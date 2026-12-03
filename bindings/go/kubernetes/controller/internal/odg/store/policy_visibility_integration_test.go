package store_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// foreignReferences counts the references of scan policies, ended ones included, to a
// usage of another tenant than the policy's. There is never one: a list of assessments
// by policy decides what is visible by the tenant of the policy alone
// (store.AssessmentFilter).
func foreignReferences(t *testing.T, db *storetest.DB) int {
	t.Helper()
	return count(t, db, `
		SELECT count(*) FROM policy_resources pr
		JOIN scan_policies p ON p.id = pr.policy_id
		JOIN resources r ON r.id = pr.resource_id
		WHERE r.tenant <> p.tenant`)
}

// A list of assessments by scan policy asks once, of the policy, what a list without a
// policy asks of every usage: whether the tenant is visible and the one asked for. Both
// must say the same in every combination of the fields of the filter, which holds as
// long as no policy references a usage of another tenant. The test tries every way a
// reference, a policy and a usage are written to get such a reference, and then compares
// the two lists over all combinations.
func Test_Integration_PolicyFilterIsTheUsageFilter(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	// Two tenants use the image, each with a policy; team-a also uses a library, which
	// one of its policies selects and another one selected once.
	img, lib := usage("1.0.0", "img", 1), usage("1.0.0", "lib", 2)
	imgA, imgB := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
	libA := upsertIn(t, db, "team-a", lib)
	uploaded, err := db.Store.UpsertUploadResource(ctx, "", usage("1.0.0", "uploaded", 0), store.OriginUpload)
	require.NoError(t, err)
	selected(t, db, "a.app", "team-a", imgA.ID, libA.ID)
	selected(t, db, "b.app", "team-b", imgB.ID)
	selected(t, db, "a.old", "team-a", imgA.ID, libA.ID)
	setResources(t, db, "a.old", imgA.ID)
	selected(t, db, "a.gone", "team-a", imgA.ID)
	_, err = db.Store.DeletePolicy(ctx, "a.gone")
	require.NoError(t, err)

	commit(t, db, *imgA.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
	commit(t, db, *libA.ArtifactID, trivy, reportOf(result("", vuln("curl", "CVE-3", 7.5))))
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{
		ArtifactID: *uploaded.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability,
		Data: map[string]any{"package_name": "busybox", "package_version": "1.0.0", "cve": "CVE-4", "cvss_v3_score": 9.1, "severity": "CRITICAL"},
	}}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	// One finding of the image is resolved later, so that the lists with resolved
	// findings and as of an instant have something the plain list lacks.
	commit(t, db, *imgA.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	afterwards := db.Now(t).Add(time.Hour)

	t.Run("no way of writing gives a policy the usage of another tenant", func(t *testing.T) {
		references := func() string {
			return storetest.Value[string](t, db, `
				SELECT COALESCE(string_agg(policy_id || ':' || resource_id || ':' || (ended_at IS NULL), ',' ORDER BY policy_id, resource_id, started_at), '')
				FROM policy_resources`)
		}
		before := references()
		// References: the one writer of them refuses, alone and mixed with usages of
		// the policy's tenant, a usage of another tenant and one of no tenant.
		for policyID, foreign := range map[string][]int64{
			"a.app": {imgB.ID}, "b.app": {imgA.ID, imgB.ID}, "a.old": {uploaded.ID, imgA.ID},
		} {
			policy, err := db.Store.GetPolicy(ctx, policyID)
			require.NoError(t, err)
			_, _, err = db.Store.SetPolicyResources(ctx, policyID, policy.Generation, foreign)
			require.ErrorIs(t, err, store.ErrOtherTenant, policyID)
		}
		// Policies: the tenant of a policy never changes, not for one that is deleted
		// and put again either.
		for _, policyID := range []string{"a.app", "a.gone"} {
			_, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{ID: policyID, Tenant: "team-b", Spec: []byte(`{"component":"example.org/app"}`)})
			require.ErrorIs(t, err, store.ErrTenantConflict, policyID)
			stored := storetest.Value[string](t, db, `SELECT tenant FROM scan_policies WHERE id = $1`, policyID)
			assert.Equal(t, "team-a", stored, policyID)
		}
		// Usages: the same resource of another tenant is another usage, and the one
		// there is keeps its tenant when it is recorded again and when it is linked to
		// another artifact.
		again := upsertIn(t, db, "team-b", lib)
		assert.NotEqual(t, libA.ID, again.ID)
		_, _, err := db.Store.LinkArtifact(ctx, libA.ID, digest(3), "")
		require.NoError(t, err)
		_, _, err = db.Store.LinkArtifact(ctx, libA.ID, digest(2), "")
		require.NoError(t, err)
		_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{libA.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		for id, tenant := range map[int64]string{imgA.ID: "team-a", libA.ID: "team-a", imgB.ID: "team-b", again.ID: "team-b", uploaded.ID: ""} {
			stored, err := db.Store.GetResource(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, tenant, stored.Tenant, "usage %d", id)
		}
		assert.Equal(t, before, references(), "no reference was started or ended")
		assert.Zero(t, foreignReferences(t, db))
	})

	// pairs names the assessments of a list, in its order.
	pairs := func(list []store.Assessment) []string {
		out := make([]string, 0, len(list))
		for i := range list {
			out = append(out, fmt.Sprintf("%d/%d %s %s %s", list[i].ResourceID, list[i].Finding.ID, list[i].Tenant, list[i].State, list[i].EffectiveSeverity))
		}
		return out
	}
	modes := map[string]func(store.AssessmentFilter) []string{
		"open": func(f store.AssessmentFilter) []string {
			list, _, err := db.Store.ListAssessments(ctx, f, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			return pairs(list)
		},
		"with resolved": func(f store.AssessmentFilter) []string {
			f.IncludeResolved = true
			list, _, err := db.Store.ListAssessments(ctx, f, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			return pairs(list)
		},
		"as of": func(f store.AssessmentFilter) []string {
			f.IncludeResolved = true
			list, _, err := db.Store.ListAssessmentsAsOf(ctx, f, afterwards, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			return pairs(list)
		},
	}
	// referenced are the usages a policy selects at present: what the policy condition
	// of the filter lets through.
	referenced := func(policyID string) []int64 {
		rows, err := db.Pool.Query(ctx, `SELECT resource_id FROM policy_resources WHERE policy_id = $1 AND ended_at IS NULL ORDER BY 1`, policyID)
		require.NoError(t, err)
		defer rows.Close()
		ids := []int64{}
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}
	require.Equal(t, []int64{imgA.ID, libA.ID}, referenced("a.app"))
	require.Equal(t, []int64{imgA.ID}, referenced("a.old"), "the reference to the library ended")
	require.Empty(t, referenced("a.gone"), "a deleted policy references nothing")

	teamA, teamB, noTenant := "team-a", "team-b", ""
	visibilities := map[string]store.Tenants{
		"all": store.AllTenants(), "none": store.OnlyTenants(), "a": store.OnlyTenants("team-a"), "b": store.OnlyTenants("team-b"),
		"a and b": store.OnlyTenants("team-a", "team-b"), "the empty tenant": store.OnlyTenants(""), "the zero value": {},
	}
	tenants := map[string]*string{"any": nil, "a": &teamA, "b": &teamB, "empty": &noTenant}
	resources := map[string][]int64{
		"any": nil, "none": {}, "of b": {imgB.ID}, "of a": {libA.ID}, "of both and of nobody": {imgA.ID, imgB.ID, libA.ID, uploaded.ID},
	}
	compared, listed := 0, 0
	for _, policyID := range []string{"a.app", "a.old", "b.app", "a.gone", "nope"} {
		selects := referenced(policyID)
		for visibility, visible := range visibilities {
			for tenant, only := range tenants {
				for narrowing, ids := range resources {
					byPolicy := store.AssessmentFilter{Visible: visible, Tenant: only, PolicyID: policyID, ResourceIDs: ids}
					// The same question without the policy: of the usages the policy
					// selects, those that are asked for, each probed for its tenant.
					byUsage := store.AssessmentFilter{Visible: visible, Tenant: only, ResourceIDs: selects}
					if ids != nil {
						byUsage.ResourceIDs = slices.DeleteFunc(slices.Clone(selects), func(id int64) bool { return !slices.Contains(ids, id) })
					}
					for mode, list := range modes {
						got := list(byPolicy)
						require.Equal(t, list(byUsage), got, "policy %s, visible %s, tenant %s, resources %s, %s", policyID, visibility, tenant, narrowing, mode)
						compared++
						listed += len(got)
						for _, line := range got {
							// What a list by policy shows is of the tenant of the policy:
							// the policies of the test are named by their tenant.
							require.Contains(t, line, " team-"+policyID[:1]+" ", policyID)
						}
					}
				}
			}
		}
	}
	assert.Equal(t, 5*len(visibilities)*len(tenants)*len(resources)*len(modes), compared)
	assert.Positive(t, listed)

	// What the combinations must show, said outright for the ones that matter most.
	open := modes["open"]
	assert.Len(t, open(store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: "a.app"}), 2, "the open finding of the image and the one of the library")
	assert.Len(t, open(store.AssessmentFilter{Visible: store.OnlyTenants("team-a"), PolicyID: "a.app"}), 2)
	assert.Empty(t, open(store.AssessmentFilter{Visible: store.OnlyTenants("team-b"), PolicyID: "a.app"}), "the policy of another tenant shows nothing")
	assert.Empty(t, open(store.AssessmentFilter{Visible: store.AllTenants(), Tenant: &teamB, PolicyID: "a.app"}))
	assert.Empty(t, open(store.AssessmentFilter{Visible: store.OnlyTenants("team-a"), PolicyID: "a.app", ResourceIDs: []int64{imgB.ID}}),
		"the usage another tenant has of the same artifact is none the policy selects")
	assert.Len(t, open(store.AssessmentFilter{Visible: store.OnlyTenants("team-a"), PolicyID: "a.old"}), 1, "an ended reference selects nothing")
	assert.Len(t, modes["with resolved"](store.AssessmentFilter{Visible: store.OnlyTenants("team-a"), PolicyID: "a.old"}), 2,
		"resolved findings of the usage that is selected, none of the usage that was")
	assert.Zero(t, foreignReferences(t, db))
}
