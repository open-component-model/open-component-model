package odg_test

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// apiShared is the inventory of the tests about what tenants share: the scan policies of
// two tenants select the same resource of the same component version, which is one
// artifact, and a resource whose digest is not known.
type apiShared struct {
	*apiEnv

	// usageA and usageB are the usages of the shared resource in a/x and b/y; lateA and
	// lateB those of the resource without digest.
	usageA, usageB, lateA, lateB int64
}

const apiSharedComponent = "example.org/shared"

// apiSharedSelector names the shared resource by its coordinates.
func apiSharedSelector() odgv2.UsageSelector {
	return odgv2.UsageSelector{ComponentName: apiSharedComponent, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage"}
}

func startAPIShared(t *testing.T) *apiShared {
	t.Helper()
	s := &apiShared{apiEnv: startAPI(t)}
	s.putPolicy(apiPolicyA, apiTenantA, apiSharedComponent, odgv2.Origin{Cluster: "a", Namespace: "x", Name: "app"})
	s.putPolicy(apiPolicyB, apiTenantB, apiSharedComponent, odgv2.Origin{})
	img, late := apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 1), apiResource(apiSharedComponent, "1.0.0", "late", "1.0.0", 0)
	a := s.expand(apiPolicyA, "", img, late)
	b := s.expand(apiPolicyB, "", img, late)
	s.usageA, s.lateA, s.usageB, s.lateB = a[0], a[1], b[0], b[1]
	s.commit("trivy", 1, store.ScanKindContent, s.critical())

	s.as("reader-a", "reader:a/x")
	s.as("writer-a", "writer:a/x")
	s.as("writer-b", "writer:b/y")
	s.as("writer-both", "writer:a/x|b/y")
	s.as("reader-nowhere", "reader:nowhere/.*")
	s.as("scanner-a", "scanner:a/.*")
	s.as("scanner", "scanner:.*")
	return s
}

// effective returns the effective severity of the finding of the shared resource by the
// tenant of the usage it is assessed in.
func (s *apiShared) effective() map[string]string {
	s.t.Helper()
	result := map[string]string{}
	for _, finding := range s.query(s.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}}) {
		result[finding.Resource.Tenant] = finding.EffectiveSeverity
	}
	return result
}

// Test_Integration_APISharedUsages pins what tenants that select the same resource
// share and what they do not: the artifact, its scans, its findings and its tasks are
// one; the usage, the assessment of a finding in it and the rescorings that decide it
// are each tenant's own. A write to what is shared needs every tenant that shares it.
func Test_Integration_APISharedUsages(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	tenantA, tenantB, empty := apiTenantA, apiTenantB, ""
	inA, inB := apiSharedSelector(), apiSharedSelector()
	inA.Tenant, inB.Tenant = &tenantA, &tenantB

	t.Run("each tenant has a usage of its own, of one artifact", func(t *testing.T) {
		require.NotEqual(t, s.usageA, s.usageB)
		listed, err := s.admin.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{Name: new("img")})
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Resources, 2)
		tenants := map[string]int64{}
		for _, resource := range listed.JSON200.Resources {
			tenants[resource.Resource.Tenant] = resource.ID
			assert.Equal(t, apiDigest(1), resource.Resource.Digest)
		}
		assert.Equal(t, map[string]int64{apiTenantA: s.usageA, apiTenantB: s.usageB}, tenants)
		assert.EqualValues(t, 1, s.count("artifacts"))
		assert.EqualValues(t, 1, s.count("findings"), "a finding is a fact about the artifact")
		assert.EqualValues(t, 2, s.count("assessments"), "its assessment is each usage's own")

		// The tenant filters of the lists and of the query.
		for name, c := range map[string]struct {
			client *odgv2.ClientWithResponses
			tenant *string
			want   []int64
		}{
			"every tenant":               {s.admin, nil, []int64{s.usageA, s.usageB}},
			"one tenant":                 {s.admin, &tenantB, []int64{s.usageB}},
			"the empty tenant":           {s.admin, &empty, nil},
			"a principal of one tenant":  {s.client("reader-a"), nil, []int64{s.usageA}},
			"its own tenant":             {s.client("reader-a"), &tenantA, []int64{s.usageA}},
			"a tenant it does not see":   {s.client("reader-a"), &tenantB, nil},
			"a tenant that is not there": {s.admin, new("c/z"), nil},
		} {
			var found []int64
			for _, finding := range s.query(c.client, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}, Tenant: c.tenant}) {
				found = append(found, finding.ResourceID)
				assert.Equal(t, apiDigest(1), finding.Resource.Digest, name)
			}
			assert.ElementsMatch(t, c.want, found, "findings: %s", name)

			resources, err := c.client.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{Name: new("img"), Tenant: c.tenant})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resources.StatusCode(), "%s: %s", name, resources.Body)
			var listed []int64
			for _, resource := range resources.JSON200.Resources {
				listed = append(listed, resource.ID)
			}
			assert.ElementsMatch(t, c.want, listed, "resources: %s", name)

			if c.tenant == nil {
				continue
			}
			reports, err := c.client.ListResourceReportsWithResponse(ctx, &odgv2.ListResourceReportsParams{Tenant: c.tenant})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, reports.StatusCode(), "%s: %s", name, reports.Body)
			var reported []int64
			for _, report := range reports.JSON200.Reports {
				if report.Resource.Resource.Name == "img" {
					reported = append(reported, report.ResourceID)
				}
				assert.Equal(t, *c.tenant, report.Tenant, name)
				assert.Equal(t, *c.tenant, report.Resource.Resource.Tenant, name)
			}
			assert.ElementsMatch(t, c.want, reported, "reports: %s", name)
		}
		// A selector that names its tenant, and a tenant for the whole query, both narrow.
		assert.Empty(t, s.query(s.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{inA}, Tenant: &tenantB}))
		own := s.query(s.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{inA, inB}, Tenant: &tenantB})
		require.Len(t, own, 1)
		assert.Equal(t, s.usageB, own[0].ResourceID)
		alone := s.do("", http.MethodPost, "/api/v2/findings/query", `{"tenant":"a/x"}`)
		assert.Equal(t, http.StatusBadRequest, alone.Status, "a tenant alone selects nothing: %s", alone.Body)
		unbounded := s.do("", http.MethodGet, "/api/v2/resource-reports", "")
		assert.Equal(t, http.StatusBadRequest, unbounded.Status, "%s", unbounded.Body)
	})

	t.Run("a request for one resource says which tenant it means", func(t *testing.T) {
		ambiguous, err := s.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}})
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, ambiguous.StatusCode(), "%s", ambiguous.Body)
		require.NotNil(t, ambiguous.JSON400)
		assert.Contains(t, ambiguous.JSON400.Error.Message, `exists in the tenants "a/x", "b/y"`)

		for name, request := range map[string]odgv2.ProposeRescoringsRequest{
			"the tenant in the selector": {Resources: []odgv2.UsageSelector{inB}},
			"the id of the resource":     {ResourceIds: []int64{s.usageB}},
		} {
			proposed, err := s.admin.ProposeRescoringsWithResponse(ctx, request)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, proposed.StatusCode(), "%s: %s", name, proposed.Body)
			require.Len(t, proposed.JSON200.Proposals, 1, name)
			assert.Equal(t, s.usageB, proposed.JSON200.Proposals[0].ResourceID, name)
			assert.Equal(t, apiTenantB, proposed.JSON200.Proposals[0].Resource.Tenant, name)
		}
		// Who sees one tenant has nothing to say: there is one resource for it.
		single, err := s.client("reader-a").ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, single.StatusCode(), "%s", single.Body)
		require.Len(t, single.JSON200.Proposals, 1)
		assert.Equal(t, s.usageA, single.JSON200.Proposals[0].ResourceID)
		// A tenant or an id it does not see has no proposals.
		foreign, err := s.client("reader-a").ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{
			Resources: []odgv2.UsageSelector{inB}, ResourceIds: []int64{s.usageB},
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, foreign.StatusCode(), "%s", foreign.Body)
		assert.Empty(t, foreign.JSON200.Proposals)
	})

	var task int64
	t.Run("a scan of an artifact several tenants use is asked for once", func(t *testing.T) {
		// The usages of both tenants are one artifact: nothing is ambiguous about what
		// is to be scanned.
		triggered, err := s.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, triggered.StatusCode(), "%s", triggered.Body)
		require.Len(t, triggered.JSON201.Tasks, 1)
		task = triggered.JSON201.Tasks[0].ID
		assert.Equal(t, apiDigest(1), triggered.JSON201.Tasks[0].Digest)

		// Asking needs no more than one's own usage, and finds the same task.
		again, err := s.client("writer-a").TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: []int64{s.usageA}, Priority: odgv2.PriorityLow})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, again.StatusCode(), "%s", again.Body)
		require.Len(t, again.JSON201.Tasks, 1)
		assert.Equal(t, task, again.JSON201.Tasks[0].ID)
		refused, err := s.client("writer-a").TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: []int64{s.usageB}})
		require.NoError(t, err)
		assert.Equal(t, http.StatusConflict, refused.StatusCode(), "the usage of another tenant is not there: %s", refused.Body)
		readOnly, err := s.client("reader-a").TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: []int64{s.usageA}})
		require.NoError(t, err)
		assert.Equal(t, http.StatusForbidden, readOnly.StatusCode(), "%s", readOnly.Body)

		// The task shows each tenant a resource of its own.
		for principal, want := range map[string]int64{"reader-a": s.usageA, "writer-b": s.usageB} {
			read, err := s.client(principal).GetScanTaskWithResponse(ctx, task)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, read.StatusCode(), "%s: %s", principal, read.Body)
			require.NotNil(t, read.JSON200.Task.ResourceID, principal)
			require.NotNil(t, read.JSON200.Task.Resource, principal)
			assert.Equal(t, want, *read.JSON200.Task.ResourceID, principal)
			assert.Equal(t, "img", read.JSON200.Task.Resource.Name, principal)

			listed, err := s.client(principal).ListScanTasksWithResponse(ctx, &odgv2.ListScanTasksParams{Digest: new(apiDigest(1))})
			require.NoError(t, err)
			require.Len(t, listed.JSON200.Tasks, 1, principal)
			require.NotNil(t, listed.JSON200.Tasks[0].ResourceID, principal)
			assert.Equal(t, want, *listed.JSON200.Tasks[0].ResourceID, principal)
		}

		// Two resources without digest are not known to be one artifact: which is to be
		// resolved has to be said.
		late := apiSharedSelector()
		late.Name = "late"
		unclear, err := s.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{Resources: []odgv2.UsageSelector{late}})
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, unclear.StatusCode(), "%s", unclear.Body)
		assert.Contains(t, unclear.JSON400.Error.Message, `exists in the tenants "a/x", "b/y"`)
		late.Tenant = &tenantA
		resolved, err := s.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{Resources: []odgv2.UsageSelector{late}})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resolved.StatusCode(), "%s", resolved.Body)
		require.Len(t, resolved.JSON201.Tasks, 1)
		assert.Equal(t, odgv2.TaskKindResolve, resolved.JSON201.Tasks[0].Kind)
		require.NotNil(t, resolved.JSON201.Tasks[0].ResourceID)
		assert.Equal(t, s.lateA, *resolved.JSON201.Tasks[0].ResourceID)
	})

	t.Run("a task is changed with the consent of every tenant that waits for it", func(t *testing.T) {
		path := "/api/v2/scan-tasks/" + strconv.FormatInt(task, 10)
		s.db.Exec(t, `UPDATE scan_tasks SET state = 'failed', attempts = 5 WHERE id = $1`, task)
		for name, call := range map[string]apiCall{
			"changing its priority": {method: http.MethodPatch, path: path, body: `{"priority":"low"}`},
			"retrying it":           {method: http.MethodPost, path: path + "/retry"},
			"deleting it":           {method: http.MethodDelete, path: path},
		} {
			for _, principal := range []string{"writer-a", "writer-b"} {
				answer := s.do(principal, call.method, call.path, call.body)
				require.Equal(t, http.StatusForbidden, answer.Status, "%s as %s: %s", name, principal, answer.Body)
				assert.Equal(t, odgv2.ErrorCodePermissionDenied, answer.code(t), name)
				assert.NotContains(t, string(answer.Body), "b/y", "who else uses the artifact stays unsaid")
			}
		}
		assert.EqualValues(t, 1, storetest.Value[int64](t, s.db, `SELECT count(*) FROM scan_tasks WHERE id = $1 AND state = 'failed'`, task))

		changed := s.do("writer-both", http.MethodPatch, path, `{"priority":"high"}`)
		require.Equal(t, http.StatusOK, changed.Status, "%s", changed.Body)
		assert.Equal(t, odgv2.PriorityHigh, apiDecoded[odgv2.ScanTaskResult](t, changed.Body).Task.Priority)
		retried := s.do("writer-both", http.MethodPost, path+"/retry", "")
		require.Equal(t, http.StatusOK, retried.Status, "%s", retried.Body)
		assert.Equal(t, odgv2.TaskStatePending, apiDecoded[odgv2.ScanTaskResult](t, retried.Body).Task.State)
		require.Equal(t, http.StatusNoContent, s.do("writer-both", http.MethodDelete, path, "").Status)

		// A task that resolves a resource belongs to the tenant of that resource alone.
		resolving, err := s.admin.ListScanTasksWithResponse(ctx, &odgv2.ListScanTasksParams{Kind: new(odgv2.TaskKindResolve)})
		require.NoError(t, err)
		require.Len(t, resolving.JSON200.Tasks, 1)
		resolve := "/api/v2/scan-tasks/" + strconv.FormatInt(resolving.JSON200.Tasks[0].ID, 10)
		assert.Equal(t, http.StatusNotFound, s.do("writer-b", http.MethodDelete, resolve, "").Status)
		assert.Equal(t, http.StatusNoContent, s.do("writer-a", http.MethodDelete, resolve, "").Status)
	})

	t.Run("a rescoring decides the findings of its tenant, one of the empty tenant those of all", func(t *testing.T) {
		assert.Equal(t, map[string]string{apiTenantA: "CRITICAL", apiTenantB: "CRITICAL"}, s.effective())
		everybody := s.rescore(s.admin, "", odgv2.RescoringScopeGlobal, odgv2.RescoringResource{}, "HIGH")
		assert.Equal(t, map[string]string{apiTenantA: "HIGH", apiTenantB: "HIGH"}, s.effective())
		own := s.rescore(s.client("writer-a"), apiTenantA, odgv2.RescoringScopeComponent, odgv2.RescoringResource{ComponentName: apiSharedComponent}, "LOW")
		assert.Equal(t, map[string]string{apiTenantA: "LOW", apiTenantB: "HIGH"}, s.effective(), "the decision of a/x changes the view of a/x alone")

		// Proposals show the rescorings that apply to the resource: its tenant's and the
		// empty tenant's, never another tenant's.
		for id, want := range map[int64][]string{s.usageA: {own.ID, everybody.ID}, s.usageB: {everybody.ID}} {
			proposed, err := s.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{ResourceIds: []int64{id}})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, proposed.StatusCode(), "%s", proposed.Body)
			require.Len(t, proposed.JSON200.Proposals, 1)
			var applicable []string
			for _, rescoring := range proposed.JSON200.Proposals[0].ApplicableRescorings {
				applicable = append(applicable, rescoring.ID)
			}
			assert.Equal(t, want, applicable, "resource %d", id)
		}

		// A rescoring is written by who may write its tenant.
		for name, c := range map[string]struct {
			principal, tenant string
		}{
			"another tenant":   {"writer-a", apiTenantB},
			"the empty tenant": {"writer-a", ""},
			"both, for all":    {"writer-both", ""},
		} {
			answer := s.do(c.principal, http.MethodPost, "/api/v2/rescorings", `{"rescorings":[{"tenant":"`+c.tenant+
				`","finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"`+apiCVE+`"},"scope":"global","severity":"NONE","comment":"c"}]}`)
			require.Equal(t, http.StatusForbidden, answer.Status, "%s: %s", name, answer.Body)
		}
		assert.Equal(t, http.StatusForbidden, s.do("writer-a", http.MethodDelete, "/api/v2/rescorings/"+everybody.ID, "").Status,
			"a rescoring of the empty tenant is read by everybody and revoked by who may write for everybody")
		assert.Equal(t, http.StatusNotFound, s.do("writer-b", http.MethodDelete, "/api/v2/rescorings/"+own.ID, "").Status)

		// What decides the findings of every tenant is read by every reader, also by one
		// whose tenants do not exist; the rescoring of a tenant only by who sees it.
		from := url.QueryEscape(s.db.Now(t).Add(-time.Hour).Format(time.RFC3339))
		for principal, want := range map[string][]string{
			"reader-nowhere": {everybody.ID}, "reader-a": {own.ID, everybody.ID}, "writer-b": {everybody.ID}, "": {own.ID, everybody.ID},
		} {
			listed, err := s.client(principal).ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, listed.StatusCode(), "%s: %s", principal, listed.Body)
			var ids []string
			for _, rescoring := range listed.JSON200.Rescorings {
				ids = append(ids, rescoring.ID)
			}
			assert.Equal(t, want, ids, "rescorings of %q", principal)

			history := s.do(principal, http.MethodGet, "/api/v2/events?kind=rescoring.created&from="+from, "")
			require.Equal(t, http.StatusOK, history.Status, "%s: %s", principal, history.Body)
			var about []string
			for _, event := range apiDecoded[odgv2.EventList](t, history.Body).Events {
				about = append(about, event.RescoringID)
			}
			assert.Equal(t, want, about, "events of %q", principal)
		}

		s.revoke(own.ID)
		assert.Equal(t, map[string]string{apiTenantA: "HIGH", apiTenantB: "HIGH"}, s.effective())
		s.revoke(everybody.ID)
		assert.Equal(t, map[string]string{apiTenantA: "CRITICAL", apiTenantB: "CRITICAL"}, s.effective())
	})

	t.Run("a report is pushed by who speaks for every tenant", func(t *testing.T) {
		pushed := func(scanner, data string) string {
			finished := s.db.Now(t).Add(time.Minute)
			return `{"scanner":"` + scanner + `","digest":"` + apiDigest(1) + `","partial":true,"report":{"target":"sbom","started_at":"` +
				finished.Add(-time.Second).Format(time.RFC3339) + `","finished_at":"` + finished.Format(time.RFC3339) +
				`","results":[{"findings":[{"type":"finding/vulnerability","data":` + data + `}]}]}}`
		}
		const zlib = `{"package_name":"zlib","package_version":"1.3","cve":"CVE-2024-0009","cvss_score":5.0}`
		scans := s.count("scans")
		for _, principal := range []string{"scanner-a", "writer-both", "writer-a"} {
			answer := s.do(principal, http.MethodPost, "/api/v2/scan-reports", pushed("trivy", zlib))
			require.Equal(t, http.StatusForbidden, answer.Status, "%s: %s", principal, answer.Body)
			assert.Equal(t, odgv2.ErrorCodePermissionDenied, answer.code(t), principal)
		}
		for name, body := range map[string]string{
			"a scanner nobody configured": pushed("nobody", zlib),
			"a finding without its id":    pushed("trivy", `{"package_name":"zlib","package_version":"1.3","cvss_score":5.0}`),
		} {
			answer := s.do("scanner", http.MethodPost, "/api/v2/scan-reports", body)
			require.Equal(t, http.StatusBadRequest, answer.Status, "%s: %s", name, answer.Body)
			assert.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.code(t), name)
		}
		assert.Equal(t, scans, s.count("scans"), "nothing of a report that is refused is committed")

		accepted := s.do("scanner", http.MethodPost, "/api/v2/scan-reports", pushed("trivy", zlib))
		require.Equal(t, http.StatusAccepted, accepted.Status, "%s", accepted.Body)
		assert.Equal(t, scans+1, s.count("scans"))
		// Every tenant that uses the artifact has the finding, and the history names who
		// pushed it.
		for _, tenant := range []*string{&tenantA, &tenantB} {
			assert.Len(t, s.query(s.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{apiSharedSelector()}, Tenant: tenant}), 2, *tenant)
		}
		opened := apiDecoded[odgv2.EventList](t, s.do("", http.MethodGet, "/api/v2/events?kind=finding.opened", "").Body).Events
		require.Len(t, opened, 2)
		opened = apiLatestFirst(opened, func(event odgv2.Event) int64 { return event.ID })
		assert.Equal(t, "scanner", opened[0].Actor, "the newest finding was opened by the principal that pushed it")
		assert.NotEqual(t, "scanner", opened[1].Actor)
	})
}

// Test_Integration_APIPolicyIdentity pins how the id, the tenant and the origin of a
// scan policy are tied, so that nobody takes an id another tenant will need or mirrors
// a custom resource of a namespace that is not its own.
func Test_Integration_APIPolicyIdentity(t *testing.T) {
	env := startAPI(t)
	env.as("writer-ci", "writer:ci/x")
	spec := `{"repository":` + apiRepository + `,"component":"example.org/c"}`
	origin := func(cluster, namespace, name string) string {
		return `,"origin":{"cluster":"` + cluster + `","namespace":"` + namespace + `","name":"` + name + `"}`
	}

	for _, c := range []struct {
		name               string
		principal          string
		id, tenant, origin string
		status             int
	}{
		// The three forms.
		{"the empty tenant: one label", "", "plain", "", "", http.StatusOK},
		{"a tenant of one label", "", "ci.build", "ci", "", http.StatusOK},
		{"a tenant of two labels", "writer-ci", "ci.x.build", "ci/x", "", http.StatusOK},
		{"a mirror of a custom resource", "writer-ci", "ci.x.app.v2", "ci/x", origin("ci", "x", "app.v2"), http.StatusOK},
		// Squatting: an id that belongs to another tenant.
		{"the empty tenant takes the id of a mirror", "", "prod.team-a.app", "", "", http.StatusBadRequest},
		{"the empty tenant takes the id of a tenant", "", "ci.other", "", "", http.StatusBadRequest},
		{"a tenant takes the id of a nested tenant", "", "ci.x.other", "ci", "", http.StatusBadRequest},
		{"a tenant takes the id of a mirror elsewhere", "writer-ci", "prod.team-a.app", "ci/x", "", http.StatusBadRequest},
		{"a tenant takes an id of the empty tenant", "writer-ci", "other", "ci/x", "", http.StatusBadRequest},
		{"a tenant takes a dotted name without origin", "writer-ci", "ci.x.app.v3", "ci/x", "", http.StatusBadRequest},
		// Spoofing: an origin that is not the tenant's own.
		{"a mirror of another namespace", "writer-ci", "prod.team-a.app", "ci/x", origin("prod", "team-a", "app"), http.StatusBadRequest},
		{"a mirror in the tenant of another", "writer-ci", "prod.team-a.app", "prod/team-a", origin("prod", "team-a", "app"), http.StatusForbidden},
		{"a mirror under another id", "writer-ci", "ci.x.other", "ci/x", origin("ci", "x", "app"), http.StatusBadRequest},
		{"a mirror without tenant", "", "ci.x.app", "", origin("ci", "x", "app"), http.StatusBadRequest},
		// The form of the members.
		{"an origin without name", "", "ci.x.app", "ci/x", `,"origin":{"cluster":"ci","namespace":"x"}`, http.StatusBadRequest},
		{"a cluster uid without origin", "", "ci.x.app", "ci/x", `,"origin":{"cluster_uid":"uid-1"}`, http.StatusBadRequest},
		{"a tenant of three labels", "", "a.b.c.app", "a/b/c", "", http.StatusBadRequest},
		{"a tenant with a dot", "", "a.b.app", "a.b", "", http.StatusBadRequest},
		{"a tenant in upper case", "", "prod.app", "Prod", "", http.StatusBadRequest},
		{"an id with an underscore", "", "my_app", "", "", http.StatusBadRequest},
	} {
		answer := env.do(c.principal, http.MethodPut, "/api/v2/scan-policies/"+c.id, `{"tenant":"`+c.tenant+`"`+c.origin+`,"spec":`+spec+`}`)
		require.Equal(t, c.status, answer.Status, "%s: %s", c.name, answer.Body)
		if code, failed := apiErrorCodes[answer.Status]; failed {
			assert.Equal(t, code, answer.code(t), c.name)
			continue
		}
		stored := apiDecoded[odgv2.ScanPolicy](t, answer.Body)
		assert.Equal(t, c.tenant, stored.Tenant, c.name)
		assert.Equal(t, c.id, stored.ID, c.name)
	}
	// Nothing was taken: the controller of the cluster puts its policy.
	env.putPolicy("prod.team-a.app", "prod/team-a", "example.org/c", odgv2.Origin{Cluster: "prod", Namespace: "team-a", Name: "app"})

	t.Run("a policy is the mirror of one cluster", func(t *testing.T) {
		put := func(uid string, status int) odgv2.ScanPolicy {
			t.Helper()
			member := ""
			if uid != "" {
				member = `,"cluster_uid":"` + uid + `"`
			}
			answer := env.do("", http.MethodPut, "/api/v2/scan-policies/prod.team-a.app",
				`{"tenant":"prod/team-a","origin":{"cluster":"prod","namespace":"team-a","name":"app"`+member+`},"spec":`+spec+`}`)
			require.Equal(t, status, answer.Status, "%s", answer.Body)
			if status != http.StatusOK {
				assert.Equal(t, odgv2.ErrorCodeConflict, answer.code(t))
				return odgv2.ScanPolicy{}
			}
			return apiDecoded[odgv2.ScanPolicy](t, answer.Body)
		}
		first := put("uid-1", http.StatusOK)
		assert.Equal(t, "uid-1", first.Origin.ClusterUID)
		assert.EqualValues(t, 2, first.Generation, "a policy that had no uid takes the first that is named")

		kept := put("", http.StatusOK)
		assert.Equal(t, "uid-1", kept.Origin.ClusterUID, "a put that names none keeps the stored one")
		assert.EqualValues(t, 2, kept.Generation, "and changes nothing")
		same := put("uid-1", http.StatusOK)
		assert.EqualValues(t, 2, same.Generation)

		put("uid-2", http.StatusConflict)
		read := apiDecoded[odgv2.ScanPolicy](t, env.do("", http.MethodGet, "/api/v2/scan-policies/prod.team-a.app", "").Body)
		assert.Equal(t, "uid-1", read.Origin.ClusterUID, "another cluster with the same cluster id does not take the policy over")
		assert.EqualValues(t, 2, read.Generation)
	})

	// Two clusters configured with the same cluster id put the same policy for the
	// first time at the same moment: one of them creates it, the others are refused,
	// and the policy is the winner's from then on.
	t.Run("of two clusters that put a policy first at once, one gets it", func(t *testing.T) {
		const clusters = 4
		client := env.as("clusters", "writer:prod/.*")
		for round := range 10 {
			name := fmt.Sprintf("raced-%d", round)
			id := "prod.team-a." + name
			type outcome struct {
				uid    string
				status int
				code   odgv2.ErrorCode
				err    error
			}
			outcomes := make(chan outcome, clusters)
			start := make(chan struct{})
			for cluster := range clusters {
				uid := fmt.Sprintf("uid-%d", cluster)
				go func() {
					<-start
					var request odgv2.PutScanPolicyRequest
					request.Tenant = "prod/team-a"
					request.Origin = odgv2.Origin{Cluster: "prod", Namespace: "team-a", Name: name, ClusterUID: uid}
					request.Spec = odgv2.ScanPolicySpec{Repository: jsontext.Value(apiRepository), Component: "example.org/c"}
					answer, err := client.PutScanPolicyWithResponse(t.Context(), id, request)
					got := outcome{uid: uid, err: err}
					if err == nil {
						got.status = answer.StatusCode()
						if answer.JSON409 != nil {
							got.code = answer.JSON409.Error.Code
						}
					}
					outcomes <- got
				}()
			}
			close(start)
			winner := ""
			for range clusters {
				got := <-outcomes
				require.NoError(t, got.err)
				if got.status == http.StatusConflict {
					assert.Equal(t, odgv2.ErrorCodeConflict, got.code)
					continue
				}
				require.Equal(t, http.StatusOK, got.status, "round %d", round)
				require.Empty(t, winner, "round %d: two clusters were given the policy", round)
				winner = got.uid
			}
			require.NotEmpty(t, winner, "round %d", round)
			read := apiDecoded[odgv2.ScanPolicy](t, env.do("", http.MethodGet, "/api/v2/scan-policies/"+id, "").Body)
			assert.Equal(t, winner, read.Origin.ClusterUID)
			assert.EqualValues(t, 1, read.Generation)
			assert.Equal(t, 1, storetest.Value[int](t, env.db, `SELECT count(*) FROM events WHERE kind = 'scan_policy.put' AND policy_id = $1`, id),
				"round %d: one put is recorded", round)
		}
	})
}

// Test_Integration_APIRepositories pins what a scan policy is checked for when it is
// put, beyond its form: the repository must be of a type the service reads, under any
// name of that type, and at a location the tenant of the policy may read.
func Test_Integration_APIRepositories(t *testing.T) {
	env := startAPI(t, apiWithEntries(entry{
		"type": "odg.config.ocm.software/v1alpha1",
		"tenants": []entry{
			{"pattern": "prod/team-a", "repositories": []string{"ghcr.io/acme", "registry.example.org:5000"}},
			{"pattern": "sandbox/.*", "repositories": []string{}},
			{"pattern": "prod/platform", "repositories": []string{"*"}},
		},
	}))
	put := func(id, tenant, specification string) apiAnswer {
		t.Helper()
		return env.do("", http.MethodPut, "/api/v2/scan-policies/"+id, `{"tenant":"`+tenant+`","spec":`+specification+`}`)
	}
	in := func(repository string) string {
		return `{"repository":` + repository + `,"component":"example.org/c"}`
	}
	const (
		allowed = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`
		beside  = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme-evil/ocm"}`
		ported  = `{"type":"OCIRepository/v1","baseUrl":"http://registry.example.org:5000"}`
		archive = `{"type":"CommonTransportFormat/v1","filePath":"/data/archive.ctf"}`
	)

	t.Run("the registry allow-list of the tenant", func(t *testing.T) {
		for _, c := range []struct {
			name, id, tenant, repository string
			status                       int
			message                      string
		}{
			{"a location of the list", "prod.team-a.one", "prod/team-a", allowed, http.StatusOK, ""},
			{"a location of the list, with its port", "prod.team-a.two", "prod/team-a", ported, http.StatusOK, ""},
			{"a location beside the list", "prod.team-a.three", "prod/team-a", beside, http.StatusUnprocessableEntity, "ghcr.io/acme-evil/ocm"},
			{"an archive", "prod.team-a.four", "prod/team-a", archive, http.StatusUnprocessableEntity, "an archive repository cannot be used"},
			{"a tenant that may read nothing", "sandbox.x.one", "sandbox/x", allowed, http.StatusUnprocessableEntity, "ghcr.io/acme/ocm"},
			{"a tenant that may read everything", "prod.platform.one", "prod/platform", beside, http.StatusOK, ""},
			{"its archive", "prod.platform.two", "prod/platform", archive, http.StatusOK, ""},
			{"a tenant no entry restricts", "prod.team-b.one", "prod/team-b", beside, http.StatusOK, ""},
			{"its archive", "prod.team-b.two", "prod/team-b", archive, http.StatusOK, ""},
			{"the empty tenant", "free", "", beside, http.StatusOK, ""},
		} {
			answer := put(c.id, c.tenant, in(c.repository))
			require.Equal(t, c.status, answer.Status, "%s: %s", c.name, answer.Body)
			if c.status == http.StatusOK {
				continue
			}
			// Not a 403: who asks plays no part in it, and asking again is no use.
			assert.Equal(t, odgv2.ErrorCodeRepositoryNotAllowed, answer.code(t), c.name)
			assert.Contains(t, string(answer.Body), c.message, c.name)
			assert.Equal(t, http.StatusNotFound, env.do("", http.MethodGet, "/api/v2/scan-policies/"+c.id, "").Status, c.name)
		}
		// Replacing the repository of a policy is checked as putting it is.
		moved := put("prod.team-a.one", "prod/team-a", in(beside))
		require.Equal(t, http.StatusUnprocessableEntity, moved.Status, "%s", moved.Body)
		kept := apiDecoded[odgv2.ScanPolicy](t, env.do("", http.MethodGet, "/api/v2/scan-policies/prod.team-a.one", "").Body)
		assert.JSONEq(t, allowed, string(kept.Spec.Repository))

		// 403 stays the answer to who may not write for the tenant, and it comes first:
		// a principal without a role for the tenant does not learn what the tenant may read.
		env.as("writer-b", "writer:prod/team-b")
		foreign := env.do("writer-b", http.MethodPut, "/api/v2/scan-policies/prod.team-a.six", `{"tenant":"prod/team-a","spec":`+in(beside)+`}`)
		require.Equal(t, http.StatusForbidden, foreign.Status, "%s", foreign.Body)
		assert.Equal(t, odgv2.ErrorCodePermissionDenied, foreign.code(t))
		assert.NotContains(t, string(foreign.Body), "allow-list")
		env.as("writer-a", "writer:prod/team-a")
		own := env.do("writer-a", http.MethodPut, "/api/v2/scan-policies/prod.team-a.six", `{"tenant":"prod/team-a","spec":`+in(beside)+`}`)
		require.Equal(t, http.StatusUnprocessableEntity, own.Status, "%s", own.Body)
		assert.Equal(t, odgv2.ErrorCodeRepositoryNotAllowed, own.code(t))
	})

	t.Run("every name of a repository type is one repository", func(t *testing.T) {
		stored := apiDecoded[odgv2.ScanPolicy](t, put("names", "", in(apiRepository)).Body)
		for _, name := range []string{"OCIRepository", "OCI/v1", "oci", "OCIRegistry/v1", "OCIRegistry", "ociRegistry/v1", "ociRegistry"} {
			answer := put("names", "", in(strings.Replace(apiRepository, "OCIRepository/v1", name, 1)))
			require.Equal(t, http.StatusOK, answer.Status, "%s: %s", name, answer.Body)
			again := apiDecoded[odgv2.ScanPolicy](t, answer.Body)
			assert.JSONEq(t, apiRepository, string(again.Spec.Repository), "%s is stored with the canonical name", name)
			assert.Equal(t, stored.Generation, again.Generation, "%s: the same policy, put again", name)
		}
		short := apiDecoded[odgv2.ScanPolicy](t, put("archived", "", in(`{"type":"ctf","filePath":"/data/archive.ctf"}`)).Body)
		assert.JSONEq(t, archive, string(short.Spec.Repository))
		// The allow-list reads the legacy names as well.
		legacy := put("prod.team-a.five", "prod/team-a", in(strings.Replace(beside, "OCIRepository/v1", "OCIRegistry", 1)))
		assert.Equal(t, http.StatusUnprocessableEntity, legacy.Status, "%s", legacy.Body)
	})

	t.Run("what can be wrong without asking the repository is refused at once", func(t *testing.T) {
		with := func(member string) string {
			return `{"repository":` + apiRepository + `,"component":"example.org/c",` + member + `}`
		}
		for name, c := range map[string]struct{ specification, message string }{
			"a repository of an unknown type":   {in(`{"type":"S3/v1","bucket":"b"}`), "spec.repository"},
			"a repository without type":         {in(`{"baseUrl":"ghcr.io"}`), "spec.repository"},
			"a registry without address":        {in(`{"type":"OCIRepository/v1"}`), "baseUrl"},
			"a version constraint that is none": {with(`"versions":{"constraint":">=1.0.0 <"}`), "spec.versions.constraint"},
			"a scanner that is not configured":  {with(`"scanners":["trivy","nobody"]`), `spec.scanners: scanner \"nobody\" is not configured`},
			"an identity without attribute":     {with(`"resources":{"identities":[{}]}`), "spec.resources.identities[0]"},
			"an interval without unit":          {with(`"interval":"0"`), "spec.interval"},
			"an interval with a sign":           {with(`"interval":"+1h"`), "spec.interval"},
			"a rescan interval cut short":       {with(`"rescan_interval":".5h"`), "spec.rescan_interval"},
			"a rescan interval in days":         {with(`"rescan_interval":"1d"`), "spec.rescan_interval"},
			"a mode that is none":               {with(`"mode":"source"`), "mode"},
			"latest below one":                  {with(`"versions":{"latest":0}`), "versions.latest"},
			"no component":                      {`{"repository":` + apiRepository + `,"component":""}`, "component"},
		} {
			answer := put("checked", "", c.specification)
			require.Equal(t, http.StatusBadRequest, answer.Status, "%s: %s", name, answer.Body)
			assert.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.code(t), name)
			assert.Contains(t, string(answer.Body), c.message, name)
		}
		fine := put("checked", "", with(`"versions":{"constraint":">=1.0.0 <2.0.0"},"scanners":["trivy"],"resources":{"identities":[{"name":"img"}]},"interval":"1h30m","rescan_interval":"0s"`))
		require.Equal(t, http.StatusOK, fine.Status, "%s", fine.Body)
	})
}

// Test_Integration_APILimits pins every limit of the contract on what a request names
// or selects: beyond it the answer is 400, at it the request is served.
func Test_Integration_APILimits(t *testing.T) {
	env := startAPI(t)
	env.as("reader-a", "reader:a/x")
	// A component with more resources than a query may select, of which one name has
	// more than an event list may be asked the history of.
	const many = 10001
	env.db.Exec(t, `
		INSERT INTO resources (tenant, component_name, component_version, name, type, version, lineage_key, origin)
		SELECT 'a/x', 'example.org/many', '1.0.0', CASE WHEN g <= 1001 THEN 'crowd' ELSE 'r' || g END, 'ociImage', g::text, 'many|' || g, 'policy'
		FROM generate_series(1, $1::int) g`, many)

	list := func(n int, item func(i int) string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = item(i)
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	selectors := func(n int) string {
		return list(n, func(i int) string { return fmt.Sprintf(`{"name":"none-%d","type":"ociImage"}`, i) })
	}
	components := func(n int) string {
		return list(n, func(i int) string { return fmt.Sprintf(`{"name":"example.org/none-%d"}`, i) })
	}
	ids := func(n int) string { return list(n, func(i int) string { return strconv.Itoa(1_000_000 + i) }) }
	idParameters := func(n int) string {
		var query strings.Builder
		for i := range n {
			query.WriteString("&resource_id=" + strconv.Itoa(1_000_000+i))
		}
		return query.String()
	}

	for _, c := range []struct {
		name               string
		method, path, body string
		status             int
		message            string
	}{
		{"query: 200 selectors", http.MethodPost, "/api/v2/findings/query", `{"resources":` + selectors(200) + `}`, http.StatusOK, ""},
		{"query: 201 selectors", http.MethodPost, "/api/v2/findings/query", `{"resources":` + selectors(201) + `}`, http.StatusBadRequest, "at most 200"},
		{"query: 200 components", http.MethodPost, "/api/v2/findings/query", `{"components":` + components(200) + `}`, http.StatusOK, ""},
		{"query: 201 components", http.MethodPost, "/api/v2/findings/query", `{"components":` + components(201) + `}`, http.StatusBadRequest, "at most 200"},
		{"query: 1000 ids", http.MethodPost, "/api/v2/findings/query", `{"resource_ids":` + ids(1000) + `}`, http.StatusOK, ""},
		{"query: 1001 ids", http.MethodPost, "/api/v2/findings/query", `{"resource_ids":` + ids(1001) + `}`, http.StatusBadRequest, "at most 1000"},
		{
			"query: a component of more resources than a query selects", http.MethodPost, "/api/v2/findings/query",
			`{"components":[{"name":"example.org/many"}]}`, http.StatusBadRequest, "more than 10000 resources",
		},
		{
			"query: a selector of fewer", http.MethodPost, "/api/v2/findings/query",
			`{"resources":[{"component_name":"example.org/many","name":"crowd","type":"ociImage"}]}`, http.StatusOK, "",
		},
		{"proposals: 201 selectors", http.MethodPost, "/api/v2/rescorings/proposals", `{"resources":` + selectors(201) + `}`, http.StatusBadRequest, "at most 200"},
		{"proposals: 200 selectors", http.MethodPost, "/api/v2/rescorings/proposals", `{"resources":` + selectors(200) + `}`, http.StatusOK, ""},
		{"proposals: 1001 ids", http.MethodPost, "/api/v2/rescorings/proposals", `{"resource_ids":` + ids(1001) + `}`, http.StatusBadRequest, "at most 1000"},
		{"proposals: 1000 ids", http.MethodPost, "/api/v2/rescorings/proposals", `{"resource_ids":` + ids(1000) + `}`, http.StatusOK, ""},
		{"proposals: neither", http.MethodPost, "/api/v2/rescorings/proposals", `{}`, http.StatusBadRequest, "at least one of resources and resource_ids"},
		{
			"proposals: a selector that matches a crowd", http.MethodPost, "/api/v2/rescorings/proposals",
			`{"resources":[{"component_name":"example.org/many","name":"crowd","type":"ociImage"}]}`, http.StatusBadRequest, "matches more than 20 resources",
		},
		{"trigger: 201 selectors", http.MethodPost, "/api/v2/scan-tasks", `{"resources":` + selectors(201) + `}`, http.StatusBadRequest, "at most 200"},
		{"trigger: 1001 ids", http.MethodPost, "/api/v2/scan-tasks", `{"resource_ids":` + ids(1001) + `}`, http.StatusBadRequest, "at most 1000"},
		{"trigger: neither", http.MethodPost, "/api/v2/scan-tasks", `{}`, http.StatusBadRequest, "at least one of resources and resource_ids"},
		{
			"trigger: a selector that matches a crowd", http.MethodPost, "/api/v2/scan-tasks",
			`{"resources":[{"component_name":"example.org/many","name":"crowd","type":"ociImage"}]}`, http.StatusBadRequest, "matches more than 20 resources",
		},
		{"events: 1000 ids", http.MethodGet, "/api/v2/events?page_size=1" + idParameters(1000), "", http.StatusOK, ""},
		{"events: 1001 ids", http.MethodGet, "/api/v2/events?page_size=1" + idParameters(1001), "", http.StatusBadRequest, "at most 1000"},
		{"events: a name of 1001 resources", http.MethodGet, "/api/v2/events?name=crowd", "", http.StatusBadRequest, "select more than 1000 resources"},
		{"events: a component of more", http.MethodGet, "/api/v2/events?component_name=example.org/many", "", http.StatusBadRequest, "select more than 1000 resources"},
		{"events: a name of one resource", http.MethodGet, "/api/v2/events?component_name=example.org/many&name=r2000", "", http.StatusOK, ""},
		{"a body of more than 4 MiB", http.MethodPost, "/api/v2/findings/query", `{"policy_id":"` + strings.Repeat("a", 4<<20) + `"}`, http.StatusBadRequest, "larger than 4194304 bytes"},
	} {
		answer := env.do("", c.method, c.path, c.body)
		require.Equal(t, c.status, answer.Status, "%s: %s", c.name, answer.Body)
		if c.status == http.StatusBadRequest {
			assert.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.code(t), c.name)
			assert.Contains(t, string(answer.Body), c.message, c.name)
		}
	}

	// Naming resources does not get a principal of some tenants around the bound of
	// the history: the names must select few enough, as for everybody.
	for path, status := range map[string]int{
		"/api/v2/events":                                            http.StatusBadRequest,
		"/api/v2/events?name=crowd":                                 http.StatusBadRequest,
		"/api/v2/events?component_name=example.org/many":            http.StatusBadRequest,
		"/api/v2/events?component_name=example.org/many&name=r2000": http.StatusOK,
		"/api/v2/events?component_name=example.org/elsewhere":       http.StatusOK,
		"/api/v2/events?resource_id=1":                              http.StatusOK,
		"/api/v2/events?from=" + url.QueryEscape(env.db.Now(t).Add(-40*24*time.Hour).Format(time.RFC3339)): http.StatusBadRequest,
		"/api/v2/events?from=" + url.QueryEscape(env.db.Now(t).Add(-24*time.Hour).Format(time.RFC3339)):    http.StatusOK,
	} {
		answer := env.do("reader-a", http.MethodGet, path, "")
		assert.Equal(t, status, answer.Status, "%s: %s", path, answer.Body)
	}

	// A policy spec is a document of the contract too: its repository is kept as it is
	// read, and nothing else of it.
	spec := odgv2.ScanPolicySpec{Repository: jsontext.Value(apiRepository), Component: "example.org/c", Interval: "24h"}
	put, err := env.admin.PutScanPolicyWithResponse(t.Context(), "limits", odgv2.PutScanPolicyRequest{Spec: spec})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, put.StatusCode(), "%s", put.Body)
	assert.Equal(t, "24h", put.JSON200.Spec.Interval)
}
