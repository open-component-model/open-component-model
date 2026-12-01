package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// PolicyOrigin names the custom resource a scan policy mirrors. It is empty for a
// policy that was created through the API directly.
type PolicyOrigin struct {
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Policy is a scan policy: what to scan, and the summary of what was found.
type Policy struct {
	ID     string
	Tenant string
	// Spec is the ScanPolicySpec of the API as JSON. The store does not read it.
	Spec   jsontext.Value
	Origin PolicyOrigin
	// Generation counts the changes of Spec and Origin, starting at 1.
	Generation int64
	// NextExpandAt is when the policy is expanded next. While an expansion runs it is the
	// end of that expansion's lease.
	NextExpandAt time.Time
	// LastExpandedAt is the end of the last successful expansion, nil before the first.
	LastExpandedAt *time.Time
	// LastError is the error of the last expansion, empty when it succeeded.
	LastError string
	// ExpansionFailures counts the failed expansions in a row.
	ExpansionFailures int
	// Summary is the summary the summariser computed, "{}" before the first.
	Summary jsontext.Value
	// SummaryRevision orders the policies by when what a client shows of them changed
	// last: the summary or the expansion error. 0 before the first change.
	SummaryRevision int64
	// SummaryDirtyAt is since when the summary is out of date, nil when it is current.
	SummaryDirtyAt *time.Time
	// Traceparent is the trace context of the request that changed the policy last, until
	// an expansion has picked it up.
	Traceparent string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// DeletedAt is when the policy was deleted, nil while it is not.
	DeletedAt *time.Time
}

// PolicyInput is what PutPolicy stores.
type PolicyInput struct {
	ID     string
	Tenant string
	Origin PolicyOrigin
	// Spec is the ScanPolicySpec of the API as JSON.
	Spec jsontext.Value
	// Traceparent is the trace context of the request; the next expansion continues it.
	Traceparent string
}

// PolicyFilter selects scan policies. An empty field does not restrict.
type PolicyFilter struct {
	// Visible restricts the list to policies of these tenants; the zero value sees nothing.
	Visible       Tenants
	OriginCluster string
	// SinceRevision selects the policies whose SummaryRevision is greater.
	SinceRevision *int64
	// ResourceID selects the policies that select the resource at present.
	ResourceID int64
	// IncludeDeleted also returns deleted policies.
	IncludeDeleted bool
}

const policyColumns = `p.id, p.tenant, p.spec, p.origin, p.generation, p.next_expand_at, p.last_expanded_at,
	COALESCE(p.last_error, ''), p.expansion_failures, p.summary, p.summary_revision, p.summary_dirty_at,
	COALESCE(p.traceparent, ''), p.created_at, p.updated_at, p.deleted_at`

func scanPolicy(row pgx.Row) (Policy, error) {
	var p Policy
	var origin []byte
	err := row.Scan(&p.ID, &p.Tenant, (*[]byte)(&p.Spec), &origin, &p.Generation, &p.NextExpandAt, &p.LastExpandedAt,
		&p.LastError, &p.ExpansionFailures, (*[]byte)(&p.Summary), &p.SummaryRevision, &p.SummaryDirtyAt,
		&p.Traceparent, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt)
	if err != nil {
		return Policy{}, err
	}
	if err := json.Unmarshal(origin, &p.Origin); err != nil {
		return Policy{}, fmt.Errorf("policy %q: origin: %w", p.ID, err)
	}
	return p, nil
}

// PutPolicy creates the policy or replaces its spec and origin, and reports whether it
// changed anything.
//
// A change (also bringing a deleted policy back) counts the generation up and makes the
// policy due for expansion at once. Putting what is stored already changes nothing: a
// client may put a policy as often as it likes without causing expansions. A policy that
// exists under another tenant is ErrTenantConflict.
func (q Queries) PutPolicy(ctx context.Context, in PolicyInput) (policy *Policy, changed bool, err error) {
	if len(in.Spec) == 0 {
		return nil, false, fmt.Errorf("putting policy %q: the spec is empty", in.ID)
	}
	origin, err := json.Marshal(in.Origin, ocmruntime.JSONOptions)
	if err != nil {
		return nil, false, fmt.Errorf("putting policy %q: origin: %w", in.ID, err)
	}
	err = q.atomic(ctx, func(q Queries) error {
		policy, err = one(q.db.QueryRow(ctx, `
INSERT INTO scan_policies AS p (id, tenant, spec, origin, traceparent) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET
	spec = EXCLUDED.spec,
	origin = EXCLUDED.origin,
	generation = p.generation + 1,
	next_expand_at = now(),
	expansion_failures = 0,
	traceparent = EXCLUDED.traceparent,
	updated_at = now(),
	deleted_at = NULL
WHERE p.tenant = EXCLUDED.tenant
  AND (p.spec IS DISTINCT FROM EXCLUDED.spec OR p.origin IS DISTINCT FROM EXCLUDED.origin OR p.deleted_at IS NOT NULL)
RETURNING `+policyColumns, in.ID, in.Tenant, []byte(in.Spec), origin, nullIfEmpty(in.Traceparent)), scanPolicy)
		if err != nil || policy != nil {
			changed = policy != nil
			return err
		}
		// Nothing was written: the policy is stored as given, or it is another tenant's.
		policy, err = found(one(q.db.QueryRow(ctx, `SELECT `+policyColumns+` FROM scan_policies p WHERE p.id = $1`, in.ID), scanPolicy))
		if err != nil {
			return err
		}
		if policy.Tenant != in.Tenant {
			return ErrTenantConflict
		}
		return nil
	})
	if errors.Is(err, ErrTenantConflict) {
		return nil, false, ErrTenantConflict
	}
	if err != nil {
		return nil, false, fmt.Errorf("putting policy %q: %w", in.ID, err)
	}
	return policy, changed, nil
}

// GetPolicy returns a policy by id, also a deleted one (see Policy.DeletedAt).
func (q Queries) GetPolicy(ctx context.Context, id string) (*Policy, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+policyColumns+` FROM scan_policies p WHERE p.id = $1`, id), scanPolicy))
}

// DeletePolicy marks the policy deleted and ends its references to resources; it returns
// the resources whose reference ended. Every row stays: the policy can be put again, and
// what was found for its resources is kept. ErrNotFound for a policy that does not exist
// or is deleted already.
func (q Queries) DeletePolicy(ctx context.Context, id string) (ended []int64, err error) {
	err = q.atomic(ctx, func(q Queries) error {
		// Two statements on purpose: the first waits for a SetPolicyResources that holds
		// the row, the second then sees the references it started.
		tag, err := q.db.Exec(ctx,
			`UPDATE scan_policies SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		rows, err := q.db.Query(ctx, `
			UPDATE policy_resources SET ended_at = now() WHERE policy_id = $1 AND ended_at IS NULL
			RETURNING resource_id`, id)
		if err != nil {
			return err
		}
		ended, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("deleting policy %q: %w", id, err)
	}
	return ended, nil
}

// ClaimDuePolicy returns the policy that has been due for expansion longest and holds it
// for the lease: until then no other caller gets it. It returns nil when no policy is due.
//
// The claim is a lease and not a row lock, so that an expansion, which reads registries,
// keeps no transaction open. The claimer extends the lease with ExtendExpansion while it
// works and ends it with FinishExpansion; a claimer that dies leaves the policy to be
// claimed again when the lease is over.
func (q Queries) ClaimDuePolicy(ctx context.Context, lease time.Duration) (*Policy, error) {
	policy, err := one(q.db.QueryRow(ctx, `
UPDATE scan_policies p SET next_expand_at = now() + $1::interval
WHERE p.id = (
	SELECT id FROM scan_policies
	WHERE deleted_at IS NULL AND next_expand_at <= now()
	ORDER BY next_expand_at
	LIMIT 1
	FOR UPDATE SKIP LOCKED
)
RETURNING `+policyColumns, lease), scanPolicy)
	if err != nil {
		return nil, fmt.Errorf("claiming a policy to expand: %w", err)
	}
	return policy, nil
}

// ExtendExpansion extends the lease of an expansion of the policy at the given
// generation (the one ClaimDuePolicy returned). ErrLeaseLost tells the expansion to stop:
// the policy was put again, so the spec it works on is outdated, or it was deleted.
func (q Queries) ExtendExpansion(ctx context.Context, id string, generation int64, lease time.Duration) error {
	tag, err := q.db.Exec(ctx, `
		UPDATE scan_policies SET next_expand_at = now() + $3::interval
		WHERE id = $1 AND generation = $2 AND deleted_at IS NULL`, id, generation, lease)
	if err != nil {
		return fmt.Errorf("extending the expansion of policy %q: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// FinishExpansion records the end of an expansion of the policy at the given generation
// (the one ClaimDuePolicy returned): next is when it is due again, errText the error, or
// empty for success.
//
// It also marks the summary dirty, and gives the policy a new summary revision when the
// expansion error changed, so that clients following revisions see it. When the policy
// was put again while the expansion ran, the expansion worked on an outdated spec: the
// policy then stays due at once and keeps the trace context of that put.
func (q Queries) FinishExpansion(ctx context.Context, id string, generation int64, next time.Time, errText string) error {
	err := q.atomic(ctx, func(q Queries) error {
		var errorChanged bool
		err := q.db.QueryRow(ctx, `
			SELECT last_error IS DISTINCT FROM NULLIF($2, '') FROM scan_policies WHERE id = $1 FOR NO KEY UPDATE`,
			id, errText).Scan(&errorChanged)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if errorChanged {
			if err := q.lockRevision(ctx); err != nil {
				return err
			}
		}
		_, err = q.db.Exec(ctx, `
UPDATE scan_policies p SET
	next_expand_at = CASE WHEN p.generation = $2 THEN $3 ELSE now() END,
	traceparent = CASE WHEN p.generation = $2 THEN NULL ELSE p.traceparent END,
	last_expanded_at = CASE WHEN $4 = '' THEN now() ELSE p.last_expanded_at END,
	last_error = NULLIF($4, ''),
	expansion_failures = CASE WHEN $4 = '' THEN 0 ELSE p.expansion_failures + 1 END,
	summary_dirty_at = COALESCE(p.summary_dirty_at, now()),
	summary_revision = CASE WHEN $5 THEN nextval('scan_policy_revision') ELSE p.summary_revision END
WHERE p.id = $1`, id, generation, next, errText, errorChanged)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("finishing the expansion of policy %q: %w", id, err)
	}
	return nil
}

// lockRevision is taken by a transaction before it assigns a summary revision and held
// until the transaction ends. Revisions therefore become visible in increasing order,
// and a client that reads "everything after revision n" never misses one that was
// assigned earlier and committed later.
//
// It is always the last lock a transaction takes; the row of the policy is locked first.
func (q Queries) lockRevision(ctx context.Context) error {
	_, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockRevision)
	return err
}

// MarkDirty marks the summaries of the policies that select one of the resources as out
// of date. A summary that is dirty already keeps the time since when.
//
// The mark is written inside the caller's transaction, together with the change that
// makes the summary stale: the summariser then cannot clear it before the change is
// visible.
func (q Queries) MarkDirty(ctx context.Context, resourceIDs []int64) error {
	if len(resourceIDs) == 0 {
		return nil
	}
	// Rows are locked in the order of their ids, so that two callers marking overlapping
	// sets of policies cannot deadlock.
	_, err := q.db.Exec(ctx, `
UPDATE scan_policies p SET summary_dirty_at = COALESCE(p.summary_dirty_at, now())
FROM (
	SELECT sp.id FROM scan_policies sp
	WHERE sp.deleted_at IS NULL AND sp.id IN (
		SELECT pr.policy_id FROM policy_resources pr WHERE pr.resource_id = ANY($1) AND pr.ended_at IS NULL
	)
	ORDER BY sp.id
	FOR NO KEY UPDATE OF sp
) locked
WHERE p.id = locked.id`, resourceIDs)
	if err != nil {
		return fmt.Errorf("marking policy summaries dirty: %w", err)
	}
	return nil
}

// MarkArtifactDirty is MarkDirty for every resource that is the artifact.
func (q Queries) MarkArtifactDirty(ctx context.Context, artifactID int64) error {
	_, err := q.db.Exec(ctx, `
UPDATE scan_policies p SET summary_dirty_at = COALESCE(p.summary_dirty_at, now())
FROM (
	SELECT sp.id FROM scan_policies sp
	WHERE sp.deleted_at IS NULL AND sp.id IN (
		SELECT pr.policy_id FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id
		WHERE r.artifact_id = $1 AND pr.ended_at IS NULL
	)
	ORDER BY sp.id
	FOR NO KEY UPDATE OF sp
) locked
WHERE p.id = locked.id`, artifactID)
	if err != nil {
		return fmt.Errorf("marking the policy summaries of artifact %d dirty: %w", artifactID, err)
	}
	return nil
}

// ClaimDirty returns up to limit policies whose summary has been dirty for at least
// olderThan, longest first, and locks their rows until the transaction ends; policies
// another transaction holds are skipped. Deleted policies are included: their summary
// is brought up to date one last time.
//
// Call it on a Tx, compute the summaries, and store them with SaveSummary in the same
// transaction. On a Store the lock ends with the statement and claims nothing.
func (q Queries) ClaimDirty(ctx context.Context, olderThan time.Duration, limit int) ([]Policy, error) {
	rows, err := q.db.Query(ctx, `
SELECT `+policyColumns+` FROM scan_policies p
WHERE p.summary_dirty_at IS NOT NULL AND p.summary_dirty_at <= now() - $1::interval
ORDER BY p.summary_dirty_at
LIMIT $2
FOR UPDATE SKIP LOCKED`, olderThan, limit)
	policies, err := collect(rows, err, scanPolicy)
	if err != nil {
		return nil, fmt.Errorf("claiming dirty policy summaries: %w", err)
	}
	return policies, nil
}

// SaveSummary stores the summary of a policy and clears its dirty mark. Only a summary
// that differs from the stored one gets a new revision; it returns the revision the
// policy has afterwards and whether it is new.
//
// Assigning a revision takes a lock that other transactions assigning one wait for until
// this transaction ends (see lockRevision): compute first, save last.
func (q Queries) SaveSummary(ctx context.Context, id string, summary jsontext.Value) (revision int64, changed bool, err error) {
	err = q.atomic(ctx, func(q Queries) error {
		err := q.db.QueryRow(ctx, `
			SELECT summary IS DISTINCT FROM $2::jsonb FROM scan_policies WHERE id = $1 FOR NO KEY UPDATE`,
			id, []byte(summary)).Scan(&changed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !changed {
			return q.db.QueryRow(ctx, `
				UPDATE scan_policies SET summary_dirty_at = NULL WHERE id = $1 RETURNING summary_revision`, id).Scan(&revision)
		}
		if err := q.lockRevision(ctx); err != nil {
			return err
		}
		return q.db.QueryRow(ctx, `
			UPDATE scan_policies SET summary = $2, summary_revision = nextval('scan_policy_revision'), summary_dirty_at = NULL
			WHERE id = $1 RETURNING summary_revision`, id, []byte(summary)).Scan(&revision)
	})
	if errors.Is(err, ErrNotFound) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, fmt.Errorf("saving the summary of policy %q: %w", id, err)
	}
	return revision, changed, nil
}

const pagePolicies = "policies"

// ListPolicies returns one page of the policies matching the filter, ordered by summary
// revision and id: a client that remembers the highest revision it has seen asks for
// what changed since with PolicyFilter.SinceRevision.
func (q Queries) ListPolicies(ctx context.Context, f PolicyFilter, page Page) ([]Policy, string, error) {
	var c conditions
	c.add("(?::text[] IS NULL OR p.tenant = ANY(?::text[]))", f.Visible.arg())
	if !f.IncludeDeleted {
		c.sql = append(c.sql, "p.deleted_at IS NULL")
	}
	if f.OriginCluster != "" {
		c.add("p.origin->>'cluster' = ?", f.OriginCluster)
	}
	if f.SinceRevision != nil {
		c.add("p.summary_revision > ?", *f.SinceRevision)
	}
	if f.ResourceID != 0 {
		c.add(`EXISTS (SELECT 1 FROM policy_resources pr WHERE pr.policy_id = p.id AND pr.resource_id = ? AND pr.ended_at IS NULL)`, f.ResourceID)
	}
	if token, err := parsePageToken(pagePolicies, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		afterRevision, err := parseTokenInt(token[0])
		if err != nil {
			return nil, "", err
		}
		revision := c.arg(afterRevision)
		c.sql = append(c.sql, "(p.summary_revision, p.id) > ("+revision+", "+c.arg(token[1])+")")
	}

	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+policyColumns+` FROM scan_policies p`+c.where()+
		` ORDER BY p.summary_revision, p.id LIMIT `+strconv.Itoa(limit+1), c.args...)
	policies, err := collect(rows, err, scanPolicy)
	if err != nil {
		return nil, "", fmt.Errorf("listing policies: %w", err)
	}
	next := ""
	if len(policies) > limit {
		policies = policies[:limit]
		last := policies[limit-1]
		next = pageToken(pagePolicies, strconv.FormatInt(last.SummaryRevision, 10), last.ID)
	}
	return policies, next, nil
}
