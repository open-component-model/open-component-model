package service

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// TestReportOnTheWire pins the JSON of a report: it is the contract other
// implementations are written against.
func TestReportOnTheWire(t *testing.T) {
	wireReport, err := toWireReport(fullReport())
	require.NoError(t, err)
	data, err := plugins.MarshalJSON(wireReport)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"target": "sbom",
		"results": [
			{
				"platform": "linux/amd64",
				"digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"findings": [
					{
						"type": "finding/vulnerability",
						"data": {
							"package_name": "openssl",
							"package_version": "1.1.1",
							"purl": "pkg:apk/alpine/openssl@1.1.1",
							"cve": "CVE-2024-0001",
							"aliases": ["GHSA-aaaa-bbbb-cccc"],
							"cvss_score": 9.8,
							"cvss_vector": "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
							"severity": "CRITICAL",
							"rating_source": "nvd",
							"summary": "a summary",
							"recommendation": "upgrade",
							"urls": ["https://nvd.nist.gov/vuln/detail/CVE-2024-0001"]
						},
						"assessment": {
							"status": "NOT_AFFECTED",
							"comment": "not reachable",
							"automated": true,
							"updated_at": "2026-11-27T09:30:00Z",
							"raw": {"remediationStatus": "NOT_AFFECTED", "nested": {"n": 1}}
						}
					},
					{
						"type": "finding/vulnerability",
						"data": {
							"package_name": "busybox",
							"package_version": "1.36.1-r2",
							"cve": "CVE-2024-58251",
							"severity": "MEDIUM",
							"rating_source": "ubuntu"
						}
					},
					{
						"type": "finding/license",
						"data": {"package_name": "zlib", "package_version": "1.3", "license": {"name": "Zlib"}},
						"assessment": {"status": "IGNORED", "automated": false}
					}
				],
				"sbom": {
					"format": "cyclonedx",
					"document": {"bomFormat": "CycloneDX", "components": [{"name": "openssl", "version": "1.1.1"}]}
				}
			},
			{
				"platform": "linux/arm64",
				"findings": [],
				"sbom": {"format": "spdx", "document": {"spdxVersion": "SPDX-2.3"}}
			}
		],
		"scanner_version": "1.2.3",
		"db_updated_at": "2026-11-27T04:30:00Z",
		"started_at": "2026-11-27T10:30:00Z",
		"finished_at": "2026-11-27T10:30:42Z",
		"details": {"unrated_vulnerabilities": "4"}
	}`, string(data))

	// The document a client decodes is the report the scanner returned.
	var decoded servicev1.ScanReport
	require.NoError(t, json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)))
	report, err := fromWireReport(&decoded)
	require.NoError(t, err)
	require.Equal(t, fullReport(), report)
}

func TestMinimalReportOnTheWire(t *testing.T) {
	wireReport, err := toWireReport(minimalReport(scan.TargetKindFile))
	require.NoError(t, err)
	data, err := plugins.MarshalJSON(wireReport)
	require.NoError(t, err)
	// Required arrays are written even when empty; absent optional members are left out.
	require.JSONEq(t, `{"finished_at":"2026-11-27T10:30:01Z","results":[{"findings":[]}],"started_at":"2026-11-27T10:30:00Z","target":"file"}`, string(data))
}

func TestSBOMDocumentIsCompactedOnTheWire(t *testing.T) {
	report := minimalReport(scan.TargetKindFile)
	report.Results[0].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte("{\n  \"bomFormat\": \"CycloneDX\"\n}\n")}
	wireReport, err := toWireReport(report)
	require.NoError(t, err)
	data, err := plugins.MarshalJSON(wireReport)
	require.NoError(t, err)

	var decoded servicev1.ScanReport
	require.NoError(t, json.Unmarshal(data, &decoded))
	got, err := fromWireReport(&decoded)
	require.NoError(t, err)
	document := string(got.Results[0].SBOM.Document)
	require.JSONEq(t, `{"bomFormat":"CycloneDX"}`, document)
	require.NotContains(t, document, " ", "the document arrives without its insignificant whitespace")
	require.NotContains(t, document, "\n")
}

// TestResourceKindOnTheWire: the kind of an artefact travels as it is given, and a
// resource without one is written without the member, which means a resource.
func TestResourceKindOnTheWire(t *testing.T) {
	tests := []struct {
		kind     string
		wantWire string
	}{
		{kind: "", wantWire: ""},
		{kind: scan.KindResource, wantWire: `"kind":"resource"`},
		{kind: scan.KindSource, wantWire: `"kind":"source"`},
		{kind: scan.KindRuntime, wantWire: `"kind":"runtime"`},
	}
	for _, tt := range tests {
		t.Run("kind="+tt.kind, func(t *testing.T) {
			request := fileRequest([]byte("content"))
			request.Resource.Kind = tt.kind

			wire, err := toWireRequest(request)
			require.NoError(t, err)
			require.True(t, wire.Resource.Kind == "" || wire.Resource.Kind.Valid())
			data, err := plugins.MarshalJSON(wire.Resource)
			require.NoError(t, err)
			if tt.wantWire == "" {
				require.NotContains(t, string(data), `"kind"`)
			} else {
				require.Contains(t, string(data), tt.wantWire)
			}

			var back servicev1.Resource
			require.NoError(t, json.Unmarshal(data, &back, json.RejectUnknownMembers(true)))
			got := fromWireResource(back)
			require.Equal(t, request.Resource, got)
			require.Equal(t, request.Resource.EffectiveKind(), got.EffectiveKind())
		})
	}

	request := fileRequest([]byte("content"))
	request.Resource.Kind = "binary"
	_, err := toWireRequest(request)
	require.ErrorContains(t, err, `unknown resource kind "binary"`)
}

func TestInvalidReports(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(r *scan.Report)
		wantMessage string
	}{
		{"unknown target", func(r *scan.Report) { r.Target = "directory" }, `unknown target kind "directory"`},
		{"no results", func(r *scan.Report) { r.Results = nil }, "report has no results"},
		{"finding without type", func(r *scan.Report) { r.Results[0].Other[0].Type = "" }, "result 0: finding 0: finding has no type"},
		{"vulnerability as other finding", func(r *scan.Report) { r.Results[0].Other[0].Type = scan.FindingTypeVulnerability }, "is reported as a vulnerability"},
		{"finding without data", func(r *scan.Report) { r.Results[0].Other[0].Data = nil }, "is not a JSON object"},
		{"unknown sbom format", func(r *scan.Report) { r.Results[1].SBOM.Format = "" }, `result 1: unknown sbom format ""`},
		{"sbom that is not an object", func(r *scan.Report) { r.Results[1].SBOM.Document = []byte(`[]`) }, "result 1: sbom document is not a JSON object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := fullReport()
			tt.mutate(report)
			_, err := ReportToWire(report)
			require.ErrorContains(t, err, tt.wantMessage)
		})
	}

	t.Run("data that is not JSON fails when it is written", func(t *testing.T) {
		report := fullReport()
		report.Results[0].Other[0].Data = []byte(`{"license":`)
		wireReport, err := toWireReport(report)
		require.NoError(t, err)
		_, err = plugins.MarshalJSON(wireReport)
		require.Error(t, err)
	})
}
