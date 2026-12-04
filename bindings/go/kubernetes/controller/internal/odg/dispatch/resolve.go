package dispatch

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
)

// digestPrefix is the prefix of the digests artifacts of resolved resources get.
const digestPrefix = "sha256:"

// resolve works on a task that finds out which artifact a resource is whose descriptor
// declares no digest: it fetches the content, takes its SHA-256, links the resource to
// the artifact of that digest and enqueues the scans the artifact needs. A resource
// whose content changed is linked to another artifact than before, which is how a
// change of such a resource is noticed at all.
//
// Everything is read as the tenant of the resource may read it. A resource whose
// content is somewhere its tenant is not allowed is not linked, whatever its descriptor
// declares by now (the error matches ocmaccess.ErrNotAllowed). That is not a failure
// of the task but its result, the one an expansion that finds the same comes to: the
// usage is recorded with the reason as its link error and without a link, and the
// task ends (see refused).
func (d *Dispatcher) resolve(r *run) error {
	task := r.task
	if task.ResourceID == nil {
		return fmt.Errorf("task %d of kind %s has no resource", task.ID, task.Kind)
	}
	resource, err := d.store.GetResource(r.ctx, *task.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		return d.resolved(r, nil, "", "")
	}
	if err != nil {
		return err
	}
	if len(resource.Repository) == 0 {
		// An upload or an import: nothing says where its content is.
		slog.WarnContext(r.ctx, "a resource without repository cannot be resolved", "task", task.ID, "resource", resource.ID)
		return d.resolved(r, nil, "", "")
	}

	digest, mediaType, err := d.digestOf(r, resource)
	switch {
	case errors.Is(err, ocmaccess.ErrNotAllowed):
		return d.refused(r, resource, err)
	case err != nil:
		return err
	}
	return d.resolved(r, resource, digest, mediaType)
}

// digestOf finds out the digest of the artifact a resource is, reading everything as
// the tenant of the resource may read it.
func (d *Dispatcher) digestOf(r *run, resource *store.Resource) (digest, mediaType string, err error) {
	ocm := d.ocm.For(d.access, resource.Tenant)
	if err := ocm.CheckRepository(resource.Repository); err != nil {
		return "", "", err
	}
	if err := d.takeToken(r, resource.Repository); err != nil {
		return "", "", err
	}
	desc, err := ocm.Descriptor(r.ctx, resource.Repository, resource.ComponentName, resource.ComponentVersion)
	if err != nil {
		return "", "", err
	}
	res, err := findResource(desc, resource.Resource)
	if err != nil {
		return "", "", err
	}
	if err := ocm.CheckResource(r.ctx, resource.Repository, desc, res); err != nil {
		return "", "", err
	}
	// A descriptor that declares a digest by now needs no download.
	if digest = scan.DigestString(res.Digest); digest != "" {
		return digest, "", nil
	}
	source, err := ocm.Source(r.ctx, resource.Repository, desc)
	if err != nil {
		return "", "", err
	}
	content, err := source.Download(r.ctx, res)
	if err != nil {
		return "", "", fmt.Errorf("failed to download resource %q: %w", res.Name, err)
	}
	if content == nil {
		return "", "", fmt.Errorf("download of resource %q returned no content", res.Name)
	}
	if digest, mediaType, err = contentDigest(content); err != nil {
		return "", "", fmt.Errorf("content of resource %q: %w", res.Name, err)
	}
	return digest, mediaType, r.ctx.Err()
}

// refused ends a resolve task whose resource its tenant may not read, in one
// transaction and as an expansion records such a resource: the usage gets the reason
// as its link error and loses a link it had, the assessments it had from that link are
// brought to an end, and the task ends. Nothing failed: no attempt is counted and no
// error is kept on a task, and the summaries of the policies that select the resource
// count it as one that cannot be scanned.
//
// The locks are taken in the order of the store: the resource, the artifact it was
// linked to and its assessments, then the task.
func (d *Dispatcher) refused(r *run, resource *store.Resource, cause error) error {
	task := r.task
	ctx, cancel := r.settling(max(2*d.lease, minCommitTimeout))
	defer cancel()
	reason := cause.Error()
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		ref, err := tx.UpsertRefusedResource(ctx, resource.Tenant, resource.Resource, resource.Repository, resource.Labels, reason)
		if err != nil {
			return err
		}
		if ref.Unlinked {
			if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink}); err != nil {
				return err
			}
		}
		return d.finish(ctx, tx, r)
	})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "a resource its tenant may not read is not linked to an artifact and not scanned", "task", task.ID,
		"resource", resource.ID, "tenant", resource.Tenant, "component", resource.ComponentName, "version", resource.ComponentVersion,
		"name", resource.Name, "reason", reason)
	return nil
}

// contentDigest returns the SHA-256 digest of content, as "sha256:<hex>", and its media
// type when it has one. The digest the content knows of itself is used when it is a
// SHA-256 digest; otherwise the content is read once and hashed.
func contentDigest(content blob.ReadOnlyBlob) (digest, mediaType string, err error) {
	if aware, ok := content.(blob.MediaTypeAware); ok {
		mediaType, _ = aware.MediaType()
	}
	if aware, ok := content.(blob.DigestAware); ok {
		if known, ok := aware.Digest(); ok && strings.HasPrefix(known, digestPrefix) {
			return known, mediaType, nil
		}
	}
	reader, err := content.ReadCloser()
	if err != nil {
		return "", "", err
	}
	hash := sha256.New()
	_, err = blob.CopyReader(hash, reader)
	if err = errors.Join(err, reader.Close()); err != nil {
		return "", "", err
	}
	return digestPrefix + hex.EncodeToString(hash.Sum(nil)), mediaType, nil
}

// planAttempts is how often the scans of a resolved resource are planned at most when
// what the scanners declare keeps changing while they are planned.
const planAttempts = 3

// errRedeclared says that what the scanners declare changed between the moment it was
// recalled and the transaction that was to enqueue what was planned from it.
var errRedeclared = errors.New("what the scanners declare changed while the scans of the resource were planned")

// resolved ends a resolve task, in one transaction: the resource is linked to the
// artifact with the given digest and, when that is another artifact than before,
// assessed (the findings of the artifact concern it from now on); the scans the artifact
// needs under the policies that select the resource are enqueued; the task ends. Without
// a resource there is nothing to link, and the task just ends.
//
// The scans are planned as an expansion plans them, with what the scanners declare to
// scan as it is kept for all processes of the service: it is recalled first, so that a
// scanner counts that has not answered this process. The transaction holds the
// declarations at the revision that was recalled. When a scanner declared something
// meanwhile, the scans are planned again; a declaration that comes in later waits for
// the transaction, and the expansions it makes due find the resource linked.
//
// The locks are taken in the order of the store: the scanner declarations, the
// resource, the artifact and its assessments, then tasks, the task of this run first.
func (d *Dispatcher) resolved(r *run, resource *store.Resource, digest, mediaType string) error {
	task := r.task
	ctx, cancel := r.settling(max(2*d.lease, minCommitTimeout))
	defer cancel()
	if resource == nil {
		return d.store.InTx(ctx, func(tx *store.Tx) error { return d.finish(ctx, tx, r) })
	}

	specs, err := d.selecting(r, resource.ID)
	if err != nil {
		return err
	}
	triagePolicy, err := d.triagePolicy(ctx)
	if err != nil {
		return fmt.Errorf("reading the triage policy in force: %w", err)
	}
	linked := resource.Resource
	linked.Digest = digest
	traceparent := telemetry.Traceparent(r.ctx)
	now := time.Now()

	var artifactID int64
	var changed bool
	for attempt := 1; ; attempt++ {
		declarations, err := d.scanners.Recall(ctx)
		if err != nil {
			return err
		}
		err = d.store.InTx(ctx, func(tx *store.Tx) error {
			// The function may run again: nothing is kept from an earlier run.
			held, err := tx.HoldScannerDeclarations(ctx, declarations)
			if err != nil {
				return err
			}
			if !held {
				return errRedeclared
			}
			if artifactID, changed, err = tx.LinkArtifact(ctx, resource.ID, digest, mediaType); err != nil {
				return err
			}
			if changed {
				if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{resource.ID}, Cause: store.AssessLink}); err != nil {
					return err
				}
			}
			states, err := tx.ArtifactScans(ctx, []int64{artifactID})
			if err != nil {
				return err
			}
			var tasks []store.NewTask
			for _, spec := range specs {
				needed, err := plan.ArtifactTasks(d.scanners, triagePolicy, spec, linked, artifactID, states, now, store.CauseResolve)
				if err != nil {
					// The policy names a scanner the service does not have: its expansion
					// reports that. The other policies get their scans.
					slog.WarnContext(ctx, "the scans of a resolved resource could not be planned for one of its policies",
						"task", task.ID, "resource", resource.ID, "error", err.Error())
					continue
				}
				for _, candidate := range needed {
					if !slices.ContainsFunc(tasks, func(t store.NewTask) bool { return t.Scanner == candidate.Scanner }) {
						candidate.Traceparent = traceparent
						tasks = append(tasks, candidate)
					}
				}
			}
			slices.SortFunc(tasks, func(a, b store.NewTask) int { return cmp.Compare(a.Scanner, b.Scanner) })

			if err := tx.Heartbeat(ctx, task.ID, d.owner, d.lease); err != nil {
				return err
			}
			for _, needed := range tasks {
				if _, err := tx.Enqueue(ctx, needed); err != nil {
					return err
				}
			}
			return tx.FinishTask(ctx, task.ID, store.TaskResolve)
		})
		if errors.Is(err, errRedeclared) && attempt < planAttempts {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	slog.InfoContext(ctx, "resource resolved", "task", task.ID, "resource", resource.ID, "component", resource.ComponentName,
		"version", resource.ComponentVersion, "name", resource.Name, "digest", digest, "artifact", artifactID, "changed", changed)
	return nil
}

// selecting returns the specs of the scan policies that select a resource at present
// and are not suspended.
func (d *Dispatcher) selecting(r *run, resourceID int64) ([]plan.Spec, error) {
	var specs []plan.Spec
	page := store.Page{Size: store.MaxPageSize}
	for {
		policies, next, err := d.store.ListPolicies(r.ctx, store.PolicyFilter{Visible: store.AllTenants(), ResourceID: resourceID}, page)
		if err != nil {
			return nil, err
		}
		for i := range policies {
			spec, err := plan.Decode(policies[i].Spec)
			if err != nil || spec.Suspended {
				// A spec that cannot be read is the error of that policy's expansion.
				continue
			}
			specs = append(specs, spec)
		}
		if next == "" {
			return specs, nil
		}
		page.Token = next
	}
}
