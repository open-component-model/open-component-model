package odg_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Test_Integration_AuthTenancy is the tenancy case of the plan with real principals: a
// reader whose role binding names the tenants "a/.*" sees the policies, resources and
// findings of the tenant a/x and nothing of the tenant b/y, whether it presents a token
// of the provider or logged in with a browser; what it may not see it may not change
// either, and what its role does not permit it may not do at all.
func Test_Integration_AuthTenancy(t *testing.T) {
	e := authStart(t)
	world := e.world()

	// The administrator puts a policy for each of two tenants; a scheduler and a
	// dispatcher (here: the store) expand them and commit a scan with a finding.
	e.policy(apiPolicyA, apiTenantA, apiComponentA)
	e.policy(apiPolicyB, apiTenantB, apiComponentB)
	world.expand(apiPolicyA, "", apiResource(apiComponentA, "1.0.0", "img", "1.0.0", 1))
	world.expand(apiPolicyB, "", apiResource(apiComponentB, "1.0.0", "img", "1.0.0", 2))
	for artifact := 1; artifact <= 2; artifact++ {
		world.commit("trivy", artifact, store.ScanKindContent,
			world.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8)}}))
	}

	// The reader as a machine client, and as a user in a browser.
	browser := e.agent(true)
	require.Equal(t, http.StatusFound, browser.login("reader-a").Status)
	script := e.agent(false)
	callers := map[string]func(method, path, body string) authAnswer{
		"with a token of the provider": func(method, path, body string) authAnswer {
			return script.do(method, path, body, authBearer(e.token("reader-a"))...)
		},
		"with a session": func(method, path, body string) authAnswer {
			return browser.do(method, path, body, authSameOrigin()...)
		},
	}
	everything := `{"components":[{"name":"` + apiComponentA + `"},{"name":"` + apiComponentB + `"}]}`

	for name, call := range callers {
		t.Run("the reader of a/… "+name, func(t *testing.T) {
			policies := authDecoded[odgv2.ScanPolicyList](t, call(http.MethodGet, "/api/v2/scan-policies", ""))
			require.Len(t, policies.Policies, 1)
			assert.Equal(t, apiPolicyA, policies.Policies[0].ID)
			assert.Equal(t, apiTenantA, policies.Policies[0].Tenant)
			assert.Equal(t, http.StatusOK, call(http.MethodGet, "/api/v2/scan-policies/"+apiPolicyA, "").Status)
			hidden := call(http.MethodGet, "/api/v2/scan-policies/"+apiPolicyB, "")
			assert.Equal(t, http.StatusNotFound, hidden.Status, "what a principal may not see is not there for it: %s", hidden.Body)

			resources := authDecoded[odgv2.ResourceList](t, call(http.MethodGet, "/api/v2/resources", ""))
			require.Len(t, resources.Resources, 1)
			assert.Equal(t, apiComponentA, resources.Resources[0].Resource.ComponentName)
			assert.Empty(t, authDecoded[odgv2.ResourceList](t, call(http.MethodGet, "/api/v2/resources?policy_id="+apiPolicyB, "")).Resources)
			assert.Empty(t, authDecoded[odgv2.ResourceList](t, call(http.MethodGet, "/api/v2/resources?digest="+apiDigest(2), "")).Resources)

			findings := authDecoded[odgv2.FindingList](t, call(http.MethodPost, "/api/v2/findings/query", everything))
			require.Len(t, findings.Findings, 1)
			assert.Equal(t, apiComponentA, findings.Findings[0].Resource.ComponentName)
			// The findings of a policy the reader does not see are not listed: the policy
			// is not there for it, or selects nothing.
			foreign := call(http.MethodPost, "/api/v2/findings/query", `{"policy_id":"`+apiPolicyB+`"}`)
			if foreign.Status == http.StatusOK {
				assert.Empty(t, authDecoded[odgv2.FindingList](t, foreign).Findings)
			} else {
				assert.Equal(t, http.StatusNotFound, foreign.Status, "%s", foreign.Body)
			}

			// A reader changes nothing, in its own tenant or any other.
			for _, write := range [][3]string{
				{http.MethodPut, "/api/v2/scan-policies/a.x.mine", `{"tenant":"a/x","origin":{},"spec":{"repository":` + apiRepository + `,"component":"example.org/c"}}`},
				{http.MethodDelete, "/api/v2/scan-policies/" + apiPolicyA, ""},
				{http.MethodDelete, "/api/v2/scan-policies/" + apiPolicyB, ""},
				{http.MethodPost, "/api/v2/triage-policies/abc/activate", ""},
				{http.MethodPost, "/api/v2/scan-reports", `{}`},
			} {
				refused := call(write[0], write[1], write[2])
				require.Equalf(t, http.StatusForbidden, refused.Status, "%s %s: %s", write[0], write[1], refused.Body)
				assert.Equal(t, odgv2.ErrorCodePermissionDenied, authDecoded[odgv2.Error](t, refused).Error.Code)
			}

			info := authDecoded[auth.UserInfo](t, call(http.MethodGet, auth.PathUser, ""))
			require.Len(t, info.Bindings, 1)
			assert.Equal(t, store.RoleGrant{Role: "reader", Tenants: []string{"a/.*"}}, info.Bindings[0])
		})
	}

	t.Run("the others", func(t *testing.T) {
		seen := func(subject string) []string {
			listed, err := e.api(subject).ListScanPoliciesWithResponse(t.Context(), &odgv2.ListScanPoliciesParams{})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
			var ids []string
			for _, policy := range listed.JSON200.Policies {
				ids = append(ids, policy.ID)
			}
			slices.Sort(ids)
			return ids
		}
		assert.Equal(t, []string{apiPolicyA, apiPolicyB}, seen("admin"))
		assert.Equal(t, []string{apiPolicyB}, seen("writer-b"))

		// The writer of b/… writes there, and nowhere else.
		writer := e.agent(false)
		spec := `,"origin":{},"spec":{"repository":` + apiRepository + `,"component":"example.org/c"}}`
		own := writer.do(http.MethodPut, "/api/v2/scan-policies/b.y.more", `{"tenant":"b/y"`+spec, authBearer(e.token("writer-b"))...)
		require.Equal(t, http.StatusOK, own.Status, "%s", own.Body)
		other := writer.do(http.MethodPut, "/api/v2/scan-policies/a.x.more", `{"tenant":"a/x"`+spec, authBearer(e.token("writer-b"))...)
		require.Equal(t, http.StatusForbidden, other.Status, "%s", other.Body)
		activate := writer.do(http.MethodPost, "/api/v2/triage-policies/abc/activate", "", authBearer(e.token("writer-b"))...)
		require.Equal(t, http.StatusForbidden, activate.Status, "no writer decides which triage policy is in force")

		// A scanner sees the scanners and nothing of the inventory.
		scanners, err := e.api("scanner").ListScannersWithResponse(t.Context())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, scanners.StatusCode(), "%s", scanners.Body)
		inventory := writer.get("/api/v2/resources", authBearer(e.token("scanner"))...)
		require.Equal(t, http.StatusForbidden, inventory.Status)
	})
}
