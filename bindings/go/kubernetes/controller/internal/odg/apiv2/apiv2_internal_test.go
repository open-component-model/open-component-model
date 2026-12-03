package apiv2

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// request sends a request to a handler and returns the status and the body of the answer.
func request(t *testing.T, handler http.Handler, method, path, body string) (int, string) {
	t.Helper()
	var content io.Reader
	if body != "" {
		content = strings.NewReader(body)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), method, path, content))
	return recorder.Code, recorder.Body.String()
}

// failure reads the Error of the contract from the body of an answer.
func failure(t *testing.T, body string) odgv2.ErrorDetail {
	t.Helper()
	var answer odgv2.Error
	require.NoError(t, json.Unmarshal([]byte(body), &answer, json.RejectUnknownMembers(true)), "the answer is no Error: %s", body)
	require.NotEmpty(t, answer.Error.Message)
	return answer.Error
}

// api returns the API on services that are never reached: the requests of these tests
// are answered before a service is asked. With authenticated set every request is the
// anonymous administrator, as the middleware of a service without authentication makes
// it; otherwise nobody authenticated it.
func api(t *testing.T, authenticated bool) http.Handler {
	t.Helper()
	built, err := NewAPI(Options{Services: &service.Services{}})
	require.NoError(t, err)
	if !authenticated {
		return built.Handler()
	}
	return as(auth.Anonymous(), built.Handler())
}

// as serves requests as a principal.
func as(principal auth.Principal, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func TestNewAPINeedsServices(t *testing.T) {
	_, err := NewAPI(Options{})
	require.ErrorContains(t, err, "the services are required")
	_, err = Services(nil)
	require.ErrorContains(t, err, "incomplete")
}

// operations returns the method and path pattern of every operation of the contract.
func operations(t *testing.T) []string {
	t.Helper()
	var patterns []string
	path := ""
	for _, line := range strings.Split(string(odgv2.Spec), "\n") {
		switch {
		case strings.HasPrefix(line, "  /api/v2/"):
			path = strings.TrimSuffix(strings.TrimSpace(line), ":")
		case path != "" && regexp.MustCompile(`^    (get|put|post|patch|delete):$`).MatchString(line):
			patterns = append(patterns, strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(line), ":"))+" "+path)
		case strings.HasPrefix(line, "components:"):
			path = ""
		}
	}
	require.Len(t, patterns, 31)
	return patterns
}

// TestEveryOperationNeedsAPrincipal pins that no route of the contract is served to a
// request nobody authenticated, and that the contract itself is.
func TestEveryOperationNeedsAPrincipal(t *testing.T) {
	handler := api(t, false)
	for _, pattern := range operations(t) {
		method, path, _ := strings.Cut(pattern, " ")
		// Path parameters: a number where the contract wants one, a name elsewhere.
		path = strings.NewReplacer("{id}/retry", "1/retry", "scan-tasks/{id}", "scan-tasks/1", "operations/{id}", "operations/1",
			"scans/{id}", "scans/1", "{policy_id}/{resource_id}", "app/1", "{id}", "app", "{digest}", "sha256:00", "{hash}", "00").Replace(path)
		// What the generated code wants of the query before a handler sees the request.
		switch {
		case strings.HasSuffix(path, "/export"):
			path += "?format=sarif"
		case strings.HasSuffix(path, "/scan-reports/sarif"):
			path += "?scanner=codescan&digest=sha256:00"
		}
		status, body := request(t, handler, method, path, `{}`)
		require.Equal(t, http.StatusUnauthorized, status, "%s: %s", pattern, body)
		assert.Equal(t, odgv2.ErrorCodeUnauthenticated, failure(t, body).Code, pattern)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, PathSpec, nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, odgv2.Spec, recorder.Body.Bytes(), "the contract is served byte for byte")
	assert.Equal(t, "application/yaml", recorder.Header().Get("Content-Type"))
}

func TestThePrincipalOfTheContextWins(t *testing.T) {
	built, err := NewAPI(Options{Services: &service.Services{}})
	require.NoError(t, err)
	// A principal without any role is refused by the services; here it only shows that
	// the handler found it: the request gets past the 401.
	recorder := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(auth.WithPrincipal(t.Context(), auth.Principal{Subject: "someone"}), http.MethodGet, "/api/v2/scan-policies?page_size=0", nil)
	built.Handler().ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusBadRequest, recorder.Code, "%s", recorder.Body)
}

// TestRequestsAreCheckedBeforeAnythingIsAsked walks what the handlers check themselves:
// what generated code does not, and what needs no service to refuse.
func TestRequestsAreCheckedBeforeAnythingIsAsked(t *testing.T) {
	handler := api(t, true)
	spec := `{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app"}`
	rescoring := func(member string) string {
		return `{"rescorings":[{"finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"CVE-1"},"scope":"global","severity":"NONE","comment":"c"` + member + `}]}`
	}
	for name, tt := range map[string]struct {
		method, path, body string
		want               string
	}{
		"a page size of zero":             {http.MethodGet, "/api/v2/scan-policies?page_size=0", "", "page_size must be between 1 and 500"},
		"a page size above the maximum":   {http.MethodGet, "/api/v2/resources?page_size=501", "", "page_size must be between 1 and 500"},
		"a page size that is no number":   {http.MethodGet, "/api/v2/rescorings?page_size=many", "", "page_size"},
		"a page size in a body":           {http.MethodPost, "/api/v2/findings/query", `{"policy_id":"app","page_size":0}`, "page_size must be between 1 and 500"},
		"a boolean that is none":          {http.MethodGet, "/api/v2/scan-policies?include_deleted=maybe", "", "include_deleted"},
		"a time that is none":             {http.MethodGet, "/api/v2/events?from=yesterday", "", "from"},
		"a revision that is no number":    {http.MethodGet, "/api/v2/scan-policies?since_revision=x", "", "since_revision"},
		"a task id that is no number":     {http.MethodGet, "/api/v2/scan-tasks/first", "", "id"},
		"an operation id that is none":    {http.MethodGet, "/api/v2/operations/first", "", "id"},
		"a resource id that is none":      {http.MethodGet, "/api/v2/resource-reports/app/first", "", "resource_id"},
		"an unknown task kind":            {http.MethodGet, "/api/v2/scan-tasks?kind=download", "", `kind "download"`},
		"an unknown task state":           {http.MethodGet, "/api/v2/scan-tasks?state=pending&state=done", "", `state "done"`},
		"an unknown operation kind":       {http.MethodGet, "/api/v2/operations?kind=cleanup", "", `kind "cleanup"`},
		"an unknown operation state":      {http.MethodGet, "/api/v2/operations?state=done", "", `state "done"`},
		"no body":                         {http.MethodPut, "/api/v2/scan-policies/app", "", "a request body is required"},
		"a body that is no JSON":          {http.MethodPut, "/api/v2/scan-policies/app", `{"spec":`, "not what the contract describes"},
		"a member the contract lacks":     {http.MethodPut, "/api/v2/scan-policies/app", `{"spec":` + spec + `,"owner":"me"}`, "owner"},
		"a nested member it lacks":        {http.MethodPut, "/api/v2/scan-policies/app", `{"spec":{"repository":{},"component":"c","platform":"linux/amd64"}}`, "platform"},
		"a member given twice":            {http.MethodPut, "/api/v2/scan-policies/app", `{"tenant":"a","tenant":"b","spec":` + spec + `}`, "tenant"},
		"two documents":                   {http.MethodPut, "/api/v2/scan-policies/app", `{"spec":` + spec + `} {}`, "not what the contract describes"},
		"a member of the wrong type":      {http.MethodPost, "/api/v2/findings/query", `{"policy_id":7}`, "not what the contract describes"},
		"a date that is none":             {http.MethodPost, "/api/v2/findings/query", `{"policy_id":"app","due_before":"soon"}`, "not what the contract describes"},
		"an unknown scope":                {http.MethodPost, "/api/v2/rescorings", strings.Replace(rescoring(""), `"global"`, `"universe"`, 1), `rescorings[0]: scope "universe"`},
		"an unknown kind of artefact":     {http.MethodPost, "/api/v2/rescorings", rescoring(`,"resource":{"kind":"binary"}`), `resource.kind "binary"`},
		"a subject that is no object":     {http.MethodPost, "/api/v2/rescorings", strings.Replace(rescoring(""), `{"package_name":"openssl","cve":"CVE-1"}`, `"CVE-1"`, 1), "subject is required"},
		"a rescoring without subject":     {http.MethodPost, "/api/v2/rescorings", `{"rescorings":[{"finding_type":"finding/vulnerability","scope":"global","severity":"NONE","comment":"c"}]}`, "subject is required"},
		"a negative processing time":      {http.MethodPost, "/api/v2/rescorings", rescoring(`,"allowed_processing_time_seconds":-1`), "allowed_processing_time_seconds"},
		"a processing time beyond time":   {http.MethodPost, "/api/v2/rescorings", rescoring(`,"allowed_processing_time_seconds":9223372036854775807`), "allowed_processing_time_seconds"},
		"an unknown priority":             {http.MethodPost, "/api/v2/scan-tasks", `{"resources":[{"name":"img","type":"ociImage"}],"priority":"urgent"}`, `priority "urgent"`},
		"an unknown mode":                 {http.MethodPost, "/api/v2/scan-tasks", `{"resources":[{"name":"img","type":"ociImage"}],"mode":"source"}`, `mode "source"`},
		"a task update without priority":  {http.MethodPatch, "/api/v2/scan-tasks/1", `{}`, "priority is required"},
		"a task update to no priority":    {http.MethodPatch, "/api/v2/scan-tasks/1", `{"priority":"urgent"}`, "priority is required"},
		"a report without results":        {http.MethodPost, "/api/v2/scan-reports", `{"scanner":"trivy","digest":"sha256:00","report":{"target":"sbom","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:00:01Z","results":[]}}`, "report:"},
		"a report for no kind of target":  {http.MethodPost, "/api/v2/scan-reports", `{"scanner":"trivy","digest":"sha256:00","report":{"target":"disk","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:00:01Z","results":[{}]}}`, "report:"},
		"a report with an unknown member": {http.MethodPost, "/api/v2/scan-reports", `{"scanner":"trivy","digest":"sha256:00","findings":[]}`, "findings"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := request(t, handler, tt.method, tt.path, tt.body)
			require.Equal(t, http.StatusBadRequest, status, "%s", body)
			detail := failure(t, body)
			assert.Equal(t, odgv2.ErrorCodeInvalidArgument, detail.Code)
			assert.Contains(t, detail.Message, tt.want)
		})
	}
}

func TestABodyIsReadToItsEndAndBounded(t *testing.T) {
	handler := api(t, true)
	body := `{"policy_id":"` + strings.Repeat("a", maxBody) + `"}`
	status, answer := request(t, handler, http.MethodPost, "/api/v2/findings/query", body)
	require.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, failure(t, answer).Message, fmt.Sprintf("larger than %d bytes", maxBody))

	// The handler reads everything the caller sends before it answers, also when the
	// first bytes already say that the request is wrong.
	reader := &countingReader{Reader: strings.NewReader(`{"owner":"me","padding":"` + strings.Repeat("x", 1<<16) + `"}`)}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v2/scan-policies/app", reader))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.True(t, reader.done, "the body was read to its end")
}

type countingReader struct {
	io.Reader

	done bool
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		r.done = true
	}
	return n, err
}

// TestALargeBodyIsDecodedWhileItIsRead pins the reading of a pushed report: bounded,
// strict, and to its end when it is taken.
func TestALargeBodyIsDecodedWhileItIsRead(t *testing.T) {
	type document struct {
		Name string `json:"name"`
	}
	read := func(body string, limit int64) (bool, document, int, string) {
		var decoded document
		recorder := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v2/scan-reports", strings.NewReader(body))
		ok := decodeStream(recorder, request, limit, &decoded)
		return ok, decoded, recorder.Code, recorder.Body.String()
	}

	ok, decoded, _, _ := read(`{"name":"report"}`+"\n", 1<<10)
	require.True(t, ok)
	assert.Equal(t, "report", decoded.Name)

	for name, tt := range map[string]struct {
		body string
		want string
	}{
		"a body beyond the limit":     {`{"name":"` + strings.Repeat("a", 1<<10) + `"}`, "larger than 1024 bytes"},
		"no body":                     {``, "a request body is required"},
		"a member the contract lacks": {`{"name":"a","owner":"me"}`, "owner"},
		"a member given twice":        {`{"name":"a","name":"b"}`, "not what the contract describes"},
		"two documents":               {`{"name":"a"} {"name":"b"}`, "not what the contract describes"},
		"a document that is cut":      {`{"name":`, "not what the contract describes"},
	} {
		t.Run(name, func(t *testing.T) {
			ok, _, status, body := read(tt.body, 1<<10)
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, status, "%s", body)
			assert.Contains(t, failure(t, body).Message, tt.want)
		})
	}
}

// TestPushedReportsAreTakenAFewAtATime pins who is refused before a report is read, and
// that no more reports are held in memory than the contract says.
func TestPushedReportsAreTakenAFewAtATime(t *testing.T) {
	built, err := NewAPI(Options{Services: &service.Services{}})
	require.NoError(t, err)
	const report = `{"scanner":"trivy","digest":"sha256:00","report":{"target":"disk","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:00:01Z","results":[{}]}}`

	bound, err := auth.NewBinding("scanner", "prod/.*")
	require.NoError(t, err)
	writer, err := auth.NewBinding("writer")
	require.NoError(t, err)
	for name, principal := range map[string]auth.Principal{
		"a scanner of some tenants": {Subject: "scanner", Bindings: []auth.Binding{bound}},
		"a writer of every tenant":  {Subject: "writer", Bindings: []auth.Binding{writer}},
	} {
		// The body is not read: a reader that fails proves it.
		recorder := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v2/scan-reports", failingReader{})
		as(principal, built.Handler()).ServeHTTP(recorder, request)
		require.Equal(t, http.StatusForbidden, recorder.Code, "%s: %s", name, recorder.Body)
		assert.Equal(t, odgv2.ErrorCodePermissionDenied, failure(t, recorder.Body.String()).Code, name)
	}

	handler := as(auth.Anonymous(), built.Handler())
	for range MaxConcurrentReports {
		built.reports <- struct{}{}
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v2/scan-reports", failingReader{}))
	require.Equal(t, http.StatusTooManyRequests, recorder.Code, "%s", recorder.Body)
	assert.Equal(t, odgv2.ErrorCodeBusy, failure(t, recorder.Body.String()).Code)
	assert.Equal(t, "30", recorder.Header().Get("Retry-After"))

	// A report that is done makes room, whatever became of it.
	<-built.reports
	status, body := request(t, handler, http.MethodPost, "/api/v2/scan-reports", report)
	require.Equal(t, http.StatusBadRequest, status, "%s", body)
	assert.Len(t, built.reports, MaxConcurrentReports-1, "the place of a report that was refused is free again")
}

// failingReader is a body nobody may read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("the body was read")
}

func TestFailAnswersWithTheKindOfTheError(t *testing.T) {
	for name, tt := range map[string]struct {
		err     error
		status  int
		code    odgv2.ErrorCode
		message string
	}{
		"invalid":   {&service.Error{Kind: service.ErrInvalidArgument, Message: "comment is required"}, http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, "comment is required"},
		"denied":    {&service.Error{Kind: service.ErrPermissionDenied, Message: "no role permits it"}, http.StatusForbidden, odgv2.ErrorCodePermissionDenied, "no role permits it"},
		"not found": {&service.Error{Kind: service.ErrNotFound, Message: "task 7 does not exist"}, http.StatusNotFound, odgv2.ErrorCodeNotFound, "task 7 does not exist"},
		"conflict":  {fmt.Errorf("retrying: %w", &service.Error{Kind: service.ErrConflict, Message: "task 7 has not failed"}), http.StatusConflict, odgv2.ErrorCodeConflict, "retrying: task 7 has not failed"},
		"a failure of the service says nothing about itself": {errors.New(`pq: relation "findings" does not exist`), http.StatusInternalServerError, odgv2.ErrorCodeInternal, "internal error"},
		"a store sentinel that got through is a failure":     {store.ErrNotFound, http.StatusInternalServerError, odgv2.ErrorCodeInternal, "internal error"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			fail(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/scan-tasks/7", nil), tt.err)
			require.Equal(t, tt.status, recorder.Code)
			assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			assert.Equal(t, odgv2.ErrorDetail{Code: tt.code, Message: tt.message}, failure(t, recorder.Body.String()))
		})
	}

	t.Run("a request that was given up is still answered", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		recorder := httptest.NewRecorder()
		fail(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v2/scans", nil), ctx.Err())
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	})
}

func TestPaging(t *testing.T) {
	page, err := paging(nil, nil)
	require.NoError(t, err)
	assert.Equal(t, store.Page{Size: 50}, page)
	page, err = paging(new(500), new("token"))
	require.NoError(t, err)
	assert.Equal(t, store.Page{Size: 500, Token: "token"}, page)
	page, err = paging(new(1), new(""))
	require.NoError(t, err)
	assert.Equal(t, store.Page{Size: 1}, page)
	for _, size := range []int{0, -1, 501} {
		_, err = paging(&size, nil)
		require.Error(t, err, size)
	}
}

// marshalled returns what an answer is written as.
func marshalled(t *testing.T, v any) string {
	t.Helper()
	body, err := plugins.MarshalJSON(v)
	require.NoError(t, err)
	return string(body)
}

// TestRequiredArraysAndObjectsAreNeverNull converts values with nothing in them and pins
// that what the contract requires is written as an empty array or object, and what it
// lets be null as null.
func TestRequiredArraysAndObjectsAreNeverNull(t *testing.T) {
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	policy, err := toPolicy(&store.Policy{ID: "app", Spec: []byte(`{"repository":{"type":"oci"},"component":"c"}`), Summary: []byte(`{}`), CreatedAt: at, UpdatedAt: at})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"app","tenant":"","origin":{},"spec":{"repository":{"type":"oci"},"component":"c"},"generation":0,"expanded_generation":0,"summary_generation":0,
		"last_expanded_at":null,"summary_revision":0,"created_at":"2026-11-30T12:00:00Z","updated_at":"2026-11-30T12:00:00Z","deleted_at":null}`, marshalled(t, policy))

	summarised, err := toPolicy(&store.Policy{
		ID: "app", Spec: []byte(`{"repository":{},"component":"c"}`),
		Summary: []byte(`{"resources":2,"artifacts":1,"scanned":1,"pending":0,"failed":0,"versions":[{"component":"c","version":"1","resources":2}]}`),
	})
	require.NoError(t, err)
	require.NotNil(t, summarised.Summary)
	body := marshalled(t, summarised)
	assert.Contains(t, body, `"findings":[]`, "a summary that was stored without its lists")
	assert.Contains(t, body, `"worst":[]`)
	assert.NotContains(t, body, "null,\"summary_revision", "sanity")

	_, err = toPolicy(&store.Policy{ID: "app", Spec: []byte(`[]`)})
	require.ErrorContains(t, err, `the stored spec of scan policy "app"`)

	tracked := marshalled(t, toTracked(&store.TrackedResource{Resource: store.Resource{ID: 7, Tenant: "prod/team-a", Resource: scan.Resource{Name: "img", Type: "ociImage", Kind: "resource"}}}))
	assert.JSONEq(t, `{"id":7,"resource":{"tenant":"prod/team-a","name":"img","type":"ociImage","kind":"resource"},"policies":[],"last_scans":[],"summary":[],
		"first_seen_at":"0001-01-01T00:00:00Z","last_seen_at":"0001-01-01T00:00:00Z"}`, tracked)
	refused := marshalled(t, toTracked(&store.TrackedResource{Resource: store.Resource{
		ID: 8, Tenant: "prod/team-a", LinkError: "location not allowed for the tenant", Resource: scan.Resource{Name: "img", Type: "ociImage", Kind: "resource"},
	}}))
	assert.JSONEq(t, `{"id":8,"resource":{"tenant":"prod/team-a","name":"img","type":"ociImage","kind":"resource"},"link_error":"location not allowed for the tenant",
		"policies":[],"last_scans":[],"summary":[],"first_seen_at":"0001-01-01T00:00:00Z","last_seen_at":"0001-01-01T00:00:00Z"}`, refused,
		"a usage that may not be linked says why, and one that may says nothing")

	state := marshalled(t, toScanState(&store.ArtifactScan{Scanner: "trivy", Status: store.ScanFailed, FinishedAt: at}))
	assert.JSONEq(t, `{"scanner":"trivy","status":"failed","finished_at":"2026-11-30T12:00:00Z","succeeded_at":null,"db_updated_at":null,"platforms":[]}`, state)

	finding := marshalled(t, toFinding(&service.Finding{Assessment: store.Assessment{
		ResourceID: 7, Resource: scan.Resource{Name: "img", Type: "ociImage"}, State: store.AssessmentOpen, DiscoveredAt: at,
		Finding: store.Finding{ID: 3, Type: scan.FindingTypeVulnerability, Datasource: "trivy", Key: "k", FirstSeenAt: at, LastSeenAt: at},
	}}))
	assert.JSONEq(t, `{"id":3,"resource_id":7,"resource":{"tenant":"","name":"img","type":"ociImage","kind":"resource"},"type":"finding/vulnerability","datasource":"trivy","key":"k",
		"platforms":[],"state":"open","severity":"","severity_value":0,"effective_severity":"","effective_severity_value":0,"discovered_at":"2026-11-30",
		"due_date":null,"rescoring_id":null,"external_assessment":null,"source_writeback":null,"triage_policy":"","first_seen_at":"2026-11-30T12:00:00Z",
		"last_seen_at":"2026-11-30T12:00:00Z","resolved_at":null,"data":{}}`, finding)

	desired := marshalled(t, toFinding(&service.Finding{Writeback: &store.SourceWriteback{DesiredStatus: "NEW"}}).SourceWriteback)
	assert.JSONEq(t, `{"desired_status":"NEW","written_status":null,"written_at":null}`, desired, "nothing was written yet")
	written := marshalled(t, toFinding(&service.Finding{Writeback: &store.SourceWriteback{
		DesiredStatus: "NOT_AFFECTED", WrittenStatus: "", WrittenAt: &at, Result: scan.AssessmentFailed, LastError: "refused",
	}}).SourceWriteback)
	assert.JSONEq(t, `{"desired_status":"NOT_AFFECTED","written_status":"","written_at":"2026-11-30T12:00:00Z","error":"refused"}`, written,
		"a status that was written may be the empty literal of the source")

	rescoring := marshalled(t, toRescoring(&store.Rescoring{Rescoring: triage.Rescoring{
		ID: "r", FindingType: scan.FindingTypeVulnerability, Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}, Severity: "NONE", Comment: "c", CreatedAt: at,
	}, Origin: store.RescoringManual}))
	assert.JSONEq(t, `{"id":"r","tenant":"","finding_type":"finding/vulnerability","subject":{},"scope":"global","resource":{},"severity":"NONE","comment":"c",
		"origin":"manual","matching_rules":[],"triage_policy":"","evidence":{},"author":{},"created_at":"2026-11-30T12:00:00Z","revoked_at":null}`, rescoring)

	proposal := marshalled(t, toProposal(&service.Proposal{FindingType: scan.FindingTypeVulnerability, DiscoveredAt: at}))
	assert.Contains(t, proposal, `"package_versions":[]`)
	assert.Contains(t, proposal, `"matching_rules":[]`)
	assert.Contains(t, proposal, `"applicable_rescorings":[]`)
	assert.Contains(t, proposal, `"due_date":null`)
	assert.Contains(t, proposal, `"finding":{}`)

	task := marshalled(t, toTask(&service.Task{Task: store.Task{ID: 1, Kind: store.TaskResolve, Mode: scan.ModeBinary, Priority: store.PriorityHigh, State: store.TaskPending, EnqueuedAt: at, NotBefore: at}}))
	assert.JSONEq(t, `{"id":1,"kind":"resolve","scanner":"","mode":"binary","priority":"high","state":"pending","attempts":0,"rerun":false,
		"enqueued_at":"2026-11-30T12:00:00Z","not_before":"2026-11-30T12:00:00Z","lease_expires_at":null}`, task)

	scanned := marshalled(t, toScan(&store.Scan{ID: 1, Digest: "sha256:00", Scanner: "trivy", Kind: store.ScanKindPush, Status: store.ScanSucceeded, StartedAt: at, FinishedAt: at}))
	assert.JSONEq(t, `{"id":1,"digest":"sha256:00","scanner":"trivy","kind":"push","status":"succeeded","platforms":[],"db_updated_at":null,
		"started_at":"2026-11-30T12:00:00Z","finished_at":"2026-11-30T12:00:00Z","details":{},"evidence_digest":null,"evidence_scan_id":null}`, scanned)

	event := marshalled(t, toEvent(&service.Event{Event: store.Event{ID: 1, At: at, Kind: store.EventAuthLogin, Actor: "system"}}))
	assert.JSONEq(t, `{"id":1,"at":"2026-11-30T12:00:00Z","kind":"auth.login","actor":"system","tenant":"","data":{}}`, event)

	operation := marshalled(t, toOperation(&store.Operation{ID: 1, Kind: store.OperationRematchWave, Subject: "trivy", State: store.OperationRunning, Actor: "system", CreatedAt: at}))
	assert.JSONEq(t, `{"id":1,"kind":"rematch_wave","subject":"trivy","state":"running","processed":0,"total":null,"actor":"system",
		"created_at":"2026-11-30T12:00:00Z","started_at":null,"finished_at":null}`, operation)

	report := marshalled(t, toReport(&store.PolicyResource{PolicyID: "app"}))
	assert.Contains(t, report, `"tasks":[]`)
	assert.Contains(t, report, `"worst_severity":"CLEAN"`)
	assert.Contains(t, report, `"earliest_due_date":null`)
}

func TestWhatASummaryRowShows(t *testing.T) {
	due := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	report := toReport(&store.PolicyResource{TrackedResource: store.TrackedResource{Summary: []store.SummaryRow{
		{Type: scan.FindingTypeVulnerability, Datasource: "grype", Findings: 2, Open: 0, WorstSeverity: "NONE"},
		{Type: scan.FindingTypeVulnerability, Datasource: "trivy", Findings: 3, Open: 2, WorstSeverity: "HIGH", WorstValue: 4, EarliestDue: &due},
	}}})
	assert.Equal(t, 2, report.Open)
	assert.Equal(t, "HIGH", report.WorstSeverity)
	assert.Equal(t, 4, report.WorstSeverityValue)
	require.NotNil(t, report.EarliestDueDate)
	assert.Equal(t, "2026-12-24", report.EarliestDueDate.String())
	assert.Equal(t, []odgv2.ResourceFindingSummary{
		{Type: "finding/vulnerability", Datasource: "grype", Severity: "CLEAN", Open: 0},
		{Type: "finding/vulnerability", Datasource: "trivy", Severity: "HIGH", Open: 2},
	}, report.Resource.Summary, "a datasource without anything to do is clean, whatever was rescored to nothing")
}

func TestWhatAScannerShows(t *testing.T) {
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	never := toScanner(&service.Scanner{Listed: scanners.Listed{
		Scanner: scanners.Scanner{Name: "trivy", Endpoint: "http://trivy:8080"},
		Status:  scanners.Status{LastError: "connection refused", CheckedAt: at},
	}, State: store.ScannerState{CursorCheckedAt: &at}, Failed: 3})
	assert.JSONEq(t, `{"name":"trivy","endpoint":"http://trivy:8080","push_only":false,"healthy":false,"last_error":"connection refused","version":"","db_updated_at":null,
		"finding_types":[],"change_feed":false,"writeback":false,"change_feed_checked_at":null,"checked_at":"2026-11-30T12:00:00Z","succeeded_at":null,
		"pending":0,"running":0,"waiting":0,"failed":3}`, marshalled(t, never), "a scanner that never answered")

	writing := scanners.Listed{
		Scanner: scanners.Scanner{Name: "blackduck", Writeback: true},
		Status:  scanners.Status{Capabilities: scan.Capabilities{Writeback: true}},
	}
	assert.True(t, toScanner(&service.Scanner{Listed: writing}).Writeback, "enabled, and declared")
	writing.Writeback = false
	assert.False(t, toScanner(&service.Scanner{Listed: writing}).Writeback, "declared, and not enabled")
	writing.Writeback, writing.Status.Capabilities.Writeback = true, false
	assert.False(t, toScanner(&service.Scanner{Listed: writing}).Writeback, "enabled, and not declared")

	feed := toScanner(&service.Scanner{Listed: scanners.Listed{
		Scanner: scanners.Scanner{Name: "blackduck", SBOMFrom: "trivy"},
		Status: scanners.Status{Healthy: true, CheckedAt: at, SucceededAt: at, Capabilities: scan.Capabilities{
			Version: "2025.1", DBUpdatedAt: at, FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			TargetKinds: []scan.TargetKind{scan.TargetKindSBOM}, ResourceTypes: []string{"ociImage"}, ChangeFeed: true,
		}},
	}, State: store.ScannerState{CursorCheckedAt: &at}})
	assert.Equal(t, []string{"finding/vulnerability"}, feed.FindingTypes)
	assert.Equal(t, []string{"sbom"}, feed.TargetKinds)
	assert.Equal(t, []string{"ociImage"}, feed.ResourceTypes)
	assert.Equal(t, "trivy", feed.SbomFrom)
	assert.Equal(t, &at, feed.ChangeFeedCheckedAt)
	assert.Equal(t, &at, feed.DBUpdatedAt)
}

// TestResourcesRoundTrip: a resource the service returned selects itself when a client
// sends its coordinates back, and says whose it is.
func TestResourcesRoundTrip(t *testing.T) {
	resource := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64"}, Digest: "sha256:00", Kind: scan.KindSource,
	}
	returned := toResource("prod/team-a", resource)
	assert.Equal(t, "prod/team-a", returned.Tenant)
	selector := odgv2.UsageSelector{
		ComponentName: returned.ComponentName, ComponentVersion: returned.ComponentVersion, Name: returned.Name,
		Version: returned.Version, Type: returned.Type, ExtraIdentity: returned.ExtraIdentity, Digest: returned.Digest, Kind: returned.Kind,
	}
	assert.Equal(t, service.Selector{Resource: resource}, fromSelector(selector))
	tenant := "prod/team-a"
	selector.Tenant = &tenant
	assert.Equal(t, []service.Selector{{Resource: resource, Tenant: &tenant}, {Resource: scan.Resource{Name: "base", Type: "blob"}}},
		fromSelectors([]odgv2.UsageSelector{selector, {Name: "base", Type: "blob"}}))
	assert.Equal(t, odgv2.ResourceKindResource, toResource("", scan.Resource{Name: "base", Type: "blob"}).Kind, "a returned resource always says its kind")
}
