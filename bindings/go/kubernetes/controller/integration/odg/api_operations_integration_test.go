package odg_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// Test_Integration_APIDocument pins that the service serves the contract it was built
// from, byte for byte, to anybody.
func Test_Integration_APIDocument(t *testing.T) {
	env := startAPI(t)
	answer := env.do("", http.MethodGet, "/api/v2/openapi.yaml", "")
	require.Equal(t, http.StatusOK, answer.Status)
	assert.Equal(t, odgv2.Spec, answer.Body)
	assert.True(t, strings.HasPrefix(string(answer.Body), "openapi: 3.0.3\n"))
	assert.Equal(t, "application/yaml", answer.Header.Get("Content-Type"))

	// The API and the dashboard are parts of one role and do not shadow each other.
	assert.Equal(t, http.StatusOK, env.do("", http.MethodGet, "/dynamic/config.js", "").Status)
	assert.Equal(t, http.StatusOK, env.do("", http.MethodGet, "/", "").Status)
	assert.Equal(t, http.StatusNotFound, env.do("", http.MethodGet, "/api/v2/nothing", "").Status)
	assert.Equal(t, http.StatusMethodNotAllowed, env.do("", http.MethodPatch, "/api/v2/scanners", "{}").Status)
}

// apiWorld is the inventory of the tests about tenants: two scan policies of two
// tenants, each with a resource that was scanned, and what was decided and queued for
// them.
type apiWorld struct {
	*apiEnv

	// resourceA and resourceB are the resources of the tenants a/x and b/y; lateA is a
	// resource of a/x whose digest is not known.
	resourceA, resourceB, lateA int64
	// rescoringA and rescoringB are rescorings of the two tenants.
	rescoringA, rescoringB odgv2.Rescoring
	// taskA and taskB are the tasks of the artifacts of the two resources, resolveA the
	// task that resolves lateA.
	taskA, taskB, resolveA int64
	// scanA and scanB are the scans of the artifacts of the two resources, reportA and
	// reportB what their scanner delivered.
	scanA, scanB     int64
	reportA, reportB *scan.Report
}

const (
	apiPolicyA, apiPolicyB       = "a.x.app", "b.y.app"
	apiTenantA, apiTenantB       = "a/x", "b/y"
	apiComponentA, apiComponentB = "example.org/a", "example.org/b"
)

// selector returns the JSON of the selector of the resource "img" of a component.
func apiSelector(component string) string {
	return `{"component_name":"` + component + `","component_version":"1.0.0","name":"img","type":"ociImage"}`
}

// startWorld runs a service and fills it.
func startAPIWorld(t *testing.T) *apiWorld {
	t.Helper()
	w := &apiWorld{apiEnv: startAPI(t)}
	ctx := t.Context()
	w.putPolicy(apiPolicyA, apiTenantA, apiComponentA, odgv2.Origin{Cluster: "a", Namespace: "x", Name: "app"})
	w.putPolicy(apiPolicyB, apiTenantB, apiComponentB, odgv2.Origin{Cluster: "b", Namespace: "y", Name: "app"})
	a := w.expand(apiPolicyA, "", apiResource(apiComponentA, "1.0.0", "img", "1.0.0", 1), apiResource(apiComponentA, "1.0.0", "late", "1.0.0", 0))
	b := w.expand(apiPolicyB, "", apiResource(apiComponentB, "1.0.0", "img", "1.0.0", 2))
	w.resourceA, w.lateA, w.resourceB = a[0], a[1], b[0]
	w.reportA, w.reportB = w.critical(), w.critical()
	w.scanA = w.commit("trivy", 1, store.ScanKindContent, w.reportA).ScanID
	w.scanB = w.commit("trivy", 2, store.ScanKindContent, w.reportB).ScanID

	w.rescoringA = w.rescore(w.admin, apiTenantA, odgv2.RescoringScopeComponent, odgv2.RescoringResource{ComponentName: apiComponentA}, "HIGH")
	w.rescoringB = w.rescore(w.admin, apiTenantB, odgv2.RescoringScopeComponent, odgv2.RescoringResource{ComponentName: apiComponentB}, "HIGH")

	triggered := w.do("", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+apiSelector(apiComponentA)+`,`+apiSelector(apiComponentB)+
		`,{"component_name":"`+apiComponentA+`","name":"late","type":"ociImage"}],"priority":"medium"}`)
	require.Equal(t, http.StatusCreated, triggered.Status, "%s", triggered.Body)
	var batch odgv2.ScanTaskBatch
	require.NoError(t, json.Unmarshal(triggered.Body, &batch))
	require.Len(t, batch.Tasks, 3)
	for _, task := range batch.Tasks {
		switch {
		case task.Kind == odgv2.TaskKindResolve:
			w.resolveA = task.ID
			require.NotNil(t, task.Resource)
			assert.Equal(t, "late", task.Resource.Name)
		case task.Digest == apiDigest(1):
			w.taskA = task.ID
		case task.Digest == apiDigest(2):
			w.taskB = task.ID
		}
	}
	require.NotZero(t, w.taskA)
	require.NotZero(t, w.taskB)
	require.NotZero(t, w.resolveA)

	w.as("reader-a", "reader:a/.*")
	w.as("writer-a", "writer:a/.*")
	w.as("scanner-a", "scanner:a/.*")
	w.as("scanner", "scanner:.*")
	require.NoError(t, ctx.Err())
	return w
}

// pushed returns the body of a pushed report for an artifact.
func (w *apiWorld) pushed(scanner string, artifact int) string {
	finished := w.db.Now(w.t).Add(time.Minute)
	return `{"scanner":"` + scanner + `","digest":"` + apiDigest(artifact) + `","partial":true,"report":{"target":"sbom","started_at":"` +
		finished.Add(-time.Second).Format(time.RFC3339) + `","finished_at":"` + finished.Format(time.RFC3339) +
		`","results":[{"findings":[{"type":"finding/vulnerability","data":{"package_name":"zlib","package_version":"1.3","cve":"CVE-2024-0009","cvss_score":5.0}}]}]}}`
}

// apiCall is one request of the walk through the operations and what it is answered.
type apiCall struct {
	// principal is who asks; empty is the anonymous administrator.
	principal    string
	method, path string
	body         string
	status       int
	// check looks at the body of the answer.
	check func(body []byte)
}

// apiOperation is what the walk does for one operation of the contract. A step that is
// nil does not apply to the operation; the comment at the operation says why.
type apiOperation struct {
	id string
	// happy is a request that is served.
	happy func() apiCall
	// invalid is a request that breaks a rule of the operation: 400.
	invalid func() apiCall
	// missing is a request for something that does not exist: 404.
	missing func() apiCall
	// isolated is a request of a principal of tenant a/x that is about tenant b/y, or
	// that lists what both tenants have.
	isolated func() apiCall
}

// errorCodes are the codes the statuses of the contract carry.
var apiErrorCodes = map[int]odgv2.ErrorCode{
	http.StatusBadRequest: odgv2.ErrorCodeInvalidArgument,
	http.StatusForbidden:  odgv2.ErrorCodePermissionDenied,
	http.StatusNotFound:   odgv2.ErrorCodeNotFound,
	http.StatusConflict:   odgv2.ErrorCodeConflict,
}

// decoded reads the body of an answer strictly: a member the contract does not have
// fails the test.
func apiDecoded[T any](t *testing.T, body []byte) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal(body, &value, json.RejectUnknownMembers(true)), "%s", body)
	return value
}

// Test_Integration_APIOperations walks every operation of the contract: a request that
// is served, one that breaks a rule and is answered 400 with the Error of the contract,
// one for something that does not exist, and one that pins that a principal of one
// tenant neither sees nor changes what belongs to another.
func Test_Integration_APIOperations(t *testing.T) {
	w := startAPIWorld(t)
	policyHash := apiDecoded[odgv2.TriagePolicyList](t, w.do("", http.MethodGet, "/api/v2/triage-policies", "").Body).Policies[0].Hash
	spec := `{"repository":` + apiRepository + `,"component":"example.org/c"}`
	rescoring := func(tenant, severity string) string {
		return `{"rescorings":[{"tenant":"` + tenant + `","finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"` + apiCVE +
			`"},"scope":"global","severity":"` + severity + `","comment":"decided in a test"}]}`
	}
	// get is a request without body.
	get := func(principal, path string, status int, check func(body []byte)) func() apiCall {
		return func() apiCall {
			return apiCall{principal: principal, method: http.MethodGet, path: path, status: status, check: check}
		}
	}
	send := func(principal, method, path, body string, status int, check func(body []byte)) func() apiCall {
		return func() apiCall {
			return apiCall{principal: principal, method: method, path: path, body: body, status: status, check: check}
		}
	}
	task := func(id int64) string { return "/api/v2/scan-tasks/" + strconv.FormatInt(id, 10) }

	operations := []apiOperation{
		{
			id: "listScanPolicies",
			happy: get("", "/api/v2/scan-policies", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.ScanPolicyList](t, body).Policies, 2)
			}),
			invalid: get("", "/api/v2/scan-policies?page_size=0", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/scan-policies?include_deleted=true", http.StatusOK, func(body []byte) {
				policies := apiDecoded[odgv2.ScanPolicyList](t, body).Policies
				require.Len(t, policies, 1)
				assert.Equal(t, apiPolicyA, policies[0].ID)
			}),
		},
		{
			id: "putScanPolicy",
			happy: send("writer-a", http.MethodPut, "/api/v2/scan-policies/a.x.new", `{"tenant":"a/x","spec":`+spec+`}`, http.StatusOK, func(body []byte) {
				assert.Equal(t, apiTenantA, apiDecoded[odgv2.ScanPolicy](t, body).Tenant)
			}),
			invalid: send("", http.MethodPut, "/api/v2/scan-policies/a.x.new", `{"tenant":"a/x","spec":`+spec+`,"owner":"me"}`, http.StatusBadRequest, nil),
			// missing: the operation creates what does not exist.
			isolated: send("writer-a", http.MethodPut, "/api/v2/scan-policies/b.y.new", `{"tenant":"b/y","spec":`+spec+`}`, http.StatusForbidden, nil),
		},
		{
			id: "getScanPolicy",
			happy: get("", "/api/v2/scan-policies/"+apiPolicyA, http.StatusOK, func(body []byte) {
				assert.Equal(t, odgv2.Origin{Cluster: "a", Namespace: "x", Name: "app"}, apiDecoded[odgv2.ScanPolicy](t, body).Origin)
			}),
			invalid:  get("", "/api/v2/scan-policies/Not_An_Id", http.StatusBadRequest, nil),
			missing:  get("", "/api/v2/scan-policies/nothing", http.StatusNotFound, nil),
			isolated: get("reader-a", "/api/v2/scan-policies/"+apiPolicyB, http.StatusNotFound, nil),
		},
		{
			id:       "deleteScanPolicy",
			happy:    send("writer-a", http.MethodDelete, "/api/v2/scan-policies/a.x.new", "", http.StatusNoContent, nil),
			invalid:  send("", http.MethodDelete, "/api/v2/scan-policies/Not_An_Id", "", http.StatusBadRequest, nil),
			missing:  send("", http.MethodDelete, "/api/v2/scan-policies/nothing", "", http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodDelete, "/api/v2/scan-policies/"+apiPolicyB, "", http.StatusNotFound, nil),
		},
		{
			id: "exportScanPolicy",
			happy: get("reader-a", "/api/v2/scan-policies/"+apiPolicyA+"/export?format=openvex", http.StatusOK, func(body []byte) {
				assert.Contains(t, string(body), "https://openvex.dev/ns/v0.2.0")
			}),
			invalid:  get("", "/api/v2/scan-policies/"+apiPolicyA+"/export?format=pdf", http.StatusBadRequest, nil),
			missing:  get("", "/api/v2/scan-policies/a.x.nothing/export?format=sarif", http.StatusNotFound, nil),
			isolated: get("reader-a", "/api/v2/scan-policies/"+apiPolicyB+"/export?format=sarif", http.StatusNotFound, nil),
		},
		{
			id: "importVEX",
			happy: send("writer-a", http.MethodPost, "/api/v2/scan-policies/"+apiPolicyA+"/vex", apiEmptyVEX, http.StatusOK, func(body []byte) {
				assert.Equal(t, apiTenantA, apiDecoded[odgv2.VEXImportResult](t, body).Tenant)
			}),
			invalid:  send("", http.MethodPost, "/api/v2/scan-policies/"+apiPolicyA+"/vex", `{}`, http.StatusBadRequest, nil),
			missing:  send("", http.MethodPost, "/api/v2/scan-policies/a.x.nothing/vex", apiEmptyVEX, http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodPost, "/api/v2/scan-policies/"+apiPolicyB+"/vex", apiEmptyVEX, http.StatusNotFound, nil),
		},
		{
			id: "listResources",
			happy: get("", "/api/v2/resources", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.ResourceList](t, body).Resources, 3)
			}),
			invalid: get("", "/api/v2/resources?page_token=never-issued", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/resources", http.StatusOK, func(body []byte) {
				resources := apiDecoded[odgv2.ResourceList](t, body).Resources
				require.Len(t, resources, 2)
				for _, resource := range resources {
					assert.Equal(t, apiComponentA, resource.Resource.ComponentName)
					assert.Equal(t, []string{apiPolicyA}, resource.Policies)
				}
			}),
		},
		{
			id:    "getArtifactSbom",
			happy: get("", "/api/v2/artifacts/"+apiDigest(1)+"/sbom", http.StatusOK, func(body []byte) { assert.JSONEq(t, apiSBOM, string(body)) }),
			invalid: func() apiCall { // A second platform makes the request without platform ambiguous.
				artifact, err := w.store.GetArtifact(t.Context(), apiDigest(2))
				require.NoError(t, err)
				require.NoError(t, w.store.PutSBOM(t.Context(), artifact.ID, "trivy", "linux/arm64", scan.SBOM{Format: "cyclonedx", Document: []byte(apiSBOM)}))
				return apiCall{method: http.MethodGet, path: "/api/v2/artifacts/" + apiDigest(2) + "/sbom", status: http.StatusBadRequest}
			},
			missing:  get("", "/api/v2/artifacts/"+apiDigest(77)+"/sbom", http.StatusNotFound, nil),
			isolated: get("reader-a", "/api/v2/artifacts/"+apiDigest(2)+"/sbom?platform=linux/arm64", http.StatusNotFound, nil),
		},
		{
			id: "queryFindings",
			happy: send("", http.MethodPost, "/api/v2/findings/query", `{"policy_id":"`+apiPolicyA+`"}`, http.StatusOK, func(body []byte) {
				findings := apiDecoded[odgv2.FindingList](t, body).Findings
				require.Len(t, findings, 1)
				assert.Equal(t, w.resourceA, findings[0].ResourceID)
				assert.Equal(t, "HIGH", findings[0].EffectiveSeverity)
			}),
			invalid: send("", http.MethodPost, "/api/v2/findings/query", `{"types":["finding/vulnerability"]}`, http.StatusBadRequest, nil),
			// missing: a query.
			isolated: send("reader-a", http.MethodPost, "/api/v2/findings/query",
				`{"components":[{"name":"`+apiComponentB+`"},{"name":"`+apiComponentA+`"}]}`, http.StatusOK, func(body []byte) {
					findings := apiDecoded[odgv2.FindingList](t, body).Findings
					require.Len(t, findings, 1, "a component the principal does not see selects nothing")
					assert.Equal(t, apiComponentA, findings[0].Resource.ComponentName)
				}),
		},
		{
			id: "proposeRescorings",
			happy: send("", http.MethodPost, "/api/v2/rescorings/proposals", `{"resources":[`+apiSelector(apiComponentA)+`]}`, http.StatusOK, func(body []byte) {
				proposals := apiDecoded[odgv2.ProposalList](t, body).Proposals
				require.Len(t, proposals, 1)
				assert.Equal(t, "HIGH", proposals[0].ProposedSeverity)
			}),
			invalid: send("", http.MethodPost, "/api/v2/rescorings/proposals", `{"resources":[{"name":"img","type":"ociImage"}]}`, http.StatusBadRequest, nil),
			// missing: a resource that matches nothing has no proposals.
			isolated: send("reader-a", http.MethodPost, "/api/v2/rescorings/proposals", `{"resources":[`+apiSelector(apiComponentB)+`]}`, http.StatusOK, func(body []byte) {
				assert.Empty(t, apiDecoded[odgv2.ProposalList](t, body).Proposals)
			}),
		},
		{
			id: "listRescorings",
			happy: get("", "/api/v2/rescorings?finding_type=finding/vulnerability", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.RescoringList](t, body).Rescorings, 2)
			}),
			invalid: get("", "/api/v2/rescorings?page_size=501", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/rescorings", http.StatusOK, func(body []byte) {
				rescorings := apiDecoded[odgv2.RescoringList](t, body).Rescorings
				require.Len(t, rescorings, 1)
				assert.Equal(t, w.rescoringA.ID, rescorings[0].ID)
			}),
		},
		{
			id: "createRescorings",
			happy: send("writer-a", http.MethodPost, "/api/v2/rescorings", rescoring(apiTenantA, "MEDIUM"), http.StatusCreated, func(body []byte) {
				created := apiDecoded[odgv2.RescoringBatch](t, body).Rescorings
				require.Len(t, created, 1)
				assert.Equal(t, apiTenantA, created[0].Tenant)
				assert.JSONEq(t, `{"id":"writer-a","subject":"writer-a","display_name":"writer-a"}`, string(created[0].Author))
			}),
			invalid: send("", http.MethodPost, "/api/v2/rescorings", rescoring(apiTenantA, "WORST"), http.StatusBadRequest, nil),
			// missing: the operation creates.
			isolated: send("writer-a", http.MethodPost, "/api/v2/rescorings", rescoring(apiTenantB, "MEDIUM"), http.StatusForbidden, nil),
		},
		{
			id: "revokeRescoring",
			happy: send("writer-a", http.MethodDelete, "/api/v2/rescorings/"+w.rescoringA.ID, "", http.StatusOK, func(body []byte) {
				assert.NotNil(t, apiDecoded[odgv2.RescoringResult](t, body).Rescoring.RevokedAt)
			}),
			// invalid: the id is a plain string; one that is no UUID names nothing.
			missing:  send("", http.MethodDelete, "/api/v2/rescorings/not-a-uuid", "", http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodDelete, "/api/v2/rescorings/"+w.rescoringB.ID, "", http.StatusNotFound, nil),
		},
		{
			id: "listScanTasks",
			happy: get("", "/api/v2/scan-tasks?scanner=trivy&state=pending&state=failed&page_size=500", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.ScanTaskList](t, body).Tasks, 2)
			}),
			invalid: get("", "/api/v2/scan-tasks?state=sleeping", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/scan-tasks", http.StatusOK, func(body []byte) {
				var ids []int64
				for _, listed := range apiDecoded[odgv2.ScanTaskList](t, body).Tasks {
					ids = append(ids, listed.ID)
				}
				assert.ElementsMatch(t, []int64{w.taskA, w.resolveA}, ids, "the task of its artifact and the task resolving its resource")
			}),
		},
		{
			id: "getScanTask",
			happy: get("reader-a", task(w.resolveA), http.StatusOK, func(body []byte) {
				read := apiDecoded[odgv2.ScanTaskResult](t, body).Task
				assert.Equal(t, odgv2.TaskKindResolve, read.Kind)
				assert.Equal(t, odgv2.PriorityMedium, read.Priority)
				require.NotNil(t, read.Resource)
				assert.Equal(t, "late", read.Resource.Name)
			}),
			invalid:  get("", "/api/v2/scan-tasks/first", http.StatusBadRequest, nil),
			missing:  get("", task(987654321), http.StatusNotFound, nil),
			isolated: get("reader-a", task(w.taskB), http.StatusNotFound, nil),
		},
		{
			id: "triggerScans",
			happy: send("writer-a", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+apiSelector(apiComponentA)+`],"scanners":["trivy"]}`, http.StatusCreated, func(body []byte) {
				tasks := apiDecoded[odgv2.ScanTaskBatch](t, body).Tasks
				require.Len(t, tasks, 1)
				assert.Equal(t, w.taskA, tasks[0].ID, "the task that exists is returned")
				assert.Equal(t, odgv2.PriorityCritical, tasks[0].Priority, "with the higher priority")
			}),
			invalid: send("", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[{"name":"img","type":"ociImage"}]}`, http.StatusBadRequest, nil),
			// missing: a resource that matches nothing is a conflict, see isolated.
			isolated: send("writer-a", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+apiSelector(apiComponentB)+`]}`, http.StatusConflict, nil),
		},
		{
			id: "updateScanTask",
			happy: send("writer-a", http.MethodPatch, task(w.taskA), `{"priority":"low"}`, http.StatusOK, func(body []byte) {
				assert.Equal(t, odgv2.PriorityLow, apiDecoded[odgv2.ScanTaskResult](t, body).Task.Priority)
			}),
			invalid:  send("", http.MethodPatch, task(w.taskA), `{"priority":"urgent"}`, http.StatusBadRequest, nil),
			missing:  send("", http.MethodPatch, task(987654321), `{"priority":"low"}`, http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodPatch, task(w.taskB), `{"priority":"low"}`, http.StatusNotFound, nil),
		},
		{
			id: "retryScanTask",
			happy: func() apiCall {
				w.db.Exec(t, `UPDATE scan_tasks SET state = 'failed', attempts = 5, last_error = 'the scanner said no' WHERE id = $1`, w.taskA)
				return apiCall{principal: "writer-a", method: http.MethodPost, path: task(w.taskA) + "/retry", status: http.StatusOK, check: func(body []byte) {
					retried := apiDecoded[odgv2.ScanTaskResult](t, body).Task
					assert.Equal(t, odgv2.TaskStatePending, retried.State)
					assert.Zero(t, retried.Attempts)
					assert.Equal(t, odgv2.TaskCauseRetry, retried.Cause)
					assert.Equal(t, "the scanner said no", retried.LastError, "the error of the last attempt stays")
				}}
			},
			invalid:  send("", http.MethodPost, "/api/v2/scan-tasks/first/retry", "", http.StatusBadRequest, nil),
			missing:  send("", http.MethodPost, task(987654321)+"/retry", "", http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodPost, task(w.taskB)+"/retry", "", http.StatusNotFound, nil),
		},
		{
			id:       "deleteScanTask",
			happy:    send("writer-a", http.MethodDelete, task(w.resolveA), "", http.StatusNoContent, nil),
			invalid:  send("", http.MethodDelete, "/api/v2/scan-tasks/first", "", http.StatusBadRequest, nil),
			missing:  send("", http.MethodDelete, task(987654321), "", http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodDelete, task(w.taskB), "", http.StatusNotFound, nil),
		},
		{
			id: "listScans",
			happy: get("", "/api/v2/scans?scanner=trivy", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.ScanList](t, body).Scans, 2)
			}),
			invalid: get("", "/api/v2/scans?from=yesterday", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/scans", http.StatusOK, func(body []byte) {
				scans := apiDecoded[odgv2.ScanList](t, body).Scans
				require.Len(t, scans, 1)
				assert.Equal(t, apiDigest(1), scans[0].Digest)
			}),
		},
		{
			id: "getScanEvidence",
			happy: get("reader-a", fmt.Sprintf("/api/v2/scans/%d/evidence", w.scanA), http.StatusOK, func(body []byte) {
				report := apiDecoded[servicev1.ScanReport](t, body)
				require.Len(t, report.Results, 1)
				assert.Len(t, report.Results[0].Findings, 1)
				assert.NotNil(t, report.Results[0].Sbom, "with the SBOM document the scanner delivered")
			}),
			invalid:  get("", "/api/v2/scans/first/evidence", http.StatusBadRequest, nil),
			missing:  get("", "/api/v2/scans/987654321/evidence", http.StatusNotFound, nil),
			isolated: get("reader-a", fmt.Sprintf("/api/v2/scans/%d/evidence", w.scanB), http.StatusNotFound, nil),
		},
		{
			id: "ingestScanReport",
			happy: func() apiCall {
				return apiCall{principal: "scanner", method: http.MethodPost, path: "/api/v2/scan-reports", body: w.pushed("trivy", 1), status: http.StatusAccepted}
			},
			invalid: func() apiCall {
				return apiCall{method: http.MethodPost, path: "/api/v2/scan-reports", body: w.pushed("nobody", 1), status: http.StatusBadRequest}
			},
			missing: func() apiCall {
				return apiCall{method: http.MethodPost, path: "/api/v2/scan-reports", body: w.pushed("trivy", 77), status: http.StatusNotFound}
			},
			// What a report says belongs to the artifact and so to every tenant that uses
			// it: a scanner that is bound to one tenant may push for none, not even for an
			// artifact only its own tenant uses.
			isolated: func() apiCall {
				return apiCall{principal: "scanner-a", method: http.MethodPost, path: "/api/v2/scan-reports", body: w.pushed("trivy", 1), status: http.StatusForbidden}
			},
		},
		{
			// The log holds nothing and is partial: it is taken, and changes nothing.
			id:       "ingestSARIF",
			happy:    send("scanner", http.MethodPost, "/api/v2/scan-reports/sarif?partial=true&scanner=trivy&digest="+apiDigest(1), apiEmptySARIF, http.StatusAccepted, nil),
			invalid:  send("", http.MethodPost, "/api/v2/scan-reports/sarif?scanner=nobody&digest="+apiDigest(1), apiEmptySARIF, http.StatusBadRequest, nil),
			missing:  send("", http.MethodPost, "/api/v2/scan-reports/sarif?scanner=trivy&digest="+apiDigest(77), apiEmptySARIF, http.StatusNotFound, nil),
			isolated: send("writer-a", http.MethodPost, "/api/v2/scan-reports/sarif?scanner=trivy&digest="+apiDigest(1), apiEmptySARIF, http.StatusForbidden, nil),
		},
		{
			id: "listScanners",
			// The operation takes no argument, names no object, and is about no tenant:
			// every role may list the scanners.
			happy: get("scanner-a", "/api/v2/scanners", http.StatusOK, func(body []byte) {
				scanners := apiDecoded[odgv2.ScannerList](t, body).Scanners
				require.Len(t, scanners, 1)
				assert.Equal(t, "trivy", scanners[0].Name)
				assert.True(t, scanners[0].Healthy)
				assert.EqualValues(t, 2, scanners[0].Pending, "the counts cover the whole queue")
			}),
		},
		{
			id: "listTriagePolicies",
			// As listScanners, for every role that reads.
			happy: get("reader-a", "/api/v2/triage-policies", http.StatusOK, func(body []byte) {
				policies := apiDecoded[odgv2.TriagePolicyList](t, body).Policies
				require.Len(t, policies, 1)
				assert.True(t, policies[0].Active)
			}),
		},
		{
			id: "activateTriagePolicy",
			happy: send("", http.MethodPost, "/api/v2/triage-policies/"+policyHash+"/activate", "", http.StatusAccepted, func(body []byte) {
				assert.Equal(t, odgv2.OperationStatePending, apiDecoded[odgv2.OperationResult](t, body).Operation.State)
			}),
			// invalid: the hash is a plain string; one that names no policy is missing.
			missing: send("", http.MethodPost, "/api/v2/triage-policies/"+strings.Repeat("f", 64)+"/activate", "", http.StatusNotFound, nil),
			// The operation is about no tenant; only an administrator may ask for it.
			isolated: send("writer-a", http.MethodPost, "/api/v2/triage-policies/"+policyHash+"/activate", "", http.StatusForbidden, nil),
		},
		{
			id: "listEvents",
			happy: get("", "/api/v2/events?kind=scan_policy.put&kind=rescoring.created", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.EventList](t, body).Events, 6, "three policies were put and three rescorings created")
			}),
			invalid: get("reader-a", "/api/v2/events", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: func() apiCall {
				from := url.QueryEscape(w.db.Now(t).Add(-time.Hour).Format(time.RFC3339))
				return apiCall{principal: "reader-a", method: http.MethodGet, path: "/api/v2/events?page_size=500&from=" + from, status: http.StatusOK, check: func(body []byte) {
					events := apiDecoded[odgv2.EventList](t, body).Events
					require.NotEmpty(t, events)
					kinds := map[string]bool{}
					for _, event := range events {
						kinds[event.Kind] = true
						assert.NotEqual(t, apiPolicyB, event.PolicyID)
						assert.NotEqual(t, apiDigest(2), event.Digest)
						assert.NotEqual(t, w.rescoringB.ID, event.RescoringID)
						if event.ResourceID != nil {
							assert.NotEqual(t, w.resourceB, *event.ResourceID)
						}
						assert.Contains(t, []string{"", apiTenantA}, event.Tenant)
					}
					for _, kind := range []string{
						store.EventScanPolicyPut, store.EventFindingOpened, store.EventAssessmentChanged, store.EventRescoringCreated, store.EventScanTaskTriggered,
					} {
						assert.True(t, kinds[kind], "the history of its own tenant has %s", kind)
					}
					assert.False(t, kinds[store.EventOperationCreated], "what concerns the service as a whole belongs to the empty tenant")
				}}
			},
		},
		{
			id: "listOperations",
			happy: get("", "/api/v2/operations?kind=triage_policy_activation", http.StatusOK, func(body []byte) {
				assert.Len(t, apiDecoded[odgv2.OperationList](t, body).Operations, 2, "the one of the first start and the one that was asked for")
			}),
			invalid: get("", "/api/v2/operations?kind=housekeeping", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/operations", http.StatusOK, func(body []byte) {
				assert.Empty(t, apiDecoded[odgv2.OperationList](t, body).Operations, "operations belong to the empty tenant")
			}),
		},
		{
			id: "getOperation",
			happy: get("", "/api/v2/operations/1", http.StatusOK, func(body []byte) {
				assert.Equal(t, odgv2.OperationStateSucceeded, apiDecoded[odgv2.OperationResult](t, body).Operation.State)
			}),
			invalid:  get("", "/api/v2/operations/first", http.StatusBadRequest, nil),
			missing:  get("", "/api/v2/operations/987654321", http.StatusNotFound, nil),
			isolated: get("reader-a", "/api/v2/operations/1", http.StatusNotFound, nil),
		},
		{
			id: "listResourceReports",
			happy: get("", "/api/v2/resource-reports?origin_cluster=b&origin_namespace=y", http.StatusOK, func(body []byte) {
				reports := apiDecoded[odgv2.ResourceReportList](t, body).Reports
				require.Len(t, reports, 1)
				assert.Equal(t, apiPolicyB, reports[0].PolicyID)
				assert.Equal(t, apiTenantB, reports[0].Tenant)
				assert.Equal(t, w.resourceB, reports[0].ResourceID)
			}),
			invalid: get("", "/api/v2/resource-reports", http.StatusBadRequest, nil),
			// missing: a list.
			isolated: get("reader-a", "/api/v2/resource-reports?origin_cluster=a", http.StatusOK, func(body []byte) {
				reports := apiDecoded[odgv2.ResourceReportList](t, body).Reports
				require.Len(t, reports, 2)
				for _, report := range reports {
					assert.Equal(t, apiPolicyA, report.PolicyID)
				}
			}),
		},
		{
			id: "getResourceReport",
			happy: get("reader-a", fmt.Sprintf("/api/v2/resource-reports/%s/%d", apiPolicyA, w.resourceA), http.StatusOK, func(body []byte) {
				report := apiDecoded[odgv2.ResourceReportResult](t, body).Report
				assert.Equal(t, w.resourceA, report.Resource.ID)
				assert.Equal(t, []string{apiPolicyA}, report.Resource.Policies)
				require.Len(t, report.Tasks, 1)
				assert.Equal(t, w.taskA, report.Tasks[0].ID)
			}),
			invalid:  get("", "/api/v2/resource-reports/"+apiPolicyA+"/first", http.StatusBadRequest, nil),
			missing:  get("", fmt.Sprintf("/api/v2/resource-reports/%s/%d", apiPolicyA, w.resourceB), http.StatusNotFound, nil),
			isolated: get("reader-a", fmt.Sprintf("/api/v2/resource-reports/%s/%d", apiPolicyB, w.resourceB), http.StatusNotFound, nil),
		},
	}

	// The steps build on each other (a policy that is put is deleted later, a task that
	// failed is retried), so the walk is one sequence in one test: the checks report to
	// it, and a failure names the operation and the step.
	var walked []string
	for _, operation := range operations {
		walked = append(walked, operation.id)
		for _, step := range []struct {
			name string
			call func() apiCall
			// status is the status the step is about, 0 when the call says.
			status int
		}{
			{"served", operation.happy, 0},
			{"invalid", operation.invalid, http.StatusBadRequest},
			{"missing", operation.missing, http.StatusNotFound},
			{"isolated", operation.isolated, 0},
		} {
			if step.call == nil {
				continue
			}
			call := step.call()
			what := fmt.Sprintf("%s, %s: %s %s", operation.id, step.name, call.method, call.path)
			if step.status != 0 {
				require.Equal(t, step.status, call.status, what)
			}
			answer := w.do(call.principal, call.method, call.path, call.body)
			require.Equal(t, call.status, answer.Status, "%s: %s", what, answer.Body)
			if code, failed := apiErrorCodes[answer.Status]; failed {
				assert.Equal(t, code, answer.code(t), what)
				assert.Equal(t, "application/json", answer.Header.Get("Content-Type"), what)
			}
			if call.check != nil {
				call.check(answer.Body)
			}
		}
	}

	// Every operation of the contract was walked.
	var contract []string
	for _, match := range regexp.MustCompile(`(?m)^\s+operationId: (\w+)$`).FindAllSubmatch(odgv2.Spec, -1) {
		contract = append(contract, string(match[1]))
	}
	require.Len(t, contract, 31)
	slices.Sort(contract)
	slices.Sort(walked)
	assert.Equal(t, contract, walked)
}

// Test_Integration_APITenancy pins what the roles and tenants of a principal mean,
// beyond what the walk through the operations shows: a principal acts with the bindings
// of the roles that permit an operation and with no others, what it sees only as a
// reader it may not change, and what belongs to no tenant is seen by those whose
// patterns match the empty tenant.
func Test_Integration_APITenancy(t *testing.T) {
	w := startAPIWorld(t)
	ctx := t.Context()
	// An upload belongs to no tenant.
	upload, err := w.store.UpsertUploadResource(ctx, "", apiResource("example.org/uploaded", "1.0.0", "img", "1.0.0", 0), store.OriginUpload)
	require.NoError(t, err)
	_, _, err = w.store.UpsertFindings(ctx, []store.FindingUpload{{
		ArtifactID: *upload.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability,
		Data: map[string]any{"package_name": "openssl", "package_version": "1.1.1", "cve": apiCVE, "cvss_score": 9.8},
	}}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	w.rescore(w.admin, "", odgv2.RescoringScopeComponent, odgv2.RescoringResource{ComponentName: "example.org/uploaded"}, "LOW")

	w.as("mixed", "reader:a/.*", "writer:b/.*")
	w.as("everything", "reader:.*")
	w.as("nobody")
	spec := `{"repository":` + apiRepository + `,"component":"example.org/c"}`
	components := `{"components":[{"name":"` + apiComponentA + `"},{"name":"` + apiComponentB + `"},{"name":"example.org/uploaded"}]}`
	// seen returns the components a principal finds findings in.
	seen := func(principal string) []string {
		answer := w.do(principal, http.MethodPost, "/api/v2/findings/query", components)
		require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
		var names []string
		for _, finding := range apiDecoded[odgv2.FindingList](t, answer.Body).Findings {
			names = append(names, finding.Resource.ComponentName)
		}
		slices.Sort(names)
		return names
	}

	t.Run("a principal sees the tenants its patterns match, and the empty tenant only when one matches it", func(t *testing.T) {
		assert.Equal(t, []string{apiComponentA}, seen("reader-a"))
		assert.Equal(t, []string{apiComponentA, apiComponentB}, seen("mixed"), "reading is permitted to a writer as well")
		assert.Equal(t, []string{apiComponentA, apiComponentB, "example.org/uploaded"}, seen("everything"))
		assert.Equal(t, []string{apiComponentA, apiComponentB, "example.org/uploaded"}, seen(""))

		uploads := apiDecoded[odgv2.ResourceList](t, w.do("everything", http.MethodGet, "/api/v2/resources?tenant=", "").Body).Resources
		require.Len(t, uploads, 1, "the empty tenant selects what was uploaded")
		assert.Equal(t, "example.org/uploaded", uploads[0].Resource.ComponentName)
		assert.Empty(t, uploads[0].Policies)
		assert.Empty(t, apiDecoded[odgv2.ResourceList](t, w.do("reader-a", http.MethodGet, "/api/v2/resources?tenant=", "").Body).Resources)
		own := apiDecoded[odgv2.ResourceList](t, w.do("mixed", http.MethodGet, "/api/v2/resources?tenant="+url.QueryEscape(apiTenantB), "").Body).Resources
		require.Len(t, own, 1)
		assert.Equal(t, apiComponentB, own[0].Resource.ComponentName)
		assert.Empty(t, apiDecoded[odgv2.ResourceList](t, w.do("reader-a", http.MethodGet, "/api/v2/resources?tenant="+url.QueryEscape(apiTenantB), "").Body).Resources)
		policies := apiDecoded[odgv2.ScanPolicyList](t, w.do("mixed", http.MethodGet, "/api/v2/scan-policies?tenant="+url.QueryEscape(apiTenantB), "").Body).Policies
		require.Len(t, policies, 1)
		assert.Equal(t, apiPolicyB, policies[0].ID)

		// Rescorings of the empty tenant apply to every tenant, so that everybody who
		// sees a tenant sees them: they decide about findings of that tenant.
		assert.Len(t, apiDecoded[odgv2.RescoringList](t, w.do("everything", http.MethodGet, "/api/v2/rescorings", "").Body).Rescorings, 3)
		assert.Len(t, apiDecoded[odgv2.RescoringList](t, w.do("mixed", http.MethodGet, "/api/v2/rescorings", "").Body).Rescorings, 3)
		assert.Len(t, apiDecoded[odgv2.RescoringList](t, w.do("reader-a", http.MethodGet, "/api/v2/rescorings", "").Body).Rescorings, 2,
			"those of its tenant and of the empty tenant, none of another tenant")

		// A principal that sees every tenant need not bound the history.
		assert.Equal(t, http.StatusOK, w.do("everything", http.MethodGet, "/api/v2/events", "").Status)
		bounded := w.do("mixed", http.MethodGet, "/api/v2/events?policy_id="+apiPolicyB, "")
		require.Equal(t, http.StatusOK, bounded.Status, "%s", bounded.Body)
		assert.Len(t, apiDecoded[odgv2.EventList](t, bounded.Body).Events, 1)
		foreign := w.do("reader-a", http.MethodGet, "/api/v2/events?policy_id="+apiPolicyB, "")
		require.Equal(t, http.StatusOK, foreign.Status, "%s", foreign.Body)
		assert.Empty(t, apiDecoded[odgv2.EventList](t, foreign.Body).Events)
		history := w.do("reader-a", http.MethodGet, "/api/v2/events?resource_id="+strconv.FormatInt(w.resourceB, 10)+"&resource_id="+strconv.FormatInt(w.resourceA, 10), "")
		require.Equal(t, http.StatusOK, history.Status, "%s", history.Body)
		for _, event := range apiDecoded[odgv2.EventList](t, history.Body).Events {
			assert.NotEqual(t, apiDigest(2), event.Digest)
		}
		window := w.do("reader-a", http.MethodGet, "/api/v2/events?from="+url.QueryEscape(w.db.Now(t).Add(-40*24*time.Hour).Format(time.RFC3339)), "")
		assert.Equal(t, http.StatusBadRequest, window.Status, "a window of more than 31 days does not bound the list")
	})

	t.Run("a role that does not permit the operation is refused, whatever its tenants", func(t *testing.T) {
		for name, call := range map[string]apiCall{
			"a reader puts a policy of its tenant":      {principal: "reader-a", method: http.MethodPut, path: "/api/v2/scan-policies/a.x.mine", body: `{"tenant":"a/x","spec":` + spec + `}`},
			"a reader deletes a policy it sees":         {principal: "reader-a", method: http.MethodDelete, path: "/api/v2/scan-policies/" + apiPolicyA},
			"a reader revokes a rescoring it sees":      {principal: "reader-a", method: http.MethodDelete, path: "/api/v2/rescorings/" + w.rescoringA.ID},
			"a reader asks for a scan":                  {principal: "reader-a", method: http.MethodPost, path: "/api/v2/scan-tasks", body: `{"resources":[` + apiSelector(apiComponentA) + `]}`},
			"a reader changes a task it sees":           {principal: "reader-a", method: http.MethodPatch, path: "/api/v2/scan-tasks/" + strconv.FormatInt(w.taskA, 10), body: `{"priority":"low"}`},
			"a reader pushes a report":                  {principal: "reader-a", method: http.MethodPost, path: "/api/v2/scan-reports", body: w.pushed("trivy", 1)},
			"a scanner reads findings":                  {principal: "scanner-a", method: http.MethodPost, path: "/api/v2/findings/query", body: components},
			"a scanner lists resources":                 {principal: "scanner-a", method: http.MethodGet, path: "/api/v2/resources"},
			"a principal without any role lists":        {principal: "nobody", method: http.MethodGet, path: "/api/v2/scan-policies"},
			"a principal without any role sees no scan": {principal: "nobody", method: http.MethodGet, path: "/api/v2/scanners"},
		} {
			answer := w.do(call.principal, call.method, call.path, call.body)
			require.Equal(t, http.StatusForbidden, answer.Status, "%s: %s", name, answer.Body)
			assert.Equal(t, odgv2.ErrorCodePermissionDenied, answer.code(t), name)
		}
	})

	t.Run("what a principal sees only as a reader it may not change", func(t *testing.T) {
		// "mixed" reads a/x and writes b/y: for a write only the writer binding counts.
		for name, call := range map[string]apiCall{
			"deleting the policy":      {method: http.MethodDelete, path: "/api/v2/scan-policies/" + apiPolicyA},
			"revoking the rescoring":   {method: http.MethodDelete, path: "/api/v2/rescorings/" + w.rescoringA.ID},
			"changing the task":        {method: http.MethodPatch, path: "/api/v2/scan-tasks/" + strconv.FormatInt(w.taskA, 10), body: `{"priority":"low"}`},
			"deleting the task":        {method: http.MethodDelete, path: "/api/v2/scan-tasks/" + strconv.FormatInt(w.resolveA, 10)},
			"asking for a scan":        {method: http.MethodPost, path: "/api/v2/scan-tasks", body: `{"resources":[` + apiSelector(apiComponentA) + `]}`},
			"putting a policy for it":  {method: http.MethodPut, path: "/api/v2/scan-policies/a.x.mine", body: `{"tenant":"a/x","spec":` + spec + `}`},
			"a rescoring for all":      {method: http.MethodPost, path: "/api/v2/rescorings", body: `{"rescorings":[{"finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"` + apiCVE + `"},"scope":"global","severity":"NONE","comment":"for everybody"}]}`},
			"a rescoring for a tenant": {method: http.MethodPost, path: "/api/v2/rescorings", body: `{"rescorings":[{"tenant":"a/x","finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"` + apiCVE + `"},"scope":"global","severity":"NONE","comment":"for a/x"}]}`},
		} {
			answer := w.do("mixed", call.method, call.path, call.body)
			require.Equal(t, http.StatusForbidden, answer.Status, "%s: %s", name, answer.Body)
			assert.Equal(t, odgv2.ErrorCodePermissionDenied, answer.code(t), name)
		}
		assert.Nil(t, apiDecoded[odgv2.ScanPolicy](t, w.do("", http.MethodGet, "/api/v2/scan-policies/"+apiPolicyA, "").Body).DeletedAt)
	})

	t.Run("a policy keeps its tenant, and a writer acts in its own", func(t *testing.T) {
		// The id of a policy says whose it is: the policy of another tenant cannot even
		// be named with one's own.
		moved := w.do("writer-a", http.MethodPut, "/api/v2/scan-policies/"+apiPolicyB, `{"tenant":"a/x","spec":`+spec+`}`)
		require.Equal(t, http.StatusBadRequest, moved.Status, "%s", moved.Body)
		assert.Equal(t, odgv2.ErrorCodeInvalidArgument, moved.code(t))
		assert.Equal(t, apiTenantB, apiDecoded[odgv2.ScanPolicy](t, w.do("", http.MethodGet, "/api/v2/scan-policies/"+apiPolicyB, "").Body).Tenant)
		// A policy that was stored before ids were tied to tenants keeps its tenant too:
		// the answer says that the id is taken, and no more.
		_, _, err := w.store.PutPolicy(ctx, store.PolicyInput{ID: "a.x.old", Tenant: "c/z", Spec: []byte(spec)})
		require.NoError(t, err)
		taken := w.do("writer-a", http.MethodPut, "/api/v2/scan-policies/a.x.old", `{"tenant":"a/x","spec":`+spec+`}`)
		require.Equal(t, http.StatusConflict, taken.Status, "%s", taken.Body)
		assert.Equal(t, odgv2.ErrorCodeConflict, taken.code(t))
		assert.NotContains(t, string(taken.Body), "c/z", "whose it is stays unsaid")

		answer := w.do("mixed", http.MethodDelete, "/api/v2/scan-policies/"+apiPolicyB, "")
		require.Equal(t, http.StatusNoContent, answer.Status, "%s", answer.Body)
		deleted := apiDecoded[odgv2.ScanPolicyList](t, w.do("mixed", http.MethodGet, "/api/v2/scan-policies?include_deleted=true&tenant="+url.QueryEscape(apiTenantB), "").Body).Policies
		require.Len(t, deleted, 1)
		assert.NotNil(t, deleted[0].DeletedAt)
		assert.Equal(t, []string{apiComponentA, apiComponentB}, seen("mixed"), "what a deleted policy once selected stays visible to its tenant")

		revoked := w.do("mixed", http.MethodDelete, "/api/v2/rescorings/"+w.rescoringB.ID, "")
		require.Equal(t, http.StatusOK, revoked.Status, "%s", revoked.Body)
		events := apiDecoded[odgv2.EventList](t, w.do("", http.MethodGet, "/api/v2/events?kind=rescoring.revoked&kind=scan_policy.deleted", "").Body).Events
		require.Len(t, events, 2)
		for _, event := range events {
			assert.Equal(t, "mixed", event.Actor, "the history names who did it")
			assert.Equal(t, apiTenantB, event.Tenant)
		}
	})
}
