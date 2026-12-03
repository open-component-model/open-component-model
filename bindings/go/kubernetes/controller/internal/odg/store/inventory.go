package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Origins of a resource row.
const (
	// OriginPolicy is a resource a scan policy selected.
	OriginPolicy = "policy"
	// OriginUpload is a resource findings were uploaded for through the legacy API.
	OriginUpload = "upload"
	// OriginImport is a resource of the legacy import.
	OriginImport = "import"
)

// Resource is a usage: one resource of one component version in one tenant, and the
// artifact it is.
type Resource struct {
	ID int64
	// Tenant is the tenant the usage belongs to: the tenant of the scan policies that
	// select it, and the empty tenant for imports and for uploads that name none. The
	// same resource of the same component version is one usage per tenant, each with
	// assessments of its own. It never changes.
	Tenant string
	// Resource is the identity of the usage. Digest is the digest of the artifact the
	// usage is linked to, empty while it is not linked; Kind is always set.
	scan.Resource

	// ArtifactID is the artifact the usage is linked to, nil while the digest is unknown.
	ArtifactID *int64
	// LinkError says why the usage is not linked to the artifact its descriptor names:
	// the expansion that saw it last found that its tenant may not read where the
	// content is (UpsertRefusedResource). It is empty when nothing forbids the link; a
	// usage whose digest is merely not known yet has none.
	LinkError string
	// Labels are the resource labels of the descriptor, a JSON array.
	Labels jsontext.Value
	// Repository is the OCM repository specification the usage was resolved from, nil for
	// uploads and imports.
	Repository jsontext.Value
	// Origin is OriginPolicy, OriginUpload or OriginImport.
	Origin      string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// ResourceRef is the result of UpsertResource and UpsertRefusedResource.
type ResourceRef struct {
	ID int64
	// ArtifactID is the artifact the resource is linked to after the call, nil when none.
	ArtifactID *int64
	// ArtifactChanged reports that the call linked the resource to an artifact it was not
	// linked to before: the findings of that artifact now concern the resource.
	ArtifactChanged bool
	// Unlinked reports that the call took the link of the resource to an artifact away:
	// the assessments the resource has from that artifact are to be brought to an end.
	Unlinked bool
}

// TrackedResource is a resource with what is known about its scans.
type TrackedResource struct {
	Resource

	// Policies are the ids of the scan policies that select the resource, sorted.
	Policies []string
	// LastScans is the scan state of the resource's artifact, one entry per scanner,
	// sorted by scanner.
	LastScans []ArtifactScan
	// Summary counts the open assessments of the resource per finding type and
	// datasource, sorted by both (see SummaryRows and SumUp).
	Summary []SummaryRow
}

// PolicyResource is one active reference of a scan policy to a resource.
type PolicyResource struct {
	PolicyID string
	// Tenant is the tenant of the policy, which is the tenant of the resource.
	Tenant string
	Origin PolicyOrigin

	TrackedResource

	// Tasks are the tasks of the resource: the scans of its artifact, and the one
	// resolving its digest; a task that writes decisions back to a source is not one of
	// them. Sorted by id.
	Tasks []Task

	// Revision is an opaque text that is another one whenever something a reader of the
	// resource and its findings can see is another: the artifact the usage is or why it
	// is none, the policies selecting it, its findings and what their source says about
	// them, an assessment of one of them in this usage (the rescoring that decides, the
	// effective severity, the due date, the policy it was made under), the outcome of
	// the last scan of a scanner and the platforms it covered, and the tasks that
	// failed for good. Two reads with the same revision saw the same.
	//
	// It leaves out what only says that time has passed: when a scan finished that
	// reported what the scan before it reported, the vulnerability database it used,
	// when the usage was seen last, tasks that are waiting or running, and the outcome
	// of writing a decision back to a source. A re-match that changes nothing therefore
	// leaves the revision as it is.
	//
	// No finding and no assessment is read for it. It is the hash of values the store
	// keeps anyway or counts up where the change happens (see UsageState): the number of
	// assessment runs that wrote an assessment of the usage (resource_summaries.revision),
	// per scanner the last scan whose report said something else than the one before it
	// (ArtifactScan.ChangedScanID) with its status and platforms, the number of times
	// findings of the artifact were changed without a report (artifacts.revision), and
	// the failed ones among the tasks.
	//
	// The summary of a policy gets a new revision whenever the revision of one of its
	// resources is another one (see SaveSummary): whoever follows the summary revisions
	// of the policies (ListPolicies with SinceRevision) learns of every change here.
	Revision string
}

// ResourceFilter selects resources. An empty field does not restrict.
type ResourceFilter struct {
	// Visible restricts the list to the usages of the tenants; the zero value sees nothing.
	Visible Tenants
	// Tenant selects the usages of exactly this tenant, as far as visible; nil does not
	// restrict, a pointer to "" selects the usages of the empty tenant.
	Tenant *string
	// IDs selects the usages with these ids; nil does not restrict, an empty list selects
	// nothing.
	IDs []int64
	// PolicyID selects the resources a policy selects at present.
	PolicyID         string
	ComponentName    string
	ComponentVersion string
	Kind             string
	Name             string
	Type             string
	Version          string
	// ExtraIdentityKey is the normalised extra identity including the version attribute
	// (scan.NormaliseExtraIdentity); nil does not restrict, a pointer to "" selects
	// resources without extra identity.
	ExtraIdentityKey *string
	// LineageKey selects the usages of one lineage (scan.Resource.LineageKey).
	LineageKey string
	// Digest selects the usages of one artifact.
	Digest string
}

// PolicyResourceFilter selects references of policies to resources.
type PolicyResourceFilter struct {
	// Visible restricts the list to policies of these tenants; the zero value sees nothing.
	Visible Tenants
	// Tenant selects the references of the policies of exactly this tenant, as far as
	// visible; nil does not restrict, a pointer to "" selects the empty tenant.
	Tenant          *string
	PolicyID        string
	OriginCluster   string
	OriginNamespace string
	OriginName      string
}

// ComponentVersion names one version of a component.
type ComponentVersion struct {
	Name    string
	Version string
}

const resourceColumns = `r.id, r.tenant, r.component_name, r.component_version, r.kind, r.name, r.type, r.version,
	r.extra_identity, r.labels, r.repository, r.artifact_id, COALESCE(a.digest, ''), r.link_error, r.origin, r.first_seen_at, r.last_seen_at`

const resourceFrom = ` FROM resources r LEFT JOIN artifacts a ON a.id = r.artifact_id`

func scanResource(row pgx.Row) (Resource, error) {
	var r Resource
	var extraIdentity []byte
	err := row.Scan(&r.ID, &r.Tenant, &r.ComponentName, &r.ComponentVersion, &r.Kind, &r.Name, &r.Type, &r.Version,
		&extraIdentity, (*[]byte)(&r.Labels), (*[]byte)(&r.Repository), &r.ArtifactID, &r.Digest, &r.LinkError, &r.Origin,
		&r.FirstSeenAt, &r.LastSeenAt)
	if err != nil {
		return Resource{}, err
	}
	if err := json.Unmarshal(extraIdentity, &r.ExtraIdentity); err != nil {
		return Resource{}, fmt.Errorf("resource %d: extra identity: %w", r.ID, err)
	}
	if len(r.ExtraIdentity) == 0 {
		r.ExtraIdentity = nil
	}
	return r, nil
}

// upsertRetries bounds the retries of an upsert that lost the race for a new artifact
// row. One retry is enough: the statement only returns after the other transaction ended.
const upsertRetries = 3

// UpsertResource records that the resource exists as a usage of the tenant: it inserts
// the row or refreshes its last-seen time, and links it to the artifact of r.Digest
// (creating the artifact) when the digest is known. A resource without digest keeps the
// artifact it is linked to.
//
// tenant is the tenant the usage belongs to: the tenant of the scan policy for an
// expansion, the tenant an upload names, and the empty tenant for an import. The same
// resource in another tenant is another usage: its row, its assessments and its
// summaries are its own, and only the artifact, with its scans and findings, is shared.
//
// repository and labels replace the stored values when they are given; nil keeps them.
// A row that was uploaded or imported and is then selected by a policy becomes
// OriginPolicy. When the resource is linked to another artifact than before, the
// summaries of the policies selecting it become stale.
//
// An upsert with OriginPolicy is the word of an expansion on whether the usage may be
// linked: it clears the reason an earlier expansion gave for refusing the link
// (Resource.LinkError, see UpsertRefusedResource). An upload or import leaves it.
//
// A caller that upserts several resources in one transaction does so in a stable order,
// and before it assesses (see the package documentation on locks). A caller whose upsert
// changed the link (ResourceRef.ArtifactChanged) assesses the resource in the same
// transaction (Reassess with its id).
func (q Queries) UpsertResource(ctx context.Context, tenant string, r scan.Resource, origin string, repository, labels jsontext.Value) (ResourceRef, error) {
	return q.upsertResource(ctx, tenant, r, origin, repository, labels, "")
}

// UpsertRefusedResource is UpsertResource for a resource a scan policy selects and whose
// tenant may not be given what the artifact of the resource has: the usage is recorded,
// because the policy selects it, with reason as its LinkError and without a link. The
// digest of r is not used. A usage that is linked to an artifact is unlinked
// (ResourceRef.Unlinked): that is how a tenant whose allow-list was tightened loses the
// findings and SBOMs of what it may no longer read. Only the link to an artifact that
// merely stands for uploads of the tenant itself (UploadDigest) is kept: nothing of it
// is anybody else's.
//
// Nothing is deleted. The caller brings the assessments of an unlinked usage to an end
// in the same transaction, with the one Reassess of that transaction that names the
// resource: they become "resolved", each with its assessment.changed event, and the
// summaries of the usage and of the policies selecting it follow. That Reassess locks
// the artifact the usage was unlinked from as well as the ones usages are linked to, in
// the order of their ids, so that a scan report that is committed for the artifact at
// the same time cannot assess the usage after its assessments were ended (see the
// package documentation on locks).
func (q Queries) UpsertRefusedResource(ctx context.Context, tenant string, r scan.Resource, repository, labels jsontext.Value, reason string) (ResourceRef, error) {
	if reason == "" {
		return ResourceRef{}, fmt.Errorf("upserting resource %q: a refused resource needs the reason", r.Name)
	}
	r.Digest = ""
	return q.upsertResource(ctx, tenant, r, OriginPolicy, repository, labels, reason)
}

// uploadDigests matches the digests of the artifacts that stand for uploads without
// digest (UploadDigest).
const uploadDigests = `upload:%`

func (q Queries) upsertResource(ctx context.Context, tenant string, r scan.Resource, origin string, repository, labels jsontext.Value, refusal string) (ResourceRef, error) {
	if !scan.ValidKind(r.Kind) {
		return ResourceRef{}, fmt.Errorf("upserting resource %q: unknown kind %q", r.Name, r.Kind)
	}
	extraIdentity := r.ExtraIdentity
	if extraIdentity == nil {
		extraIdentity = map[string]string{}
	}
	extraIdentityJSON, err := json.Marshal(extraIdentity, ocmruntime.JSONOptions)
	if err != nil {
		return ResourceRef{}, fmt.Errorf("upserting resource %q: extra identity: %w", r.Name, err)
	}

	const statement = `
WITH ins AS (
	INSERT INTO artifacts (digest) SELECT $9::text WHERE $9::text <> ''
	ON CONFLICT (digest) DO NOTHING
	RETURNING id
), art AS (
	SELECT id FROM ins
	UNION ALL
	SELECT id FROM artifacts WHERE digest = $9::text AND $9::text <> ''
	LIMIT 1
), old AS (
	SELECT artifact_id, link_error FROM resources
	WHERE component_name = $1 AND component_version = $2 AND kind = $3 AND name = $4 AND type = $5
	  AND version = $6 AND extra_identity_key = $8 AND tenant = $14
), up AS (
	INSERT INTO resources (component_name, component_version, kind, name, type, version, extra_identity,
		extra_identity_key, lineage_key, labels, repository, artifact_id, origin, tenant, link_error)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $10, COALESCE($11::jsonb, '[]'), $12, (SELECT id FROM art), $13, $14, $15)
	ON CONFLICT (component_name, component_version, kind, name, type, version, extra_identity_key, tenant) DO UPDATE SET
		last_seen_at = now(),
		labels = COALESCE($11::jsonb, resources.labels),
		repository = COALESCE(EXCLUDED.repository, resources.repository),
		artifact_id = CASE
			WHEN $15 <> '' AND NOT EXISTS (
				SELECT 1 FROM artifacts own WHERE own.id = resources.artifact_id AND own.digest LIKE '` + uploadDigests + `'
			) THEN NULL
			ELSE COALESCE(EXCLUDED.artifact_id, resources.artifact_id) END,
		link_error = CASE WHEN EXCLUDED.origin = 'policy' THEN EXCLUDED.link_error ELSE resources.link_error END,
		origin = CASE WHEN EXCLUDED.origin = 'policy' THEN 'policy' ELSE resources.origin END
	RETURNING id, artifact_id, link_error
)
SELECT up.id, up.artifact_id, (SELECT artifact_id FROM old), (SELECT id FROM art),
       COALESCE(up.link_error <> (SELECT link_error FROM old), false) FROM up`

	var ref ResourceRef
	err = q.atomic(ctx, func(q Queries) error {
		for range upsertRetries {
			ref = ResourceRef{}
			var before, artifact *int64
			// refused says that the reason the usage is not linked for is another one
			// than before, or that there is one now, or none any more.
			var refused bool
			err := q.db.QueryRow(ctx, statement,
				r.ComponentName, r.ComponentVersion, r.EffectiveKind(), r.Name, r.Type, r.Version, extraIdentityJSON,
				scan.NormaliseExtraIdentity(r.ExtraIdentity, false), r.Digest, r.LineageKey(),
				[]byte(labels), []byte(repository), origin, tenant, refusal,
			).Scan(&ref.ID, &ref.ArtifactID, &before, &artifact, &refused)
			if err != nil {
				return err
			}
			if r.Digest != "" && artifact == nil {
				// Another transaction inserted the artifact while this statement ran: the
				// insert here did nothing and the statement's snapshot does not show the row.
				continue
			}
			ref.ArtifactChanged = ref.ArtifactID != nil && (before == nil || *before != *ref.ArtifactID)
			ref.Unlinked = ref.ArtifactID == nil && before != nil
			if ref.ArtifactChanged || ref.Unlinked {
				q.stale.resource(ref.ID)
				q.former.add(before)
			} else if refused {
				// Nothing to assess, and still something a reader of the usage sees.
				q.stale.resource(ref.ID)
			}
			return nil
		}
		return fmt.Errorf("artifact %s could not be read after it was inserted concurrently", r.Digest)
	})
	if err != nil {
		return ResourceRef{}, fmt.Errorf("upserting resource %q of %s:%s: %w", r.Name, r.ComponentName, r.ComponentVersion, err)
	}
	return ref, nil
}

// LinkArtifact links a resource to the artifact with the given digest, creating the
// artifact when it is new, and reports whether that changed the resource. It is how a
// resource whose descriptor carries no digest gets one. A media type is recorded when the
// artifact has none yet and nobody else is writing the artifact at that moment (it is
// then recorded with the next link). When the link changed, the summaries of the
// policies selecting the resource become stale.
func (q Queries) LinkArtifact(ctx context.Context, resourceID int64, digest, mediaType string) (artifactID int64, changed bool, err error) {
	if digest == "" {
		return 0, false, errors.New("linking an artifact: the digest is empty")
	}
	const statement = `
WITH ins AS (
	INSERT INTO artifacts (digest, media_type) VALUES ($2, $3)
	ON CONFLICT (digest) DO NOTHING
	RETURNING id
), art AS (
	SELECT id FROM ins
	UNION ALL
	SELECT id FROM artifacts WHERE digest = $2
	LIMIT 1
), old AS (
	SELECT artifact_id FROM resources WHERE id = $1
), up AS (
	UPDATE resources SET artifact_id = (SELECT id FROM art)
	WHERE id = $1 AND EXISTS (SELECT 1 FROM art) AND artifact_id IS DISTINCT FROM (SELECT id FROM art)
	RETURNING id
)
SELECT (SELECT id FROM art), EXISTS (SELECT 1 FROM old), EXISTS (SELECT 1 FROM up), (SELECT artifact_id FROM old)`

	err = q.atomic(ctx, func(q Queries) error {
		for range upsertRetries {
			var artifact, before *int64
			var exists bool
			if err := q.db.QueryRow(ctx, statement, resourceID, digest, mediaType).Scan(&artifact, &exists, &changed, &before); err != nil {
				return err
			}
			if !exists {
				return ErrNotFound
			}
			if artifact == nil {
				continue // see UpsertResource
			}
			artifactID = *artifact
			if changed {
				q.stale.resource(resourceID)
				q.former.add(before)
			}
			if mediaType != "" {
				// Never waited for: the lock on an artifact is the first lock of whoever
				// writes what belongs to it, and this call may come after others.
				_, err := q.db.Exec(ctx, `
					UPDATE artifacts SET media_type = $2
					WHERE id = (SELECT id FROM artifacts WHERE id = $1 AND media_type = '' FOR NO KEY UPDATE SKIP LOCKED)`,
					artifactID, mediaType)
				return err
			}
			return nil
		}
		return fmt.Errorf("artifact %s could not be read after it was inserted concurrently", digest)
	})
	if err != nil {
		return 0, false, fmt.Errorf("linking resource %d to artifact %s: %w", resourceID, digest, err)
	}
	return artifactID, changed, nil
}

// SetPolicyResources makes resourceIDs the resources the policy selects: references to
// resources that are not selected yet are started, active references to other resources
// are ended. Nothing is deleted; an ended reference stays as history.
//
// generation is the generation of the policy the selection was worked out for: the one
// ClaimDuePolicy returned to the expansion. When the policy has another generation by
// now it was put again meanwhile, the selection is that of an outdated spec, and the
// call changes nothing and returns ErrLeaseLost (as ExtendExpansion does): the policy is
// due at once and is expanded again. A policy that does not exist or is deleted is
// ErrNotFound: an expansion that lost the race against the deletion must not bring
// references back.
//
// A policy selects usages of its own tenant only: the resources are those the expansion
// upserted with the tenant of the policy (UpsertResource). When one of resourceIDs
// belongs to another tenant the call changes nothing and returns an error that matches
// ErrOtherTenant; the transaction stays usable.
//
// It returns the resources whose reference was started and those whose reference was
// ended. When there are any, the summary of the policy becomes stale, and so do the
// summaries of the other policies that select one of those resources: a resource says
// which policies select it (PolicyResource.Revision). Starting or ending
// a reference changes no assessment: rescorings apply to a usage by its tenant, not by
// who selects it. (A usage the expansion linked to an artifact is assessed for that
// reason, see UpsertResource; assessing a usage whose reference started is harmless.)
//
// The call locks the row of the policy until the transaction ends; it is the first
// thing that transaction does (see the package documentation on locks).
func (q Queries) SetPolicyResources(ctx context.Context, policyID string, generation int64, resourceIDs []int64) (started, ended []int64, err error) {
	if resourceIDs == nil {
		resourceIDs = []int64{}
	}
	err = q.atomic(ctx, func(q Queries) error {
		started, ended = nil, nil
		// The row lock orders this call against DeletePolicy and PutPolicy.
		var (
			stored int64
			tenant string
		)
		err := q.db.QueryRow(ctx,
			`SELECT generation, tenant FROM scan_policies WHERE id = $1 AND deleted_at IS NULL FOR NO KEY UPDATE`, policyID).Scan(&stored, &tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if stored != generation {
			return ErrLeaseLost
		}
		// The tenant of a usage never changes: the check needs no lock.
		var (
			foreign       int64
			foreignTenant string
		)
		err = q.db.QueryRow(ctx, `
			SELECT r.id, r.tenant FROM resources r
			WHERE r.id = ANY($1::bigint[]) AND r.tenant <> $2 ORDER BY r.id LIMIT 1`, resourceIDs, tenant).Scan(&foreign, &foreignTenant)
		switch {
		case err == nil:
			return fmt.Errorf("resource %d is of tenant %q, the policy of tenant %q: %w", foreign, foreignTenant, tenant, ErrOtherTenant)
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		rows, err := q.db.Query(ctx, `
WITH ended AS (
	UPDATE policy_resources SET ended_at = now()
	WHERE policy_id = $1 AND ended_at IS NULL AND resource_id <> ALL($2::bigint[])
	RETURNING resource_id
), started AS (
	INSERT INTO policy_resources (policy_id, resource_id)
	SELECT $1, id FROM unnest($2::bigint[]) AS id
	ON CONFLICT (policy_id, resource_id) WHERE ended_at IS NULL DO NOTHING
	RETURNING resource_id
)
SELECT resource_id, true FROM started
UNION ALL
SELECT resource_id, false FROM ended`, policyID, resourceIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var isStart bool
			if err := rows.Scan(&id, &isStart); err != nil {
				return err
			}
			if isStart {
				started = append(started, id)
			} else {
				ended = append(ended, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(started)+len(ended) > 0 {
			q.stale.policy(policyID)
			q.stale.resource(started...)
			q.stale.resource(ended...)
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil, ErrNotFound
	case errors.Is(err, ErrLeaseLost):
		return nil, nil, ErrLeaseLost
	case err != nil:
		return nil, nil, fmt.Errorf("setting the resources of policy %q: %w", policyID, err)
	}
	slices.Sort(started)
	slices.Sort(ended)
	return started, ended, nil
}

// GetResource returns a resource by id.
func (q Queries) GetResource(ctx context.Context, id int64) (*Resource, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+resourceColumns+resourceFrom+` WHERE r.id = $1`, id), scanResource))
}

// GetResources returns the resources with the given ids, ordered by id. Ids that do not
// exist are left out.
func (q Queries) GetResources(ctx context.Context, ids []int64) ([]Resource, error) {
	rows, err := q.db.Query(ctx, `SELECT `+resourceColumns+resourceFrom+` WHERE r.id = ANY($1) ORDER BY r.id`, ids)
	return collect(rows, err, scanResource)
}

// UsageFor returns a usage of the artifact that says where its content can be fetched:
// a resource with a repository, the one seen last. ErrNotFound when only uploads and
// imports use the artifact.
func (q Queries) UsageFor(ctx context.Context, artifactID int64) (*Resource, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+resourceColumns+resourceFrom+`
		WHERE r.artifact_id = $1 AND r.repository IS NOT NULL
		ORDER BY r.last_seen_at DESC, r.id DESC LIMIT 1`, artifactID), scanResource))
}

// VisibleUsages returns, for each of the artifacts that has one, a usage the tenants
// may see: of the visible usages of the artifact the one seen last. The result is
// ordered by artifact id; an artifact without visible usage is left out. It is how a
// task or a scan of an artifact gets a resource to be shown with.
func (q Queries) VisibleUsages(ctx context.Context, artifactIDs []int64, visible Tenants) ([]Resource, error) {
	if len(artifactIDs) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `SELECT `+resourceColumns+`
		FROM (SELECT DISTINCT id FROM unnest($1::bigint[]) AS wanted(id)) w
		CROSS JOIN LATERAL (
			SELECT u.id FROM resources u
			WHERE u.artifact_id = w.id AND `+resourceVisible("u.tenant", "$2")+`
			ORDER BY u.last_seen_at DESC, u.id DESC LIMIT 1
		) seen
		JOIN resources r ON r.id = seen.id
		LEFT JOIN artifacts a ON a.id = r.artifact_id
		ORDER BY r.artifact_id`, artifactIDs, visible.arg())
	usages, err := collect(rows, err, scanResource)
	if err != nil {
		return nil, fmt.Errorf("reading the visible usages of artifacts: %w", err)
	}
	return usages, nil
}

// ArtifactTenants returns every tenant that has a usage of the artifact, sorted. It is
// who a write to what belongs to the artifact concerns: its findings, SBOMs and tasks
// are shared by all of them. An artifact without usage, or one that does not exist, has
// none.
func (q Queries) ArtifactTenants(ctx context.Context, artifactID int64) ([]string, error) {
	rows, err := q.db.Query(ctx, `SELECT DISTINCT r.tenant FROM resources r WHERE r.artifact_id = $1 ORDER BY 1`, artifactID)
	if err != nil {
		return nil, fmt.Errorf("reading the tenants of artifact %d: %w", artifactID, err)
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading the tenants of artifact %d: %w", artifactID, err)
	}
	return tenants, nil
}

// tenantConditions adds what a filter says about the tenant of usages or policies: the
// tenants that are visible, and the one tenant that is asked for.
func tenantConditions(c *conditions, column string, visible Tenants, tenant *string) {
	c.sql = append(c.sql, resourceVisible(column, c.arg(visible.arg())))
	if tenant != nil {
		c.add(column+" = ?", *tenant)
	}
}

// ResourcesOfComponentVersions returns the visible resources of the given component
// versions, ordered by component name, component version and id. An entry without
// version selects every version of the component. tenant narrows the result to the
// usages of exactly that tenant; nil does not.
func (q Queries) ResourcesOfComponentVersions(ctx context.Context, versions []ComponentVersion, tenant *string, visible Tenants) ([]Resource, error) {
	names := make([]string, len(versions))
	vers := make([]string, len(versions))
	for i, cv := range versions {
		names[i], vers[i] = cv.Name, cv.Version
	}
	var c conditions
	c.sql = append(c.sql, `EXISTS (
			SELECT 1 FROM unnest(`+c.arg(names)+`::text[], `+c.arg(vers)+`::text[]) AS cv(name, version)
			WHERE r.component_name = cv.name AND (cv.version = '' OR r.component_version = cv.version)
		)`)
	tenantConditions(&c, "r.tenant", visible, tenant)
	rows, err := q.db.Query(ctx, `SELECT `+resourceColumns+resourceFrom+c.where()+`
		ORDER BY r.component_name, r.component_version, r.id`, c.args...)
	return collect(rows, err, scanResource)
}

const pageResources = "resources"

// ListResources returns one page of the resources matching the filter, ordered by id,
// each with the policies selecting it and the scan state of its artifact.
func (q Queries) ListResources(ctx context.Context, f ResourceFilter, page Page) ([]TrackedResource, string, error) {
	var c conditions
	tenantConditions(&c, "r.tenant", f.Visible, f.Tenant)
	if f.IDs != nil {
		c.add("r.id = ANY(?::bigint[])", f.IDs)
	}
	if f.PolicyID != "" {
		c.add(`EXISTS (SELECT 1 FROM policy_resources pr WHERE pr.policy_id = ? AND pr.resource_id = r.id AND pr.ended_at IS NULL)`, f.PolicyID)
	}
	for _, eq := range []struct{ column, value string }{
		{"r.component_name", f.ComponentName},
		{"r.component_version", f.ComponentVersion},
		{"r.kind", f.Kind},
		{"r.name", f.Name},
		{"r.type", f.Type},
		{"r.version", f.Version},
		{"r.lineage_key", f.LineageKey},
		{"a.digest", f.Digest},
	} {
		if eq.value != "" {
			c.add(eq.column+" = ?", eq.value)
		}
	}
	if f.ExtraIdentityKey != nil {
		c.add("r.extra_identity_key = ?", *f.ExtraIdentityKey)
	}
	if token, err := parsePageToken(pageResources, page.Token, 1); err != nil {
		return nil, "", err
	} else if token != nil {
		after, err := parseTokenInt(token[0])
		if err != nil {
			return nil, "", err
		}
		c.add("r.id > ?", after)
	}
	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+resourceColumns+resourceFrom+c.where()+` ORDER BY r.id LIMIT `+strconv.Itoa(limit+1), c.args...)
	resources, err := collect(rows, err, scanResource)
	if err != nil {
		return nil, "", fmt.Errorf("listing resources: %w", err)
	}
	next := ""
	if len(resources) > limit {
		resources = resources[:limit]
		next = pageToken(pageResources, strconv.FormatInt(resources[limit-1].ID, 10))
	}
	tracked, err := q.track(ctx, resources)
	if err != nil {
		return nil, "", fmt.Errorf("listing resources: %w", err)
	}
	return tracked, next, nil
}

// track adds to resources the policies that select them and the scan state of their
// artifacts. The policies of a usage are of its tenant: whoever sees the usage sees
// them.
func (q Queries) track(ctx context.Context, resources []Resource) ([]TrackedResource, error) {
	if len(resources) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(resources))
	var artifactIDs []int64
	for i, r := range resources {
		ids[i] = r.ID
		if r.ArtifactID != nil {
			artifactIDs = append(artifactIDs, *r.ArtifactID)
		}
	}

	policies := make(map[int64][]string, len(resources))
	rows, err := q.db.Query(ctx, `
		SELECT pr.resource_id, pr.policy_id
		FROM policy_resources pr JOIN scan_policies p ON p.id = pr.policy_id
		WHERE pr.resource_id = ANY($1) AND pr.ended_at IS NULL AND p.deleted_at IS NULL
		ORDER BY pr.resource_id, pr.policy_id`, ids)
	if err != nil {
		return nil, err
	}
	var resourceID int64
	var policyID string
	if _, err := pgx.ForEachRow(rows, []any{&resourceID, &policyID}, func() error {
		policies[resourceID] = append(policies[resourceID], policyID)
		return nil
	}); err != nil {
		return nil, err
	}

	scans := make(map[int64][]ArtifactScan, len(artifactIDs))
	if len(artifactIDs) > 0 {
		all, err := q.ArtifactScans(ctx, artifactIDs)
		if err != nil {
			return nil, err
		}
		for _, s := range all {
			scans[s.ArtifactID] = append(scans[s.ArtifactID], s)
		}
	}

	summaries := make(map[int64][]SummaryRow, len(resources))
	summary, err := q.SummaryRows(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range summary {
		summaries[row.ResourceID] = append(summaries[row.ResourceID], row)
	}

	tracked := make([]TrackedResource, len(resources))
	for i, r := range resources {
		tracked[i] = TrackedResource{Resource: r, Policies: policies[r.ID], Summary: summaries[r.ID]}
		if r.ArtifactID != nil {
			tracked[i].LastScans = scans[*r.ArtifactID]
		}
	}
	return tracked, nil
}

const pagePolicyResources = "policy-resources"

// revisionCounters are the two counters of a usage that a PolicyResource.Revision is
// made of and nothing else reads: how often findings of its artifact were changed
// without a report, and how many assessment runs wrote an assessment of it. The second
// adds up the handful of summary rows of the usage, none of which is ever deleted.
const revisionCounters = `COALESCE(a.revision, 0),
	(SELECT COALESCE(sum(s.revision), 0)::bigint FROM resource_summaries s WHERE s.resource_id = r.id)`

const policyResourceSelect = `SELECT pr.policy_id, p.tenant, p.origin, ` + revisionCounters + `, ` + resourceColumns + `
	FROM policy_resources pr
	JOIN scan_policies p ON p.id = pr.policy_id
	JOIN resources r ON r.id = pr.resource_id
	LEFT JOIN artifacts a ON a.id = r.artifact_id`

// policyResourceRow is a PolicyResource before its resource is tracked.
type policyResourceRow struct {
	policyID string
	tenant   string
	origin   PolicyOrigin
	// artifactRevision and assessed are the revisionCounters.
	artifactRevision int64
	assessed         int64
	resource         Resource
}

func scanPolicyResource(row pgx.Row) (policyResourceRow, error) {
	var pr policyResourceRow
	var origin []byte
	// The resource columns follow the five of the reference: scan them through a row
	// that puts the first five aside.
	resource, err := scanResource(prefixedRow{row: row, prefix: []any{&pr.policyID, &pr.tenant, &origin, &pr.artifactRevision, &pr.assessed}})
	if err != nil {
		return policyResourceRow{}, err
	}
	if err := json.Unmarshal(origin, &pr.origin); err != nil {
		return policyResourceRow{}, fmt.Errorf("policy %q: origin: %w", pr.policyID, err)
	}
	pr.resource = resource
	return pr, nil
}

// prefixedRow scans leading columns into prefix and the rest into the given targets.
type prefixedRow struct {
	row    pgx.Row
	prefix []any
}

func (p prefixedRow) Scan(dest ...any) error {
	return p.row.Scan(append(slices.Clone(p.prefix), dest...)...)
}

// ListPolicyResources returns one page of the active references of scan policies that
// are not deleted to resources, ordered by policy id and resource id.
//
// The page is found from the references alone: of every policy the filter selects, at
// most one page of its references from the position of the page on, in the order of the
// resource ids, and of those the first page in the order of the list. Only the
// resources of that page are read then, not those of everything the policies select.
func (q Queries) ListPolicyResources(ctx context.Context, f PolicyResourceFilter, page Page) ([]PolicyResource, string, error) {
	var c conditions
	c.sql = append(c.sql, "p.deleted_at IS NULL")
	tenantConditions(&c, "p.tenant", f.Visible, f.Tenant)
	if f.PolicyID != "" {
		c.add("p.id = ?", f.PolicyID)
	}
	if f.OriginCluster != "" {
		c.add("p.origin->>'cluster' = ?", f.OriginCluster)
	}
	if f.OriginNamespace != "" {
		c.add("p.origin->>'namespace' = ?", f.OriginNamespace)
	}
	if f.OriginName != "" {
		c.add("p.origin->>'name' = ?", f.OriginName)
	}
	// after is where the references of a policy begin: behind the last resource of the
	// page before for the policy that page ended in, at the start for the ones after it.
	after := ""
	if token, err := parsePageToken(pagePolicyResources, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		afterResource, err := parseTokenInt(token[1])
		if err != nil {
			return nil, "", err
		}
		policy := c.arg(token[0])
		c.sql = append(c.sql, "p.id >= "+policy)
		after = " AND pr.resource_id > CASE WHEN p.id = " + policy + " THEN " + c.arg(afterResource) + "::bigint ELSE 0 END"
	}

	limit := page.limit()
	size := strconv.Itoa(limit + 1)
	rows, err := q.db.Query(ctx, `
WITH page AS (
	SELECT p.id AS policy_id, p.tenant, p.origin, pr.resource_id
	FROM scan_policies p
	CROSS JOIN LATERAL (
		SELECT pr.resource_id FROM policy_resources pr
		WHERE pr.policy_id = p.id AND pr.ended_at IS NULL`+after+`
		ORDER BY pr.resource_id LIMIT `+size+`
	) pr`+c.where()+`
	ORDER BY p.id, pr.resource_id
	LIMIT `+size+`
)
SELECT page.policy_id, page.tenant, page.origin, `+revisionCounters+`, `+resourceColumns+`
FROM page
JOIN resources r ON r.id = page.resource_id
LEFT JOIN artifacts a ON a.id = r.artifact_id
ORDER BY page.policy_id, page.resource_id`, c.args...)
	refs, err := collect(rows, err, scanPolicyResource)
	if err != nil {
		return nil, "", fmt.Errorf("listing the resources of policies: %w", err)
	}
	next := ""
	if len(refs) > limit {
		refs = refs[:limit]
		last := refs[limit-1]
		next = pageToken(pagePolicyResources, last.policyID, strconv.FormatInt(last.resource.ID, 10))
	}
	out, err := q.policyResources(ctx, refs)
	if err != nil {
		return nil, "", fmt.Errorf("listing the resources of policies: %w", err)
	}
	return out, next, nil
}

// GetPolicyResource returns the active reference of a policy that is not deleted to a
// resource, as far as visible: ErrNotFound when there is none or when the policy is of
// a tenant that is not visible.
func (q Queries) GetPolicyResource(ctx context.Context, policyID string, resourceID int64, visible Tenants) (*PolicyResource, error) {
	ref, err := found(one(q.db.QueryRow(ctx, policyResourceSelect+`
		WHERE pr.policy_id = $1 AND pr.resource_id = $2 AND pr.ended_at IS NULL AND p.deleted_at IS NULL
		  AND ($3::text[] IS NULL OR p.tenant = ANY($3::text[]))`,
		policyID, resourceID, visible.arg()), scanPolicyResource))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("reading resource %d of policy %q: %w", resourceID, policyID, err)
	}
	out, err := q.policyResources(ctx, []policyResourceRow{*ref})
	if err != nil {
		return nil, fmt.Errorf("reading resource %d of policy %q: %w", resourceID, policyID, err)
	}
	return &out[0], nil
}

// policyResources completes references with the tracked state and the tasks of their
// resources, and with the revision that follows from them.
func (q Queries) policyResources(ctx context.Context, refs []policyResourceRow) ([]PolicyResource, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	resources := make([]Resource, len(refs))
	resourceIDs := make([]int64, len(refs))
	var artifactIDs []int64
	for i, ref := range refs {
		resources[i] = ref.resource
		resourceIDs[i] = ref.resource.ID
		if ref.resource.ArtifactID != nil {
			artifactIDs = append(artifactIDs, *ref.resource.ArtifactID)
		}
	}
	tracked, err := q.track(ctx, resources)
	if err != nil {
		return nil, err
	}

	rows, err := q.db.Query(ctx, `
		SELECT `+taskColumns+taskFrom+` WHERE t.artifact_id = ANY($1) AND t.kind <> 'writeback'
		UNION ALL
		SELECT `+taskColumns+taskFrom+` WHERE t.kind = 'resolve' AND t.resource_id = ANY($2)
		ORDER BY 1`, artifactIDs, resourceIDs)
	tasks, err := collect(rows, err, scanTask)
	if err != nil {
		return nil, err
	}
	byArtifact := make(map[int64][]Task)
	byResource := make(map[int64][]Task)
	for _, t := range tasks {
		switch {
		case t.ArtifactID != nil:
			byArtifact[*t.ArtifactID] = append(byArtifact[*t.ArtifactID], t)
		case t.ResourceID != nil:
			byResource[*t.ResourceID] = append(byResource[*t.ResourceID], t)
		}
	}

	out := make([]PolicyResource, len(refs))
	for i, ref := range refs {
		out[i] = PolicyResource{PolicyID: ref.policyID, Tenant: ref.tenant, Origin: ref.origin, TrackedResource: tracked[i]}
		out[i].Tasks = byResource[ref.resource.ID]
		if ref.resource.ArtifactID != nil {
			out[i].Tasks = append(slices.Clone(out[i].Tasks), byArtifact[*ref.resource.ArtifactID]...)
			slices.SortFunc(out[i].Tasks, func(a, b Task) int { return int(a.ID - b.ID) })
		}
		out[i].Revision = out[i].revision(ref.artifactRevision, ref.assessed)
	}
	return out, nil
}

// revision returns the revision of the reference (PolicyResource.Revision) from what is
// read of it and the two revisionCounters.
func (r *PolicyResource) revision(artifactRevision, assessed int64) string {
	state := UsageState{
		Digest: r.Digest, LinkError: r.LinkError,
		FindingChanges: artifactRevision, Assessed: assessed,
		Policies: r.Policies,
		Scans:    make([]ScanOutcome, len(r.LastScans)),
	}
	for i := range r.LastScans {
		s := &r.LastScans[i]
		state.Scans[i] = ScanOutcome{Scanner: s.Scanner, Status: s.Status, Platforms: s.Platforms}
		if s.ChangedScanID != nil {
			state.Scans[i].ChangedScanID = *s.ChangedScanID
		}
	}
	for i := range r.Tasks {
		if t := &r.Tasks[i]; t.State == TaskFailed {
			state.FailedTasks = append(state.FailedTasks, FailedTask{ID: t.ID, Kind: t.Kind, Scanner: t.Scanner, LastError: t.LastError})
		}
	}
	return state.Revision()
}

// ListTenants returns every tenant something belongs to, sorted: the tenants of the scan
// policies, deleted ones included; the tenants of the usages (an upload can name a
// tenant no policy has, and imports are usages of the empty tenant); and the tenants
// rescorings are bound to, revoked ones included (a rescoring can be of a tenant that
// has nothing else; one that applies to every tenant names none). A caller that knows
// tenants by pattern resolves the patterns against this list.
func (q Queries) ListTenants(ctx context.Context) ([]string, error) {
	// The tenants of the usages are read off the index of usages by tenant with one
	// probe per tenant (the next tenant after the one before), not by reading every row.
	rows, err := q.db.Query(ctx, `
		WITH RECURSIVE usage_tenants AS (
			(SELECT r.tenant FROM resources r ORDER BY r.tenant LIMIT 1)
			UNION ALL
			SELECT (SELECT r.tenant FROM resources r WHERE r.tenant > t.tenant ORDER BY r.tenant LIMIT 1)
			FROM usage_tenants t WHERE t.tenant IS NOT NULL
		)
		SELECT tenant FROM scan_policies
		UNION
		SELECT tenant FROM usage_tenants WHERE tenant IS NOT NULL
		UNION
		SELECT tenant FROM rescorings WHERE tenant <> ''
		ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("listing tenants: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
