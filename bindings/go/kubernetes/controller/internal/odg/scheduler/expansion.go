package scheduler

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// maxErrorText bounds the error of an expansion that is kept on the policy and shown to
// clients.
const maxErrorText = 4096

// maxRefusalsNamed is the number of resources the error of an expansion names that are
// not scanned; the others are counted.
const maxRefusalsNamed = 5

// errOutdated says that the policy an expansion works on was put again or deleted while
// it ran: what the expansion worked out is that of a spec nobody wants any more.
var errOutdated = errors.New("the policy changed while it was expanded")

// notScannedError is the error of an expansion that did all of its work and left
// resources out: the policy selects them, and its tenant may not read where their
// content is. Everything else the policy selects is recorded and scanned; the error is
// what tells the owner of the policy why these resources are not.
type notScannedError struct {
	// selected is the number of resources the policy selects.
	selected int
	// reasons says, per resource that is left out, why.
	reasons []string
}

func (e *notScannedError) Error() string {
	named := e.reasons[:min(len(e.reasons), maxRefusalsNamed)]
	text := fmt.Sprintf("%d of %d selected resources are not scanned: %s", len(e.reasons), e.selected, strings.Join(named, "; "))
	if more := len(e.reasons) - len(named); more > 0 {
		text += fmt.Sprintf("; and %d more", more)
	}
	return text
}

// expansionWorker expands the policies that are due, one after the other, until ctx is
// done.
func (s *Scheduler) expansionWorker(ctx context.Context) {
	for ctx.Err() == nil {
		policy, err := s.store.ClaimDuePolicy(ctx, s.lease)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "no policy could be claimed for expansion; it is tried again", "error", err.Error())
			}
			pause(ctx, s.o.ExpansionPoll)
		case policy == nil:
			pause(ctx, s.o.ExpansionPoll)
		default:
			s.expand(ctx, policy)
		}
	}
}

// expand expands a policy that was claimed and records how the expansion ended.
func (s *Scheduler) expand(ctx context.Context, policy *store.Policy) {
	spec, err := plan.Decode(policy.Spec)
	if err == nil && spec.Suspended {
		s.park(ctx, policy, spec)
		return
	}

	// The expansion continues the trace of the request that changed the policy; one
	// that is merely due again starts a trace of its own.
	ctx, span := telemetry.Tracer().Start(telemetry.ContextWithTraceparent(ctx, policy.Traceparent), "odg.policy_expansion",
		trace.WithAttributes(attribute.String("odg.policy.id", policy.ID), attribute.Int64("odg.policy.generation", policy.Generation)))
	defer span.End()

	if err == nil {
		work, stop := context.WithCancelCause(ctx)
		held := s.holdClaim(work, policy, stop)
		err = s.expandPolicy(work, policy, spec)
		if cause := context.Cause(work); errors.Is(cause, errOutdated) {
			err = errOutdated
		}
		stop(nil)
		<-held
	}

	finishCtx, cancel := finishing(ctx)
	defer cancel()
	var left *notScannedError
	switch {
	case errors.Is(err, errOutdated):
		// The policy is due at once (it was put again) or gone (it was deleted): there
		// is nothing to record for the spec this expansion had.
		slog.DebugContext(ctx, "the expansion of a policy that changed meanwhile was given up", "policy", policy.ID, "generation", policy.Generation)
	case err != nil && ctx.Err() != nil:
		// The process is stopping: the claim is given back, so that the policy does not
		// wait for the lease to run out.
		if err := s.store.ExtendExpansion(finishCtx, policy.ID, policy.Generation, 0); err != nil && !errors.Is(err, store.ErrLeaseLost) {
			slog.WarnContext(ctx, "the claim of a policy could not be given back", "policy", policy.ID, "error", err.Error())
		}
	case errors.As(err, &left):
		// The expansion is complete, and the policy is due again as after any other; its
		// error is the place the service has for saying what it did not scan and why.
		slog.WarnContext(ctx, "a policy selects resources its tenant may not read; they are not scanned", "policy", policy.ID,
			"tenant", policy.Tenant, "resources", len(left.reasons), "error", err.Error())
		s.finishExpansion(finishCtx, policy, s.nextExpansion(policy.ID, spec), errorText(err))
		s.metrics.expansions.Add(ctx, 1, metric.WithAttributes(attribute.String(telemetry.AttrOutcome, telemetry.OutcomeError)))
	case err != nil:
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		wait := expansionBackoff(s.o.ExpansionBackoff, policy.ExpansionFailures)
		slog.WarnContext(ctx, "the expansion of a policy failed", "policy", policy.ID, "failures", policy.ExpansionFailures+1,
			"retry_in", wait.String(), "error", err.Error())
		s.finishExpansion(finishCtx, policy, wait, errorText(err))
		s.metrics.expansions.Add(ctx, 1, metric.WithAttributes(attribute.String(telemetry.AttrOutcome, telemetry.OutcomeError)))
	default:
		s.finishExpansion(finishCtx, policy, s.nextExpansion(policy.ID, spec), "")
		s.metrics.expansions.Add(ctx, 1, metric.WithAttributes(attribute.String(telemetry.AttrOutcome, telemetry.OutcomeOK)))
	}
}

// park holds a suspended policy for as long as it would otherwise wait for its next
// expansion: it is kept with everything that was found and is not expanded. Putting the
// policy again makes it due at once.
//
// Nothing is recorded for it: a suspended policy has no expansion that finished, so the
// generation it was last expanded at stays that of the last spec that was expanded
// before it was suspended (0 when there was none), below its generation.
func (s *Scheduler) park(ctx context.Context, policy *store.Policy, spec plan.Spec) {
	err := s.store.ExtendExpansion(ctx, policy.ID, policy.Generation, s.nextExpansion(policy.ID, spec))
	if err != nil && !errors.Is(err, store.ErrLeaseLost) && ctx.Err() == nil {
		slog.WarnContext(ctx, "a suspended policy could not be put off", "policy", policy.ID, "error", err.Error())
	}
}

// holdClaim extends the claim of the policy while its expansion runs. When the claim is
// lost (the policy was put again or deleted) it ends the expansion with errOutdated. The
// returned channel is closed when it has stopped, which it does when ctx is done.
func (s *Scheduler) holdClaim(ctx context.Context, policy *store.Policy, stop context.CancelCauseFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(s.lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			err := s.store.ExtendExpansion(ctx, policy.ID, policy.Generation, s.lease)
			switch {
			case errors.Is(err, store.ErrLeaseLost):
				stop(errOutdated)
				return
			case err != nil && ctx.Err() == nil:
				slog.WarnContext(ctx, "the claim of a policy could not be extended", "policy", policy.ID, "error", err.Error())
			}
		}
	}()
	return done
}

// finishExpansion records the end of an expansion: the policy is due again after wait.
// The generation the policy was claimed with is passed on: it is the generation of the
// spec the expansion worked on, which the store keeps as the expanded generation.
func (s *Scheduler) finishExpansion(ctx context.Context, policy *store.Policy, wait time.Duration, errText string) {
	err := s.store.FinishExpansion(ctx, policy.ID, policy.Generation, time.Now().Add(wait), errText)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.WarnContext(ctx, "the end of an expansion could not be recorded; the policy is expanded again when its claim runs out",
			"policy", policy.ID, "error", err.Error())
	}
}

// nextExpansion returns how long a policy waits for its next expansion: the interval of
// its spec, or the resolve interval of the service, moved by up to ten percent either
// way. The shift is derived from the id of the policy, so that policies that were put
// together do not stay due together, and one policy keeps its rhythm. How often its
// artifacts are scanned again (the rescan interval of the spec) plays no part in it.
func (s *Scheduler) nextExpansion(policyID string, spec plan.Spec) time.Duration {
	interval := spec.Interval
	if interval <= 0 {
		interval = s.resolveInterval
	}
	return jittered(interval, policyID)
}

func jittered(interval time.Duration, policyID string) time.Duration {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(policyID))
	factor := 0.9 + 0.2*float64(hash.Sum32()%1000)/1000
	return time.Duration(float64(interval) * factor)
}

// expansionBackoff returns how long a policy waits after an expansion failed: base after
// the first failure, twice as long after every further one in a row, an hour at most.
func expansionBackoff(base time.Duration, failuresBefore int) time.Duration {
	wait := base
	for range min(failuresBefore, 30) {
		if wait >= MaxExpansionBackoff {
			break
		}
		wait *= 2
	}
	return min(wait, MaxExpansionBackoff)
}

// errorText renders an error for a policy: bounded, because it is stored and shown.
func errorText(err error) string {
	text := err.Error()
	if len(text) > maxErrorText {
		text = text[:maxErrorText] + " …"
	}
	return text
}

// usage is a resource a policy selects, between its descriptor and the queue.
type usage struct {
	resource scan.Resource
	// desc and res are the descriptor the resource was found in and the resource there.
	desc *descriptor.Descriptor
	res  *descriptor.Resource
	// labels are the labels of the resource in its descriptor, as JSON.
	labels []byte
	// refused says why the tenant of the policy may not read the content of the
	// resource, empty when it may. A refused usage is recorded without the digest of its
	// descriptor, so that it is not linked to the artifact, and gets no task.
	refused string
	// ref is the row of the resource, once it is recorded.
	ref store.ResourceRef
}

// expandPolicy works out what the policy selects and what that needs: it reads the
// covered component versions, records their selected resources version by version, and
// then, in one transaction, makes them the resources of the policy and enqueues their
// tasks.
//
// Everything is read as the tenant of the policy may read it. A repository the tenant
// is not allowed, that of the policy or one a component version of the closure is read
// from, ends the expansion before a request is sent there. A resource whose content is
// somewhere the tenant is not allowed is recorded as a usage, because the policy selects
// it, but is not linked to its artifact: the link is what gives a tenant the findings
// and the SBOMs of an artifact, whoever had it scanned. Such an expansion is complete,
// and ends with a notScannedError that names the resources.
func (s *Scheduler) expandPolicy(ctx context.Context, policy *store.Policy, spec plan.Spec) error {
	triagePolicy, err := s.triagePolicy(ctx)
	if err != nil {
		return fmt.Errorf("reading the triage policy in force: %w", err)
	}
	ocm := s.ocm.For(s.access, policy.Tenant)
	if err := ocm.CheckRepository(spec.Repository); err != nil {
		return err
	}
	versions, err := s.coveredVersions(ctx, ocm, spec)
	if err != nil {
		return err
	}

	var usages []*usage
	var refused []string
	seen := make(map[string]bool)
	for _, version := range versions {
		descriptors, err := s.descriptors(ctx, ocm, spec, version)
		if err != nil {
			return err
		}
		batch, err := selectResources(spec.Resources, descriptors, seen)
		if err != nil {
			return err
		}
		for _, u := range batch {
			err := ocm.CheckResource(ctx, spec.Repository, u.desc, u.res)
			switch {
			case errors.Is(err, ocmaccess.ErrNotAllowed):
				u.refused = err.Error()
				u.resource.Digest = ""
				refused = append(refused, u.refused)
			case err != nil:
				return err
			}
		}
		if err := s.record(ctx, policy.Tenant, spec, batch); err != nil {
			return err
		}
		usages = append(usages, batch...)
	}
	if err := s.schedule(ctx, policy, spec, triagePolicy, usages); err != nil {
		return err
	}
	for _, u := range usages {
		if u.refused != "" && u.ref.ArtifactID != nil {
			// The store keeps the link of a usage that is recorded without digest, and
			// offers nothing that takes a link back.
			slog.WarnContext(ctx, "a resource the tenant may not read any more is still linked to the artifact it was linked to before",
				"policy", policy.ID, "tenant", policy.Tenant, "resource", u.ref.ID, "artifact", *u.ref.ArtifactID, "reason", u.refused)
		}
	}
	if len(refused) > 0 {
		return &notScannedError{selected: len(usages), reasons: refused}
	}
	return nil
}

// coveredVersions returns the versions of the component the policy covers, newest
// first.
func (s *Scheduler) coveredVersions(ctx context.Context, ocm *ocmaccess.Client, spec plan.Spec) ([]string, error) {
	selector := spec.Versions
	var versions []string
	if len(selector.Exact) > 0 {
		for _, version := range selector.Exact {
			if !slices.Contains(versions, version) {
				versions = append(versions, version)
			}
		}
	} else {
		listed, err := ocm.Versions(ctx, spec.Repository, spec.Component)
		if err != nil {
			return nil, err
		}
		if versions, err = s.versioning.Filter(listed, selector.Constraint); err != nil {
			return nil, fmt.Errorf("versions.constraint: %w", err)
		}
		versions = newest(versions, selector)
	}
	if selector.ReleasedAfter == nil {
		return versions, nil
	}

	released := make([]string, 0, len(versions))
	for _, version := range versions {
		desc, err := ocm.Descriptor(ctx, spec.Repository, spec.Component, version)
		if err != nil {
			return nil, err
		}
		if !createdBefore(desc, *selector.ReleasedAfter) {
			released = append(released, version)
		}
	}
	return released, nil
}

// newest cuts versions, which are ordered newest first, to the number the selector
// asks for: the newest alone when it names neither a number nor a constraint.
func newest(versions []string, selector odgv2.VersionSelector) []string {
	limit := len(versions)
	switch {
	case selector.Latest != nil:
		limit = *selector.Latest
	case selector.Constraint == "":
		limit = 1
	}
	return versions[:max(0, min(limit, len(versions)))]
}

// createdBefore reports whether the descriptor says that its component version was
// created before t. A descriptor that does not say when it was created is not known to
// be older, and is kept.
func createdBefore(desc *descriptor.Descriptor, t time.Time) bool {
	created, err := time.Parse(time.RFC3339, desc.Component.CreationTime)
	return err == nil && created.Before(t)
}

// descriptors returns the descriptors a covered version stands for: its own and, for a
// recursive policy, those of every component version it references.
func (s *Scheduler) descriptors(ctx context.Context, ocm *ocmaccess.Client, spec plan.Spec, version string) ([]*descriptor.Descriptor, error) {
	if spec.Recursive {
		return ocm.Closure(ctx, spec.Repository, spec.Component, version)
	}
	desc, err := ocm.Descriptor(ctx, spec.Repository, spec.Component, version)
	if err != nil {
		return nil, err
	}
	return []*descriptor.Descriptor{desc}, nil
}

// selectResources returns the resources of the descriptors the selector selects, in the
// order of their identity, leaving out those an earlier call returned (seen): a
// component version that several covered versions reference is recorded once.
func selectResources(selector odgv2.ResourceSelector, descriptors []*descriptor.Descriptor, seen map[string]bool) ([]*usage, error) {
	var selected []*usage
	for _, desc := range descriptors {
		for i := range desc.Component.Resources {
			res := &desc.Component.Resources[i]
			if !selects(selector, res) {
				continue
			}
			resource := scan.FromDescriptor(desc.Component.Name, desc.Component.Version, res)
			key := identityKey(resource)
			if seen[key] {
				continue
			}
			seen[key] = true
			labels := res.Labels
			if labels == nil {
				labels = []descriptor.Label{}
			}
			raw, err := json.Marshal(labels, ocmruntime.JSONOptions)
			if err != nil {
				return nil, fmt.Errorf("labels of resource %q of %s:%s: %w", res.Name, desc.Component.Name, desc.Component.Version, err)
			}
			selected = append(selected, &usage{resource: resource, desc: desc, res: res, labels: raw})
		}
	}
	slices.SortFunc(selected, func(a, b *usage) int { return cmp.Compare(identityKey(a.resource), identityKey(b.resource)) })
	return selected, nil
}

// identityKey is the identity of a usage as one string, which is also the order usages
// are recorded in.
func identityKey(r scan.Resource) string {
	return r.ComponentName + "\x00" + r.ComponentVersion + "\x00" + r.Name + "\x00" + r.Type + "\x00" + r.Version + "\x00" +
		scan.NormaliseExtraIdentity(r.ExtraIdentity, false)
}

// selects reports whether the selector selects a resource: it matches every list of the
// selector that is not empty.
func selects(selector odgv2.ResourceSelector, res *descriptor.Resource) bool {
	if len(selector.Types) > 0 && !slices.Contains(selector.Types, res.Type) {
		return false
	}
	if len(selector.Names) > 0 && !slices.Contains(selector.Names, res.Name) {
		return false
	}
	if len(selector.Identities) == 0 {
		return true
	}
	// An identity matches when every attribute it has equals that attribute of the
	// resource; name and version are attributes beside those of the extra identity.
	identity := res.ToIdentity()
	return slices.ContainsFunc(selector.Identities, func(wanted map[string]string) bool {
		for name, value := range wanted {
			if got, ok := identity[name]; !ok || got != value {
				return false
			}
		}
		return true
	})
}

// record records the selected resources of one covered version as usages of the tenant
// of the policy, in one transaction: each is inserted or refreshed and linked to the
// artifact its descriptor names, and those that were linked to another artifact than
// before are assessed, because the findings of that artifact concern them from now on.
func (s *Scheduler) record(ctx context.Context, tenant string, spec plan.Spec, batch []*usage) error {
	if len(batch) == 0 {
		return nil
	}
	return s.store.InTx(ctx, func(tx *store.Tx) error {
		// The function may run again: nothing is kept from an earlier run.
		var linked []int64
		for _, u := range batch {
			ref, err := tx.UpsertResource(ctx, tenant, u.resource, store.OriginPolicy, spec.Repository, u.labels)
			if err != nil {
				return err
			}
			u.ref = ref
			if ref.ArtifactChanged {
				linked = append(linked, ref.ID)
			}
		}
		if len(linked) == 0 {
			return nil
		}
		_, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: linked, Cause: store.AssessLink})
		return err
	})
}

// schedule is the last transaction of an expansion. In the order the store asks for:
// the recorded resources become what the policy selects (which fails when the policy
// was put again or deleted since it was claimed); the resources the policy did not
// select before are assessed, because the rescorings of its tenant apply to them from
// now on; then the tasks the resources need are enqueued.
func (s *Scheduler) schedule(ctx context.Context, policy *store.Policy, spec plan.Spec, triagePolicy triage.Policy, usages []*usage) error {
	resourceIDs := make([]int64, 0, len(usages))
	var artifactIDs []int64
	for _, u := range usages {
		resourceIDs = append(resourceIDs, u.ref.ID)
		if u.ref.ArtifactID != nil {
			artifactIDs = append(artifactIDs, *u.ref.ArtifactID)
		}
	}
	slices.Sort(resourceIDs)
	resourceIDs = slices.Compact(resourceIDs)
	slices.Sort(artifactIDs)
	artifactIDs = slices.Compact(artifactIDs)
	traceparent := telemetry.Traceparent(ctx)

	return s.store.InTx(ctx, func(tx *store.Tx) error {
		started, _, err := tx.SetPolicyResources(ctx, policy.ID, policy.Generation, resourceIDs)
		switch {
		case errors.Is(err, store.ErrLeaseLost), errors.Is(err, store.ErrNotFound):
			return errOutdated
		case err != nil:
			return err
		}
		if len(started) > 0 {
			if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: started, Cause: store.AssessLink}); err != nil {
				return err
			}
		}
		var states []store.ArtifactScan
		if len(artifactIDs) > 0 {
			if states, err = tx.ArtifactScans(ctx, artifactIDs); err != nil {
				return err
			}
		}
		tasks, err := s.tasks(spec, triagePolicy, usages, states, traceparent)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if _, err := tx.Enqueue(ctx, task); err != nil {
				return err
			}
		}
		return nil
	})
}

// tasks returns the tasks the selected resources need, in the order the store wants
// tasks enqueued in: the tasks that find out the digest of a resource without one, by
// resource, then the tasks of artifacts, by scanner and artifact. An artifact that
// several resources are needs each task once.
func (s *Scheduler) tasks(spec plan.Spec, triagePolicy triage.Policy, usages []*usage, states []store.ArtifactScan, traceparent string) ([]store.NewTask, error) {
	byArtifact := make(map[int64][]store.ArtifactScan)
	for _, state := range states {
		byArtifact[state.ArtifactID] = append(byArtifact[state.ArtifactID], state)
	}
	type lane struct {
		scanner  string
		artifact int64
	}
	planned := make(map[lane]bool)
	resolving := make(map[int64]bool)
	now := time.Now()

	var resolve, artifact []store.NewTask
	for _, u := range usages {
		if u.refused != "" {
			// Nothing is fetched for a usage whose content the tenant may not read, and
			// nothing is scanned because of it.
			continue
		}
		if u.ref.ArtifactID == nil {
			if !resolving[u.ref.ID] {
				resolving[u.ref.ID] = true
				resolve = append(resolve, store.NewTask{
					Kind: store.TaskResolve, ResourceID: u.ref.ID, Priority: plan.PriorityResolve, Cause: store.CauseResolve,
				})
			}
			continue
		}
		id := *u.ref.ArtifactID
		needed, err := plan.ArtifactTasks(s.scanners, triagePolicy, spec, u.resource, id, byArtifact[id], now, store.CauseExpansion)
		if err != nil {
			return nil, err
		}
		for _, task := range needed {
			if key := (lane{task.Scanner, task.ArtifactID}); !planned[key] {
				planned[key] = true
				artifact = append(artifact, task)
			}
		}
	}
	slices.SortFunc(resolve, func(a, b store.NewTask) int { return cmp.Compare(a.ResourceID, b.ResourceID) })
	slices.SortFunc(artifact, func(a, b store.NewTask) int {
		return cmp.Or(cmp.Compare(a.Scanner, b.Scanner), cmp.Compare(a.ArtifactID, b.ArtifactID))
	})
	tasks := slices.Concat(resolve, artifact)
	for i := range tasks {
		tasks[i].Traceparent = traceparent
	}
	return tasks, nil
}
