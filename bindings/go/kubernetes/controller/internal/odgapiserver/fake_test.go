package odgapiserver

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// testCluster is the cluster id of the server under test.
	testCluster = "prod"
	// serverIdentity is what the server under test presents to the service. No answer
	// to a Kubernetes client may ever contain it.
	serverIdentity = "identity-of-the-aggregated-api-server"
)

// seen is a request the fake service received.
type seen struct {
	Method, Path string
	Query        url.Values
	Body         string
}

// fakeReport is a report of the fake service, with what its list filters by.
type fakeReport struct {
	tenant, policyID, originCluster, originName string
	id                                          int64
	// open findings of the usage, as queryFindings returns them.
	findings int
	// clusterUID is the cluster_uid of the origin of the policy, when it has one.
	clusterUID string
	// linkError makes the report one of a resource that is not linked to its artifact.
	linkError string
}

// fakeTask is a task of the fake service.
type fakeTask struct {
	id                   int64
	kind, scanner, state string
}

// fakeOperation is an operation of the fake service.
type fakeOperation struct {
	id          int64
	kind, state string
}

// fakeService answers the operations of /api/v2 the aggregated API server uses with
// canned JSON, as the service would write it. It is asked through the generated client,
// so what the server makes of an answer is what it makes of the contract.
type fakeService struct {
	server *httptest.Server

	mu         sync.Mutex
	requests   []seen
	reports    []fakeReport
	tasks      []fakeTask
	operations []fakeOperation
	scanners   []string
	// override, when it returns true, has answered the request instead of the fake.
	override func(w http.ResponseWriter, r *http.Request) bool
}

// newFakeService starts a fake service with a little of everything.
func newFakeService(t *testing.T) *fakeService {
	t.Helper()
	f := &fakeService{
		reports: []fakeReport{
			{tenant: "prod/team-a", policyID: "prod.team-a.app", originCluster: "prod", originName: "app", id: 7, findings: 3},
			{tenant: "prod/team-a", policyID: "prod.team-a.web.frontend", originCluster: "prod", originName: "web.frontend", id: 8},
			{tenant: "prod/team-b", policyID: "prod.team-b.app", originCluster: "prod", originName: "app", id: 9, findings: 1},
		},
		tasks: []fakeTask{
			{id: 100, kind: "content", scanner: "trivy", state: "pending"},
			{id: 101, kind: "match", scanner: "trivy", state: "failed"},
			{id: 102, kind: "match", scanner: "grype", state: "running"},
			{id: 103, kind: "resolve", scanner: "", state: "failed"},
		},
		operations: []fakeOperation{
			{id: 3, kind: "rematch_wave", state: "running"},
			{id: 2, kind: "rematch_wave", state: "superseded"},
			{id: 1, kind: "triage_policy_activation", state: "succeeded"},
		},
		scanners: []string{"trivy", "grype"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/resource-reports", f.listReports)
	mux.HandleFunc("GET /api/v2/resource-reports/{policy}/{id}", f.getReport)
	mux.HandleFunc("POST /api/v2/findings/query", f.queryFindings)
	mux.HandleFunc("GET /api/v2/scan-tasks", f.listTasks)
	mux.HandleFunc("GET /api/v2/scan-tasks/{id}", f.getTask)
	mux.HandleFunc("GET /api/v2/scanners", f.listScanners)
	mux.HandleFunc("GET /api/v2/operations", f.listOperations)
	mux.HandleFunc("GET /api/v2/operations/{id}", f.getOperation)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, seen{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: string(body)})
		override := f.override
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+serverIdentity {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "the request carries no valid token")
			return
		}
		if override != nil && override(w, r) {
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// noRetries is the HTTP configuration of the clients of the tests: an answer of the
// fake is the answer, at once. By default the client asks a failing service again
// several times, with pauses, before it reports the failure.
const noRetries = "retry: {maxRetries: -1}"

// client returns the client the binary builds, with the identity of the server.
func (f *fakeService) client(t *testing.T) odgv2.ClientWithResponsesInterface {
	t.Helper()
	return f.clientWith(t, noRetries, staticCredentials{identityv1.CredentialBearerToken: serverIdentity})
}

// anonymousClient returns a client without credentials, which the fake refuses as the
// service refuses a request without token.
func (f *fakeService) anonymousClient(t *testing.T) odgv2.ClientWithResponsesInterface {
	t.Helper()
	return f.clientWith(t, noRetries, nil)
}

// clientWith returns a client with the given body of an http.config.ocm.software entry.
func (f *fakeService) clientWith(t *testing.T, httpConfig string, creds credentials.Resolver) odgv2.ClientWithResponsesInterface {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(
		"type: generic.config.ocm.software/v1\nconfigurations:\n  - type: http.config.ocm.software/v1alpha1\n    "+httpConfig+"\n"), &generic))
	client, err := apiclient.New(t.Context(), &clientv1alpha1.Config{Endpoint: f.server.URL, ClusterID: testCluster}, &generic, creds, "odg-apiserver-test")
	require.NoError(t, err)
	return client
}

// answerWith makes the fake answer every request with the given status, headers and
// error of the contract until the test ends.
func (f *fakeService) answerWith(t *testing.T, status int, header http.Header, code, message string) {
	t.Helper()
	f.setOverride(func(w http.ResponseWriter, _ *http.Request) bool {
		for name, values := range header {
			w.Header()[name] = values
		}
		if code == "" {
			// What a proxy in front of the service answers.
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "<html>"+http.StatusText(status)+"</html>")
			return true
		}
		writeError(w, status, code, message)
		return true
	})
	t.Cleanup(func() { f.setOverride(nil) })
}

func (f *fakeService) setOverride(override func(w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.override = override
}

// taken returns the requests received since the last call.
func (f *fakeService) taken() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

// staticCredentials resolves every identity to the same properties.
type staticCredentials map[string]string

func (c staticCredentials) Resolve(context.Context, ocmruntime.Identity) (ocmruntime.Typed, error) {
	return &credentialsv1.DirectCredentials{Properties: c}, nil
}

var _ credentials.Resolver = staticCredentials(nil)

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message))
}

// page cuts one page out of n entries: the token is the index of its first entry.
func page(w http.ResponseWriter, r *http.Request, n int) (from, to int, next string, ok bool) {
	size := 50
	if raw := r.URL.Query().Get("page_size"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 500 {
			writeError(w, http.StatusBadRequest, "invalid_argument", "page_size must be between 1 and 500")
			return 0, 0, "", false
		}
		size = parsed
	}
	if raw := r.URL.Query().Get("page_token"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > n {
			writeError(w, http.StatusBadRequest, "invalid_argument", "invalid page_token")
			return 0, 0, "", false
		}
		from = parsed
	}
	to = min(from+size, n)
	if to < n {
		next = strconv.Itoa(to)
	}
	return from, to, next, true
}

func (f *fakeService) listReports(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if !query.Has("policy_id") && !query.Has("tenant") && !query.Has("origin_cluster") {
		writeError(w, http.StatusBadRequest, "invalid_argument", "at least one of policy_id, tenant and origin_cluster is required")
		return
	}
	var selected []fakeReport
	for _, report := range f.reports {
		if (query.Has("tenant") && report.tenant != query.Get("tenant")) ||
			(query.Has("policy_id") && report.policyID != query.Get("policy_id")) ||
			(query.Has("origin_cluster") && report.originCluster != query.Get("origin_cluster")) ||
			(query.Has("origin_name") && report.originName != query.Get("origin_name")) {
			continue
		}
		selected = append(selected, report)
	}
	from, to, next, ok := page(w, r, len(selected))
	if !ok {
		return
	}
	entries := make([]string, 0, to-from)
	for _, report := range selected[from:to] {
		entries = append(entries, report.json())
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"reports":[%s],"next_page_token":%q}`, strings.Join(entries, ","), next))
}

func (f *fakeService) getReport(w http.ResponseWriter, r *http.Request) {
	for _, report := range f.reports {
		if report.policyID == r.PathValue("policy") && strconv.FormatInt(report.id, 10) == r.PathValue("id") {
			writeJSON(w, http.StatusOK, `{"report":`+report.json()+`}`)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "the scan policy does not select the resource")
}

// json writes the report as the service does.
func (r fakeReport) json() string {
	namespace := r.tenant[strings.IndexByte(r.tenant, '/')+1:]
	origin := `{}`
	if r.originCluster != "" {
		origin = fmt.Sprintf(`{"cluster":%q,"namespace":%q,"name":%q}`, r.originCluster, namespace, r.originName)
		if r.clusterUID != "" {
			origin = fmt.Sprintf(`{"cluster":%q,"cluster_uid":%q,"namespace":%q,"name":%q}`, r.originCluster, r.clusterUID, namespace, r.originName)
		}
	}
	if r.linkError != "" {
		// As the service writes a resource its tenant may not read: no digest, no scan
		// state, no task, nothing open.
		return fmt.Sprintf(`{
  "policy_id": %[1]q, "tenant": %[2]q, "origin": %[3]s, "resource_id": %[4]d,
  "resource": {
    "id": %[4]d,
    "resource": {
      "tenant": %[2]q, "component_name": "example.org/app", "component_version": "1.2.0", "kind": "resource",
      "name": "secret", "version": "1.2.0", "type": "ociImage", "extra_identity": {}
    },
    "link_error": %[5]q,
    "policies": [%[1]q], "last_scans": [], "summary": [],
    "first_seen_at": "2026-11-29T08:00:00Z", "last_seen_at": "2026-11-30T09:30:00Z"
  },
  "tasks": [],
  "open": 0, "worst_severity": "CLEAN", "worst_severity_value": 0, "earliest_due_date": null
}`, r.policyID, r.tenant, origin, r.id, r.linkError)
	}
	return fmt.Sprintf(`{
  "policy_id": %[1]q, "tenant": %[2]q, "origin": %[3]s, "resource_id": %[4]d,
  "resource": {
    "id": %[4]d,
    "resource": {
      "tenant": %[2]q, "component_name": "example.org/app", "component_version": "1.2.0", "kind": "resource",
      "name": "img", "version": "1.2.0", "type": "ociImage", "extra_identity": {"architecture": "amd64"},
      "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
    },
    "policies": [%[1]q],
    "last_scans": [
      {"scanner": "grype", "status": "failed", "finished_at": "2026-11-30T09:00:00Z", "succeeded_at": null, "db_updated_at": null, "platforms": []},
      {"scanner": "trivy", "status": "succeeded", "finished_at": "2026-11-30T10:00:00Z", "succeeded_at": "2026-11-30T10:00:00Z",
       "db_updated_at": "2026-11-30T06:00:00Z", "platforms": ["linux/amd64", "linux/arm64"]}
    ],
    "summary": [{"type": "finding/vulnerability", "datasource": "trivy", "severity": "CRITICAL", "open": 3}],
    "first_seen_at": "2026-11-29T08:00:00Z", "last_seen_at": "2026-11-30T09:30:00Z"
  },
  "tasks": [
    {"id": 101, "kind": "match", "scanner": "trivy", "state": "pending", "attempts": 0, "not_before": "2026-11-30T11:00:00Z"},
    {"id": 102, "kind": "content", "scanner": "grype", "state": "failed", "attempts": 5, "not_before": "2026-11-30T09:00:00Z", "last_error": "scanner failed"}
  ],
  "open": 3, "worst_severity": "CRITICAL", "worst_severity_value": 8, "earliest_due_date": "2026-12-29"
}`, r.policyID, r.tenant, origin, r.id)
}

func (f *fakeService) queryFindings(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ResourceIDs []int64 `json:"resource_ids"`
		Tenant      *string `json:"tenant"`
		PageSize    int     `json:"page_size"`
	}
	if err := json.UnmarshalRead(r.Body, &request); err != nil || len(request.ResourceIDs) != 1 || request.Tenant == nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", "one resource id and a tenant are expected")
		return
	}
	var entries []string
	next := ""
	for _, report := range f.reports {
		if report.id != request.ResourceIDs[0] || report.tenant != *request.Tenant {
			continue
		}
		for i := range report.findings {
			if i == request.PageSize {
				next = strconv.Itoa(i)
				break
			}
			rescoring, external, due := "null", "null", `"2026-12-29"`
			if i == 1 {
				rescoring, due = `"0d9c7a52-0000-4000-8000-000000000001"`, "null"
			}
			if i == 2 {
				external = `{"source": "blackduck", "status": "NOT_AFFECTED", "meaning": "not_affected", "automated": false, "applied": true,
				  "observed_at": "2026-11-30T10:00:00Z", "source_updated_at": null}`
			}
			entries = append(entries, fmt.Sprintf(`{
  "id": %[1]d, "resource_id": %[2]d,
  "resource": {"tenant": %[3]q, "kind": "resource", "name": "img", "type": "ociImage"},
  "type": "finding/vulnerability", "datasource": "trivy", "key": "openssl|1.1.1|CVE-2024-%04[1]d",
  "platforms": ["linux/amd64"], "state": "open",
  "severity": "CRITICAL", "severity_value": 8, "effective_severity": "HIGH", "effective_severity_value": 4,
  "discovered_at": "2026-11-29", "due_date": %[4]s, "rescoring_id": %[5]s, "external_assessment": %[6]s,
  "triage_policy": "abc", "first_seen_at": "2026-11-29T08:00:00Z", "last_seen_at": "2026-11-30T10:00:00Z", "resolved_at": null,
  "data": {"cve": "CVE-2024-%04[1]d"}
}`, i+1, report.id, report.tenant, due, rescoring, external))
		}
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"findings":[%s],"next_page_token":%q}`, strings.Join(entries, ","), next))
}

func (f *fakeService) listTasks(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var selected []fakeTask
	for _, task := range f.tasks {
		if (query.Has("state") && !slices.Contains(query["state"], task.state)) ||
			(query.Has("kind") && task.kind != query.Get("kind")) ||
			(query.Has("scanner") && task.scanner != query.Get("scanner")) {
			continue
		}
		selected = append(selected, task)
	}
	from, to, next, ok := page(w, r, len(selected))
	if !ok {
		return
	}
	entries := make([]string, 0, to-from)
	for _, task := range selected[from:to] {
		entries = append(entries, task.json())
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"tasks":[%s],"next_page_token":%q}`, strings.Join(entries, ","), next))
}

func (f *fakeService) getTask(w http.ResponseWriter, r *http.Request) {
	for _, task := range f.tasks {
		if strconv.FormatInt(task.id, 10) == r.PathValue("id") {
			writeJSON(w, http.StatusOK, `{"task":`+task.json()+`}`)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "the task does not exist")
}

func (t fakeTask) json() string {
	digest := `"digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",`
	lease := `"lease_expires_at": null`
	if t.kind == "resolve" {
		digest = ""
	}
	if t.state == "running" {
		lease = `"lease_owner": "dispatcher-1", "lease_expires_at": "2026-11-30T10:05:00Z"`
	}
	lastError := ""
	if t.state == "failed" {
		lastError = `"last_error": "scanner failed",`
	}
	return fmt.Sprintf(`{
  "id": %[1]d, "kind": %[2]q, "scanner": %[3]q, "state": %[4]q, %[5]s %[6]s
  "mode": "binary", "priority": "high", "cause": "expansion", "attempts": 2, "rerun": false,
  "enqueued_at": "2026-11-30T09:00:00Z", "not_before": "2026-11-30T09:00:00Z", %[7]s,
  "resource_id": 7,
  "resource": {"tenant": "prod/team-a", "component_name": "example.org/app", "component_version": "1.2.0", "kind": "resource",
               "name": "img", "version": "1.2.0", "type": "ociImage"}
}`, t.id, t.kind, t.scanner, t.state, digest, lastError, lease)
}

func (f *fakeService) listScanners(w http.ResponseWriter, _ *http.Request) {
	entries := make([]string, 0, len(f.scanners))
	for i, name := range f.scanners {
		entries = append(entries, fmt.Sprintf(`{
  "name": %[1]q, "endpoint": "http://%[1]s-scanner:8080", "healthy": %[2]t, "version": "0.76.2",
  "checked_at": "2026-11-30T10:00:00Z", "succeeded_at": "2026-11-30T10:00:00Z", "db_updated_at": "2026-11-30T06:00:00Z",
  "finding_types": ["finding/vulnerability"], "change_feed": false, "change_feed_checked_at": null,
  "pending": %[3]d, "running": 1, "waiting": 0, "failed": 2
}`, name, i == 0, 10*(i+1)))
	}
	writeJSON(w, http.StatusOK, `{"scanners":[`+strings.Join(entries, ",")+`]}`)
}

func (f *fakeService) listOperations(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var selected []fakeOperation
	for _, operation := range f.operations {
		if (query.Has("state") && !slices.Contains(query["state"], operation.state)) ||
			(query.Has("kind") && !slices.Contains(query["kind"], operation.kind)) {
			continue
		}
		selected = append(selected, operation)
	}
	from, to, next, ok := page(w, r, len(selected))
	if !ok {
		return
	}
	entries := make([]string, 0, to-from)
	for _, operation := range selected[from:to] {
		entries = append(entries, operation.json())
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"operations":[%s],"next_page_token":%q}`, strings.Join(entries, ","), next))
}

func (f *fakeService) getOperation(w http.ResponseWriter, r *http.Request) {
	for _, operation := range f.operations {
		if strconv.FormatInt(operation.id, 10) == r.PathValue("id") {
			writeJSON(w, http.StatusOK, `{"operation":`+operation.json()+`}`)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "the operation does not exist")
}

func (o fakeOperation) json() string {
	total, finished := "null", "null"
	if o.state != "running" {
		total, finished = "120", `"2026-11-30T10:30:00Z"`
	}
	return fmt.Sprintf(`{
  "id": %[1]d, "kind": %[2]q, "subject": "trivy", "state": %[3]q, "processed": 120, "total": %[4]s, "actor": "system",
  "created_at": "2026-11-30T10:00:00Z", "started_at": "2026-11-30T10:00:01Z", "finished_at": %[5]s
}`, o.id, o.kind, o.state, total, finished)
}
