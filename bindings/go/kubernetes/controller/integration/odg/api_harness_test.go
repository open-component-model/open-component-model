package odg_test

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The harness of the tests of /api/v2. The service runs in the test with the api role
// and authentication turned off; requests go through the generated client. Nothing
// expands policies or dispatches scans in these tests: what a scheduler and a dispatcher
// would write is written through the store (apiEnv.expand, apiEnv.commit).

// apiPrincipalHeader names the principal a request of a test is made as. A request
// without it is the anonymous administrator of a service without authentication.
const apiPrincipalHeader = "X-Test-Principal"

// apiRepository is the repository specification of the policies of the tests. Nothing
// reads the repository.
const apiRepository = `{"type":"OCIRepository/v1","baseUrl":"registry.example.org","subPath":"ocm"}`

// apiSBOM is the inventory a content scan of the tests stores.
const apiSBOM = `{"bomFormat":"CycloneDX","specVersion":"1.5","components":[]}`

// apiStub is a scanner service of the tests: it only says what it can do.
type apiStub struct {
	capabilities scan.Capabilities
}

func (s apiStub) Capabilities(context.Context) (scan.Capabilities, error) {
	return s.capabilities, nil
}

func (s apiStub) Scan(context.Context, scan.Request) (*scan.Report, error) {
	return nil, scan.ErrUnsupported
}

// apiScanner configures one scanner of the service of a test.
type apiScanner struct {
	name     string
	types    []scan.FindingType
	sbomFrom string
	// sbomOnly says that the scanner declares SBOMs as the only target it takes, as one
	// with sbomFrom does, without the configuration naming a scanner to take them from.
	sbomOnly bool
	// feed says that the scanner announces changes itself.
	feed bool
	// writeback says that the scanner writes assessments back and that the
	// configuration enables it.
	writeback bool
	// pushOnly says that the entry has no endpoint: a tool that only pushes reports.
	pushOnly bool
}

// apiEnv is a running service with the api role, its database, and clients.
type apiEnv struct {
	t       *testing.T
	db      *storetest.DB
	store   *store.Store
	service *service
	// admin calls the API as the anonymous administrator.
	admin *odgv2.ClientWithResponses

	mu         sync.Mutex
	principals map[string]auth.Principal
}

// apiOption changes how the service of a test is started.
type apiOption func(*apiSetup)

type apiSetup struct {
	scanners []apiScanner
	entries  []entry
}

// withScanners replaces the scanners of the service; the default is a single "trivy".
func apiWithScanners(scanners ...apiScanner) apiOption {
	return func(s *apiSetup) { s.scanners = scanners }
}

// withEntries adds entries to the configuration of the service.
func apiWithEntries(entries ...entry) apiOption {
	return func(s *apiSetup) { s.entries = append(s.entries, entries...) }
}

// startAPI runs a service with the api role on a database of its own and waits until it
// is ready.
func startAPI(t *testing.T, opts ...apiOption) *apiEnv {
	t.Helper()
	setup := apiSetup{scanners: []apiScanner{{name: "trivy", types: []scan.FindingType{scan.FindingTypeVulnerability}}}}
	for _, opt := range opts {
		opt(&setup)
	}
	env := &apiEnv{t: t, db: storetest.New(t), principals: map[string]auth.Principal{}}
	env.store = env.db.Store

	var configured []entry
	for _, scanner := range setup.scanners {
		if scanner.pushOnly {
			configured = append(configured, entry{"name": scanner.name})
			continue
		}
		stub := apiStub{capabilities: scan.Capabilities{
			Name: scanner.name, Version: "1.0.0", FindingTypes: scanner.types, ChangeFeed: scanner.feed, Writeback: scanner.writeback,
		}}
		if scanner.sbomFrom != "" || scanner.sbomOnly {
			stub.capabilities.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM}
		}
		endpoint := httptest.NewServer(scanservice.NewHandler(stub, 1, t.TempDir()))
		t.Cleanup(endpoint.Close)
		item := entry{"name": scanner.name, "endpoint": endpoint.URL}
		if scanner.sbomFrom != "" {
			item["sbomFrom"] = scanner.sbomFrom
		}
		if scanner.writeback {
			item["writeback"] = true
		}
		configured = append(configured, item)
	}
	entries := append(serviceEntries(t, env.db.Config, "api"), entry{"type": "scan.config.ocm.software/v1alpha1", "scanners": configured})
	entries = append(entries, setup.entries...)

	env.service = startService(t, append(app.Components(), env.principalsComponent()), configFile(t, entries...))
	env.service.waitReady()
	env.admin = env.client("")
	return env
}

// principalsComponent is a part of the service of a test that stands in for
// authentication: it makes a request the principal its header names.
func (e *apiEnv) principalsComponent() server.Registration {
	guard := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := r.Header.Get(apiPrincipalHeader)
			if name == "" {
				next.ServeHTTP(w, r)
				return
			}
			e.mu.Lock()
			principal, known := e.principals[name]
			e.mu.Unlock()
			if !known {
				http.Error(w, "the test knows no principal "+name, http.StatusTeapot)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
		})
	}
	return server.Registration{
		Role: odgv1alpha1.RoleAPI,
		Name: "test-principals",
		New: func(context.Context, *server.Runtime) (server.Component, error) {
			return server.Component{Mount: func(router server.Router) error {
				router.Use(guard)
				return nil
			}}, nil
		},
	}
}

// client returns a client that calls the API as the named principal; the empty name is
// the anonymous administrator.
func (e *apiEnv) client(principal string) *odgv2.ClientWithResponses {
	e.t.Helper()
	client, err := odgv2.NewClientWithResponses(e.service.URL,
		odgv2.WithHTTPClient(&http.Client{Timeout: wait}),
		odgv2.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			if principal != "" {
				req.Header.Set(apiPrincipalHeader, principal)
			}
			return nil
		}))
	require.NoError(e.t, err)
	return client
}

// as registers a principal with the given role bindings, each "<role>:<tenant pattern>",
// and returns a client that calls the API as that principal.
func (e *apiEnv) as(name string, bindings ...string) *odgv2.ClientWithResponses {
	e.t.Helper()
	principal := auth.Principal{Subject: name, DisplayName: name}
	for _, spec := range bindings {
		role, pattern, ok := strings.Cut(spec, ":")
		require.True(e.t, ok, "a binding is <role>:<tenant pattern>")
		binding, err := auth.NewBinding(role, pattern)
		require.NoError(e.t, err)
		principal.Bindings = append(principal.Bindings, binding)
	}
	e.mu.Lock()
	e.principals[name] = principal
	e.mu.Unlock()
	return e.client(name)
}

// apiAnswer is the answer to a request a test made without the generated client.
type apiAnswer struct {
	Status int
	Body   []byte
	Header http.Header
}

// code returns the error code of an answer that carries the Error of the contract.
func (a apiAnswer) code(t *testing.T) odgv2.ErrorCode {
	t.Helper()
	var failure odgv2.Error
	require.NoError(t, json.Unmarshal(a.Body, &failure, json.RejectUnknownMembers(true)), "the answer is no Error: %s", a.Body)
	require.NotEmpty(t, failure.Error.Message, "an Error says what is wrong")
	return failure.Error.Code
}

// do sends a request as the named principal. body is a JSON document, or empty.
func (e *apiEnv) do(principal, method, path, body string) apiAnswer {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.t.Context()), wait)
	defer cancel()
	var content io.Reader
	if body != "" {
		content = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.service.URL+path, content)
	require.NoError(e.t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if principal != "" {
		req.Header.Set(apiPrincipalHeader, principal)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	return apiAnswer{Status: resp.StatusCode, Body: answer, Header: resp.Header}
}

// apiDigest returns the digest of the n-th artifact of a test.
func apiDigest(n int) string {
	return fmt.Sprintf("sha256:%064x", n)
}

// apiResource returns a resource of a test.
func apiResource(component, componentVersion, name, version string, artifact int) scan.Resource {
	resource := scan.Resource{
		ComponentName: component, ComponentVersion: componentVersion, Name: name, Version: version, Type: "ociImage",
	}
	if artifact > 0 {
		resource.Digest = apiDigest(artifact)
	}
	return resource
}

// putPolicy puts a scan policy for a component through the API and returns it.
func (e *apiEnv) putPolicy(id, tenant, component string, origin odgv2.Origin) *odgv2.ScanPolicy {
	e.t.Helper()
	resp, err := e.admin.PutScanPolicyWithResponse(e.t.Context(), id, odgv2.PutScanPolicyRequest{
		Tenant: tenant,
		Origin: origin,
		Spec:   odgv2.ScanPolicySpec{Repository: jsontext.Value(apiRepository), Component: component},
	})
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusOK, resp.StatusCode(), "%s", resp.Body)
	require.NotNil(e.t, resp.JSON200)
	return resp.JSON200
}

// expand makes a policy select exactly the given resources, as an expansion of the
// policy does: the resources are recorded, the references of the policy set, and what
// the artifacts of the resources are known to have is assessed for them. It returns the
// ids of the resources, in the order given. labels are the labels of every resource, a
// JSON array, or empty.
func (e *apiEnv) expand(policyID, labels string, resources ...scan.Resource) []int64 {
	e.t.Helper()
	ctx := e.t.Context()
	policy, err := e.store.GetPolicy(ctx, policyID)
	require.NoError(e.t, err)
	if labels == "" {
		labels = "[]"
	}
	ids := make([]int64, 0, len(resources))
	for _, resource := range resources {
		ref, err := e.store.UpsertResource(ctx, policy.Tenant, resource, store.OriginPolicy, jsontext.Value(apiRepository), jsontext.Value(labels))
		require.NoError(e.t, err)
		ids = append(ids, ref.ID)
	}
	require.NoError(e.t, e.store.InTx(ctx, func(tx *store.Tx) error {
		if _, _, err := tx.SetPolicyResources(ctx, policyID, policy.Generation, ids); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		_, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: ids, Cause: store.AssessLink})
		return err
	}))
	return ids
}

// apiVulnerability returns a vulnerability of the package openssl 1.1.1.
func apiVulnerability(cve string, score float64) scan.VulnerabilityFinding {
	return scan.VulnerabilityFinding{
		PackageName: "openssl", PackageVersion: "1.1.1", PURL: "pkg:apk/alpine/openssl@1.1.1", CVE: cve,
		CVSSScore: &score, CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", RatingSource: "nvd",
		Summary: "a vulnerability of the tests",
	}
}

// apiReport returns the report of a content scan with one result per platform; a result
// without SBOM gets the inventory of the tests.
func (e *apiEnv) apiReport(results ...scan.PlatformResult) *scan.Report {
	e.t.Helper()
	now := e.db.Now(e.t)
	for i := range results {
		if results[i].SBOM == nil {
			results[i].SBOM = &scan.SBOM{Format: "cyclonedx", Document: []byte(apiSBOM)}
		}
	}
	return &scan.Report{
		Target: scan.TargetKindOCILayout, Results: results, ScannerVersion: "1.0.0",
		DBUpdatedAt: now.Add(-time.Hour), StartedAt: now.Add(-time.Second), FinishedAt: now,
	}
}

// commit commits the report of a scanner for an artifact, as a dispatcher does for a
// task of the given kind: with the report as the evidence of the scan. types are the
// finding types the scanner reports; without any it reports vulnerabilities.
func (e *apiEnv) commit(scanner string, artifact int, kind store.ScanKind, report *scan.Report, types ...scan.FindingType) store.CommitScanResult {
	e.t.Helper()
	ctx := e.t.Context()
	stored, err := e.store.GetArtifact(ctx, apiDigest(artifact))
	require.NoError(e.t, err)
	if len(types) == 0 {
		types = []scan.FindingType{scan.FindingTypeVulnerability}
	}
	if kind == store.ScanKindMatch {
		report.Target = scan.TargetKindSBOM
		for i := range report.Results {
			report.Results[i].SBOM = nil
		}
	}
	result, err := e.store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: stored.ID, Scanner: scanner, Kind: kind, Cause: store.CauseExpansion, Report: report, FindingTypes: types,
		Evidence: store.ReportEvidence(report),
	})
	require.NoError(e.t, err)
	return result
}

// apiLatestFirst orders what a list answered by when it was recorded, the latest first.
// Ids are assigned in the order of recording. The lists of the service are ordered by
// the time of the database, whose clock may step back a second under load: two things
// recorded a moment apart may then be listed the other way round, so a test that means
// "the later one" says so by id and not by position.
func apiLatestFirst[T any](list []T, id func(T) int64) []T {
	ordered := slices.Clone(list)
	slices.SortFunc(ordered, func(a, b T) int { return cmp.Compare(id(b), id(a)) })
	return ordered
}

// backdate moves everything that happened so far an hour into the past and returns an
// instant between then and now: what "the state as of" a moment before the next change
// is asked with. The clock of the database may step back a second under load, so an
// instant taken from it a moment after a change may lie before the change.
func (e *apiEnv) backdate() time.Time {
	e.t.Helper()
	e.db.Exec(e.t, `UPDATE events SET at = at - interval '1 hour'`)
	return e.db.Now(e.t).Add(-30 * time.Minute)
}

// query returns every finding a query selects, page by page.
func (e *apiEnv) query(client *odgv2.ClientWithResponses, request odgv2.QueryFindingsRequest) []odgv2.Finding {
	e.t.Helper()
	var findings []odgv2.Finding
	for {
		resp, err := client.QueryFindingsWithResponse(e.t.Context(), request)
		require.NoError(e.t, err)
		require.Equal(e.t, http.StatusOK, resp.StatusCode(), "%s", resp.Body)
		findings = append(findings, resp.JSON200.Findings...)
		if resp.JSON200.NextPageToken == "" {
			return findings
		}
		request.PageToken = resp.JSON200.NextPageToken
	}
}

// count returns the number of rows of a table of the database.
func (e *apiEnv) count(table string) int64 {
	e.t.Helper()
	return storetest.Value[int64](e.t, e.db, "SELECT count(*) FROM "+table)
}

// apiTriageEntry is a triage.config.ocm.software that proposes the built-in policy and
// the finding configurations of a document in the format of the findings configuration.
func apiTriageEntry(t *testing.T, document string) entry {
	t.Helper()
	added, err := triage.Load(strings.NewReader(document))
	require.NoError(t, err)
	raw, err := json.Marshal(append(triage.DefaultConfig(), added...), ocmruntime.JSONOptions)
	require.NoError(t, err)
	var list []any
	require.NoError(t, json.Unmarshal(raw, &list))
	return entry{"type": "triage.config.ocm.software/v1alpha1", "findings": list}
}
