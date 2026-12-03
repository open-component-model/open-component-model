package bdba

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	bdbav1alpha1 "ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// The real-server test is opt-in:
//
//	ODG_BDBA_E2E=1 ODG_BDBA_CONFIG=<ocm config file> go test -run TestRealBDBA -v -timeout 90m ./scan/bdba/
//
// The file is an OCM configuration as the scanner binary reads it: an entry of the type
// bdba.scanner.config.ocm.software/v1alpha1 with the URL of the server and the group,
// and a credentials.config.ocm.software entry with a consumer whose identity is {type:
// BDBA/v1, hostname: <host of the URL>} (with port: "<port>" when the URL names a port
// that is not the default of its scheme) and whose credentials (Credentials/v1) have
// the property apiToken.
//
// The test writes to the server: it uploads a generated image of two platforms as two
// products into the group of the configuration, once; a later run finds them again. It
// has BDBA make reports of products and deletes those; it deletes no product. The
// generated image holds no software, so BDBA is expected to find no components in it;
// set ODG_BDBA_FILE to a file BDBA knows components of (an executable, an archive) to
// have a third product made of it, its findings logged, and its export described.
//
// With that file the test also writes a triage: for one vulnerability of the product
// it made of the file that nobody has triaged, it records a triage for that product
// alone (description "[ODG] …"), reads it back, changes it, and removes it again, also
// when a step in between fails. It touches no triage it did not write and no other
// product. What the export says about triages of people shows only when somebody has
// triaged a vulnerability of that product in BDBA: do so and run the test again.
const (
	envE2E       = "ODG_BDBA_E2E"
	envE2EConfig = "ODG_BDBA_CONFIG"
	envE2EFile   = "ODG_BDBA_FILE"
)

// exchange is one request the test sent and what came back.
type exchange struct {
	method, path, query string
	status              int
	header              http.Header
	body                string
	took                time.Duration
}

// recorder records every exchange of a client.
type recorder struct {
	next http.RoundTripper
	mu   sync.Mutex
	seen []exchange
}

func (r *recorder) RoundTrip(request *http.Request) (*http.Response, error) {
	started := time.Now()
	response, err := r.next.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(response.Body)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(content))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, exchange{
		method: request.Method, path: request.URL.Path, query: request.URL.RawQuery,
		status: response.StatusCode, header: response.Header.Clone(), body: string(content[:min(len(content), 600)]),
		took: time.Since(started),
	})
	return response, nil
}

// since returns the exchanges recorded after the first n.
func (r *recorder) since(n int) []exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen[min(n, len(r.seen)):])
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

// realServer reads the configuration of the real-server test and returns a scanner for
// the server it names.
func realServer(t *testing.T) (*bdbav1alpha1.Config, *Scanner, *recorder) {
	t.Helper()
	if os.Getenv(envE2E) != "1" {
		t.Skipf("set %s=1 and %s=<ocm config file> to run against a real BDBA server", envE2E, envE2EConfig)
	}
	path := os.Getenv(envE2EConfig)
	require.NotEmpty(t, path, "%s names the OCM configuration file", envE2EConfig)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(bytes.NewReader(content), &generic))
	cfg, err := bdbav1alpha1.LookupConfig(&generic)
	require.NoError(t, err)

	// The library does not know the identity type of the service: the token is looked
	// up under both spellings of it.
	credentialConfig, err := credentialsruntime.LookupCredentialConfig(&generic)
	require.NoError(t, err)
	plugins := manager.NewPluginManager(t.Context())
	graph, err := credentials.ToGraph(t.Context(), credentialConfig, credentials.Options{
		RepositoryPluginProvider:       plugins.CredentialRepositoryRegistry,
		CredentialRepositoryTypeScheme: plugins.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   plugins.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     plugins.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	})
	require.NoError(t, err)
	identity, err := runtime.ParseURLToIdentity(cfg.URL)
	require.NoError(t, err)
	var token string
	for _, spelling := range []runtime.Type{runtime.NewVersionedType("BDBA", "v1"), runtime.NewUnversionedType("BDBA")} {
		identity.SetType(spelling)
		resolved, err := graph.Resolve(t.Context(), identity)
		if errors.Is(err, credentials.ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		direct, ok := resolved.(*credentialsv1.DirectCredentials)
		require.True(t, ok, "credentials of the type Credentials/v1 are needed, got %T", resolved)
		token = direct.Properties["apiToken"]
	}
	require.NotEmpty(t, token, "the configuration holds no apiToken for a consumer {type: BDBA/v1, hostname: …} of %s", cfg.URL)

	recorded := &recorder{next: http.DefaultTransport}
	scanner, err := NewFromConfig(cfg, token, &http.Client{Transport: recorded}, t.TempDir())
	require.NoError(t, err)
	return cfg, scanner, recorded
}

// valueAt returns the value at the given path of members and positions below a JSON
// document; nil when there is none.
func valueAt(document []byte, path ...string) any {
	var value any
	if err := json.Unmarshal(document, &value); err != nil {
		return "<not JSON: " + err.Error() + ">"
	}
	for _, name := range path {
		switch current := value.(type) {
		case map[string]any:
			value = current[name]
		case []any:
			index, err := strconv.Atoi(name)
			if err != nil || index >= len(current) {
				return nil
			}
			value = current[index]
		default:
			return nil
		}
	}
	return value
}

// memberNames returns the names of the members of a JSON object, sorted, at the given
// path of members below the document.
func memberNames(document []byte, path ...string) []string {
	switch value := valueAt(document, path...).(type) {
	case map[string]any:
		return slices.Sorted(maps.Keys(value))
	case string:
		return []string{value}
	default:
		return nil
	}
}

// describeExport logs what a document of an export holds, as far as the driver depends
// on it, and returns how many of the vulnerabilities the shared reader finds in it
// carry an analysis.
func describeExport(t *testing.T, name string, document []byte, options ...cyclonedx.AnalysisOption) (analysed int) {
	t.Helper()
	if document == nil {
		t.Logf("  %s: none", name)
		return 0
	}
	components, _ := valueAt(document, "components").([]any)
	vulnerabilities, _ := valueAt(document, "vulnerabilities").([]any)
	t.Logf("  %s: %d bytes, CycloneDX %v, %d components, %d vulnerabilities; the document has %v",
		name, len(document), valueAt(document, "specVersion"), len(components), len(vulnerabilities), memberNames(document))
	t.Logf("    components[0]: %v, its licenses: %v", memberNames(document, "components", "0"), valueAt(document, "components", "0", "licenses"))
	t.Logf("    vulnerabilities[0]: %v", memberNames(document, "vulnerabilities", "0"))
	t.Logf("    vulnerabilities[0].ratings: %v", valueAt(document, "vulnerabilities", "0", "ratings"))
	t.Logf("    vulnerabilities[0].affects: %v", valueAt(document, "vulnerabilities", "0", "affects"))
	t.Logf("    vulnerabilities[0].analysis: %v", valueAt(document, "vulnerabilities", "0", "analysis"))

	found, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(document), options...)
	if err != nil {
		t.Logf("    THE SHARED READER REFUSES THE DOCUMENT: %v", err)
		return 0
	}
	unversioned := 0
	for _, finding := range found {
		if finding.Analysis != nil {
			analysed++
		}
		if finding.PackageVersion == "" {
			unversioned++
		}
	}
	t.Logf("    the shared reader: %d findings, %d of them with an analysis, %d of components without a version, %d vulnerabilities skipped",
		len(found), analysed, unversioned, skipped)
	if statements, err := cyclonedx.ParseLicenses(bytes.NewReader(document)); err != nil {
		t.Logf("    the shared reader of licences refuses the document: %v", err)
	} else {
		t.Logf("    the shared reader: %d licence statements, the first: %+v", len(statements), statements[:min(len(statements), 1)])
	}
	return analysed
}

// TestRealBDBA walks what the research into the REST API of BDBA left open, against a
// real server, and logs the answers. What the driver assumes about each of them is in
// the Client; an answer that differs is a change there.
func TestRealBDBA(t *testing.T) {
	cfg, scanner, recorded := realServer(t)
	ctx := t.Context()
	logExchanges := func(from int) {
		t.Helper()
		for _, e := range recorded.since(from) {
			t.Logf("  %s %s?%s -> %d in %s, Retry-After %q: %s", e.method, e.path, e.query, e.status, e.took.Round(time.Millisecond), e.header.Get("Retry-After"), e.body)
		}
	}

	// 1. The token as bearer token; the list of the products of a group with a query
	// for custom data (GET /api/apps/<group>/?q=meta:NAME=VALUE).
	t.Logf("question 1: does bdba at %s take the token for group %d, and answer the product query?", cfg.URL, cfg.Group)
	require.NoError(t, scanner.Connect(ctx))
	logExchanges(0)

	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, 2, 0)
	require.NoError(t, err)
	sum := sha256.Sum256(archive.Bytes())
	hexDigest := hex.EncodeToString(sum[:])
	request := scan.Request{
		Resource: scan.Resource{ComponentName: "example.org/odg-e2e", ComponentVersion: "1.0.0", Name: "odg-e2e", Version: "1.0.0", Type: "ociImage", Digest: digestAlgorithm + hexDigest},
		Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType))}}},
	}

	// 2. The upload (PUT /api/upload/<name> with the headers Group and META-…, the
	// content as a chunked body), what it answers, how the analysis proceeds (the
	// status literals and how long they last), and what a tar of layers is analysed as.
	t.Log("question 2: does bdba take the upload, name the product in results.product_id, and reach the status R?")
	before := recorded.count()
	report, err := scanner.Scan(ctx, request)
	logExchanges(before)
	require.NoError(t, err)
	t.Logf("  details: %v", report.Details)
	for _, result := range report.Results {
		t.Logf("  %s (%s): %d vulnerabilities, %d licences", result.Platform, result.Digest, len(result.Vulnerabilities), len(result.Other))
	}

	// 3. The custom data as bdba keeps them (names in upper case with underscores?),
	// and whether the product is found again by them.
	t.Log("question 3: are the products found again by ODG_DIGEST and ODG_PLATFORM, without an upload?")
	products, err := scanner.client.FindProducts(ctx, cfg.Group, map[string]string{CustomDataDigest: hexDigest})
	require.NoError(t, err)
	for _, product := range products {
		t.Logf("  product %d %q: %v", product.ID, product.Name, product.CustomData)
	}
	require.GreaterOrEqual(t, len(products), 2, "the two platforms")
	before = recorded.count()
	again, err := scanner.Scan(ctx, request)
	require.NoError(t, err)
	require.Empty(t, again.Details[DetailUploaded], "a second scan uploads nothing")
	for _, e := range recorded.since(before) {
		require.NotEqual(t, http.MethodPut, e.method, "a second scan uploads nothing")
	}

	// 4. The shape of an analysis: which members are named with dashes, where the
	// sizes are, what a component and a vulnerability hold.
	t.Log("question 4: which members does an analysis have?")
	before = recorded.count()
	_, err = scanner.client.Analysis(ctx, products[0].ID)
	require.NoError(t, err)
	if exchanges := recorded.since(before); len(exchanges) > 0 {
		t.Logf("  the answer begins: %s", exchanges[len(exchanges)-1].body)
	}
	got, err := scanner.client.call(ctx, http.MethodGet, "/api/product/"+strconv.Itoa(products[0].ID)+"/", nil, http.Header{}, nil)
	require.NoError(t, err)
	t.Logf("  results: %v", memberNames(got.body, "results"))
	t.Logf("  results.components[0]: %v", memberNames(got.body, "results", "components", "0"))
	t.Logf("  results.components[0].vulns[0]: %v", memberNames(got.body, "results", "components", "0", "vulns", "0"))
	t.Logf("  results.components[0].vulns[0].vuln: %v", memberNames(got.body, "results", "components", "0", "vulns", "0", "vuln"))

	// 5. An sbom target reads the products again.
	t.Log("question 5: does an sbom target read the products again?")
	rematch, err := scan.SBOMTarget(report.Results)
	require.NoError(t, err)
	request.Target = rematch
	reread, err := scanner.Scan(ctx, request)
	require.NoError(t, err)
	require.Len(t, reread.Results, len(report.Results))
	// The product whose export is described at the end: one with components, when
	// there is one.
	described := products[0].ID

	// 6. What bdba knows components of: the findings, the triages and their reason
	// literals, as far as the product has any.
	if path := os.Getenv(envE2EFile); path != "" {
		t.Logf("question 6: what does bdba find in %s?", path)
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		fileSum := sha256.Sum256(content)
		fileRequest := scan.Request{
			Resource: scan.Resource{ComponentName: "example.org/odg-e2e", ComponentVersion: "1.0.0", Name: "odg-e2e-file", Version: "1.0.0", Type: "blob", Digest: digestAlgorithm + hex.EncodeToString(fileSum[:])},
			Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes(content)}}},
		}
		report, err := scanner.Scan(ctx, fileRequest)
		require.NoError(t, err)
		t.Logf("  details: %v", report.Details)
		if id, err := strconv.Atoi(report.Details[DetailProducts]); err == nil {
			described = id
		}
		for _, finding := range report.Results[0].Vulnerabilities {
			score := "none"
			if finding.CVSSScore != nil {
				score = strconv.FormatFloat(*finding.CVSSScore, 'f', -1, 64)
			}
			t.Logf("  %s: score %s, vector %q, severity %q, triage %q (%q, automated %t, %s): %s",
				finding.Key(), score, finding.CVSSVector, finding.Severity, finding.Assessment.Status, finding.Assessment.Comment,
				finding.Assessment.Automated, finding.Assessment.UpdatedAt, finding.Assessment.Raw)
		}
		for _, finding := range report.Results[0].Other {
			t.Logf("  %s", finding.Data)
		}
		writeAndRemoveATriage(t, scanner, recorded, fileRequest, report)
	}

	// 7. The export: whether bdba makes the reports (POST /api-v2/products/<id>/report
	// and the three calls for a report), what the CycloneDX document of a product
	// holds, where the analyses are, and how it relates to the format of bdba itself.
	t.Logf("question 7: what does bdba export of product %d in CycloneDX?", described)
	before = recorded.count()
	exported, err := scanner.client.Export(ctx, described, time.Second)
	logExchanges(before)
	if errors.Is(err, ErrNoExport) {
		t.Logf("  BDBA EXPORTS NOTHING: %v", err)
		t.Log("  every scan reports from the format of bdba itself and counts the product in its details")
		return
	}
	require.NoError(t, err)
	if exported.NoTriages != nil {
		t.Logf("  bdba gives no report of triages: %v", exported.NoTriages)
	}
	inProduct := describeExport(t, "the report of the product (CYCLONEDX)", exported.Document, cyclonedx.AllowMissingVersions())
	inTriages := describeExport(t, "the report of triages (VEX_TRIAGES_CYCLONEDX)", exported.Triages, cyclonedx.AllowMissingVersions(), cyclonedx.IncludeUnrated())
	switch {
	case inProduct > 0:
		t.Log("  the report of the product carries analyses: the report of triages is NOT needed (exportTriageReport in client.go can be false)")
	case inTriages > 0:
		t.Log("  only the report of triages carries analyses: it IS needed (exportTriageReport in client.go stays true)")
	default:
		t.Log("  neither report carries an analysis: triage a vulnerability of the product in bdba and run again to see where it is exported")
	}

	// How the export relates to what bdba says in its own format: the names of
	// components, the vulnerabilities of other versions, and the triages on record.
	analysis, err := scanner.client.Analysis(ctx, described)
	require.NoError(t, err)
	known, counted := analysedVulnerabilities(analysis)
	found, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(exported.Document), cyclonedx.AllowMissingVersions())
	if err != nil {
		return
	}
	alike, historical, onRecord := 0, 0, 0
	for _, finding := range found {
		entry := known[vulnerabilityID{component: finding.PackageName, version: finding.PackageVersion, id: finding.CVE}]
		switch {
		case entry == nil:
			continue
		case !entry.Exact:
			historical++
		case len(entry.Triages) > 0:
			onRecord++
		}
		alike++
	}
	t.Logf("  the format of bdba itself lists %d vulnerabilities with an id (%d of other versions, %d without an id); of the %d the export lists, %d are named alike, %d of those are of other versions, %d have a triage on record",
		len(known), counted.historical, counted.withoutID, len(found), alike, historical, onRecord)
	if len(found) > 0 && len(known) > 0 && alike == 0 {
		t.Log("  THE EXPORT AND THE FORMAT OF BDBA ITSELF NAME COMPONENTS DIFFERENTLY: see vulnerabilityID in findings.go")
	}
	if len(analysis.Components) > 0 {
		t.Logf("  the first component in the format of bdba itself: lib %q, version %q", analysis.Components[0].Lib, analysis.Components[0].Version)
	}
}

// writeAndRemoveATriage walks what the research left open about writing triages, on a
// product the test uploaded itself: it records a triage for one vulnerability nobody
// has triaged, reads it back, writes it again, changes it and removes it. The triage
// is removed when the test ends, whatever happened in between.
func writeAndRemoveATriage(t *testing.T, scanner *Scanner, recorded *recorder, request scan.Request, report *scan.Report) {
	t.Helper()
	ctx := t.Context()
	t.Log("question 8: does bdba take a triage for one product (POST /api-v2/triages), list it, change it (PATCH) and remove it (DELETE)?")
	var chosen *scan.VulnerabilityFinding
	for i := range report.Results[0].Vulnerabilities {
		if candidate := &report.Results[0].Vulnerabilities[i]; string(candidate.Assessment.Raw) == rawUntriaged {
			chosen = candidate
			break
		}
	}
	if chosen == nil {
		t.Log("  the product has no vulnerability that nobody triaged and bdba concluded nothing about: nothing is written")
		return
	}
	product, err := strconv.Atoi(report.Details[DetailProducts])
	require.NoError(t, err)
	t.Logf("  the triage is for %s of product %d", chosen.Key(), product)
	data, err := json.Marshal(map[string]string{"package_name": chosen.PackageName, "package_version": chosen.PackageVersion, "cve": chosen.CVE}, runtime.JSONOptions)
	require.NoError(t, err)
	decide := func(reason, comment string) scan.AssessmentDecision {
		return scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Data: data, Status: reason, Comment: comment}
	}
	// Whatever happens below, the triage does not stay.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, err := scanner.WriteAssessments(ctx, request.Resource, []scan.AssessmentDecision{decide("", "")})
		// A server without the API for triages took none either.
		if err != nil && !errors.Is(err, ErrNoTriageAPI) {
			t.Errorf("THE TRIAGE OF %s FOR PRODUCT %d COULD NOT BE REMOVED; remove it by hand, its description begins with %q: %v",
				chosen.Key(), product, scan.WrittenAssessmentPrefix, err)
		}
	})
	write := func(what string, decision scan.AssessmentDecision) scan.AssessmentOutcome {
		t.Helper()
		before := recorded.count()
		results, err := scanner.WriteAssessments(ctx, request.Resource, []scan.AssessmentDecision{decision})
		for _, e := range recorded.since(before) {
			t.Logf("    %s %s?%s -> %d in %s: %s", e.method, e.path, e.query, e.status, e.took.Round(time.Millisecond), e.body)
		}
		if err != nil {
			t.Logf("  %s: THE WRITE FAILED: %v", what, err)
			return ""
		}
		t.Logf("  %s: %s %s", what, results[0].Outcome, results[0].Message)
		return results[0].Outcome
	}
	rematch, err := scan.SBOMTarget(report.Results)
	require.NoError(t, err)
	reported := func(what string) {
		t.Helper()
		again, err := scanner.Scan(ctx, scan.Request{Resource: request.Resource, Target: rematch})
		if err != nil {
			t.Logf("  %s: THE SCAN FAILED: %v", what, err)
			return
		}
		for _, finding := range again.Results[0].Vulnerabilities {
			if finding.Key() == chosen.Key() {
				t.Logf("  %s: status %q, comment %q, automated %t, %s: %s", what, finding.Assessment.Status,
					finding.Assessment.Comment, finding.Assessment.Automated, finding.Assessment.UpdatedAt, finding.Assessment.Raw)
				return
			}
		}
		t.Logf("  %s: THE FINDING IS NO LONGER REPORTED (does bdba leave a triaged vulnerability out of its export?)", what)
	}

	comment := scan.WrittenAssessmentPrefix + " written by the real-server test of the scanner; it is removed when the test ends"
	if write("a triage with the reason OT (sent as OTHER) for the product alone", decide("OT", comment)) != scan.AssessmentWritten {
		t.Log("  BDBA DID NOT TAKE THE TRIAGE: see CreateTriage in client.go for what is sent")
		return
	}
	reported("the next scan (the status is expected to be OT, automated)")
	if write("the same decision again", decide("OT", comment)) != scan.AssessmentUnchanged {
		t.Log("  THE TRIAGE WAS NOT RECOGNISED AS WRITTEN: see ProductTriages in client.go (how bdba lists the reason, the description and the id)")
	}

	// Whether bdba keeps a triage beside the one a person recorded for the product
	// is a question this test cannot ask without touching what a person recorded. It
	// changes its own triage instead, to a description at the limit of the client.
	long := scan.WrittenAssessmentPrefix + " " + strings.Repeat("x", MaxTriageDescription)
	write("another reason (MI) and a description of the longest length the client writes", decide("MI", long))
	triages, err := scanner.client.ProductTriages(ctx, product)
	if err != nil {
		t.Logf("  THE TRIAGES OF THE PRODUCT COULD NOT BE LISTED: %v", err)
	}
	for _, triage := range triages {
		if triage.VulnID == chosen.CVE {
			t.Logf("  bdba lists triage %d of %s %q: reason %q, a description of %d characters (%d were sent)",
				triage.ID, triage.Component, triage.Version, triage.Reason, len([]rune(triage.Description)), MaxTriageDescription)
		}
	}
	reported("the scan after the change (the status is expected to be MI)")

	if write("taking the decision back", decide("", "")) != scan.AssessmentWritten {
		t.Log("  THE TRIAGE WAS NOT REMOVED: see DeleteTriage in client.go")
	}
	reported("the scan after the removal (the status is expected to be empty)")
}
