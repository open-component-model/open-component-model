package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"strconv"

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
// It is what [Queries.SaveSummary] stores beside the summary of a policy. A summary
// counts; the digest also changes when something changed that leaves every count alone.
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

// resourcesDigest reads the [UsageState] of every usage the policy selects at present
// and returns their [ResourcesDigest].
//
// It reads what [Queries.ListPolicyResources] reads for the revisions of a page, for all
// usages of the policy at once and nothing beyond: five statements, whatever the number
// of usages, none of which touches a finding or an assessment. Each reads a set and
// leaves the matching to the database or to the loop below: asked per usage, in
// subqueries of one statement, a save took 38 ms instead of 18 ms for a policy of 5 000
// usages. The statements need not see the same instant. Whoever saves a digest does so
// for a claim of the summary ([Queries.ClaimDirty]): a change that is committed while
// they run marks the summary again, and the digest is read again for the claim that
// follows.
func (q Queries) resourcesDigest(ctx context.Context, policyID string) ([]byte, error) {
	type usage struct {
		id         int64
		artifactID *int64
		state      UsageState
	}
	rows, err := q.db.Query(ctx, `
SELECT r.id, r.artifact_id, COALESCE(a.digest, ''), r.link_error, COALESCE(a.revision, 0)
FROM policy_resources pr
JOIN resources r ON r.id = pr.resource_id
LEFT JOIN artifacts a ON a.id = r.artifact_id
WHERE pr.policy_id = $1 AND pr.ended_at IS NULL
ORDER BY r.id`, policyID)
	usages, err := collect(rows, err, func(row pgx.Row) (usage, error) {
		var u usage
		err := row.Scan(&u.id, &u.artifactID, &u.state.Digest, &u.state.LinkError, &u.state.FindingChanges)
		return u, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the usages of policy %q: %w", policyID, err)
	}
	// Several usages of a policy can be the same artifact.
	byArtifact := make(map[int64][]*UsageState, len(usages))
	byResource := make(map[int64]*UsageState, len(usages))
	for i := range usages {
		u := &usages[i]
		byResource[u.id] = &u.state
		if u.artifactID != nil {
			byArtifact[*u.artifactID] = append(byArtifact[*u.artifactID], &u.state)
		}
	}

	// The second of the revisionCounters, for every usage that has summary rows.
	var (
		resourceID int64
		assessed   int64
	)
	rows, err = q.db.Query(ctx, `
SELECT s.resource_id, sum(s.revision)::bigint FROM resource_summaries s
WHERE s.resource_id IN (`+selectedResources+`)
GROUP BY s.resource_id`, policyID)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&resourceID, &assessed}, func() error {
			if state := byResource[resourceID]; state != nil {
				state.Assessed = assessed
			}
			return nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("reading the assessment runs of policy %q: %w", policyID, err)
	}

	// The policies that select each usage, in the order track lists them in.
	var selector string
	rows, err = q.db.Query(ctx, `
SELECT o.resource_id, o.policy_id
FROM policy_resources o JOIN scan_policies op ON op.id = o.policy_id
WHERE o.ended_at IS NULL AND op.deleted_at IS NULL AND o.resource_id IN (`+selectedResources+`)
ORDER BY o.resource_id, o.policy_id`, policyID)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&resourceID, &selector}, func() error {
			if state := byResource[resourceID]; state != nil {
				state.Policies = append(state.Policies, selector)
			}
			return nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("reading the policies that select the usages of policy %q: %w", policyID, err)
	}

	var (
		artifactID int64
		outcome    ScanOutcome
	)
	rows, err = q.db.Query(ctx, `
SELECT s.artifact_id, s.scanner, s.last_status, COALESCE(s.last_changed_scan_id, 0), s.last_platforms
FROM artifact_scans s
WHERE s.artifact_id IN (`+selectedArtifacts+`)
ORDER BY s.artifact_id, s.scanner`, policyID)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&artifactID, &outcome.Scanner, &outcome.Status, &outcome.ChangedScanID, &outcome.Platforms}, func() error {
			for _, state := range byArtifact[artifactID] {
				state.Scans = append(state.Scans, outcome)
			}
			// The next row gets platforms of its own.
			outcome.Platforms = nil
			return nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("reading the scans of policy %q: %w", policyID, err)
	}

	var (
		failed     FailedTask
		ofArtifact *int64
		ofResource *int64
	)
	const failedTask = `SELECT t.id, t.kind, t.scanner, COALESCE(t.last_error, ''), t.artifact_id, t.resource_id FROM scan_tasks t
		WHERE t.state = 'failed'`
	rows, err = q.db.Query(ctx, failedTask+` AND t.kind <> 'writeback' AND t.artifact_id IN (`+selectedArtifacts+`)
		UNION ALL
		`+failedTask+` AND t.kind = 'resolve' AND t.resource_id IN (`+selectedResources+`)
		ORDER BY 1`, policyID)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&failed.ID, &failed.Kind, &failed.Scanner, &failed.LastError, &ofArtifact, &ofResource}, func() error {
			switch {
			case ofArtifact != nil:
				for _, state := range byArtifact[*ofArtifact] {
					state.FailedTasks = append(state.FailedTasks, failed)
				}
			case ofResource != nil:
				if state := byResource[*ofResource]; state != nil {
					state.FailedTasks = append(state.FailedTasks, failed)
				}
			}
			return nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("reading the failed tasks of policy %q: %w", policyID, err)
	}

	return ResourcesDigest(func(yield func(int64, string) bool) {
		for i := range usages {
			if !yield(usages[i].id, usages[i].state.Revision()) {
				return
			}
		}
	}), nil
}
