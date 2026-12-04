package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Scans are the scan queue and the history of executed scans.
type Scans struct{ *core }

// Task is a task of the scan queue.
type Task struct {
	store.Task

	// Resource is a usage the task concerns, as far as the principal sees one: for a
	// resolve task the resource it resolves, for a content or match task a visible
	// resource that is the artifact (of several the one seen last). Nil when the
	// principal sees none.
	Resource *store.Resource
}

// TaskFilter selects tasks. An empty field does not restrict.
type TaskFilter struct {
	Scanner string
	Kind    store.TaskKind
	States  []store.TaskState
	// Digest selects the tasks of one artifact.
	Digest string
}

// ScanFilter selects executed scans. An empty field does not restrict.
type ScanFilter struct {
	// Digest selects the scans of one artifact.
	Digest  string
	Scanner string
	// From and To bound when the scans finished: From inclusive, To exclusive.
	From time.Time
	To   time.Time
}

// TriggerInput asks for scans of resources. At least one of Resources, Selectors and
// ResourceIDs is required.
type TriggerInput struct {
	// Resources are selectors without tenant (see Selector). Each must name what is to
	// be scanned unambiguously: one resource the principal may ask scans for, or
	// several that are one artifact.
	Resources []scan.Resource
	// Selectors are further selectors, which may name a tenant. Resources and Selectors
	// together are at most MaxSelectors.
	Selectors []Selector
	// ResourceIDs names resources by their ids, at most MaxResourceIDs.
	ResourceIDs []int64
	// Scanners are the scanners to scan with; none stands for every scanner that scans
	// the resource (scanners.Registry.Select).
	Scanners []string
	// Priority is the priority of the tasks; zero is store.PriorityCritical.
	Priority store.Priority
	// Mode is what a content scan is given; empty is scan.DefaultMode.
	Mode scan.Mode
	// Content asks for the content of the artifacts to be scanned again: a content task
	// is asked for also for a scanner that has scanned the artifact successfully, whose
	// stored SBOMs would be matched otherwise. It is for the scanners that take content.
	// Naming a scanner that reads SBOMs only (its configuration names an sbomFrom, or
	// it declares no other target) is refused; without Scanners, such scanners are left
	// out of the request: each of them that reads the inventory of a scanner that is
	// asked follows by itself when the new scan stores another inventory than the one
	// it read (store.CommitScanParams.Readers).
	Content bool
}

// ListTasks returns one page of the tasks the principal sees, ordered by id: the tasks
// of visible artifacts and the resolve tasks of visible resources.
func (s Scans) ListTasks(ctx context.Context, p auth.Principal, f TaskFilter, page store.Page) ([]Task, string, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	stored, next, err := s.store.ListTasks(ctx, store.TaskFilter{
		Visible: visible, Scanner: f.Scanner, Kind: f.Kind, States: f.States, Digest: f.Digest,
	}, page)
	if err != nil {
		return nil, "", badToken(err)
	}
	tasks, err := s.tasks(ctx, s.store.Queries, visible, stored)
	return tasks, next, err
}

// tasks adds to tasks a usage they concern that the tenants may see: to a resolve task
// the resource it resolves, to a task of an artifact a visible usage of the artifact.
func (c *core) tasks(ctx context.Context, q store.Queries, visible store.Tenants, stored []store.Task) ([]Task, error) {
	tasks := make([]Task, len(stored))
	var resolved, artifacts []int64
	for i := range stored {
		tasks[i].Task = stored[i]
		switch {
		case stored[i].ResourceID != nil:
			resolved = append(resolved, *stored[i].ResourceID)
		case stored[i].ArtifactID != nil:
			artifacts = append(artifacts, *stored[i].ArtifactID)
		}
	}
	var resources, usages []store.Resource
	if len(resolved) > 0 {
		slices.Sort(resolved)
		var err error
		if resources, err = q.GetResources(ctx, slices.Compact(resolved)); err != nil {
			return nil, err
		}
	}
	if len(artifacts) > 0 {
		slices.Sort(artifacts)
		var err error
		if usages, err = q.VisibleUsages(ctx, slices.Compact(artifacts), visible); err != nil {
			return nil, err
		}
	}
	for i := range tasks {
		switch {
		case tasks[i].ResourceID != nil:
			at, found := slices.BinarySearchFunc(resources, *tasks[i].ResourceID, func(r store.Resource, id int64) int { return cmp.Compare(r.ID, id) })
			if found {
				tasks[i].Resource = &resources[at]
			}
		case tasks[i].ArtifactID != nil:
			// The usages are ordered by artifact.
			at, found := slices.BinarySearchFunc(usages, *tasks[i].ArtifactID, func(r store.Resource, id int64) int {
				return cmp.Compare(*r.ArtifactID, id)
			})
			if found {
				tasks[i].Resource = &usages[at]
			}
		}
	}
	return tasks, nil
}

// task returns a task when it is visible in the scope: the artifact of the task, or the
// resource it resolves, is. It returns nil for a task that does not exist or is not
// visible.
func (c *core) task(ctx context.Context, id int64, scope auth.Scope, visible store.Tenants) (*store.Task, error) {
	task, err := c.store.GetTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var seen bool
	switch {
	case scope.All():
		seen = true
	case task.ResourceID != nil:
		seen, err = c.resourceVisible(ctx, *task.ResourceID, scope)
	case task.Digest != "":
		seen, err = c.artifactVisible(ctx, task.Digest, visible)
	}
	if err != nil || !seen {
		return nil, err
	}
	return task, nil
}

// GetTask returns a task the principal sees.
func (s Scans) GetTask(ctx context.Context, p auth.Principal, id int64) (*Task, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	task, err := s.task(ctx, id, scope, visible)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, notFoundf("task %d does not exist", id)
	}
	return s.one(ctx, s.store.Queries, visible, task)
}

// one returns a single task as the lists return it.
func (c *core) one(ctx context.Context, q store.Queries, visible store.Tenants, task *store.Task) (*Task, error) {
	tasks, err := c.tasks(ctx, q, visible, []store.Task{*task})
	if err != nil {
		return nil, err
	}
	return &tasks[0], nil
}

// writable returns a task the principal may change, and what the principal sees.
//
// A task of an artifact belongs to every tenant that has a usage of the artifact: all of
// them wait for its scan. Changing it therefore needs the whole audience: a role that
// permits changing the queue and covers each of these tenants. A resolve task belongs to
// the tenant of the resource it resolves. A task the principal does not see does not
// exist for it; one it sees and may not change is refused.
func (c *core) writable(ctx context.Context, p auth.Principal, id int64) (*store.Task, store.Tenants, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, store.Tenants{}, err
	}
	read := p.Scope(readers...)
	visible, err := c.visible(ctx, read)
	if err != nil {
		return nil, store.Tenants{}, err
	}
	task, err := c.task(ctx, id, read, visible)
	if err != nil {
		return nil, store.Tenants{}, err
	}
	if task == nil {
		return nil, store.Tenants{}, notFoundf("task %d does not exist", id)
	}
	if write.All() {
		return task, visible, nil
	}
	var audience []string
	switch {
	case task.ResourceID != nil:
		resource, err := c.store.GetResource(ctx, *task.ResourceID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, store.Tenants{}, err
		}
		if err == nil {
			audience = []string{resource.Tenant}
		}
	case task.ArtifactID != nil:
		if audience, err = c.store.ArtifactTenants(ctx, *task.ArtifactID); err != nil {
			return nil, store.Tenants{}, err
		}
	}
	// A task nobody's usage stands behind concerns the service as a whole, which only a
	// role that covers every tenant may change.
	permitted := len(audience) > 0
	for _, tenant := range audience {
		permitted = permitted && write.Matches(tenant)
	}
	if !permitted {
		return nil, store.Tenants{}, deniedf("no role of the principal permits changing task %d: a task belongs to every tenant "+
			"that uses its artifact, and a writing role must cover all of them", id)
	}
	return task, visible, nil
}

// taskEvent is the event of a change of a task a client asked for. It names what the
// task is about, which is what makes it visible: its artifact, or the resource it
// resolves.
func taskEvent(kind string, p auth.Principal, task *store.Task, more map[string]any) (store.Event, error) {
	members := map[string]any{"task_id": task.ID, "kind": string(task.Kind), "priority": task.Priority.String()}
	if task.Scanner != "" {
		members["scanner"] = task.Scanner
	}
	for member, value := range more {
		members[member] = value
	}
	data, err := eventData(members)
	if err != nil {
		return store.Event{}, err
	}
	return store.Event{Kind: kind, Actor: p.Actor(), ArtifactID: task.ArtifactID, ResourceID: task.ResourceID, Data: data}, nil
}

// UpdatePriority changes the priority of a task and returns the task.
func (s Scans) UpdatePriority(ctx context.Context, p auth.Principal, id int64, priority store.Priority) (*Task, error) {
	if !priority.Valid() {
		return nil, invalidf("priority must be one of low, medium, high and critical")
	}
	before, visible, err := s.writable(ctx, p, id)
	if err != nil {
		return nil, err
	}
	var updated *Task
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		task, err := tx.UpdatePriority(ctx, id, priority)
		if errors.Is(err, store.ErrNotFound) {
			return notFoundf("task %d does not exist", id)
		}
		if err != nil {
			return err
		}
		if before.Priority != priority {
			event, err := taskEvent(store.EventScanTaskPriorityChanged, p, task, map[string]any{"previous": before.Priority.String()})
			if err != nil {
				return err
			}
			if err := tx.AppendEvent(ctx, event); err != nil {
				return err
			}
		}
		updated, err = s.one(ctx, tx.Queries, visible, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// Retry makes a failed task pending again and returns it. A task in another state is a
// conflict.
func (s Scans) Retry(ctx context.Context, p auth.Principal, id int64) (*Task, error) {
	_, visible, err := s.writable(ctx, p, id)
	if err != nil {
		return nil, err
	}
	var retried *Task
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		task, err := tx.Retry(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFailed):
			return conflictf("task %d has not failed; only a failed task is retried", id)
		case errors.Is(err, store.ErrNotFound):
			return notFoundf("task %d does not exist", id)
		case err != nil:
			return err
		}
		event, err := taskEvent(store.EventScanTaskRetried, p, task, nil)
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(ctx, event); err != nil {
			return err
		}
		retried, err = s.one(ctx, tx.Queries, visible, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	return retried, nil
}

// DeleteTask removes a task from the queue, whatever its state.
func (s Scans) DeleteTask(ctx context.Context, p auth.Principal, id int64) error {
	task, _, err := s.writable(ctx, p, id)
	if err != nil {
		return err
	}
	return s.store.InTx(ctx, func(tx *store.Tx) error {
		deleted, err := tx.DeleteTasks(ctx, []int64{id})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return notFoundf("task %d does not exist", id)
		}
		event, err := taskEvent(store.EventScanTaskDeleted, p, task, map[string]any{"state": string(task.State)})
		if err != nil {
			return err
		}
		return tx.AppendEvent(ctx, event)
	})
}

// target is a resource scans are asked for, with the name the request gave it.
type target struct {
	resource store.TrackedResource
	name     string
}

// targets returns the resources a request for scans names, each one the principal may
// ask scans for.
//
// A selector names one resource, or several that are one artifact (the same resource in
// several tenants): the tasks are those of the artifact, whichever of them is taken.
// Anything else it matches is ambiguous. A selector or an id that names nothing the
// principal may ask scans for is refused when the principal sees it as a reader, and
// otherwise is a conflict: no scan policy covers it.
func (c *core) targets(ctx context.Context, writable, readable store.Tenants, named []Selector, ids []int64) ([]target, error) {
	var targets []target
	for _, selector := range named {
		matched, more, err := c.match(ctx, writable, selector, ambiguityShown)
		if err != nil {
			return nil, err
		}
		if len(matched) == 0 {
			seen, _, err := c.match(ctx, readable, selector, 1)
			if err != nil {
				return nil, err
			}
			if len(seen) > 0 {
				return nil, deniedf("no role of the principal permits asking for scans of resource %s", describe(selector))
			}
			return nil, conflictf("resource %s is not covered by a scan policy: no tracked resource matches it", describe(selector))
		}
		if len(matched) > 1 {
			one := !more && matched[0].ArtifactID != nil
			for i := range matched {
				one = one && matched[i].ArtifactID != nil && *matched[i].ArtifactID == *matched[0].ArtifactID
			}
			if !one {
				return nil, ambiguous(selector, matched, more)
			}
		}
		targets = append(targets, target{resource: matched[0], name: describe(selector)})
	}

	found, err := c.byIDs(ctx, writable, ids)
	if err != nil {
		return nil, err
	}
	var missing []int64
	for _, id := range ids {
		at, ok := slices.BinarySearchFunc(found, id, func(r store.TrackedResource, id int64) int { return cmp.Compare(r.ID, id) })
		if !ok {
			missing = append(missing, id)
			continue
		}
		targets = append(targets, target{resource: found[at], name: "with id " + strconv.FormatInt(id, 10)})
	}
	if len(missing) > 0 {
		seen, err := c.byIDs(ctx, readable, missing)
		if err != nil {
			return nil, err
		}
		if len(seen) > 0 {
			return nil, deniedf("no role of the principal permits asking for scans of the resource with id %d", seen[0].ID)
		}
		return nil, conflictf("the resource with id %d is not covered by a scan policy: no tracked resource has that id", missing[0])
	}
	return targets, nil
}

// Trigger enqueues scans of resources with the cause store.CauseTrigger and returns the
// tasks as they are queued, ordered by id; a task several resources share is returned
// once.
//
// Every selector and id must name what is to be scanned unambiguously, among the
// resources the principal may ask scans for (see TriggerInput). Asking for a scan harms
// nobody: the tenant of the resource is enough, also when other tenants use the
// artifact. For a resource whose artifact is known, one task per scanner is asked for:
// a content task when the scanner never scanned the artifact successfully, a match task
// otherwise. For a resource without digest a resolve task is asked for. A resource that
// matches nothing visible, or whose content cannot be fetched because only uploads or
// imports use its artifact, is a conflict: no scan policy covers it.
//
// Without scanners named, the scanners are those a scan policy would get for the
// resource (scanners.Registry.Select), also one that is down at present: its task waits
// in the queue until it is back.
//
// With TriggerInput.Content a content task is asked for whatever the scanner has
// scanned: the content is fetched and scanned again, the inventory the scanner stored
// is replaced by the one of the new scan, and its report is committed like any other
// (a report that says what the last one said changes no finding and keeps no new
// evidence). The queue stays what it is: there is one task per scanner and artifact, a
// match task that is queued becomes the content task, one that a worker has runs once
// more as content when its work ends, and a content task that is queued or running
// satisfies the request. It is asked of the scanners that take content only (see
// TriggerInput.Content); a resource without digest gets its resolve task as always.
func (s Scans) Trigger(ctx context.Context, p auth.Principal, in TriggerInput) ([]Task, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	named := selectors(in.Resources, in.Selectors)
	if len(named) == 0 && len(in.ResourceIDs) == 0 {
		return nil, invalidf("at least one of resources and resource_ids is required")
	}
	if in.Priority == 0 {
		in.Priority = store.PriorityCritical
	}
	if !in.Priority.Valid() {
		return nil, invalidf("priority must be one of low, medium, high and critical")
	}
	if in.Mode == "" {
		in.Mode = scan.DefaultMode
	}
	if _, err := scan.ParseMode(string(in.Mode)); err != nil {
		return nil, invalidf("mode %q is not one of binary, sbom and sbom_with_binary_fallback", in.Mode)
	}
	for _, name := range in.Scanners {
		if _, ok := s.scanners.Get(name); !ok {
			return nil, invalidf("scanner %q is not configured", name)
		}
	}
	if err := checkSelectors(named); err != nil {
		return nil, err
	}
	if err := checkIDs(in.ResourceIDs); err != nil {
		return nil, err
	}
	writable, err := s.visible(ctx, write)
	if err != nil {
		return nil, err
	}
	readable, err := s.visible(ctx, p.Scope(readers...))
	if err != nil {
		return nil, err
	}
	policy, err := s.policy(ctx)
	if err != nil {
		return nil, err
	}
	// The scanners of a resource are selected from what the scanners declare, as it is
	// kept for all processes of the service.
	if _, err := s.scanners.Recall(ctx); err != nil {
		return nil, err
	}
	// Whether a scanner takes content is part of what it declares.
	if in.Content {
		for _, name := range in.Scanners {
			if !s.scanners.SBOMOnly(name) {
				continue
			}
			reads := "the SBOMs that come with an artifact"
			if source := s.scanners.SBOMFrom(name); source != "" {
				reads = fmt.Sprintf("the SBOMs scanner %q stores", source)
			}
			return nil, invalidf("scanner %q is given no content: it reads %s. The content can be scanned again by the scanners that take it: "+
				"name those, or name none. A scanner that reads their SBOMs is asked again by itself when a scan stores another inventory", name, reads)
		}
	}
	traceparent := telemetry.Traceparent(ctx)

	targets, err := s.targets(ctx, writable, readable, named, in.ResourceIDs)
	if err != nil {
		return nil, err
	}
	var requests []store.NewTask
	for _, wanted := range targets {
		resource := wanted.resource
		task := store.NewTask{Mode: in.Mode, Priority: in.Priority, Cause: store.CauseTrigger, Traceparent: traceparent}
		if resource.ArtifactID == nil {
			if len(resource.Repository) == 0 {
				return nil, conflictf("resource %s is not covered by a scan policy: its content cannot be fetched", wanted.name)
			}
			task.Kind, task.ResourceID = store.TaskResolve, resource.ID
			requests = append(requests, task)
			continue
		}
		if _, err := s.store.UsageFor(ctx, *resource.ArtifactID); errors.Is(err, store.ErrNotFound) {
			return nil, conflictf("resource %s is not covered by a scan policy: only uploads or imports use its artifact", wanted.name)
		} else if err != nil {
			return nil, err
		}
		selected, err := s.scanners.Select(resource.Resource.Resource, policy, in.Scanners)
		if err != nil {
			return nil, invalidf("%v", err)
		}
		for _, scanner := range selected {
			task.Kind, task.Scanner, task.ArtifactID = store.TaskContent, scanner, *resource.ArtifactID
			if in.Content {
				// The scanners that read SBOMs follow the scan that brings new ones.
				if s.scanners.SBOMOnly(scanner) {
					continue
				}
				requests = append(requests, task)
				continue
			}
			for i := range resource.LastScans {
				if resource.LastScans[i].Scanner == scanner && resource.LastScans[i].SucceededAt != nil {
					task.Kind = store.TaskMatch
				}
			}
			requests = append(requests, task)
		}
	}

	// Tasks are enqueued in a stable order: resolve tasks by resource, the others by
	// scanner and artifact.
	slices.SortFunc(requests, func(a, b store.NewTask) int {
		return cmp.Or(cmp.Compare(a.Scanner, b.Scanner), cmp.Compare(a.ArtifactID, b.ArtifactID), cmp.Compare(a.ResourceID, b.ResourceID))
	})
	requests = slices.CompactFunc(requests, func(a, b store.NewTask) bool {
		return a.Scanner == b.Scanner && a.ArtifactID == b.ArtifactID && a.ResourceID == b.ResourceID
	})

	var tasks []Task
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		queued := make([]store.Task, 0, len(requests))
		events := make([]store.Event, 0, len(requests))
		for _, request := range requests {
			task, err := tx.Enqueue(ctx, request)
			if err != nil {
				return fmt.Errorf("enqueueing a %s task: %w", request.Kind, err)
			}
			members := map[string]any{"state": string(task.State)}
			if in.Content && request.Kind == store.TaskContent {
				// The content was asked for, whatever the scanner had scanned.
				members["content"] = true
			}
			event, err := taskEvent(store.EventScanTaskTriggered, p, task, members)
			if err != nil {
				return err
			}
			queued, events = append(queued, *task), append(events, event)
		}
		if err := tx.AppendEvents(ctx, events); err != nil {
			return err
		}
		slices.SortFunc(queued, func(a, b store.Task) int { return cmp.Compare(a.ID, b.ID) })
		var err error
		tasks, err = s.tasks(ctx, tx.Queries, readable, queued)
		return err
	})
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// List returns one page of the executed scans of artifacts the principal sees, newest
// first.
func (s Scans) List(ctx context.Context, p auth.Principal, f ScanFilter, page store.Page) ([]store.Scan, string, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return nil, "", invalidf("from must be before to")
	}
	scans, next, err := s.store.ListScans(ctx, store.ScanFilter{
		Visible: visible, Digest: f.Digest, Scanner: f.Scanner, From: f.From, To: f.To,
	}, page)
	return scans, next, badToken(err)
}

// Evidence returns the evidence of a scan of an artifact the principal sees: what the
// scanner delivered, from which the findings of the scan were derived. WriteEvidence
// writes its document.
//
// Not found is a scan that does not exist, one of an artifact the principal sees no
// usage of, and one without evidence: a scan that failed or was skipped, uploaded scan
// information, and a scan whose evidence the retention removed.
func (s Scans) Evidence(ctx context.Context, p auth.Principal, scanID int64) (*store.StoredEvidence, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	evidence, err := s.store.ScanEvidence(ctx, visible, scanID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFoundf("scan %d does not exist or has no evidence", scanID)
	}
	return evidence, err
}

// WriteEvidence writes the document of an evidence that Evidence returned to w, as it
// is read from the store: the bytes the digest of the evidence is the digest of.
func (s Scans) WriteEvidence(ctx context.Context, evidence *store.StoredEvidence, w io.Writer) error {
	return s.store.WriteEvidence(ctx, evidence, w)
}
