package bdbatest_test

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

const (
	plainReport   = `{"reportType":"CYCLONEDX","reportOptions":{"format":"JSON"}}`
	triagesReport = `{"reportType":"VEX_TRIAGES_CYCLONEDX","reportOptions":{}}`
)

// asJSON are the headers of a request for a report.
var asJSON = map[string]string{"Accept": bdbatest.MediaTypeReportGenerate, "Content-Type": "application/json"}

// send sends a request with the API token of the server and returns the status and the
// answer as it is.
func send(t *testing.T, fake *bdbatest.Server, method, target, accept string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, fake.URL+target, nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+fake.APIToken)
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	content, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(content)
}

// ask asks for a report of a product and returns its id.
func ask(t *testing.T, fake *bdbatest.Server, product int, request string) int {
	t.Helper()
	status, header, answer := call(t, fake, http.MethodPost, "/api-v2/products/"+strconv.Itoa(product)+"/report", asJSON, request)
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, bdbatest.MediaTypeReportGenerate, header.Get("Content-Type"))
	return int(answer["reportId"].(float64))
}

// document downloads a report that is ready.
func document(t *testing.T, fake *bdbatest.Server, report int) map[string]any {
	t.Helper()
	status, header, answer := call(t, fake, http.MethodGet, "/api-v2/reports/"+strconv.Itoa(report)+"/download", map[string]string{"Accept": bdbatest.MediaTypeCycloneDX}, "")
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, bdbatest.MediaTypeCycloneDX, header.Get("Content-Type"))
	return answer
}

// listed returns the entries of a list of a document by the value of one of their
// members.
func listed(t *testing.T, document map[string]any, list, member string) map[string]map[string]any {
	t.Helper()
	entries := map[string]map[string]any{}
	for _, entry := range document[list].([]any) {
		object := entry.(map[string]any)
		entries[object[member].(string)] = object
	}
	return entries
}

func TestAReportIsMadeOverTime(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	fake := bdbatest.New(t, bdbatest.WithReportProcessing(2), bdbatest.WithClock(func() time.Time { return now }))
	id := fake.AddProduct("tool", nil, zlib, bdbatest.Component{Name: "busybox", PURL: "pkg:generic/busybox", Licenses: []string{"GPL-2.0-only"}})

	report := ask(t, fake, id, `{"reportType":"CYCLONEDX","reportOptions":{"format":"JSON","specVersion":"1.5","includePaths":false}}`)
	target := "/api-v2/reports/" + strconv.Itoa(report)
	require.Equal(t, []bdbatest.Report{{
		ID: report, ProductID: id, Type: bdbatest.ReportCycloneDX, Status: bdbatest.ReportBusy,
		Options: map[string]any{"format": "JSON", "specVersion": "1.5", "includePaths": false},
	}}, fake.Reports())

	status, _ := send(t, fake, http.MethodGet, target+"/download", bdbatest.MediaTypeCycloneDX)
	require.Equal(t, http.StatusBadRequest, status, "a report that is not ready cannot be downloaded")
	for range 2 {
		status, header, answer := call(t, fake, http.MethodGet, target, map[string]string{"Accept": bdbatest.MediaTypeReport}, "")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, bdbatest.MediaTypeReport, header.Get("Content-Type"))
		require.Equal(t, bdbatest.ReportBusy, answer["status"])
	}
	_, _, answer := call(t, fake, http.MethodGet, target, map[string]string{"Accept": bdbatest.MediaTypeReport}, "")
	require.Equal(t, bdbatest.ReportReady, answer["status"])
	require.Equal(t, bdbatest.ReportCycloneDX, answer["reportType"])

	exported := document(t, fake, report)
	require.Equal(t, "CycloneDX", exported["bomFormat"])
	require.Equal(t, "1.5", exported["specVersion"], "the version the request names")
	require.Equal(t, "tool", exported["metadata"].(map[string]any)["component"].(map[string]any)["name"])
	components := listed(t, exported, "components", "name")
	require.Equal(t, map[string]any{
		"type": "library", "bom-ref": "component-0", "name": "zlib", "version": "1.2.11",
		"licenses": []any{map[string]any{"license": map[string]any{"name": "Zlib"}}},
	}, components["zlib"])
	require.NotContains(t, components["busybox"], "version", "a component without a version has none")
	require.Equal(t, "pkg:generic/busybox", components["busybox"]["purl"])
	vulnerabilities := listed(t, exported, "vulnerabilities", "id")
	require.Len(t, vulnerabilities, 1, "a vulnerability of other versions of the component is not listed")
	require.Equal(t, map[string]any{
		"bom-ref": "vulnerability-0-CVE-2018-25032", "id": "CVE-2018-25032",
		"source":      map[string]any{"name": "NVD", "url": "https://nvd.nist.gov/vuln/detail/CVE-2018-25032"},
		"description": "Memory corruption.",
		"ratings": []any{
			map[string]any{"source": map[string]any{"name": "NVD"}, "score": 7.5, "severity": "high", "method": "CVSSv31", "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H"},
			map[string]any{"source": map[string]any{"name": "NVD"}, "score": 5.0, "severity": "medium", "method": "CVSSv2"},
		},
		"affects": []any{map[string]any{"ref": "component-0"}},
	}, vulnerabilities["CVE-2018-25032"])

	status, _ = send(t, fake, http.MethodDelete, target, bdbatest.MediaTypeReport)
	require.Equal(t, http.StatusNoContent, status)
	require.Equal(t, []bdbatest.Report{{
		ID: report, ProductID: id, Type: bdbatest.ReportCycloneDX, Status: bdbatest.ReportReady, Downloads: 1, Deleted: true,
		Options: map[string]any{"format": "JSON", "specVersion": "1.5", "includePaths": false},
	}}, fake.Reports())
	for _, gone := range []string{target, target + "/download"} {
		status, _ := send(t, fake, http.MethodGet, gone, bdbatest.MediaTypeReport+", "+bdbatest.MediaTypeCycloneDX)
		require.Equal(t, http.StatusNotFound, status, gone)
	}

	t.Run("without vulnerabilities when the request filters them out", func(t *testing.T) {
		filtered := ask(t, fake, id, `{"reportType":"CYCLONEDX","reportOptions":{"format":"JSON","vulnerabilityFilter":"NO_VULNS"}}`)
		fake.FinishReports()
		exported := document(t, fake, filtered)
		require.Equal(t, bdbatest.DefaultSpecVersion, exported["specVersion"])
		require.NotContains(t, exported, "vulnerabilities")
		require.Len(t, exported["components"], 2)
	})

	t.Run("with the vulnerabilities of other versions when the server lists them", func(t *testing.T) {
		historical := bdbatest.New(t, bdbatest.WithHistoricalInExport(), bdbatest.WithReportProcessing(0))
		id := historical.AddProduct("tool", nil, zlib)
		require.Len(t, document(t, historical, ask(t, historical, id, plainReport))["vulnerabilities"], 2)
	})
}

func TestRequestsForReportsTheServerRefuses(t *testing.T) {
	fake := bdbatest.New(t)
	id := fake.AddProduct("tool", nil, zlib)
	target := "/api-v2/products/" + strconv.Itoa(id) + "/report"

	tests := []struct {
		name    string
		target  string
		header  map[string]string
		request string
		want    int
	}{
		{name: "no media type of the answer", target: target, header: map[string]string{"Content-Type": "application/json"}, request: plainReport, want: http.StatusNotAcceptable},
		{name: "the media type of another answer", target: target, header: map[string]string{"Accept": "application/json", "Content-Type": "application/json"}, request: plainReport, want: http.StatusNotAcceptable},
		{name: "no JSON", target: target, header: asJSON, request: "reportType=CYCLONEDX", want: http.StatusBadRequest},
		{name: "a body that does not say it is JSON", target: target, header: map[string]string{"Accept": bdbatest.MediaTypeReportGenerate}, request: plainReport, want: http.StatusBadRequest},
		{name: "a report the server does not know", target: target, header: asJSON, request: `{"reportType":"SARIF","reportOptions":{}}`, want: http.StatusBadRequest},
		{name: "no options", target: target, header: asJSON, request: `{"reportType":"CYCLONEDX"}`, want: http.StatusBadRequest},
		{name: "no format", target: target, header: asJSON, request: `{"reportType":"CYCLONEDX","reportOptions":{}}`, want: http.StatusBadRequest},
		{name: "a version of CycloneDX the server does not write", target: target, header: asJSON, request: `{"reportType":"CYCLONEDX","reportOptions":{"format":"JSON","specVersion":"1.3"}}`, want: http.StatusBadRequest},
		{name: "a product that does not exist", target: "/api-v2/products/1/report", header: asJSON, request: plainReport, want: http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, _, _ := call(t, fake, http.MethodPost, tc.target, tc.header, tc.request)
			require.Equal(t, tc.want, status)
		})
	}
	require.Empty(t, fake.Reports())

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fake.URL+target, strings.NewReader(plainReport))
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusUnauthorized, response.StatusCode, "a report needs the token as everything does")

	report := ask(t, fake, id, plainReport)
	status, _ := send(t, fake, http.MethodGet, "/api-v2/reports/"+strconv.Itoa(report), "application/json")
	require.Equal(t, http.StatusNotAcceptable, status)
	status, _ = send(t, fake, http.MethodGet, "/api-v2/reports/"+strconv.Itoa(report)+"/download", bdbatest.MediaTypeReport)
	require.Equal(t, http.StatusNotAcceptable, status)

	t.Run("a server without the newer api", func(t *testing.T) {
		old := bdbatest.New(t, bdbatest.WithoutAPIv2())
		id := old.AddProduct("tool", nil, zlib)
		status, _, _ := call(t, old, http.MethodPost, "/api-v2/products/"+strconv.Itoa(id)+"/report", asJSON, plainReport)
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, "R", results(t, old, id)["status"], "the older api is all there is")
	})

	t.Run("a server without the report of triages", func(t *testing.T) {
		older := bdbatest.New(t, bdbatest.WithoutTriageReport())
		id := older.AddProduct("tool", nil, zlib)
		status, _, _ := call(t, older, http.MethodPost, "/api-v2/products/"+strconv.Itoa(id)+"/report", asJSON, triagesReport)
		require.Equal(t, http.StatusBadRequest, status)
		ask(t, older, id, plainReport)
	})
}

func TestReportsThatFail(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithReportProcessing(0), bdbatest.WithProcessing(1))
	id := fake.AddProduct("tool", nil, zlib)
	state := func(report int) (string, string) {
		_, _, answer := call(t, fake, http.MethodGet, "/api-v2/reports/"+strconv.Itoa(report), map[string]string{"Accept": bdbatest.MediaTypeReport}, "")
		return answer["status"].(string), answer["failReason"].(string)
	}

	fake.ReportsEndIn(bdbatest.ReportTriages, bdbatest.ReportFailed, "Out of memory")
	status, reason := state(ask(t, fake, id, triagesReport))
	require.Equal(t, bdbatest.ReportFailed, status)
	require.Equal(t, "Out of memory", reason)
	status, _ = state(ask(t, fake, id, plainReport))
	require.Equal(t, bdbatest.ReportReady, status, "the reports of the other type are made")

	fake.ReportsEndIn("", bdbatest.ReportCreated, "")
	stuck := ask(t, fake, id, plainReport)
	for range 3 {
		status, _ = state(stuck)
		require.Equal(t, bdbatest.ReportCreated, status, "a literal that is no end is kept for good")
	}
	fake.ReportsEndIn("", bdbatest.ReportReady, "")

	// A product that is still analysed has nothing to report.
	busy := upload(t, fake, "tool_2", "content", nil)
	status, reason = state(ask(t, fake, busy, plainReport))
	require.Equal(t, bdbatest.ReportFailed, status)
	require.Equal(t, "The product has not been analysed.", reason)

	t.Run("a report can hold what a test gives it", func(t *testing.T) {
		fake.ReportsHold(bdbatest.ReportCycloneDX, []byte(`{"bomFormat":"CycloneDX","components":[]}`))
		require.Equal(t, map[string]any{"bomFormat": "CycloneDX", "components": []any{}}, document(t, fake, ask(t, fake, id, plainReport)))
		fake.ReportsHold(bdbatest.ReportCycloneDX, nil)
		require.Contains(t, document(t, fake, ask(t, fake, id, plainReport)), "serialNumber", "and what the server writes again")
	})
}

func TestTheReportOfTriages(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := bdbatest.WithClock(func() time.Time { return now })
	fake := bdbatest.New(t, bdbatest.WithReportProcessing(0), clock)
	busybox := bdbatest.Component{Name: "busybox", Vulnerabilities: []bdbatest.Vulnerability{{CVE: "CVE-2011-2716", CVSS2: 6.8}, {CVE: "CVE-2022-28391", CVSS3: 8.8}}}
	id := fake.AddProduct("tool", nil, zlib, busybox)

	exported := document(t, fake, ask(t, fake, id, triagesReport))
	require.Empty(t, exported["vulnerabilities"], "nothing is triaged")
	require.Empty(t, exported["components"])

	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "NA", Description: "not built in"})
	now = now.Add(time.Hour)
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "WF", Description: "accepted", Justification: "code_not_reachable"})
	fake.Triage(id, "busybox", "CVE-2011-2716", bdbatest.Triage{Reason: "IG", State: "not_affected"})
	fake.Remediate(id, "busybox", "CVE-2022-28391", "The vulnerable module is not part of the product.")

	exported = document(t, fake, ask(t, fake, id, triagesReport))
	require.Len(t, exported["components"], 2, "the components the statements are about")
	statements := listed(t, exported, "vulnerabilities", "id")
	require.Len(t, statements, 3)
	require.Equal(t, map[string]any{
		"id":       "CVE-2018-25032",
		"source":   map[string]any{"name": "NVD", "url": "https://nvd.nist.gov/vuln/detail/CVE-2018-25032"},
		"analysis": map[string]any{"state": "exploitable", "detail": "accepted", "justification": "code_not_reachable", "response": []any{"will_not_fix"}},
		"affects":  []any{map[string]any{"ref": "component-0"}},
	}, statements["CVE-2018-25032"], "the triage that was changed last; no ratings")
	require.Equal(t, map[string]any{"state": "not_affected"}, statements["CVE-2011-2716"]["analysis"], "the state the triage names")
	require.Equal(t, map[string]any{"state": "not_affected", "justification": "code_not_present", "detail": "The vulnerable module is not part of the product."},
		statements["CVE-2022-28391"]["analysis"], "what bdba decided on its own")

	t.Run("without what bdba decided on its own when the request says so", func(t *testing.T) {
		exported := document(t, fake, ask(t, fake, id, `{"reportType":"VEX_TRIAGES_CYCLONEDX","reportOptions":{"includeAutomaticRemediations":false}}`))
		require.NotContains(t, listed(t, exported, "vulnerabilities", "id"), "CVE-2022-28391")
	})

	t.Run("the report of the product has no analyses unless the server writes them there", func(t *testing.T) {
		for _, vulnerability := range listed(t, document(t, fake, ask(t, fake, id, plainReport)), "vulnerabilities", "id") {
			require.NotContains(t, vulnerability, "analysis")
		}
		// What bdba knows in its own format has the triages, and not what it decided
		// on its own.
		components := results(t, fake, id)["components"].([]any)
		require.Len(t, components[0].(map[string]any)["vulns"].([]any)[0].(map[string]any)["triage"], 2)
		require.Empty(t, components[1].(map[string]any)["vulns"].([]any)[1].(map[string]any)["triage"])

		inline := bdbatest.New(t, bdbatest.WithReportProcessing(0), bdbatest.WithAnalysisInExport(), bdbatest.WithAnalysisTimes(), clock)
		id := inline.AddProduct("tool", nil, zlib)
		inline.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "FP"})
		first := now
		now = now.Add(time.Hour)
		inline.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "PA", Description: "patched"})
		vulnerabilities := listed(t, document(t, inline, ask(t, inline, id, plainReport)), "vulnerabilities", "id")
		require.Equal(t, map[string]any{
			"state": "resolved", "detail": "patched",
			"firstIssued": first.Format(time.RFC3339Nano), "lastUpdated": now.Format(time.RFC3339Nano),
		}, vulnerabilities["CVE-2018-25032"]["analysis"], "with the times of the triages when the server writes them")
	})

	t.Run("a report that points into the report of the product has no components", func(t *testing.T) {
		detached := bdbatest.New(t, bdbatest.WithReportProcessing(0), bdbatest.WithDetachedTriageReport())
		id := detached.AddProduct("tool", nil, zlib)
		detached.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "NA"})
		exported := document(t, detached, ask(t, detached, id, triagesReport))
		require.NotContains(t, exported, "components")
		statement := listed(t, exported, "vulnerabilities", "id")["CVE-2018-25032"]
		ref := statement["affects"].([]any)[0].(map[string]any)["ref"].(string)
		require.Regexp(t, `^urn:cdx:[0-9a-f-]{36}/1#component-0$`, ref)
	})
}
