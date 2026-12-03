package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// UsageState is everything the revision of a usage is made of ([PolicyResource.Revision]):
// the values whose change a reader of the usage and its findings can see, and none that
// only says that time has passed. The store keeps every one of them anyway or counts it
// up where the change happens, so no finding and no assessment is read for a revision.
//
// It is one type with one hash so that the two readers of it cannot disagree about what
// a change is: the revision a reference of a policy is listed with
// ([Queries.ListPolicyResources]), and what gives the summary of a policy a new revision
// although the summary itself says the same ([Queries.SaveSummary], [ResourcesDigest]).
type UsageState struct {
	// Digest is the digest of the artifact the usage is, empty while it is none.
	Digest string
	// LinkError says why the usage is not linked to the artifact its descriptor names
	// (Resource.LinkError).
	LinkError string
	// FindingChanges counts the times findings of the artifact were changed by
	// something else than a scan report: an upload, an explicit resolve
	// (artifacts.revision).
	FindingChanges int64
	// Assessed counts the assessment runs that wrote an assessment of the usage: the sum
	// of resource_summaries.revision over its rows. It moves with a rescoring that
	// leaves every count alone, with another due date, with another policy hash.
	Assessed int64
	// Policies are the ids of the scan policies that select the usage, sorted.
	Policies []string
	// Scans are the outcomes of the last scan of every scanner, sorted by scanner.
	Scans []ScanOutcome
	// FailedTasks are the tasks of the usage that failed for good, sorted by id: the
	// scans of its artifact and the task resolving its digest. A task that is pending,
	// running or waiting is none of them, and neither is one that writes decisions back
	// to a source.
	FailedTasks []FailedTask
}

// ScanOutcome is what a [UsageState] holds of the last scan of one scanner.
type ScanOutcome struct {
	Scanner string
	// Status is ArtifactScan.Status.
	Status string
	// ChangedScanID is the last succeeded scan whose report differed from the one before
	// it (ArtifactScan.ChangedScanID), 0 before the first report. A re-match that
	// reports what the scan before it reported leaves it as it is.
	ChangedScanID int64
	// Platforms are the platforms the last succeeded scan covered.
	Platforms []string
}

// FailedTask is what a [UsageState] holds of a task that failed for good.
type FailedTask struct {
	ID        int64
	Kind      TaskKind
	Scanner   string
	LastError string
}

// Revision returns the revision of the usage: an opaque text that two states have in
// common only when they are the same. See [PolicyResource.Revision] for what it stands
// for.
func (u *UsageState) Revision() string {
	h := sha256.New()
	// Every text ends with a byte no text holds, so that no two different sets of values
	// are written alike.
	text := func(values ...string) {
		for _, value := range values {
			_, _ = io.WriteString(h, value)
			_, _ = h.Write([]byte{0})
		}
	}
	number := func(values ...int64) {
		for _, value := range values {
			text(strconv.FormatInt(value, 10))
		}
	}
	text("v1", u.Digest, u.LinkError)
	number(u.FindingChanges, u.Assessed, int64(len(u.Policies)))
	text(u.Policies...)
	number(int64(len(u.Scans)))
	for i := range u.Scans {
		s := &u.Scans[i]
		text(s.Scanner, s.Status)
		number(s.ChangedScanID, int64(len(s.Platforms)))
		text(s.Platforms...)
	}
	for i := range u.FailedTasks {
		t := &u.FailedTasks[i]
		number(t.ID)
		text(string(t.Kind), t.Scanner, t.LastError)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ResourcesDigest returns the digest of the usages a scan policy selects: of their ids
// and revisions (see [UsageState.Revision]), in the order of the ids. Two sets of usages
// have the same digest only when they are the same usages with the same revisions: when
// a reader of every one of them and its findings would see the same.
//
// It is what [Queries.PolicySummary] returns with what a summary is computed from, and
// what [Queries.SaveSummary] stores beside the summary of a policy. A summary counts;
// the digest also changes when something changed that leaves every count alone.
func ResourcesDigest(usages iter.Seq2[int64, string]) []byte {
	h := sha256.New()
	for id, revision := range usages {
		_, _ = io.WriteString(h, strconv.FormatInt(id, 10))
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, revision)
		_, _ = h.Write([]byte{0})
	}
	return h.Sum(nil)
}

// selectedUsages selects the usages a policy ($1) selects at present, as the artifact
// or the resource each is: a deleted policy selects none.
const (
	selectedArtifacts = `SELECT r.artifact_id FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id
		WHERE pr.policy_id = $1 AND pr.ended_at IS NULL AND r.artifact_id IS NOT NULL`
	selectedResources = `SELECT pr.resource_id FROM policy_resources pr WHERE pr.policy_id = $1 AND pr.ended_at IS NULL`
)

// PolicySummary reads what the summary of a policy is computed from: every usage the
// policy selects with the state of its scans and tasks, and the summary of their open
// assessments. A policy that selects nothing, is deleted or does not exist gives empty
// data.
//
// With that it returns the digest of the revisions of those usages
// ([PolicySummaryData.Resources]). A summary and a revision are made of the same rows,
// counted for the one and listed for the other: the usages and their artifacts, the
// last scan of every scanner, the tasks, the summaries of the assessments. So they are
// read once, for both: five statements, whatever the number of usages, none of which
// touches a finding or an assessment. Each reads a set and leaves the matching to the
// database or to the loops below (asked per usage, in subqueries of one statement, the
// read took twice as long for a policy of 5 000 usages); what [Queries.ListPolicyResources]
// reads for the revisions of a page is read here for all usages of the policy at once.
//
// The statements need not see the same instant. Whoever saves what is computed from
// this does so for a claim of the summary ([Queries.ClaimDirty]): a change that is
// committed while they run marks the summary again, and everything is read again for
// the claim that follows.
func (q Queries) PolicySummary(ctx context.Context, policyID string) (*PolicySummaryData, error) {
	data := &PolicySummaryData{}
	err := q.atomic(ctx, func(q Queries) error {
		*data = PolicySummaryData{}
		return q.policySummary(ctx, policyID, data)
	})
	if err != nil {
		return nil, fmt.Errorf("reading the summary of policy %q: %w", policyID, err)
	}
	return data, nil
}

func (q Queries) policySummary(ctx context.Context, policyID string, data *PolicySummaryData) error {
	rows, err := q.db.Query(ctx, `
SELECT r.id, r.component_name, r.component_version, r.artifact_id, r.last_seen_at,
       COALESCE(a.digest, ''), r.link_error, COALESCE(a.revision, 0)
FROM policy_resources pr
JOIN resources r ON r.id = pr.resource_id
LEFT JOIN artifacts a ON a.id = r.artifact_id
WHERE pr.policy_id = $1 AND pr.ended_at IS NULL
ORDER BY r.id`, policyID)
	// states are the UsageState of the usages, in their order.
	var states []UsageState
	data.Usages, err = collect(rows, err, func(row pgx.Row) (PolicyUsage, error) {
		var (
			u     PolicyUsage
			state UsageState
		)
		err := row.Scan(&u.ResourceID, &u.ComponentName, &u.ComponentVersion, &u.ArtifactID, &u.LastSeenAt,
			&state.Digest, &state.LinkError, &state.FindingChanges)
		states = append(states, state)
		return u, err
	})
	if err != nil {
		return fmt.Errorf("usages: %w", err)
	}
	// Several usages of a policy can be the same artifact.
	byArtifact := make(map[int64][]int, len(data.Usages))
	byResource := make(map[int64]int, len(data.Usages))
	for i := range data.Usages {
		u := &data.Usages[i]
		byResource[u.ResourceID] = i
		if u.ArtifactID != nil {
			byArtifact[*u.ArtifactID] = append(byArtifact[*u.ArtifactID], i)
		}
	}

	// The summaries of the assessments: those that count something are what the summary
	// of the policy adds up, and the runs every one of them counts, also one whose last
	// open assessment has ended, are the second of the revisionCounters.
	var (
		summary  SummaryRow
		assessed int64
	)
	rows, err = q.db.Query(ctx, `
SELECT `+summaryRowColumns+`, s.revision FROM resource_summaries s
WHERE s.resource_id IN (`+selectedResources+`)
ORDER BY s.resource_id, s.type, s.datasource`, policyID)
	if err == nil {
		targets := []any{
			&summary.ResourceID, &summary.Type, &summary.Datasource, &summary.Findings, &summary.Open,
			&summary.WorstSeverity, &summary.WorstValue, &summary.EarliestDue, &assessed,
		}
		_, err = pgx.ForEachRow(rows, targets, func() error {
			if i, selected := byResource[summary.ResourceID]; selected {
				states[i].Assessed += assessed
			}
			if summary.Findings > 0 {
				data.Findings = append(data.Findings, summary)
			}
			// The next row gets a due date of its own.
			summary.EarliestDue = nil
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("summaries of assessments: %w", err)
	}

	// The policies that select each usage, in the order track lists them in.
	var (
		resourceID int64
		selector   string
	)
	rows, err = q.db.Query(ctx, `
SELECT o.resource_id, o.policy_id
FROM policy_resources o JOIN scan_policies op ON op.id = o.policy_id
WHERE o.ended_at IS NULL AND op.deleted_at IS NULL AND o.resource_id IN (`+selectedResources+`)
ORDER BY o.resource_id, o.policy_id`, policyID)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&resourceID, &selector}, func() error {
			if i, selected := byResource[resourceID]; selected {
				states[i].Policies = append(states[i].Policies, selector)
			}
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("policies that select the usages: %w", err)
	}

	// The last scan of every scanner: counted by its outcome for the summary, listed
	// for the revision.
	var (
		artifactID int64
		outcome    ScanOutcome
		finishedAt time.Time
	)
	rows, err = q.db.Query(ctx, `
SELECT s.artifact_id, s.scanner, s.last_status, COALESCE(s.last_changed_scan_id, 0), s.last_platforms, s.last_finished_at
FROM artifact_scans s
WHERE s.artifact_id IN (`+selectedArtifacts+`)
ORDER BY s.artifact_id, s.scanner`, policyID)
	if err == nil {
		targets := []any{&artifactID, &outcome.Scanner, &outcome.Status, &outcome.ChangedScanID, &outcome.Platforms, &finishedAt}
		_, err = pgx.ForEachRow(rows, targets, func() error {
			for _, i := range byArtifact[artifactID] {
				states[i].Scans = append(states[i].Scans, outcome)
				u := &data.Usages[i]
				switch outcome.Status {
				case ScanSucceeded:
					u.ScansSucceeded++
				case ScanFailed:
					u.ScansFailed++
				case ScanSkipped:
					u.ScansSkipped++
				}
				if u.LastScanAt == nil || finishedAt.After(*u.LastScanAt) {
					u.LastScanAt = new(finishedAt)
				}
			}
			// The next row gets platforms of its own.
			outcome.Platforms = nil
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("scans: %w", err)
	}

	// The tasks: the scans of the artifacts and the tasks resolving the digests of the
	// resources, counted by their state for the summary; those that failed for good are
	// listed for the revision. A task that writes decisions back to a source is no scan
	// of the resource and is neither.
	var (
		task       FailedTask
		state      TaskState
		enqueuedAt time.Time
		ofArtifact *int64
		ofResource *int64
	)
	const tasks = `SELECT t.id, t.kind, t.scanner, t.state, t.enqueued_at, COALESCE(t.last_error, ''), t.artifact_id, t.resource_id
		FROM scan_tasks t WHERE `
	rows, err = q.db.Query(ctx, tasks+`t.kind <> 'writeback' AND t.artifact_id IN (`+selectedArtifacts+`)
		UNION ALL
		`+tasks+`t.kind = 'resolve' AND t.resource_id IN (`+selectedResources+`)
		ORDER BY 1`, policyID)
	if err == nil {
		targets := []any{&task.ID, &task.Kind, &task.Scanner, &state, &enqueuedAt, &task.LastError, &ofArtifact, &ofResource}
		_, err = pgx.ForEachRow(rows, targets, func() error {
			var usages []int
			switch {
			case ofArtifact != nil:
				usages = byArtifact[*ofArtifact]
			case ofResource != nil:
				if i, selected := byResource[*ofResource]; selected {
					usages = []int{i}
				}
			}
			for _, i := range usages {
				u := &data.Usages[i]
				switch state {
				case TaskPending:
					u.TasksPending++
					if u.OldestPendingAt == nil || enqueuedAt.Before(*u.OldestPendingAt) {
						u.OldestPendingAt = new(enqueuedAt)
					}
				case TaskRunning, TaskWaiting:
					u.TasksRunning++
				case TaskFailed:
					u.TasksFailed++
					states[i].FailedTasks = append(states[i].FailedTasks, task)
				}
			}
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("tasks: %w", err)
	}

	data.Resources = ResourcesDigest(func(yield func(int64, string) bool) {
		for i := range data.Usages {
			if !yield(data.Usages[i].ResourceID, states[i].Revision()) {
				return
			}
		}
	})
	return nil
}
