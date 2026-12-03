package store

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// staleSummaries collects, for one transaction, the scan policies whose summary the
// transaction makes out of date: named directly, or as the policies that select
// resources or usages of artifacts.
//
// The marks are written by one statement, the last one before the transaction commits,
// in the order of the policy ids (see flush). However often and in whatever order the
// methods of a transaction make summaries stale, the rows of the marks are therefore
// locked once and in one order, and only for as long as the commit takes.
type staleSummaries struct {
	// all stands for every policy that is not deleted.
	all       bool
	policies  []string
	resources []int64
	artifacts []int64
}

func (s *staleSummaries) policy(id string) {
	s.policies = append(s.policies, id)
}

func (s *staleSummaries) resource(ids ...int64) {
	s.resources = append(s.resources, ids...)
}

func (s *staleSummaries) artifact(ids ...int64) {
	s.artifacts = append(s.artifacts, ids...)
}

// task adds the policies a task matters to: those selecting a usage of its artifact, or
// the resource it resolves.
func (s *staleSummaries) task(artifactID, resourceID *int64) {
	if artifactID != nil {
		s.artifacts = append(s.artifacts, *artifactID)
	}
	if resourceID != nil {
		s.resources = append(s.resources, *resourceID)
	}
}

// rewind takes back what was added since before was copied.
func (s *staleSummaries) rewind(before staleSummaries) {
	*s = before
}

func (s *staleSummaries) empty() bool {
	return !s.all && len(s.policies) == 0 && len(s.resources) == 0 && len(s.artifacts) == 0
}

// collected returns what was collected as the three parameters of stalePolicies.
func (s *staleSummaries) collected() (policies []string, resources, artifacts []int64) {
	policies, resources, artifacts = s.policies, s.resources, s.artifacts
	if policies == nil {
		policies = []string{}
	}
	if resources == nil {
		resources = []int64{}
	}
	if artifacts == nil {
		artifacts = []int64{}
	}
	return policies, resources, artifacts
}

// A statement that marks the summaries of the policies a query selects (one column, the
// id) as out of date is markSummariesOf, the query, markSummariesSet.
//
// A mark is a number of the sequence that also numbers the claims of summarisers: a mark
// with a higher number than a claim was set after that claim. The number is therefore
// drawn after the row is locked (in the SET clause, not from the row that was to be
// inserted): a mark that waited for a claim to commit must not carry a number from
// before it. The rows are written in the order of the policy ids.
const (
	markSummariesOf = `
INSERT INTO summary_marks AS m (policy_id, dirty_seq, dirty_at)
SELECT w.id, nextval('summary_mark_seq'), now() FROM (`
	markSummariesSet = `) w(id) ORDER BY w.id
ON CONFLICT (policy_id) DO UPDATE SET
	dirty_seq = nextval('summary_mark_seq'),
	dirty_at = COALESCE(m.dirty_at, EXCLUDED.dirty_at)`
)

// stalePolicies selects the policies whose summaries a transaction made stale, from
// three parameters: the named ones, the ones that select one of the resources, and the
// ones that select a usage of one of the artifacts. Only active references count; a
// deleted policy has none.
func stalePolicies(policies, resources, artifacts string) string {
	return `
	SELECT unnest(` + policies + `::text[])
	UNION
	SELECT pr.policy_id FROM policy_resources pr
	WHERE pr.ended_at IS NULL AND pr.resource_id = ANY(` + resources + `::bigint[])
	UNION
	SELECT pr.policy_id FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id
	WHERE pr.ended_at IS NULL AND r.artifact_id = ANY(` + artifacts + `::bigint[])`
}

const allPolicies = `SELECT sp.id FROM scan_policies sp WHERE sp.deleted_at IS NULL`

// policiesOfTasks selects the policies the tasks in a CTE named t matter to (its columns
// artifact_id and resource_id).
const policiesOfTasks = `
	SELECT pr.policy_id FROM policy_resources pr
	WHERE pr.ended_at IS NULL AND pr.resource_id IN (SELECT c.resource_id FROM t c WHERE c.resource_id IS NOT NULL)
	UNION
	SELECT pr.policy_id FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id
	WHERE pr.ended_at IS NULL AND r.artifact_id IN (SELECT c.artifact_id FROM t c WHERE c.artifact_id IS NOT NULL)`

const (
	// markAll marks every policy.
	markAll = markSummariesOf + allPolicies + markSummariesSet
	// markTasks is the part of a statement that changes tasks which marks the summaries
	// in the same go: it follows the CTE t that holds the changed tasks.
	markTasks = `, stale AS (` + markSummariesOf + policiesOfTasks + markSummariesSet + `)`
)

// markStale marks what a transaction collected ($1 policies, $2 resources, $3
// artifacts). It is put together once.
var markStale = markSummariesOf + stalePolicies("$1", "$2", "$3") + markSummariesSet

// execer is what flush needs of a pool or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// flush writes the marks. It is the last statement of a transaction.
func (s *staleSummaries) flush(ctx context.Context, db execer) error {
	if s.empty() {
		return nil
	}
	var err error
	if s.all {
		_, err = db.Exec(ctx, markAll)
	} else {
		policies, resources, artifacts := s.collected()
		_, err = db.Exec(ctx, markStale, policies, resources, artifacts)
	}
	if err != nil {
		return fmt.Errorf("marking policy summaries dirty: %w", err)
	}
	return nil
}

// mark makes summaries stale: in a transaction they are marked when it commits, outside
// one at once.
func (q Queries) mark(ctx context.Context, add func(s *staleSummaries)) error {
	if q.tx {
		add(q.stale)
		return nil
	}
	var stale staleSummaries
	add(&stale)
	return q.single(ctx, func() error { return stale.flush(ctx, q.db) })
}

// MarkDirty marks the summaries of the policies that select one of the resources as out
// of date. A summary that is dirty already keeps the time since when.
//
// On a Tx the marks are written when the transaction commits, with its last statement:
// the summariser cannot clear a mark before the change that makes the summary stale is
// visible, and the rows of the marks are locked last and in one order, whatever the
// transaction did before. The store marks what its own methods make stale (assessments
// that change, scans that are recorded, tasks that are enqueued or end, references of a
// policy that start or end); MarkDirty is for a caller that knows of another reason.
func (q Queries) MarkDirty(ctx context.Context, resourceIDs []int64) error {
	if len(resourceIDs) == 0 {
		return nil
	}
	return q.mark(ctx, func(s *staleSummaries) { s.resource(resourceIDs...) })
}

// MarkArtifactDirty is MarkDirty for every resource that is the artifact.
func (q Queries) MarkArtifactDirty(ctx context.Context, artifactID int64) error {
	return q.mark(ctx, func(s *staleSummaries) { s.artifact(artifactID) })
}

// DirtyPolicy is a scan policy whose summary a summariser has claimed.
type DirtyPolicy struct {
	// ID is the id of the policy.
	ID string
	// Seq identifies the claim: SaveSummary takes it. It is a number of the sequence
	// that numbers the marks as well, so every mark set after the claim has a higher one.
	Seq int64
	// DirtyAt is since when the summary has been out of date.
	DirtyAt time.Time
}

// ClaimDirty claims up to limit policies whose summary has been dirty for at least
// olderThan, longest first, for the lease: until it is over, or the summary is saved, no
// other caller gets them. Policies whose mark another transaction is writing are skipped.
// Deleted policies are included: their summary is brought up to date one last time.
//
// The claim is a lease and holds no lock: the summariser computes the summaries
// (PolicySummary) outside any transaction, however long that takes, and stores each with
// SaveSummary and the Seq of its claim. A change that is committed while it computes
// marks the summary again and is not held up. A summariser that dies leaves its
// policies to be claimed again when the lease is over.
func (q Queries) ClaimDirty(ctx context.Context, olderThan time.Duration, limit int, lease time.Duration) ([]DirtyPolicy, error) {
	rows, err := q.db.Query(ctx, `
WITH due AS (
	SELECT m.policy_id FROM summary_marks m
	WHERE m.dirty_at IS NOT NULL AND m.dirty_at <= now() - $1::interval
	  AND (m.claimed_until IS NULL OR m.claimed_until <= now())
	ORDER BY m.dirty_at
	LIMIT $2
	FOR NO KEY UPDATE SKIP LOCKED
)
UPDATE summary_marks m SET claim_seq = nextval('summary_mark_seq'), claimed_at = now(), claimed_until = now() + $3::interval,
	claim_generation = (SELECT p.expanded_generation FROM scan_policies p WHERE p.id = m.policy_id)
FROM due WHERE m.policy_id = due.policy_id
RETURNING m.policy_id, m.claim_seq, m.dirty_at`, olderThan, limit, lease)
	claimed, err := collect(rows, err, func(row pgx.Row) (DirtyPolicy, error) {
		var p DirtyPolicy
		err := row.Scan(&p.ID, &p.Seq, &p.DirtyAt)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("claiming dirty policy summaries: %w", err)
	}
	slices.SortFunc(claimed, func(a, b DirtyPolicy) int {
		if c := a.DirtyAt.Compare(b.DirtyAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return claimed, nil
}

// SaveSummary stores the summary a summariser computed for a policy it claimed with
// ClaimDirty; seenSeq is the Seq of that claim. With the summary it stores the
// generation it was computed for (Policy.SummaryGeneration): the generation the policy
// was last expanded at when the claim was made, which is before the summariser read
// anything. It returns the revision the policy has afterwards and whether it is new.
//
// A new revision is what tells whoever follows the policies (ListPolicies with
// SinceRevision) to read the policy and its resources again. It is given when the
// summary differs from the stored one, when it is for another generation, and when a
// resource of the policy changed in a way no summary shows: a summary counts, and a
// rescoring that leaves every count and the worst severity alone, another due date,
// other text of a finding or a scanner that failed beside one that succeeded changes
// none of its numbers. For that the call reads the digest of the revisions of the
// usages the policy selects (ResourcesDigest, over what PolicyResource.Revision is made
// of) and stores it with the summary: another digest is another revision, whatever the
// summary says. The digest leaves out what a revision of a resource leaves out, so a
// re-match that reports what was reported before changes it as little.
//
// The digest is read here, after the claim, and not handed in: it costs five
// statements over the usages of the policy, none of which reads a finding or an
// assessment (about as much as reading what the summary is computed from), and nothing
// is read for it when a policy is listed. Like the summary it
// may be older than a change that is committed while it is read; that change marks the
// summary again (everything that changes a UsageState does), and the digest is read
// again for the claim that follows.
//
// The dirty mark is cleared only when no change marked the summary after the claim. A
// mark that was set while the summariser computed survives: the policy stays dirty and
// is claimed again, so no change is lost to a summary that was computed without it.
//
// ErrLeaseLost when the claim is not the caller's any more: its lease ran out and the
// policy was claimed again, the summary of the claim was saved already, or there never
// was such a claim. Nothing is stored then, so a summariser that was slow cannot
// overwrite the summary of the one that took over. A claim whose lease ran out and that
// nobody took is still good. ErrNotFound when the policy does not exist.
//
// Assigning a revision takes a lock that other transactions assigning one wait for until
// this transaction ends (see lockRevision): compute first, save last, in a transaction
// that does nothing else.
func (q Queries) SaveSummary(ctx context.Context, id string, summary jsontext.Value, seenSeq int64) (revision int64, changed bool, err error) {
	err = q.undoable(ctx, func(q Queries) error {
		// Before the row of the policy is locked: nothing waits for this read.
		resources, err := q.resourcesDigest(ctx, id)
		if err != nil {
			return err
		}
		var claim, generation *int64
		err = q.db.QueryRow(ctx, `
			SELECT p.summary_revision, m.claim_seq, COALESCE(m.claim_generation, p.summary_generation),
			       p.summary IS DISTINCT FROM $2::jsonb
			       OR p.summary_generation IS DISTINCT FROM COALESCE(m.claim_generation, p.summary_generation)
			       OR p.summary_resources IS DISTINCT FROM $3
			FROM scan_policies p
			LEFT JOIN summary_marks m ON m.policy_id = p.id AND m.claimed_until IS NOT NULL
			WHERE p.id = $1 FOR NO KEY UPDATE OF p`,
			id, []byte(summary), resources).Scan(&revision, &claim, &generation, &changed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if claim == nil || *claim != seenSeq {
			return ErrLeaseLost
		}
		if changed {
			if err := q.lockRevision(ctx); err != nil {
				return err
			}
			err := q.db.QueryRow(ctx, `
				UPDATE scan_policies SET summary = $2, summary_generation = $3, summary_resources = $4,
					summary_revision = nextval('scan_policy_revision')
				WHERE id = $1 RETURNING summary_revision`, id, []byte(summary), generation, resources).Scan(&revision)
			if err != nil {
				return err
			}
		}
		// The claim is checked again on the row itself, which is locked from here on: it
		// may have run out and been taken since the first look.
		tag, err := q.db.Exec(ctx, `
			UPDATE summary_marks SET
				dirty_at = CASE WHEN dirty_seq > claim_seq THEN claimed_at END,
				dirty_seq = CASE WHEN dirty_seq > claim_seq THEN dirty_seq END,
				claimed_until = NULL
			WHERE policy_id = $1 AND claim_seq = $2 AND claimed_until IS NOT NULL`, id, seenSeq)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return 0, false, ErrNotFound
	case errors.Is(err, ErrLeaseLost):
		return 0, false, ErrLeaseLost
	case err != nil:
		return 0, false, fmt.Errorf("saving the summary of policy %q: %w", id, err)
	}
	return revision, changed, nil
}
