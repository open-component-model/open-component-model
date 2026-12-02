package blackducktest_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
)

const (
	project = "odg"
	version = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var zlib = blackducktest.Finding{Component: "zlib", Version: "1.2.11", ID: "CVE-2018-25032", Related: "BDSA-2018-0001", BaseScore: new(7.5), Severity: "HIGH"}

// caller sends requests to a server the way a client of Black Duck does.
type caller struct {
	t      *testing.T
	fake   *blackducktest.Server
	client *http.Client
	bearer string
}

func newCaller(t *testing.T, fake *blackducktest.Server) *caller {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	c := &caller{t: t, fake: fake, client: &http.Client{Transport: transport, Timeout: time.Minute}}
	status, granted := c.do(http.MethodPost, "/api/tokens/authenticate", http.Header{"Authorization": {"token " + fake.APIToken}}, nil)
	require.Equal(t, http.StatusOK, status)
	c.bearer, _ = granted["bearerToken"].(string)
	require.NotEmpty(t, c.bearer)
	return c
}

// do sends a request and returns the status and the JSON object of the answer. target
// is a path or a URL of the server.
func (c *caller) do(method, target string, header http.Header, body io.Reader) (int, map[string]any) {
	c.t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = c.fake.URL + target
	}
	request, err := http.NewRequestWithContext(c.t.Context(), method, target, body)
	require.NoError(c.t, err)
	if c.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := c.client.Do(request)
	require.NoError(c.t, err)
	defer func() { require.NoError(c.t, response.Body.Close()) }()
	content, err := io.ReadAll(response.Body)
	require.NoError(c.t, err)
	var answer map[string]any
	if len(content) > 0 {
		require.NoError(c.t, json.Unmarshal(content, &answer), "%s", content)
	}
	return response.StatusCode, answer
}

func (c *caller) get(target, accept string) (int, map[string]any) {
	c.t.Helper()
	return c.do(http.MethodGet, target, http.Header{"Accept": {accept}}, nil)
}

// items returns the items of a list.
func (c *caller) items(target, accept string) []map[string]any {
	c.t.Helper()
	status, answer := c.get(target, accept)
	require.Equal(c.t, http.StatusOK, status, "%v", answer)
	listed, _ := answer["items"].([]any)
	items := make([]map[string]any, 0, len(listed))
	for _, item := range listed {
		object, ok := item.(map[string]any)
		require.True(c.t, ok)
		items = append(items, object)
	}
	return items
}

// upload imports a document and returns the status of the answer.
func (c *caller) upload(projectName, versionName, fileName, mediaType, document string) int {
	c.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(c.t, form.WriteField("projectName", projectName))
	require.NoError(c.t, form.WriteField("versionName", versionName))
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", fileName)},
		"Content-Type":        {mediaType},
	})
	require.NoError(c.t, err)
	_, err = file.Write([]byte(document))
	require.NoError(c.t, err)
	require.NoError(c.t, form.Close())
	status, _ := c.do(http.MethodPost, "/api/scan/data", http.Header{"Content-Type": {form.FormDataContentType()}}, &body)
	return status
}

func document(name string) string {
	return `{"bomFormat":"CycloneDX","specVersion":"1.6","metadata":{"component":{"type":"application","name":"` + name + `"}},"components":[]}`
}

func href(t *testing.T, object map[string]any) string {
	t.Helper()
	meta, ok := object["_meta"].(map[string]any)
	require.True(t, ok, "%v", object)
	link, _ := meta["href"].(string)
	require.NotEmpty(t, link)
	return link
}

func link(t *testing.T, object map[string]any, rel string) string {
	t.Helper()
	meta, ok := object["_meta"].(map[string]any)
	require.True(t, ok, "%v", object)
	links, _ := meta["links"].([]any)
	for _, entry := range links {
		if l, ok := entry.(map[string]any); ok && l["rel"] == rel {
			target, _ := l["href"].(string)
			return target
		}
	}
	require.Fail(t, "no link", "%s in %v", rel, object)
	return ""
}

func TestAuthentication(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithVersion("2025.10.1"))
	anonymous := &caller{t: t, fake: fake, client: http.DefaultClient}

	status, answer := anonymous.get("/api/current-version", "application/json")
	require.Equal(t, http.StatusOK, status, "the version needs no authentication")
	require.Equal(t, "2025.10.1", answer["version"])

	status, answer = anonymous.get("/api/projects", "application/json")
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, "{core.rest.unauthorized}", answer["errorCode"])

	for _, authorization := range []string{"", "token wrong", "Bearer " + fake.APIToken} {
		status, _ = anonymous.do(http.MethodPost, "/api/tokens/authenticate", http.Header{"Authorization": {authorization}}, nil)
		require.Equal(t, http.StatusUnauthorized, status, "%q", authorization)
	}

	authenticated := newCaller(t, fake)
	status, _ = authenticated.get("/api/projects", "application/json")
	require.Equal(t, http.StatusOK, status)

	fake.ExpireTokens()
	status, _ = authenticated.get("/api/projects", "application/json")
	require.Equal(t, http.StatusUnauthorized, status, "a token that ended")

	status, _ = authenticated.get("/api/users", "application/json")
	require.Equal(t, http.StatusNotFound, status, "what the server does not have")
}

func TestImportIsProcessedOverTime(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithProcessing(2, 2), blackducktest.WithCreationDelay(1))
	fake.SetFindings(zlib)
	c := newCaller(t, fake)

	require.Equal(t, http.StatusCreated, c.upload(project, version, "sbom.json", blackducktest.MediaTypeCycloneDX, document("odg/"+version)))
	imports := fake.Imports()
	require.Len(t, imports, 1)
	require.Equal(t, "odg/"+version, imports[0].ScanName, "the scan is named after what the document says it is about")

	// The filter matches every name that contains what is asked for.
	projects := c.items("/api/projects?q="+url.QueryEscape("name:OD"), "application/json")
	require.Len(t, projects, 1)
	require.Equal(t, project, projects[0]["name"])
	versions := link(t, projects[0], "versions")
	require.Empty(t, c.items(versions+"?q="+url.QueryEscape("versionName:"+version), "application/json"), "the version is being created")
	listed := c.items(versions+"?q="+url.QueryEscape("versionName:"+version[:8]), "application/json")
	require.Len(t, listed, 1)
	versionURL := href(t, listed[0])

	locations := c.items("/api/codelocations?q="+url.QueryEscape("name:odg/"), "application/json")
	require.Len(t, locations, 1)
	require.Equal(t, versionURL, locations[0]["mappedProjectVersion"])
	latest := link(t, locations[0], "latest-scan")

	var scanID string
	for _, want := range []string{"STARTED", "STARTED", "SUCCESS", "SUCCESS"} {
		status, summary := c.get(latest, "application/json")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, want, summary["scanState"])
		require.InDelta(t, 1, summary["matchCount"], 0)
		scanID = href(t, summary)[strings.LastIndex(href(t, summary), "/")+1:]
	}

	status, _ := c.get(versionURL+"/bom-status/"+scanID, "application/json")
	require.Equal(t, http.StatusNotAcceptable, status, "the BOM resources are served in one media type only")
	status, _ = c.get(versionURL+"/vulnerable-bom-components", "application/vnd.blackducksoftware.bill-of-materials-8+json")
	require.Equal(t, http.StatusNotAcceptable, status)

	require.Empty(t, c.items(versionURL+"/vulnerable-bom-components", blackducktest.MediaTypeBOM), "nothing before the BOM is built")
	_, whole := c.get(versionURL+"/bom-status", blackducktest.MediaTypeBOM)
	require.Equal(t, "PROCESSING", whole["status"])
	for _, want := range []string{"BUILDING", "BUILDING", "SUCCESS", "SUCCESS"} {
		_, state := c.get(versionURL+"/bom-status/"+scanID, blackducktest.MediaTypeBOM)
		require.Equal(t, want, state["status"])
	}
	_, whole = c.get(versionURL+"/bom-status", blackducktest.MediaTypeBOM)
	require.Equal(t, "UP_TO_DATE", whole["status"])

	components := c.items(versionURL+"/vulnerable-bom-components", blackducktest.MediaTypeBOM)
	require.Len(t, components, 1)
	require.Equal(t, "zlib", components[0]["componentName"])
	require.NotContains(t, components[0], "packageUrl", "a member without a value is absent")
	remediation, ok := components[0]["vulnerabilityWithRemediation"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "CVE-2018-25032", remediation["vulnerabilityName"])
	require.Equal(t, "NEW", remediation["remediationStatus"])
	require.Equal(t, remediation["remediationCreatedAt"], remediation["remediationUpdatedAt"], "never changed")
	require.Equal(t, blackducktest.DefaultUser, remediation["remediationUpdatedBy"])
	require.NotContains(t, remediation, "remediationComment")
	require.NotContains(t, remediation, "overallScore")
	require.True(t, strings.HasSuffix(remediation["relatedVulnerability"].(string), "/api/vulnerabilities/BDSA-2018-0001"), "the related vulnerability is a URL")

	t.Run("a person changes the remediation", func(t *testing.T) {
		fake.Remediate(project, version, "zlib", "CVE-2018-25032", blackducktest.Remediation{Status: "MITIGATED", Comment: "not reachable", By: "jane"})
		changed, ok := c.items(versionURL+"/vulnerable-bom-components", blackducktest.MediaTypeBOM)[0]["vulnerabilityWithRemediation"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "MITIGATED", changed["remediationStatus"])
		require.Equal(t, "not reachable", changed["remediationComment"])
		require.Equal(t, "jane", changed["remediationUpdatedBy"])
		require.Equal(t, blackducktest.DefaultUser, changed["remediationCreatedBy"])
		require.Greater(t, changed["remediationUpdatedAt"], changed["remediationCreatedAt"])
	})

	t.Run("notifications", func(t *testing.T) {
		fake.AddFinding(project, version, blackducktest.Finding{Component: "zlib", Version: "1.2.11", ID: "CVE-2022-37434", Severity: "CRITICAL"})
		fake.DropFinding(project, version, "zlib", "CVE-2018-25032")

		status, _ := c.get("/api/notifications?startDate=2026-01-01", "application/json")
		require.Equal(t, http.StatusBadRequest, status, "dates have milliseconds and are UTC")

		notifications := c.items("/api/notifications?limit=100&filter="+url.QueryEscape("notificationType:VULNERABILITY"), "application/json")
		var kinds []any
		for _, n := range notifications {
			kinds = append(kinds, n["type"])
		}
		require.Equal(t, []any{"VULNERABILITY", "VULNERABILITY", "VERSION_BOM_CODE_LOCATION_BOM_COMPUTED"}, kinds,
			"newest first; the filter is not applied; a changed remediation is not announced")
		content, ok := notifications[0]["content"].(map[string]any)
		require.True(t, ok)
		require.Len(t, content["deletedVulnerabilityIds"], 1)
		affected, ok := content["affectedProjectVersions"].([]any)
		require.True(t, ok)
		require.Equal(t, map[string]any{"projectName": project, "projectVersionName": version, "projectVersion": versionURL}, affected[0])

		future := time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
		require.Empty(t, c.items("/api/notifications?startDate="+future, "application/json"))
	})
}

func TestImportNamesAndReplacesScans(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithProcessing(0, 0))
	c := newCaller(t, fake)

	require.Equal(t, http.StatusCreated, c.upload(project, version, "first.json", blackducktest.MediaTypeCycloneDX, document("odg/a")))
	require.Equal(t, http.StatusCreated, c.upload(project, version, "again.json", blackducktest.MediaTypeCycloneDX, document("odg/a")), "the same name replaces the scan of the same version")
	require.Len(t, c.items("/api/codelocations?limit=100", "application/json"), 1)

	require.Equal(t, http.StatusConflict, c.upload(project, "another", "first.json", blackducktest.MediaTypeCycloneDX, document("odg/a")), "the name belongs to a scan of another version")
	require.Equal(t, []string{version}, fake.Versions(project), "a refused import creates nothing")

	require.Equal(t, http.StatusCreated, c.upload(project, version, "unnamed.json", blackducktest.MediaTypeCycloneDX, `{"bomFormat":"CycloneDX"}`))
	require.Equal(t, "unnamed.json", fake.Imports()[2].ScanName, "a document that does not say what it is about is named after its file")

	require.Equal(t, http.StatusBadRequest, c.upload(project, version, "x.json", blackducktest.MediaTypeCycloneDX, `{"spdxVersion":"SPDX-2.3"}`))
	require.Equal(t, http.StatusUnsupportedMediaType, c.upload(project, version, "x.json", "application/spdx", `{"spdxVersion":"SPDX-2.3"}`))
	require.Equal(t, http.StatusBadRequest, c.upload("", version, "x.json", blackducktest.MediaTypeCycloneDX, document("odg/b")))
	require.Len(t, fake.Imports(), 3)
}

func TestServerWithoutAStatusPerScan(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithoutScanBOMStatus(), blackducktest.WithProcessing(0, 2))
	fake.SetFindings(zlib)
	c := newCaller(t, fake)
	require.Equal(t, http.StatusCreated, c.upload(project, version, "sbom.json", blackducktest.MediaTypeCycloneDX, document("odg/"+version)))

	versionURL := href(t, c.items(link(t, c.items("/api/projects", "application/json")[0], "versions"), "application/json")[0])
	latest := link(t, c.items("/api/codelocations", "application/json")[0], "latest-scan")
	_, summary := c.get(latest, "application/json")
	require.Equal(t, "SUCCESS", summary["scanState"])
	scanID := href(t, summary)[strings.LastIndex(href(t, summary), "/")+1:]

	status, _ := c.get(versionURL+"/bom-status/"+scanID, blackducktest.MediaTypeBOM)
	require.Equal(t, http.StatusNotFound, status, "the server does not tell per scan")

	var seen []any
	for range 5 {
		_, state := c.get(versionURL+"/bom-status", blackducktest.MediaTypeBOM)
		seen = append(seen, state["status"])
	}
	require.Equal(t, []any{"UP_TO_DATE", "PROCESSING", "PROCESSING", "UP_TO_DATE", "UP_TO_DATE"}, seen,
		"up to date once before the BOM is begun")
	require.Len(t, c.items(versionURL+"/vulnerable-bom-components", blackducktest.MediaTypeBOM), 1)
}

func TestListsArePaged(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithMaxPageSize(2), blackducktest.WithProcessing(0, 0))
	c := newCaller(t, fake)
	for _, name := range []string{"a", "b", "c"} {
		require.Equal(t, http.StatusCreated, c.upload(project, name, name+".json", blackducktest.MediaTypeCycloneDX, document("odg/"+name)))
	}

	status, first := c.get("/api/codelocations?limit=100", "application/json")
	require.Equal(t, http.StatusOK, status)
	require.InDelta(t, 3, first["totalCount"], 0)
	require.Len(t, first["items"], 2, "the server caps the size of a page")
	require.Len(t, c.items("/api/codelocations?limit=100&offset=2", "application/json"), 1)
	require.Empty(t, c.items("/api/codelocations?limit=100&offset=3", "application/json"))
	require.Len(t, c.items("/api/codelocations", "application/json"), 2)

	fake.RejectNext(1, http.StatusTooManyRequests, "7")
	status, _ = c.get("/api/codelocations", "application/json")
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Equal(t, 1, fake.Rejected())
	require.Equal(t, 5, fake.Count(http.MethodGet, "/api/codelocations"))
}
