package scheduler

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// SeverityClean is the severity a summary names for a finding type nothing is open of.
const SeverityClean = "CLEAN"

// maxSummaryVersions is the number of component versions a summary lists.
const maxSummaryVersions = 50

// summarise is one round of the summariser: it claims the summaries that have been out
// of date for long enough, computes each from what the store has, holding neither lock
// nor transaction, and saves it with the number of its claim. A summary that was marked
// again while it was computed stays dirty and is computed again; one whose claim another
// process took over meanwhile is that process's to save.
func (s *Scheduler) summarise(ctx context.Context) error {
	claimed, err := s.store.ClaimDirty(ctx, s.o.SummaryDebounce, summaryBatch, summaryLease)
	if err != nil {
		return err
	}
	var errs []error
	for _, dirty := range claimed {
		if ctx.Err() != nil {
			break
		}
		data, err := s.store.PolicySummary(ctx, dirty.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		raw, err := json.Marshal(Summarise(data), ocmruntime.JSONOptions)
		if err != nil {
			errs = append(errs, fmt.Errorf("summary of policy %q: %w", dirty.ID, err))
			continue
		}
		// The summary and the digest of the resources are of the one read above. A
		// transaction of its own, as the store asks: saving takes the lock that orders
		// the revisions.
		_, _, err = s.store.SaveSummary(ctx, dirty.ID, raw, data.Resources, dirty.Seq)
		if err != nil && !errors.Is(err, store.ErrLeaseLost) && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tally sums up the open findings of one finding type.
type tally struct {
	open     int
	severity string
	value    int
}

func (t *tally) add(row *store.SummaryRow) {
	t.open += row.Open
	if row.Open == 0 {
		return
	}
	// Of several categorisations with the highest value the one whose id sorts first,
	// as the store does within a row.
	if t.severity == "" || row.WorstValue > t.value || (row.WorstValue == t.value && row.WorstSeverity < t.severity) {
		t.severity, t.value = row.WorstSeverity, row.WorstValue
	}
}

// tallies sums up open findings per finding type.
type tallies map[scan.FindingType]*tally

func (t tallies) add(row *store.SummaryRow) {
	entry := t[row.Type]
	if entry == nil {
		entry = &tally{}
		t[row.Type] = entry
	}
	entry.add(row)
}

// summaries returns one entry per finding type, ordered by type. It is never nil.
func (t tallies) summaries() []odgv2.FindingSummary {
	out := make([]odgv2.FindingSummary, 0, len(t))
	for findingType, entry := range t {
		severity := entry.severity
		if entry.open == 0 {
			severity = SeverityClean
		}
		out = append(out, odgv2.FindingSummary{Type: string(findingType), Severity: severity, Open: entry.open})
	}
	slices.SortFunc(out, func(a, b odgv2.FindingSummary) int { return cmp.Compare(a.Type, b.Type) })
	return out
}

// Summarise computes the summary of a scan policy from what the store has about the
// resources it selects.
//
// Every count is a count of resources: a resource is scanned, pending or failed as its
// store.PolicyUsage says, and an open finding of an artifact counts once for every
// resource that is the artifact. A resource that is no artifact and has no task that
// would find out which one it is counts as failed as well: nothing is going to scan it.
// That is what an expansion leaves of a resource whose content the tenant of the policy
// may not read (the link error of the usage says so). The finding entries are never nil,
// so that they are written as arrays.
func Summarise(data *store.PolicySummaryData) odgv2.PolicySummary {
	summary := odgv2.PolicySummary{Resources: len(data.Usages)}

	type version struct {
		component, version string
		resources          int
		lastSeen           time.Time
		findings           tallies
	}
	type versionKey struct{ component, version string }
	versions := make(map[versionKey]*version)
	versionOf := make(map[int64]*version, len(data.Usages))
	artifacts := make(map[int64]struct{}, len(data.Usages))

	for i := range data.Usages {
		u := &data.Usages[i]
		if u.ArtifactID != nil {
			artifacts[*u.ArtifactID] = struct{}{}
		}
		if u.Scanned() {
			summary.Scanned++
		}
		if u.Pending() {
			summary.Pending++
		}
		if u.Failed() || unreachable(u) {
			summary.Failed++
		}
		if u.LastScanAt != nil && (summary.LastScanAt == nil || u.LastScanAt.After(*summary.LastScanAt)) {
			summary.LastScanAt = u.LastScanAt
		}
		if u.OldestPendingAt != nil && (summary.OldestPendingAt == nil || u.OldestPendingAt.Before(*summary.OldestPendingAt)) {
			summary.OldestPendingAt = u.OldestPendingAt
		}

		key := versionKey{u.ComponentName, u.ComponentVersion}
		v := versions[key]
		if v == nil {
			v = &version{component: u.ComponentName, version: u.ComponentVersion, findings: tallies{}}
			versions[key] = v
		}
		v.resources++
		if u.LastSeenAt.After(v.lastSeen) {
			v.lastSeen = u.LastSeenAt
		}
		versionOf[u.ResourceID] = v
	}
	summary.Artifacts = len(artifacts)

	all := tallies{}
	for i := range data.Findings {
		row := &data.Findings[i]
		all.add(row)
		if v := versionOf[row.ResourceID]; v != nil {
			v.findings.add(row)
		}
	}
	summary.Findings = all.summaries()

	// The component versions that were seen last, in the order of component and version.
	listed := make([]*version, 0, len(versions))
	for _, v := range versions {
		listed = append(listed, v)
	}
	byName := func(a, b *version) int {
		return cmp.Or(cmp.Compare(a.component, b.component), cmp.Compare(a.version, b.version))
	}
	if len(listed) > maxSummaryVersions {
		slices.SortFunc(listed, func(a, b *version) int {
			return cmp.Or(b.lastSeen.Compare(a.lastSeen), byName(a, b))
		})
		listed = listed[:maxSummaryVersions]
	}
	slices.SortFunc(listed, byName)
	summary.Versions = make([]odgv2.VersionSummary, 0, len(listed))
	for _, v := range listed {
		summary.Versions = append(summary.Versions, odgv2.VersionSummary{
			Component: v.component, Version: v.version, Resources: v.resources, Worst: v.findings.summaries(),
		})
	}
	return summary
}

// unreachable reports whether nothing is going to scan a usage: it is linked to no
// artifact, and no task finds out its digest or has failed doing so.
func unreachable(u *store.PolicyUsage) bool {
	return u.ArtifactID == nil && u.TasksPending+u.TasksRunning+u.TasksFailed == 0
}
