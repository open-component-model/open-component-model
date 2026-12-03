package blackduck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	blackduckv1alpha1 "ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1"
)

// The real-server test is opt-in:
//
//	ODG_BLACKDUCK_E2E=1 ODG_BLACKDUCK_CONFIG=<ocm config file> go test -run TestRealBlackDuck -v -timeout 90m ./scan/blackduck/
//
// The file is an OCM configuration as the scanner binary reads it: an entry of the type
// blackduck.scanner.config.ocm.software/v1alpha1 with the URL of the server, and a
// credentials.config.ocm.software entry with a consumer whose identity is {type:
// BlackDuck/v1, hostname: <host of the URL>} (with port: "<port>" when the URL names a
// port that is not the default of its scheme) and whose credentials (Credentials/v1)
// have the property apiToken. The user of the token needs the roles Global Code
// Scanner and Project Creator, and one that may remediate vulnerabilities and create
// reports for the project.
//
// The test writes to the server: it imports two small documents into the project of
// the configuration, as two versions named by digests, imports the first of them a
// second time and tries to import it for a third version (which Black Duck is expected
// to refuse), asks for SBOM reports of the first version (and removes them), and sets
// the remediation of one vulnerability of that version several times, at the end back
// to "new". It leaves a remediation alone that a person decided. It deletes nothing
// else.
const (
	envE2E       = "ODG_BLACKDUCK_E2E"
	envE2EConfig = "ODG_BLACKDUCK_CONFIG"
)

// knownDocument is a CycloneDX document with components every Black Duck knows
// vulnerabilities of; unknownDocument one with a component nobody knows.
const (
	knownDocument = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,
"metadata":{"component":{"type":"container","bom-ref":"image","name":"odg-e2e"}},
"components":[
{"type":"library","bom-ref":"pkg:maven/org.apache.logging.log4j/log4j-core@2.14.1","group":"org.apache.logging.log4j","name":"log4j-core","version":"2.14.1","purl":"pkg:maven/org.apache.logging.log4j/log4j-core@2.14.1"},
{"type":"library","bom-ref":"pkg:npm/lodash@4.17.15","name":"lodash","version":"4.17.15","purl":"pkg:npm/lodash@4.17.15"},
{"type":"library","bom-ref":"pkg:pypi/django@2.2.0","name":"django","version":"2.2.0","purl":"pkg:pypi/django@2.2.0"}]}`
	unknownDocument = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,
"metadata":{"component":{"type":"container","bom-ref":"image","name":"odg-e2e-unknown"}},
"components":[
{"type":"library","bom-ref":"pkg:generic/odg-e2e-nobody-knows-this@0.0.1","name":"odg-e2e-nobody-knows-this","version":"0.0.1","purl":"pkg:generic/odg-e2e-nobody-knows-this@0.0.1"}]}`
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

// matching returns the exchanges with the given method whose path contains part.
func (r *recorder) matching(method, part string) []exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []exchange
	for _, e := range r.seen {
		if e.method == method && strings.Contains(e.path, part) {
			found = append(found, e)
		}
	}
	return found
}

// realServer reads the configuration of the real-server test and returns a client and
// a scanner for the server it names.
func realServer(t *testing.T) (*blackduckv1alpha1.Config, *Client, *Scanner, *recorder) {
	t.Helper()
	if os.Getenv(envE2E) != "1" {
		t.Skipf("set %s=1 and %s=<ocm config file> to run against a real Black Duck server", envE2E, envE2EConfig)
	}
	path := os.Getenv(envE2EConfig)
	require.NotEmpty(t, path, "%s names the OCM configuration file", envE2EConfig)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(bytes.NewReader(content), &generic))
	cfg, err := blackduckv1alpha1.LookupConfig(&generic)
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
	for _, spelling := range []runtime.Type{runtime.NewVersionedType("BlackDuck", "v1"), runtime.NewUnversionedType("BlackDuck")} {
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
	require.NotEmpty(t, token, "the configuration holds no apiToken for a consumer {type: BlackDuck/v1, hostname: …} of %s", cfg.URL)

	recorded := &recorder{next: http.DefaultTransport}
	scanner, err := NewFromConfig(cfg, token, &http.Client{Transport: recorded, Timeout: 5 * time.Minute})
	require.NoError(t, err)
	return cfg, scanner.client, scanner, recorded
}

// artifact returns the digest the test keeps a document under and the request to scan
// it.
func artifact(document string) (string, scan.Request) {
	sum := sha256.Sum256([]byte(document))
	digest := hex.EncodeToString(sum[:])
	return digest, scan.Request{
		Resource: scan.Resource{ComponentName: "example.org/odg-e2e", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage", Digest: digestAlgorithm + digest},
		Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{
			Platform: "linux/amd64", MediaType: repository.MediaTypeCycloneDXJSON,
			Content: direct.NewFromBytes([]byte(document), direct.WithMediaType(repository.MediaTypeCycloneDXJSON)),
		}}},
	}
}

// raw sends a request to the server and returns what came back, whatever its status.
func raw(ctx context.Context, c *Client, method, target string, query url.Values, header http.Header, body []byte) (status int, content string, err error) {
	got, err := c.call(ctx, method, target, query, header, body)
	var failure *APIError
	switch {
	case errors.As(err, &failure):
		return failure.Status, failure.Body, nil
	case err != nil:
		return 0, "", err
	}
	return got.status, string(got.body[:min(len(got.body), 600)]), nil
}

// TestRealBlackDuck walks the questions the research into the REST API of Black Duck
// left open, against a real server, and logs the answers. What the driver assumes about
// each of them is in the Client; an answer that differs is a change there.
func TestRealBlackDuck(t *testing.T) {
	cfg, client, scanner, recorded := realServer(t)
	ctx := t.Context()

	require.NoError(t, scanner.Connect(ctx), "authentication and the version of the server")
	declared, err := scanner.Capabilities(ctx)
	require.NoError(t, err)
	t.Logf("server %s, version %s, project %q", cfg.URL, declared.Version, cfg.ProjectName)

	known, knownRequest := artifact(knownDocument)
	scanName := cfg.ProjectName + "/" + known
	started := time.Now()
	report, err := scanner.Scan(ctx, knownRequest)
	require.NoError(t, err, "question 3: a CycloneDX 1.6 document as the driver merges it is imported and processed")
	t.Logf("scan of %s took %s, details %v, %d findings", known, time.Since(started).Round(time.Second), report.Details, len(report.Results[0].Vulnerabilities))
	versionURL, found, err := client.FindVersion(ctx, cfg.ProjectName, known)
	require.NoError(t, err)
	require.True(t, found)

	t.Run("1: what an import answers, and that it creates project and version", func(t *testing.T) {
		for _, e := range recorded.matching(http.MethodPost, "/api/scan/data") {
			t.Logf("POST /api/scan/data → %d in %s; Location %q, Content-Type %q, body %q",
				e.status, e.took.Round(time.Millisecond), e.header.Get("Location"), e.header.Get("Content-Type"), e.body)
		}
		t.Logf("the version is %s", versionURL)
	})

	t.Run("2: what names a scan, and what a second import of the same name does", func(t *testing.T) {
		scans, err := client.Scans(ctx, versionURL, scanName)
		require.NoError(t, err)
		for _, s := range scans {
			t.Logf("scan %q (assumed: begins with %q), id %s, state %s, matches %d, message %q", s.Name, scanName, s.ID, s.State, s.MatchCount, s.StatusMessage)
		}
		require.NotEmpty(t, scans, "the driver did not find its scan by the name it gave the document")

		merged, err := merge(scanName, knownRequest.Target.Parts)
		require.NoError(t, err)
		header, form := importRequest(t, cfg.ProjectName, known, merged)
		status, body, err := raw(ctx, client, http.MethodPost, "/api/scan/data", nil, header, form)
		require.NoError(t, err)
		t.Logf("the same document for the same version again → %d %q (assumed: accepted, replaces the scan)", status, body)

		other := strings.Repeat("0", digestHexLength-1) + "1"
		header, form = importRequest(t, cfg.ProjectName, other, merged)
		status, body, err = raw(ctx, client, http.MethodPost, "/api/scan/data", nil, header, form)
		require.NoError(t, err)
		t.Logf("the same document for version %s → %d %q (assumed: 409)", other, status, body)
	})

	t.Run("4: the states an import goes through, and the end of one black duck knows nothing of", func(t *testing.T) {
		states := map[string]int{}
		for _, e := range recorded.matching(http.MethodGet, "/bom-status") {
			states[fmt.Sprintf("%d %s", e.status, e.body)]++
		}
		t.Logf("answers of bom-status seen while waiting: %v (assumed: NOT_INCLUDED, BUILDING, then SUCCESS; 404 on a server before 2022.10.0)", states)

		unknown, unknownRequest := artifact(unknownDocument)
		started := time.Now()
		report, err := scanner.Scan(ctx, unknownRequest)
		t.Logf("scan of a document without a known component (%s) took %s: error %v (assumed: none, matchCount 0 ends the wait)", unknown, time.Since(started).Round(time.Second), err)
		if err == nil {
			t.Logf("details %v, %d findings", report.Details, len(report.Results[0].Vulnerabilities))
		}
		if url, found, err := client.FindVersion(ctx, cfg.ProjectName, unknown); err == nil && found {
			scans, err := client.Scans(ctx, url, cfg.ProjectName+"/"+unknown)
			t.Logf("its scans: %+v (error %v)", scans, err)
		}
	})

	t.Run("5: the shape of the vulnerable components", func(t *testing.T) {
		for _, query := range []url.Values{
			{"limit": {"500"}, "showUnscoredRelatedVulnerability": {"true"}},
			{"limit": {"500"}},
		} {
			started := time.Now()
			got, err := client.call(ctx, http.MethodGet, versionURL+"/vulnerable-bom-components", query, http.Header{"Accept": {mediaTypeBOM}}, nil)
			if err != nil {
				t.Logf("query %v → %v", query, err)
				continue
			}
			var listed page[map[string]any]
			require.NoError(t, json.Unmarshal(got.body, &listed, lenient))
			t.Logf("query %v → %d of %d items in %s, Content-Type %q", query, len(listed.Items), listed.TotalCount, time.Since(started).Round(time.Millisecond), got.header.Get("Content-Type"))
			if len(listed.Items) > 0 {
				t.Logf("members of an item: %v", slices.Sorted(maps.Keys(listed.Items[0])))
				if remediation, ok := listed.Items[0]["vulnerabilityWithRemediation"].(map[string]any); ok {
					t.Logf("members of its vulnerabilityWithRemediation: %v (needed: vulnerabilityName, a score or severity, remediationStatus, remediationCreatedAt/UpdatedAt/By)", slices.Sorted(maps.Keys(remediation)))
				}
			}
		}
	})

	t.Run("6: who and when the remediations say", func(t *testing.T) {
		kinds := map[string]int{}
		for component, err := range client.VulnerableComponents(ctx, versionURL) {
			require.NoError(t, err)
			v := component.Vulnerability
			comment := v.RemediationComment[:min(len(v.RemediationComment), 40)]
			kinds[fmt.Sprintf("status %s, created by %q, updated by %q, edited %t, comment %q → automated %t",
				v.RemediationStatus, v.RemediationCreatedBy, v.RemediationUpdatedBy, edited(&v), comment, scanner.automated(&v))]++
		}
		for kind, count := range kinds {
			t.Logf("%d × %s", count, kind)
		}
		t.Log("assumed: untouched entries are never edited; BDSA auto-remediation is told by its comment; a person shows as another updater with a later date")
	})

	t.Run("7: the notifications", func(t *testing.T) {
		since := time.Now().Add(-6 * 24 * time.Hour)
		types := map[string]int{}
		var times []string
		type item struct {
			Type      string `json:"type"`
			CreatedAt string `json:"createdAt"`
		}
		query := url.Values{"startDate": {since.UTC().Format(notificationTime)}}
		for found, err := range list[item](ctx, client, "/api/notifications", query, mediaTypeJSON, pageSizeNotifications) {
			if err != nil {
				t.Logf("reading all notifications: %v", err)
				break
			}
			types[found.Type]++
			if len(times) < 5 {
				times = append(times, found.CreatedAt)
			}
		}
		t.Logf("notifications of the last six days by type: %v; the first in the order of the server: %v", types, times)

		for _, format := range []string{notificationTime, time.RFC3339, "2006-01-02"} {
			status, body, err := raw(ctx, client, http.MethodGet, "/api/notifications", url.Values{"startDate": {since.UTC().Format(format)}, "limit": {"1"}}, http.Header{"Accept": {mediaTypeJSON}}, nil)
			require.NoError(t, err)
			t.Logf("startDate in the form %q → %d %.80q", format, status, body)
		}

		digests, next, err := scanner.Changes(ctx, formatCursor(since))
		require.NoError(t, err)
		t.Logf("the change feed since %s: %d digests %v, next cursor %s (a remediation changed by hand in the UI must not show here)", formatCursor(since), len(digests), digests, next)
	})

	t.Run("8: the vulnerability update report", func(t *testing.T) {
		body := fmt.Sprintf(`{"startDate":%q,"endDate":%q,"reportFormat":"CSV"}`,
			time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))
		got, err := client.call(ctx, http.MethodPost, "/api/vulnerability-update-reports", nil,
			http.Header{"Accept": {mediaTypeJSON}, "Content-Type": {mediaTypeJSON}}, []byte(body))
		if err != nil {
			t.Logf("POST /api/vulnerability-update-reports %s → %v (not built into the driver; 404 means the path is another)", body, err)
			return
		}
		t.Logf("POST /api/vulnerability-update-reports → %d, Location %q, body %.300q", got.status, got.header.Get("Location"), got.body)
	})

	t.Run("10: the sbom report, and what it lists of the vulnerable components", func(t *testing.T) {
		listed, statuses := map[string]string{}, map[string]int{}
		for component, err := range client.VulnerableComponents(ctx, versionURL) {
			require.NoError(t, err)
			listed[findingKey(&component)] = component.Vulnerability.RemediationStatus
		}
		for _, status := range listed {
			statuses[status]++
		}
		t.Logf("the list of vulnerable components has %d component versions with a vulnerability, by remediation status %v", len(listed), statuses)

		configured := client.report
		defer func() { client.report = configured }()
		for _, kind := range []string{ReportCycloneDX16, ReportCycloneDX15, ReportCycloneDX14} {
			client.report = kind
			started := time.Now()
			document, err := client.Report(ctx, versionURL, 2*time.Second)
			if err != nil {
				t.Logf("%s → %v (a scan then reports what the list says, with the reason in its details)", kind, err)
				continue
			}
			var read struct {
				SpecVersion     string                      `json:"specVersion"`
				Components      []jsontext.Value            `json:"components"`
				Vulnerabilities []map[string]jsontext.Value `json:"vulnerabilities"`
			}
			require.NoError(t, json.Unmarshal(document, &read, lenient), "the document of the report is JSON")
			t.Logf("%s → %d bytes in %s: specVersion %s, %d components, %d vulnerabilities (none: the SBOM template leaves them out)",
				kind, len(document), time.Since(started).Round(time.Millisecond), read.SpecVersion, len(read.Components), len(read.Vulnerabilities))
			if len(read.Components) > 0 {
				t.Logf("a component: %.500s", read.Components[0])
			}
			if len(read.Vulnerabilities) > 0 {
				first := read.Vulnerabilities[0]
				t.Logf("members of a vulnerability: %v; ratings %.300s; analysis %.300s (needed: a rating with score or severity, affects; hoped for: vector, analysis)",
					slices.Sorted(maps.Keys(first)), first["ratings"], first["analysis"])
			}

			reported, skipped, err := scanner.parseReport(bytes.NewReader(document))
			if err != nil {
				t.Logf("the reader of the shared package cannot read it: %v", err)
				continue
			}
			matched, unmatched, vectors, byStatus := 0, 0, 0, map[string]int{}
			for _, finding := range reported {
				if finding.PackageVersion == "" || strings.EqualFold(finding.PackageVersion, UnknownVersion) {
					finding.PackageVersion = UnknownVersion
				}
				status, ok := listed[finding.Key()]
				if !ok {
					if unmatched++; unmatched <= 3 {
						t.Logf("in the report and not in the list: %s", finding.Key())
					}
					continue
				}
				matched++
				byStatus[status]++
				if finding.CVSSVector != "" {
					vectors++
				}
			}
			t.Logf("the shared reader returns %d findings (%d skipped): %d are vulnerable components of the list (by remediation status %v, %d with a vector), %d are not "+
				"(assumed: none; component name, version and vulnerability id are the same in both places)", len(reported), skipped, matched, byStatus, vectors, unmatched)
		}
		for _, e := range recorded.matching(http.MethodPost, "/sbom-reports") {
			t.Logf("POST …/sbom-reports → %d in %s, Location %q, body %q", e.status, e.took.Round(time.Millisecond), e.header.Get("Location"), e.body)
		}
		states := map[string]int{}
		for _, e := range recorded.matching(http.MethodGet, "/reports/") {
			if strings.HasSuffix(e.path, "/download.zip") {
				t.Logf("GET …/download.zip → %d, Content-Type %q, Content-Disposition %q", e.status, e.header.Get("Content-Type"), e.header.Get("Content-Disposition"))
				continue
			}
			states[fmt.Sprintf("%d %.120s", e.status, e.body)]++
		}
		t.Logf("answers about a report while waiting: %v (assumed: a status other than COMPLETED and FAILED, then COMPLETED)", states)
		for _, e := range recorded.matching(http.MethodDelete, "/reports/") {
			t.Logf("DELETE of a report → %d %q", e.status, e.body)
		}
	})

	t.Run("11: writing a remediation and reading it back", func(t *testing.T) {
		if len(report.Results[0].Vulnerabilities) == 0 {
			t.Skip("black duck lists no vulnerability for the document: there is nothing to remediate")
		}
		finding := report.Results[0].Vulnerabilities[0]
		data, err := plugins.MarshalJSON(finding)
		require.NoError(t, err)
		held := func() VulnerableComponent {
			for component, err := range client.VulnerableComponents(ctx, versionURL) {
				require.NoError(t, err)
				if findingKey(&component) == finding.Key() {
					return component
				}
			}
			require.FailNow(t, "the vulnerable component is gone", finding.Key())
			return VulnerableComponent{}
		}
		say := func(what string) VulnerableComponent {
			component := held()
			v := component.Vulnerability
			t.Logf("%s: status %s, comment %q (%d characters), created %s by %q, updated %s by %q → automated %t",
				what, v.RemediationStatus, v.RemediationComment, utf8.RuneCountInString(v.RemediationComment),
				v.RemediationCreatedAt, v.RemediationCreatedBy, v.RemediationUpdatedAt, v.RemediationUpdatedBy, scanner.automated(&v))
			return component
		}
		before := say("before, " + finding.Key())
		if state := before.Vulnerability; edited(&state) && !strings.HasPrefix(state.RemediationComment, scan.WrittenAssessmentPrefix) {
			t.Skip("somebody decided about this vulnerability: the test does not write over it")
		}
		write := func(what, status, comment string) {
			results, err := scanner.WriteAssessments(ctx, knownRequest.Resource, []scan.AssessmentDecision{
				{Type: scan.FindingTypeVulnerability, Data: data, Status: status, Comment: comment},
			})
			if err != nil {
				t.Logf("%s → error %v", what, err)
				return
			}
			t.Logf("%s → %s %q", what, results[0].Outcome, results[0].Message)
		}
		put := func(what, contentType, body string) {
			status, answer, err := raw(ctx, client, http.MethodPut, before.RemediationURL, nil,
				http.Header{"Accept": {mediaTypeJSON}, "Content-Type": {contentType}}, []byte(body))
			require.NoError(t, err)
			t.Logf("%s → %d %q", what, status, answer)
		}

		since := time.Now()
		comment := scan.WrittenAssessmentPrefix + " e2e " + since.UTC().Format(time.RFC3339) + ": written by the real-server test of the driver"
		write(fmt.Sprintf("NOT_AFFECTED with the justification %q of the configuration (assumed: written, 202)", scanner.justifications["NOT_AFFECTED"]), "NOT_AFFECTED", comment)
		say("after the write (assumed: the status, the comment, the user of the token, automated)")
		write("the same again (assumed: unchanged)", "NOT_AFFECTED", comment)

		put("NOT_AFFECTED without a justification (is one needed on this call?)", mediaTypeJSON, fmt.Sprintf(`{"remediationStatus":"NOT_AFFECTED","comment":%q}`, comment))
		put("a status sent as "+mediaTypeBOM+" (the driver sends "+mediaTypeJSON+")", mediaTypeBOM, fmt.Sprintf(`{"remediationStatus":"NEEDS_REVIEW","comment":%q}`, comment))
		long := comment + " " + strings.Repeat("x", 4*MaxRemediationComment)
		put(fmt.Sprintf("a comment of %d characters (the driver cuts at %d: is that needed, or too much?)", utf8.RuneCountInString(long), MaxRemediationComment),
			mediaTypeJSON, fmt.Sprintf(`{"remediationStatus":"NEEDS_REVIEW","comment":%q}`, long))
		say("after the long comment (is it held as a whole, cut, or refused?)")

		write("no status (assumed: written, the remediation is NEW again)", "", "")
		say("after the reset (assumed: NEW without a comment)")

		for _, e := range recorded.matching(http.MethodPut, "/remediation") {
			t.Logf("PUT …/remediation → %d in %s, body %q", e.status, e.took.Round(time.Millisecond), e.body)
		}
		types := map[string]int{}
		type item struct {
			Type string `json:"type"`
		}
		query := url.Values{"startDate": {since.UTC().Format(notificationTime)}}
		for found, err := range list[item](ctx, client, "/api/notifications", query, mediaTypeJSON, pageSizeNotifications) {
			if err != nil {
				t.Logf("reading the notifications: %v", err)
				break
			}
			types[found.Type]++
		}
		digests, _, err := scanner.Changes(ctx, formatCursor(since))
		require.NoError(t, err)
		t.Logf("notifications since the first write, by type: %v; the change feed returns %v (does black duck announce a remediation that was written? "+
			"If so, people's decisions arrive with the feed and not only with the resync)", types, digests)
	})

	t.Run("9: requests the server turned away", func(t *testing.T) {
		recorded.mu.Lock()
		defer recorded.mu.Unlock()
		turned := 0
		for _, e := range recorded.seen {
			if e.status == http.StatusTooManyRequests || e.status == http.StatusServiceUnavailable {
				turned++
				t.Logf("%s %s → %d, Retry-After %q", e.method, e.path, e.status, e.header.Get("Retry-After"))
			}
		}
		t.Logf("%d of %d requests were answered 429 or 503 at %v requests per second", turned, len(recorded.seen), cfg.RateLimit.RequestsPerSecond)
	})
}

// importRequest returns the header and the body of an import the way the client sends
// it.
func importRequest(t *testing.T, project, version string, document []byte) (http.Header, []byte) {
	t.Helper()
	body, contentType, err := importForm(project, version, project+"-"+version+".json", document, MediaTypeCycloneDX)
	require.NoError(t, err)
	return http.Header{"Accept": {mediaTypeJSON}, "Content-Type": {contentType}}, body
}
