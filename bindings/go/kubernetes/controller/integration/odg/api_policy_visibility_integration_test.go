package odg_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// Test_Integration_APIQueryByPolicy pins what a query for the findings of a scan policy
// shows to whom. The store decides the visibility of such a query once, by the tenant
// of the policy, and not per resource (store.AssessmentFilter); this test says, from
// outside, that nothing is seen that way that the tenant of the caller does not cover,
// whatever else the query names: a policy of another tenant answers 200 with nothing,
// like a policy that does not exist, and a policy never shows a resource of another
// tenant, however the resource is asked for.
func Test_Integration_APIQueryByPolicy(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	tenantA, tenantB, empty, unknown := apiTenantA, apiTenantB, "", "c/z"
	inA, inB := apiSharedSelector(), apiSharedSelector()
	inA.Tenant, inB.Tenant = &tenantA, &tenantB
	shared := []odgv2.ComponentVersion{{Name: apiSharedComponent, Version: "1.0.0"}}
	// A finding of the shared artifact that is resolved, so that the queries with
	// resolved findings and as of an instant have more to show than the plain one.
	second := s.critical()
	second.Results[0].Vulnerabilities = append(second.Results[0].Vulnerabilities, apiVulnerability("CVE-2024-0002", 5.0))
	s.commit("trivy", 1, store.ScanKindMatch, second)
	s.commit("trivy", 1, store.ScanKindMatch, s.critical())
	afterwards := s.db.Now(t).Add(time.Hour)

	type request = odgv2.QueryFindingsRequest
	// narrowings are what a query names beside the policy, and which of the two usages
	// of the shared resource it leaves when the policy is the one of a/x.
	narrowings := map[string]struct {
		request request
		leavesA bool
	}{
		"nothing else":                             {request{}, true},
		"its own tenant":                           {request{Tenant: &tenantA}, true},
		"the other tenant":                         {request{Tenant: &tenantB}, false},
		"the empty tenant":                         {request{Tenant: &empty}, false},
		"a tenant that is not there":               {request{Tenant: &unknown}, false},
		"the resource, of whichever tenant":        {request{Resources: []odgv2.UsageSelector{apiSharedSelector()}}, true},
		"the resource of its tenant":               {request{Resources: []odgv2.UsageSelector{inA}}, true},
		"the resource of the other tenant":         {request{Resources: []odgv2.UsageSelector{inB}}, false},
		"both resources":                           {request{Resources: []odgv2.UsageSelector{inA, inB}}, true},
		"the id of its usage":                      {request{ResourceIds: []int64{s.usageA}}, true},
		"the id of the other usage":                {request{ResourceIds: []int64{s.usageB}}, false},
		"both ids":                                 {request{ResourceIds: []int64{s.usageA, s.usageB, s.lateB}}, true},
		"the component":                            {request{Components: shared}, true},
		"the component and the other tenant":       {request{Components: shared, Tenant: &tenantB}, false},
		"the other usage and the other tenant":     {request{ResourceIds: []int64{s.usageB}, Tenant: &tenantB}, false},
		"the other resource and its own tenant":    {request{Resources: []odgv2.UsageSelector{inB}, Tenant: &tenantA}, false},
		"the component and the id of the other":    {request{Components: shared, ResourceIds: []int64{s.usageB}}, false},
		"the resource and the id of the other":     {request{Resources: []odgv2.UsageSelector{apiSharedSelector()}, ResourceIds: []int64{s.usageB}}, false},
		"the other resource and the id of its own": {request{Resources: []odgv2.UsageSelector{inB}, ResourceIds: []int64{s.usageA}}, false},
	}
	modes := map[string]struct {
		set      func(*request)
		findings int
	}{
		"open":          {func(*request) {}, 1},
		"with resolved": {func(r *request) { r.IncludeResolved = new(true) }, 2},
		"as of":         {func(r *request) { r.AsOf = &afterwards; r.IncludeResolved = new(true) }, 2},
	}
	// sees says which policies a principal may be shown.
	principals := map[string]struct{ seesA, seesB bool }{
		"": {true, true}, "reader-a": {true, false}, "writer-a": {true, false}, "writer-b": {false, true},
		"writer-both": {true, true}, "reader-nowhere": {false, false}, "scanner": {false, false},
	}
	asked := 0
	for principal, sees := range principals {
		client := s.client(principal)
		for narrowing, n := range narrowings {
			for mode, m := range modes {
				for policyID, c := range map[string]struct {
					visible bool
					usage   int64
					leaves  bool
				}{
					// The narrowings are written for the policy of a/x; for the policy of
					// b/y a usage is left exactly when the narrowing names no tenant, no
					// selector with a tenant and no id, or names those of b/y as well.
					apiPolicyA: {sees.seesA, s.usageA, n.leavesA},
					apiPolicyB: {sees.seesB, s.usageB, leavesB(n.request, s.usageB, tenantB)},
					"nope":     {true, 0, false},
				} {
					query := n.request
					query.PolicyID = policyID
					m.set(&query)
					name := "principal " + principal + ", policy " + policyID + ", " + narrowing + ", " + mode
					if principal == "scanner" {
						// A role that reads no findings is refused whatever it asks for.
						answer, err := client.QueryFindingsWithResponse(ctx, query)
						require.NoError(t, err)
						require.Equal(t, http.StatusForbidden, answer.StatusCode(), name)
						continue
					}
					// Every other answer is 200: what is not visible is not there.
					found := s.query(client, query)
					asked++
					if !c.visible || !c.leaves {
						require.Empty(t, found, name)
						continue
					}
					require.Len(t, found, m.findings, name)
					for _, finding := range found {
						require.Equal(t, c.usage, finding.ResourceID, name)
						require.Equal(t, map[string]string{apiPolicyA: tenantA, apiPolicyB: tenantB}[policyID], finding.Resource.Tenant, name)
					}
				}
			}
		}
	}
	assert.Equal(t, (len(principals)-1)*len(narrowings)*len(modes)*3, asked)
	assert.Zero(t, storetest.Value[int](t, s.db, `
		SELECT count(*) FROM policy_resources pr JOIN scan_policies p ON p.id = pr.policy_id JOIN resources r ON r.id = pr.resource_id
		WHERE r.tenant <> p.tenant`), "no policy references a usage of another tenant")

	t.Run("a reference that ended selects nothing, in any mode", func(t *testing.T) {
		// The policy of a/x stops selecting the shared resource: its findings there are
		// history of the usage, and no query by the policy shows them any more.
		s.expand(apiPolicyA, "", apiResource(apiSharedComponent, "1.0.0", "late", "1.0.0", 0))
		for mode, m := range modes {
			query := request{PolicyID: apiPolicyA}
			m.set(&query)
			assert.Empty(t, s.query(s.admin, query), mode)
			assert.Empty(t, s.query(s.client("reader-a"), query), mode)
			// The usage is still there for a query that names it, for who may see it.
			query = request{ResourceIds: []int64{s.usageA}}
			m.set(&query)
			assert.Len(t, s.query(s.client("reader-a"), query), m.findings, mode)
			assert.Empty(t, s.query(s.client("writer-b"), query), mode)
		}
	})

	t.Run("a deleted policy selects nothing", func(t *testing.T) {
		deleted, err := s.admin.DeleteScanPolicyWithResponse(ctx, apiPolicyB)
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, deleted.StatusCode(), "%s", deleted.Body)
		for mode, m := range modes {
			query := request{PolicyID: apiPolicyB}
			m.set(&query)
			assert.Empty(t, s.query(s.admin, query), mode)
			assert.Empty(t, s.query(s.client("writer-b"), query), mode)
		}
	})
}

// leavesB reports whether what a query names beside the scan policy of b/y leaves the
// usage that policy has of the shared resource.
func leavesB(r odgv2.QueryFindingsRequest, usageB int64, tenantB string) bool {
	if r.Tenant != nil && *r.Tenant != tenantB {
		return false
	}
	if r.ResourceIds != nil && !slices.Contains(r.ResourceIds, usageB) {
		return false
	}
	if r.Resources != nil && !slices.ContainsFunc(r.Resources, func(s odgv2.UsageSelector) bool { return s.Tenant == nil || *s.Tenant == tenantB }) {
		return false
	}
	return true
}
