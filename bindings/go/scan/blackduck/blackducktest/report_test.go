package blackducktest_test

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
)

// built imports a document for the version of the tests into a server that processes
// imports at once, has the BOM built and returns the URL of the version.
func built(t *testing.T, c *caller) string {
	t.Helper()
	require.Equal(t, http.StatusCreated, c.upload(project, version, "sbom.json", blackducktest.MediaTypeCycloneDX, document("odg/"+version)))
	projects := c.items("/api/projects?q="+url.QueryEscape("name:"+project), "application/json")
	require.Len(t, projects, 1)
	versions := c.items(link(t, projects[0], "versions"), "application/json")
	require.Len(t, versions, 1)
	versionURL := href(t, versions[0])

	locations := c.items("/api/codelocations?q="+url.QueryEscape("name:odg/"), "application/json")
	require.Len(t, locations, 1)
	status, summary := c.get(link(t, locations[0], "latest-scan"), "application/json")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "SUCCESS", summary["scanState"])
	status, bom := c.get(versionURL+"/bom-status/"+path.Base(href(t, summary)), blackducktest.MediaTypeBOM)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "SUCCESS", bom["status"])
	return versionURL
}

// remediations returns the vulnerable components of a version by the id of their
// vulnerability: the vulnerabilityWithRemediation member and the URL of the item.
func remediations(t *testing.T, c *caller, versionURL string) (map[string]map[string]any, map[string]string) {
	t.Helper()
	states, urls := map[string]map[string]any{}, map[string]string{}
	for _, item := range c.items(versionURL+"/vulnerable-bom-components?limit=100", blackducktest.MediaTypeBOM) {
		state, ok := item["vulnerabilityWithRemediation"].(map[string]any)
		require.True(t, ok)
		id, _ := state["vulnerabilityName"].(string)
		states[id], urls[id] = state, href(t, item)
	}
	return states, urls
}

// put asks the server to set a remediation.
func (c *caller) put(target, contentType, body string) (int, map[string]any) {
	c.t.Helper()
	return c.do(http.MethodPut, target, http.Header{"Content-Type": {contentType}}, strings.NewReader(body))
}

func TestRemediationIsUpdated(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithProcessing(0, 0), blackducktest.WithCommentLimit(40))
	fake.SetFindings(zlib, blackducktest.Finding{Component: "curl", Version: "7.79.0", ID: "CVE-2024-0300", Severity: "LOW"})
	c := newCaller(t, fake)
	versionURL := built(t, c)
	before, urls := remediations(t, c, versionURL)
	require.Equal(t, "NEW", before["CVE-2018-25032"]["remediationStatus"])
	notifications := len(c.items("/api/notifications?limit=100", "application/json"))

	status, _ := c.put(urls["CVE-2018-25032"], "application/json", `{"remediationStatus":"IGNORED","comment":"accepted","componentName":"zlib"}`)
	require.Equal(t, http.StatusAccepted, status, "members the server has no use for are ignored")
	after, _ := remediations(t, c, versionURL)
	state := after["CVE-2018-25032"]
	require.Equal(t, "IGNORED", state["remediationStatus"])
	require.Equal(t, "accepted", state["remediationComment"])
	require.Equal(t, blackducktest.DefaultUser, state["remediationUpdatedBy"])
	require.NotEqual(t, state["remediationCreatedAt"], state["remediationUpdatedAt"], "a change is later than what it changes")
	require.Equal(t, before["CVE-2024-0300"], after["CVE-2024-0300"], "nothing else changes")
	require.Len(t, c.items("/api/notifications?limit=100", "application/json"), notifications, "no notification follows a changed remediation")

	status, _ = c.put(urls["CVE-2018-25032"], blackducktest.MediaTypeBOM, `{"remediationStatus":"NEW","comment":""}`)
	require.Equal(t, http.StatusAccepted, status)
	after, _ = remediations(t, c, versionURL)
	require.Equal(t, "NEW", after["CVE-2018-25032"]["remediationStatus"])
	require.NotContains(t, after["CVE-2018-25032"], "remediationComment", "a comment that is empty is absent")

	refused := []struct {
		name, target, contentType, body string
		status                          int
		why                             string
	}{
		{name: "another media type", contentType: "text/plain", body: `{"remediationStatus":"IGNORED"}`, status: http.StatusUnsupportedMediaType, why: "is updated as"},
		{name: "no JSON", contentType: "application/json", body: `IGNORED`, status: http.StatusBadRequest, why: "cannot be read"},
		{name: "a status that is none", contentType: "application/json", body: `{"remediationStatus":"FIXED"}`, status: http.StatusBadRequest, why: "is none this server knows"},
		{name: "not affected without a justification", contentType: "application/json", body: `{"remediationStatus":"NOT_AFFECTED"}`, status: http.StatusBadRequest, why: "needs a remediationJustification"},
		{name: "a justification of another status", contentType: "application/json", body: `{"remediationStatus":"NOT_AFFECTED","remediationJustification":"VENDOR_FIX"}`, status: http.StatusBadRequest, why: "needs a remediationJustification"},
		{name: "a justification nobody asked for", contentType: "application/json", body: `{"remediationStatus":"IGNORED","remediationJustification":"NO_CODE"}`, status: http.StatusBadRequest, why: "takes no remediationJustification"},
		{name: "a comment that is too long", contentType: "application/json", body: `{"remediationStatus":"IGNORED","comment":"` + strings.Repeat("ä", 41) + `"}`, status: http.StatusBadRequest, why: "longer than 40 characters"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			updates := len(fake.Updates())
			status, answer := c.put(urls["CVE-2024-0300"], tc.contentType, tc.body)
			require.Equal(t, tc.status, status, "%v", answer)
			require.Contains(t, answer["errorMessage"], tc.why)
			recorded := fake.Updates()
			require.Len(t, recorded, updates+1)
			require.Contains(t, recorded[updates].Refused, tc.why, "what was refused is recorded with the reason")
			after, _ := remediations(t, c, versionURL)
			require.Equal(t, before["CVE-2024-0300"], after["CVE-2024-0300"])
		})
	}

	t.Run("a justification with the status that needs one", func(t *testing.T) {
		for body, want := range map[string]string{
			`{"remediationStatus":"NOT_AFFECTED","remediationJustification":"NOT_CONTROLLED","comment":"` + strings.Repeat("ä", 40) + `"}`: "NOT_AFFECTED",
			`{"remediationStatus":"AFFECTED","remediationJustification":"WORKAROUND"}`:                                                     "AFFECTED",
		} {
			status, answer := c.put(urls["CVE-2024-0300"], "application/json", body)
			require.Equal(t, http.StatusAccepted, status, "%v", answer)
			after, _ := remediations(t, c, versionURL)
			require.Equal(t, want, after["CVE-2024-0300"]["remediationStatus"])
		}
	})

	t.Run("a vulnerability the version does not have", func(t *testing.T) {
		gone := strings.Replace(urls["CVE-2024-0300"], "CVE-2024-0300", "CVE-2024-9999", 1)
		status, _ := c.put(gone, "application/json", `{"remediationStatus":"IGNORED"}`)
		require.Equal(t, http.StatusNotFound, status)
	})

	t.Run("a server before 2025.1.0 knows three statuses less", func(t *testing.T) {
		old := blackducktest.New(t, blackducktest.WithProcessing(0, 0), blackducktest.WithVersion("2024.10.1"))
		old.SetFindings(zlib)
		c := newCaller(t, old)
		_, urls := remediations(t, c, built(t, c))
		for _, late := range []string{"AFFECTED", "NOT_AFFECTED", "UNDER_INVESTIGATION"} {
			status, _ := c.put(urls["CVE-2018-25032"], "application/json", `{"remediationStatus":"`+late+`","remediationJustification":"NO_CODE"}`)
			require.Equal(t, http.StatusBadRequest, status, late)
		}
		status, _ := c.put(urls["CVE-2018-25032"], "application/json", `{"remediationStatus":"MITIGATED"}`)
		require.Equal(t, http.StatusAccepted, status)
	})
}

// reported asks for a report of a version, waits for it and returns the document in
// it and the URL of the report.
func reported(t *testing.T, c *caller, versionURL, kind string) (map[string]any, string) {
	t.Helper()
	location := requested(t, c, versionURL, kind)
	for range 100 {
		status, state := c.get(location, "application/json")
		require.Equal(t, http.StatusOK, status)
		if state["status"] != "IN_PROGRESS" {
			require.Equal(t, "COMPLETED", state["status"])
			return downloaded(t, c, location), location
		}
	}
	require.Fail(t, "the report was never written")
	return nil, ""
}

// requested asks for a report of a version and returns where it is.
func requested(t *testing.T, c *caller, versionURL, kind string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, versionURL+"/sbom-reports",
		strings.NewReader(`{"reportFormat":"JSON","reportType":"SBOM","sbomType":"`+kind+`","includeSubprojects":false}`))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+c.bearer)
	request.Header.Set("Content-Type", blackducktest.MediaTypeReport)
	response, err := c.client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusCreated, response.StatusCode)
	location := response.Header.Get("Location")
	require.NotEmpty(t, location, "the answer says where the report is")
	return location
}

// downloaded downloads a report and returns the one document in its archive.
func downloaded(t *testing.T, c *caller, location string) map[string]any {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location+"/download.zip", nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+c.bearer)
	request.Header.Set("Accept", "application/zip")
	response, err := c.client.Do(request)
	require.NoError(t, err)
	content, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode, "%s", content)
	require.Equal(t, "application/zip", response.Header.Get("Content-Type"))

	packed, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	require.NoError(t, err)
	require.Len(t, packed.File, 1, "the archive holds the one document")
	require.True(t, strings.HasSuffix(packed.File[0].Name, ".json"), packed.File[0].Name)
	require.Contains(t, packed.File[0].Name, "/", "in a directory")
	file, err := packed.File[0].Open()
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.UnmarshalRead(file, &document))
	require.NoError(t, file.Close())
	return document
}

func TestReportIsWrittenOverTime(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithProcessing(0, 0), blackducktest.WithReportProcessing(2))
	fake.SetFindings(zlib)
	c := newCaller(t, fake)
	versionURL := built(t, c)

	location := requested(t, c, versionURL, "CYCLONEDX_16")
	require.True(t, strings.HasPrefix(location, versionURL+"/reports/"), location)
	for _, want := range []string{"IN_PROGRESS", "IN_PROGRESS", "COMPLETED", "COMPLETED"} {
		if want == "IN_PROGRESS" {
			status, _ := c.get(location+"/download.zip", "application/zip")
			require.Equal(t, http.StatusNotFound, status, "a report that is not written cannot be downloaded")
		}
		status, state := c.get(location, "application/json")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, want, state["status"])
		require.Equal(t, "SBOM", state["reportType"])
	}
	status, _ := c.get(location+"/download.zip", "application/json")
	require.Equal(t, http.StatusNotAcceptable, status, "a report is an archive")
	document := downloaded(t, c, location)
	require.Equal(t, "CycloneDX", document["bomFormat"])
	require.Equal(t, "1.6", document["specVersion"])
	require.Equal(t, []blackducktest.Report{{Project: project, Version: version, Kind: "CYCLONEDX_16", Status: "COMPLETED", Downloaded: 1}}, fake.Reports())

	status, _ = c.do(http.MethodDelete, location, nil, nil)
	require.Equal(t, http.StatusNoContent, status)
	status, _ = c.get(location, "application/json")
	require.Equal(t, http.StatusNotFound, status, "a report that was removed is gone")
	require.True(t, fake.Reports()[0].Deleted)

	t.Run("what the server does not write", func(t *testing.T) {
		for name, request := range map[string][2]string{
			"another media type": {"application/json", `{"reportFormat":"JSON","sbomType":"CYCLONEDX_16"}`},
			"an SPDX report":     {blackducktest.MediaTypeReport, `{"reportFormat":"JSON","sbomType":"SPDX_23"}`},
			"another format":     {blackducktest.MediaTypeReport, `{"reportFormat":"YAML","sbomType":"CYCLONEDX_16"}`},
			"no JSON":            {blackducktest.MediaTypeReport, `CYCLONEDX_16`},
		} {
			status, _ := c.do(http.MethodPost, versionURL+"/sbom-reports", http.Header{"Content-Type": {request[0]}}, strings.NewReader(request[1]))
			require.GreaterOrEqual(t, status, 400, name)
			require.Less(t, status, 500, name)
		}
		require.Len(t, fake.Reports(), 1)
	})

	t.Run("a report that fails, and one that holds something else", func(t *testing.T) {
		fake.ReportsEndIn("FAILED")
		location := requested(t, c, versionURL, "CYCLONEDX_15")
		for _, want := range []string{"IN_PROGRESS", "IN_PROGRESS", "FAILED"} {
			_, state := c.get(location, "application/json")
			require.Equal(t, want, state["status"])
		}
		status, _ := c.get(location+"/download.zip", "application/zip")
		require.Equal(t, http.StatusNotFound, status)

		fake.ReportsEndIn("COMPLETED")
		fake.ReportsHold(func([]byte) []byte { return []byte(`{"something":"else"}`) })
		document, _ := reported(t, c, versionURL, "CYCLONEDX_15")
		require.Equal(t, map[string]any{"something": "else"}, document)
	})

	t.Run("a server that knows no reports", func(t *testing.T) {
		old := blackducktest.New(t, blackducktest.WithProcessing(0, 0), blackducktest.WithoutReports())
		old.SetFindings(zlib)
		c := newCaller(t, old)
		status, _ := c.do(http.MethodPost, built(t, c)+"/sbom-reports", http.Header{"Content-Type": {blackducktest.MediaTypeReport}},
			strings.NewReader(`{"reportFormat":"JSON","sbomType":"CYCLONEDX_16"}`))
		require.Equal(t, http.StatusNotFound, status)
	})
}

// listedIn returns the vulnerabilities of a report by their id.
func listedIn(t *testing.T, document map[string]any) map[string]map[string]any {
	t.Helper()
	vulnerabilities := map[string]map[string]any{}
	listed, _ := document["vulnerabilities"].([]any)
	for _, entry := range listed {
		vulnerability, ok := entry.(map[string]any)
		require.True(t, ok)
		id, _ := vulnerability["id"].(string)
		vulnerabilities[id] = vulnerability
	}
	return vulnerabilities
}

func TestReportListsWhatTheVersionOfTheServerLists(t *testing.T) {
	findings := []blackducktest.Finding{
		{Component: "a", Version: "1", ID: "CVE-2024-0001", BaseScore: new(9.8), Severity: "CRITICAL", Vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", PackageURL: "pkg:generic/a@1"},
		{Component: "b", ID: "CVE-2024-0002", Severity: "LOW"},
		{Component: "c", Version: "1", ID: "CVE-2024-0003"},
		{Component: "d", Version: "1", ID: "CVE-2024-0004", BaseScore: new(5.0)},
		{Component: "e", Version: "1", ID: "CVE-2024-0005", BaseScore: new(5.0)},
		{Component: "f", Version: "1", ID: "CVE-2024-0006", BaseScore: new(5.0)},
		{Component: "g", Version: "1", ID: "BDSA-2024-0007", BaseScore: new(5.0)},
	}
	remediate := func(fake *blackducktest.Server, late bool) {
		fake.Remediate(project, version, "d", "CVE-2024-0004", blackducktest.Remediation{Status: "IGNORED", By: "jane"})
		fake.Remediate(project, version, "e", "CVE-2024-0005", blackducktest.Remediation{Status: "DUPLICATE", By: "jane"})
		fake.Remediate(project, version, "f", "CVE-2024-0006", blackducktest.Remediation{Status: "MITIGATED", By: "jane"})
		fake.Remediate(project, version, "g", "BDSA-2024-0007", blackducktest.Remediation{Status: "PATCHED", By: "jane"})
		if late {
			fake.Remediate(project, version, "b", "CVE-2024-0002", blackducktest.Remediation{Status: "NOT_AFFECTED", By: "jane"})
		}
	}

	tests := []struct {
		name     string
		options  []blackducktest.Option
		want     []string
		analyses map[string]any
		enhanced bool
	}{
		{
			name: "2026.1.1: everything but what is ignored or a duplicate", options: []blackducktest.Option{blackducktest.WithVersion("2026.1.1")},
			want: []string{"CVE-2024-0001", "CVE-2024-0002", "CVE-2024-0003", "CVE-2024-0006", "BDSA-2024-0007"}, enhanced: true,
			analyses: map[string]any{
				"CVE-2024-0001":  map[string]any{"state": "in_triage"},
				"CVE-2024-0002":  map[string]any{"state": "not_affected"},
				"CVE-2024-0006":  map[string]any{"state": "not_affected", "justification": "protected_by_mitigating_control"},
				"BDSA-2024-0007": map[string]any{"state": "resolved"},
			},
		},
		{
			name: "2025.10.1: nor what is new", options: []blackducktest.Option{blackducktest.WithVersion("2025.10.1")},
			want: []string{"CVE-2024-0002", "CVE-2024-0006", "BDSA-2024-0007"}, enhanced: true,
		},
		{
			name: "2024.7.0: every vulnerability, without analysis and vector", options: []blackducktest.Option{blackducktest.WithVersion("2024.7.0")},
			want: []string{"CVE-2024-0001", "CVE-2024-0002", "CVE-2024-0003", "CVE-2024-0004", "CVE-2024-0005", "CVE-2024-0006", "BDSA-2024-0007"},
		},
		{name: "a template without vulnerabilities", options: []blackducktest.Option{blackducktest.WithoutReportVulnerabilities()}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := blackducktest.New(t, append([]blackducktest.Option{blackducktest.WithProcessing(0, 0), blackducktest.WithReportProcessing(0)}, tc.options...)...)
			fake.SetFindings(findings...)
			c := newCaller(t, fake)
			versionURL := built(t, c)
			remediate(fake, tc.enhanced)

			document, _ := reported(t, c, versionURL, "CYCLONEDX_16")
			components, _ := document["components"].([]any)
			require.Len(t, components, len(findings), "every component version of the BOM, whatever its vulnerabilities")
			versions := map[string]any{}
			for _, entry := range components {
				component, ok := entry.(map[string]any)
				require.True(t, ok)
				versions[component["name"].(string)] = component["version"]
			}
			require.Equal(t, "Unknown", versions["b"], "a component without a version")
			require.Equal(t, "1", versions["a"])

			listed := listedIn(t, document)
			if tc.want == nil {
				require.NotContains(t, document, "vulnerabilities")
				return
			}
			ids := make([]string, 0, len(listed))
			for id := range listed {
				ids = append(ids, id)
			}
			require.ElementsMatch(t, tc.want, ids)
			for id, analysis := range tc.analyses {
				require.Equal(t, analysis, listed[id]["analysis"], id)
			}
			if rated, ok := listed["CVE-2024-0001"]; ok {
				rating := rated["ratings"].([]any)[0].(map[string]any)
				require.InDelta(t, 9.8, rating["score"], 0)
				require.Equal(t, "critical", rating["severity"])
				if tc.enhanced {
					require.Equal(t, "CVSSv31", rating["method"])
					require.Equal(t, "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", rating["vector"])
				} else {
					require.NotContains(t, rating, "vector")
					require.NotContains(t, rated, "analysis")
				}
			}
			if unrated, ok := listed["CVE-2024-0003"]; ok {
				require.NotContains(t, unrated, "ratings", "nothing to rate it by")
			}
		})
	}
}
