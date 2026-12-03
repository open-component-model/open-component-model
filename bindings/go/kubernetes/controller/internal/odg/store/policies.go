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
	// ClusterUID is what tells two clusters apart that were configured with the same
	// Cluster name (the UID of the cluster's kube-system namespace); empty when the
	// client gave none. The store keeps and returns it as part of the origin, and
	// PutPolicy sees to it that a policy is not taken over by a cluster with another
	// UID.
	ClusterUID string `json:"cluster_uid,omitempty"`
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
	// ExpandedGeneration is the generation of the spec the last expansion that finished
	// worked on, whether it succeeded or failed (FinishExpansion); 0 before the first.
	// While it is lower than Generation, LastError, LastExpandedAt and what the summary
	// counts still describe an older spec.
	ExpandedGeneration int64
	// SummaryGeneration is the ExpandedGeneration the stored Summary was computed for: the
	// one the policy had when the summariser claimed the summary it then saved
	// (ClaimDirty, SaveSummary); 0 before the first summary. While it is lower than
	// Generation, the summary still counts the selection of an older spec.
	SummaryGeneration int64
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
	// last: the summary, the expansion error, or a resource the policy selects, which
	// need not change the summary (see SaveSummary and PolicyResource.Revision). 0
	// before the first change.
	SummaryRevision int64
	// SummaryDirtyAt is since when the summary is out of date, nil when it is current
	// (see MarkDirty and ClaimDirty).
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
	Visible Tenants
	// Tenant selects the policies of exactly this tenant, as far as visible; nil does not
	// restrict, a pointer to "" selects the empty tenant.
	Tenant        *string
	OriginCluster string
	// SinceRevision selects the policies whose SummaryRevision is greater.
	SinceRevision *int64
	// ResourceID selects the policies that select the resource at present.
	ResourceID int64
	// IncludeDeleted also returns deleted policies.
	IncludeDeleted bool
}

const policyColumns = `p.id, p.tenant, p.spec, p.origin, p.generation, p.expanded_generation, p.summary_generation, p.next_expand_at,
	p.last_expanded_at, COALESCE(p.last_error, ''), p.expansion_failures, p.summary, p.summary_revision,
	(SELECT m.dirty_at FROM summary_marks m WHERE m.policy_id = p.id),
	COALESCE(p.traceparent, ''), p.created_at, p.updated_at, p.deleted_at`

func scanPolicy(row pgx.Row) (Policy, error) {
	var p Policy
	var origin []byte
	err := row.Scan(&p.ID, &p.Tenant, (*[]byte)(&p.Spec), &origin, &p.Generation, &p.ExpandedGeneration, &p.SummaryGeneration,
		&p.NextExpandAt, &p.LastExpandedAt,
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
//
// A policy that is stored with a cluster uid in its origin is not taken over by a put
// whose origin names another one: that is ErrClusterConflict, and nothing changes. A put
// with an origin that names no uid keeps the stored one. Both are decided by the
// statement that writes, on the row as it is then: of two first puts of one id that
// arrive together with different uids, one creates the policy and the other gets
// ErrClusterConflict, whichever order they are committed in.
func (q Queries) PutPolicy(ctx context.Context, in PolicyInput) (policy *Policy, changed bool, err error) {
	if len(in.Spec) == 0 {
		return nil, false, fmt.Errorf("putting policy %q: the spec is empty", in.ID)
	}
	origin, err := json.Marshal(in.Origin, ocmruntime.JSONOptions)
	if err != nil {
		return nil, false, fmt.Errorf("putting policy %q: origin: %w", in.ID, err)
	}
	// merged is the origin the put stores over an existing policy: its own, with the
	// cluster uid of the stored origin when it has an origin and names no uid itself.
	const merged = `CASE
		WHEN EXCLUDED.origin->>'cluster' IS NOT NULL AND EXCLUDED.origin->>'cluster_uid' IS NULL AND p.origin->>'cluster_uid' IS NOT NULL
		THEN EXCLUDED.origin || jsonb_build_object('cluster_uid', p.origin->>'cluster_uid')
		ELSE EXCLUDED.origin END`
	err = q.atomic(ctx, func(q Queries) error {
		changed = false
		policy, err = one(q.db.QueryRow(ctx, `
INSERT INTO scan_policies AS p (id, tenant, spec, origin, traceparent) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET
	spec = EXCLUDED.spec,
	origin = `+merged+`,
	generation = p.generation + 1,
	next_expand_at = now(),
	expansion_failures = 0,
	traceparent = EXCLUDED.traceparent,
	updated_at = now(),
	deleted_at = NULL
WHERE p.tenant = EXCLUDED.tenant
  AND NOT COALESCE(EXCLUDED.origin->>'cluster_uid' <> p.origin->>'cluster_uid', false)
  AND (p.spec IS DISTINCT FROM EXCLUDED.spec OR p.origin IS DISTINCT FROM `+merged+` OR p.deleted_at IS NOT NULL)
RETURNING `+policyColumns, in.ID, in.Tenant, []byte(in.Spec), origin, nullIfEmpty(in.Traceparent)), scanPolicy)
		if err != nil || policy != nil {
			changed = policy != nil
			return err
		}
		// Nothing was written: the policy is stored as given, or it is another tenant's
		// or another cluster's.
		policy, err = found(one(q.db.QueryRow(ctx, `SELECT `+policyColumns+` FROM scan_policies p WHERE p.id = $1`, in.ID), scanPolicy))
		if err != nil {
			return err
		}
		if policy.Tenant != in.Tenant {
			return ErrTenantConflict
		}
		if in.Origin.ClusterUID != "" && policy.Origin.ClusterUID != "" && in.Origin.ClusterUID != policy.Origin.ClusterUID {
			return ErrClusterConflict
		}
		return nil
	})
	if errors.Is(err, ErrTenantConflict) {
		return nil, false, ErrTenantConflict
	}
	if errors.Is(err, ErrClusterConflict) {
		return nil, false, ErrClusterConflict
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
// what was found for its resources is kept. The summaries of the other policies that
// select one of those resources become stale: a resource says which policies select it
// (PolicyResource.Revision). ErrNotFound for a policy that does not exist or is deleted
// already.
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
		if err != nil {
			return err
		}
		return q.mark(ctx, func(s *staleSummaries) { s.resource(ended...) })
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
// empty for success. The generation becomes the policy's ExpandedGeneration, whatever
// the outcome: it says which spec the error, the time of the last expansion and the
// selection the summary counts belong to.
//
// It also marks the summary dirty, and gives the policy a new summary revision when the
// expansion error or the expanded generation changed, so that clients following
// revisions see it. When the policy was put again while the expansion ran, the expansion
// worked on an outdated spec: the policy then stays due at once and keeps the trace
// context of that put.
//
// declarations is the revision of the scanner declarations the expansion planned with:
// the one ScannerDeclarations returned when the expansion read, before it planned, what
// the scanners scan. When the declarations are at another revision by now, a scanner
// declared what it scans, or something else than before, while the expansion ran, and
// the expansion planned without it: the policy stays due at once then as well. That is
// decided either before a declaration is recorded, which then makes the policy due, or
// after it, never in between (RecordScannerDeclaration).
func (q Queries) FinishExpansion(ctx context.Context, id string, generation, declarations int64, next time.Time, errText string) error {
	err := q.atomic(ctx, func(q Queries) error {
		// Before the row of the policy, and a statement of its own: the statements
		// after it see a declaration that the lock waited for.
		if _, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, lockDeclarations); err != nil {
			return err
		}
		var errorChanged bool
		err := q.db.QueryRow(ctx, `
			SELECT last_error IS DISTINCT FROM NULLIF($2, '') OR expanded_generation <> $3
			FROM scan_policies WHERE id = $1 FOR NO KEY UPDATE`,
			id, errText, generation).Scan(&errorChanged)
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
	next_expand_at = CASE WHEN p.generation = $2 AND `+declarationsRevision+` = $6 THEN $3 ELSE now() END,
	traceparent = CASE WHEN p.generation = $2 THEN NULL ELSE p.traceparent END,
	last_expanded_at = CASE WHEN $4 = '' THEN now() ELSE p.last_expanded_at END,
	last_error = NULLIF($4, ''),
	expansion_failures = CASE WHEN $4 = '' THEN 0 ELSE p.expansion_failures + 1 END,
	expanded_generation = $2,
	summary_revision = CASE WHEN $5 THEN nextval('scan_policy_revision') ELSE p.summary_revision END
WHERE p.id = $1`, id, generation, next, errText, errorChanged, declarations)
		if err != nil {
			return err
		}
		q.stale.policy(id)
		return nil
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
// The row of the policy is locked before it, and only the marks of stale summaries,
// which every transaction writes last, are locked after it.
func (q Queries) lockRevision(ctx context.Context) error {
	_, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockRevision)
	return err
}

const pagePolicies = "policies"

// ListPolicies returns one page of the policies matching the filter, ordered by summary
// revision and id: a client that remembers the highest revision it has seen asks for
// what changed since with PolicyFilter.SinceRevision.
func (q Queries) ListPolicies(ctx context.Context, f PolicyFilter, page Page) ([]Policy, string, error) {
	var c conditions
	tenantConditions(&c, "p.tenant", f.Visible, f.Tenant)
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
