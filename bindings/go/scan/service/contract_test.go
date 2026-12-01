package service

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// sbomRequest is the request fullReport answers: an SBOM per platform.
func sbomRequest() scan.Request {
	return scan.Request{
		Resource: scan.Resource{Name: "image", Type: "ociImage"},
		Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{
			{Platform: "linux/amd64", MediaType: repository.MediaTypeCycloneDXJSON, Content: direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX"}`))},
			{Platform: "linux/arm64", MediaType: repository.MediaTypeSPDXJSON, Content: direct.NewFromBytes([]byte(`{"spdxVersion":"SPDX-2.3"}`))},
		}},
	}
}

// TestUnknownRequestMembersAreIgnored: a caller of a later version of the contract may
// send members this scanner does not know. The scan runs as if they were not there.
func TestUnknownRequestMembersAreIgnored(t *testing.T) {
	var got scan.Request
	scanner := &stubScanner{scan: func(_ context.Context, req scan.Request) (*scan.Report, error) {
		got = req
		return minimalReport(req.Target.Kind), nil
	}}
	server, _, dir := serve(t, scanner, 1)

	tests := []struct {
		name    string
		request string
	}{
		{"top level", `{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{}]},"priority":"high"}`},
		{"in the resource", `{"resource":{"name":"app","type":"blob","labels":[{"name":"a"}]},"target":{"kind":"file","parts":[{}]}}`},
		{"in the target", `{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{}],"hints":{"a":1}}}`},
		{"in a part", `{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{"size":7}]}}`},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, _ := upload(t, server.URL, rawPart{partRequest, []byte(tt.request)}, rawPart{partContent, []byte("content")})
			require.Equal(t, http.StatusOK, status)
			require.EqualValues(t, i+1, scanner.scans.Load(), "the scan reaches the scanner")
			require.Equal(t, scan.Resource{Name: "app", Type: "blob"}, got.Resource)
			require.Equal(t, scan.TargetKindFile, got.Target.Kind)
			require.Len(t, got.Target.Parts, 1)
			requireEmptyDir(t, dir)
		})
	}
}

// TestClientIgnoresUnknownMembersOfAnswers: a scanner of a later version of the
// contract may answer with members this client does not know.
func TestClientIgnoresUnknownMembersOfAnswers(t *testing.T) {
	t.Run("capabilities", func(t *testing.T) {
		client := answering(t, http.StatusOK, "application/json", `{"name":"next","version":"9","finding_types":["finding/vulnerability"],"regions":["eu"],"limits":{"parts":64}}`)
		capabilities, err := client.Capabilities(t.Context())
		require.NoError(t, err)
		require.Equal(t, &scan.Capabilities{Name: "next", Version: "9", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, capabilities)
	})
	t.Run("accepted scan", func(t *testing.T) {
		client := answering(t, http.StatusAccepted, "application/json", `{"id":"scan-1","retry_after_seconds":3,"position":4}`)
		report, accepted, err := client.Scan(t.Context(), fileRequest([]byte("content")))
		require.NoError(t, err)
		require.Nil(t, report)
		require.Equal(t, "scan-1", accepted.ID)
	})
	t.Run("changes", func(t *testing.T) {
		client := answering(t, http.StatusOK, "application/json", `{"digests":["sha256:aa"],"next_cursor":"c2","complete":true}`)
		digests, next, err := client.Changes(t.Context(), "c1")
		require.NoError(t, err)
		require.Equal(t, []string{"sha256:aa"}, digests)
		require.Equal(t, "c2", next)
	})
	t.Run("error", func(t *testing.T) {
		client := answering(t, http.StatusServiceUnavailable, "application/json", `{"error":{"code":"not_ready","message":"no database","since":"today"},"trace":"abc"}`)
		_, err := client.Capabilities(t.Context())
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, CodeNotReady, answer.Code)
		require.Equal(t, "no database", answer.Message)
	})
}

// errDriverNotReady is the not-ready error of a driver: an error of its own that matches
// scan.ErrNotReady.
var errDriverNotReady = fmt.Errorf("stub is not ready: %w", scan.ErrNotReady)

// TestScanAnswersNotReadyWhenTheScannerStopsBeingReady: a scanner that is ready when the
// request comes in and not any more when it scans answers 503, which a caller repeats
// without counting an attempt, and not 500.
func TestScanAnswersNotReadyWhenTheScannerStopsBeingReady(t *testing.T) {
	var ready atomic.Bool
	ready.Store(true)
	scanner := &stubScanner{
		capabilities: func() (scan.Capabilities, error) {
			if !ready.Load() {
				return scan.Capabilities{}, errDriverNotReady
			}
			return scan.Capabilities{Name: "stub", Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, nil
		},
		scan: func(context.Context, scan.Request) (*scan.Report, error) {
			// The database went away between the two calls.
			ready.Store(false)
			return nil, fmt.Errorf("scan: %w: the database is older than its maximum age", errDriverNotReady)
		},
	}
	_, client, dir := serve(t, scanner, 1)

	_, _, err := client.Scan(t.Context(), fileRequest([]byte("content")))
	var answer *Error
	require.ErrorAs(t, err, &answer)
	require.Equal(t, http.StatusServiceUnavailable, answer.Status)
	require.Equal(t, CodeNotReady, answer.Code)
	require.Contains(t, answer.Message, "older than its maximum age")
	require.EqualValues(t, 1, scanner.scans.Load(), "the scan reached the scanner")
	requireEmptyDir(t, dir)

	// From now on it is the capabilities that say so.
	_, _, err = client.Scan(t.Context(), fileRequest([]byte("content")))
	require.ErrorAs(t, err, &answer)
	require.Equal(t, http.StatusServiceUnavailable, answer.Status)
	require.EqualValues(t, 1, scanner.scans.Load())
}

// TestHandlerRefusesReportsTheClientWouldRefuse: a report of the scanner that breaks the
// contract is a failure of the scanner service (500 internal naming the violation), not
// an answer the caller has to find fault with.
func TestHandlerRefusesReportsTheClientWouldRefuse(t *testing.T) {
	score := 11.0
	tests := []struct {
		name        string
		request     func() scan.Request
		report      func() *scan.Report
		wantMessage string
	}{
		{
			name:        "another target kind than the request's",
			request:     func() scan.Request { return fileRequest([]byte("content")) },
			report:      func() *scan.Report { return minimalReport(scan.TargetKindArchive) },
			wantMessage: `the report is for a target of kind "archive", the request was for one of kind "file"`,
		},
		{
			name:    "two results for a file",
			request: func() scan.Request { return fileRequest([]byte("content")) },
			report: func() *scan.Report {
				report := minimalReport(scan.TargetKindFile)
				report.Results = append(report.Results, scan.PlatformResult{})
				return report
			},
			wantMessage: `a report for a target of kind "file" has exactly one result, got 2`,
		},
		{
			name:    "fewer results than sbom parts",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results = report.Results[:1]
				return report
			},
			wantMessage: "the sbom target has 2 parts, the report has 1 results",
		},
		{
			name:    "results in another order than the sbom parts",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0], report.Results[1] = report.Results[1], report.Results[0]
				return report
			},
			wantMessage: `result 0 is for platform "linux/arm64", part 0 of the sbom target is for "linux/amd64"`,
		},
		{
			name:    "a finding type the scanner does not declare",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Other[0].Type = "finding/malware"
				return report
			},
			wantMessage: `type "finding/malware", which the scanner does not declare`,
		},
		{
			name:    "vulnerability without package version",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Vulnerabilities[1].PackageVersion = ""
				return report
			},
			wantMessage: "result 0: vulnerability 1: a vulnerability needs package_name, package_version and cve",
		},
		{
			name:    "score out of range",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Vulnerabilities[0].CVSSScore = &score
				return report
			},
			wantMessage: "cvss_score 11 of CVE-2024-0001 is not between 0 and 10",
		},
		{
			name:    "severity in lower case",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Vulnerabilities[1].Severity = "medium"
				return report
			},
			wantMessage: `severity "medium" of CVE-2024-58251 is not in upper case`,
		},
		{
			name:    "vector with its prefix",
			request: sbomRequest,
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Vulnerabilities[0].CVSSVector = "CVSS:3.1/AV:N"
				return report
			},
			wantMessage: `cvss_vector "CVSS:3.1/AV:N" of CVE-2024-0001 has its prefix`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) { return tt.report(), nil }}
			_, client, dir := serve(t, scanner, 1)

			_, _, err := client.Scan(t.Context(), tt.request())
			var answer *Error
			require.ErrorAs(t, err, &answer, "the scanner service answers, and with an error")
			require.Equal(t, http.StatusInternalServerError, answer.Status)
			require.Equal(t, CodeInternal, answer.Code)
			require.Contains(t, answer.Message, "the scanner returned an invalid report")
			require.Contains(t, answer.Message, tt.wantMessage)
			requireEmptyDir(t, dir)

			// The client refuses the same report with the same words when a scanner
			// service of another making answers with it. What a scanner declares is
			// not part of an answer, so that one check is the scanner's alone.
			if tt.name == "a finding type the scanner does not declare" {
				return
			}
			wire, err := toWireReport(tt.report())
			require.NoError(t, err)
			body, err := plugins.MarshalJSON(wire)
			require.NoError(t, err)
			_, _, err = answering(t, http.StatusOK, "application/json", string(body)).Scan(t.Context(), tt.request())
			require.ErrorContains(t, err, "the scanner answered with an invalid report")
			require.ErrorContains(t, err, tt.wantMessage)
			require.NotErrorAs(t, err, &answer)
		})
	}

	t.Run("one result without a platform covers every sbom part", func(t *testing.T) {
		scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) {
			return minimalReport(scan.TargetKindSBOM), nil
		}}
		_, client, _ := serve(t, scanner, 1)
		report, _, err := client.Scan(t.Context(), sbomRequest())
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
	})
}

func TestValidateReport(t *testing.T) {
	sbomTarget := sbomRequest().Target
	fileTarget := fileRequest(nil).Target
	declared := []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense}

	require.NoError(t, ValidateReport(fullReport(), nil, nil))
	require.NoError(t, ValidateReport(fullReport(), &sbomTarget, nil))
	require.NoError(t, ValidateReport(fullReport(), &sbomTarget, declared))
	require.NoError(t, ValidateReport(fullReport(), nil, declared))
	require.NoError(t, ValidateReport(minimalReport(scan.TargetKindSBOM), &sbomTarget, declared))
	require.NoError(t, ValidateReport(minimalReport(scan.TargetKindFile), &fileTarget, []scan.FindingType{}))

	layout := fullReport()
	layout.Target = scan.TargetKindOCILayout
	require.NoError(t, ValidateReport(layout, &scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{}}}, declared),
		"an oci layout has as many results as it has images")

	nan := math.NaN()
	tests := []struct {
		name        string
		report      func() *scan.Report
		target      *scan.Target
		declared    []scan.FindingType
		wantMessage string
	}{
		{name: "no report", report: func() *scan.Report { return nil }, wantMessage: "no report"},
		{name: "unknown target kind", report: func() *scan.Report { return minimalReport("directory") }, wantMessage: `unknown target kind "directory"`},
		{
			name: "no results",
			report: func() *scan.Report {
				report := minimalReport(scan.TargetKindFile)
				report.Results = nil
				return report
			},
			wantMessage: "report has no results",
		},
		{name: "kind of the request", report: fullReport, target: &fileTarget, wantMessage: `the report is for a target of kind "sbom", the request was for one of kind "file"`},
		{
			name: "one result with a platform for two parts",
			report: func() *scan.Report {
				report := fullReport()
				report.Results = report.Results[:1]
				return report
			},
			target:      &sbomTarget,
			wantMessage: "it must have one per part, or one without a platform",
		},
		{name: "vulnerabilities not declared", report: fullReport, declared: []scan.FindingType{scan.FindingTypeLicense}, wantMessage: `result 0: findings of type "finding/vulnerability", which the scanner does not declare`},
		{name: "other finding not declared", report: fullReport, declared: []scan.FindingType{scan.FindingTypeVulnerability}, wantMessage: `result 0: finding 0: type "finding/license", which the scanner does not declare`},
		{name: "nothing declared", report: fullReport, declared: []scan.FindingType{}, wantMessage: "which the scanner does not declare"},
		{
			name: "score that is not a number",
			report: func() *scan.Report {
				report := fullReport()
				report.Results[0].Vulnerabilities[0].CVSSScore = &nan
				return report
			},
			wantMessage: "is not between 0 and 10",
		},
		{
			name: "sbom without document",
			report: func() *scan.Report {
				report := fullReport()
				report.Results[1].SBOM.Document = nil
				return report
			},
			wantMessage: "result 1: sbom document is not a JSON object",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorContains(t, ValidateReport(tt.report(), tt.target, tt.declared), tt.wantMessage)
		})
	}
}

// TestReportWireFunctions: the exported conversions are what the handler and the client
// use, validation included.
func TestReportWireFunctions(t *testing.T) {
	wire, err := ReportToWire(fullReport())
	require.NoError(t, err)
	require.Equal(t, "1.2.3", wire.ScannerVersion)
	data, err := plugins.MarshalJSON(wire)
	require.NoError(t, err)

	var decoded servicev1.ScanReport
	require.NoError(t, json.Unmarshal(data, &decoded))
	report, err := ReportFromWire(&decoded)
	require.NoError(t, err)
	require.Equal(t, fullReport(), report)

	t.Run("to wire refuses what breaks the contract", func(t *testing.T) {
		broken := fullReport()
		broken.Results[0].Vulnerabilities[0].CVE = ""
		_, err := ReportToWire(broken)
		require.ErrorContains(t, err, "a vulnerability needs package_name, package_version and cve")
		_, err = ReportToWire(nil)
		require.ErrorContains(t, err, "no report")
	})
	t.Run("from wire refuses what breaks the contract", func(t *testing.T) {
		_, err := ReportFromWire(nil)
		require.ErrorContains(t, err, "no report")

		tests := []struct {
			name        string
			mutate      func(r *servicev1.ScanReport)
			wantMessage string
		}{
			{"unknown target", func(r *servicev1.ScanReport) { r.Target = "directory" }, `unknown target kind "directory"`},
			{"no results", func(r *servicev1.ScanReport) { r.Results = nil }, "report has no results"},
			{"finding without type", func(r *servicev1.ScanReport) { r.Results[0].Findings[2].Type = "" }, "result 0: finding 0: finding has no type"},
			{"data that is not an object", func(r *servicev1.ScanReport) { r.Results[0].Findings[2].Data = jsontext.Value(`[]`) }, "is not a JSON object"},
			{"vulnerability data of the wrong shape", func(r *servicev1.ScanReport) { r.Results[0].Findings[0].Data = jsontext.Value(`{"cvss_score":"high"}`) }, "result 0: finding 0"},
			{"vulnerability without id", func(r *servicev1.ScanReport) {
				r.Results[0].Findings[0].Data = jsontext.Value(`{"package_name":"a","package_version":"1"}`)
			}, "a vulnerability needs package_name, package_version and cve"},
			{"unknown sbom format", func(r *servicev1.ScanReport) { r.Results[1].Sbom.Format = "syft" }, `result 1: unknown sbom format "syft"`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var broken servicev1.ScanReport
				require.NoError(t, json.Unmarshal(data, &broken))
				tt.mutate(&broken)
				_, err := ReportFromWire(&broken)
				require.ErrorContains(t, err, tt.wantMessage)
			})
		}
	})
}

// TestScannerVersionOnTheWire: the version is optional, and absent when not known.
func TestScannerVersionOnTheWire(t *testing.T) {
	report := minimalReport(scan.TargetKindFile)
	wire, err := ReportToWire(report)
	require.NoError(t, err)
	data, err := plugins.MarshalJSON(wire)
	require.NoError(t, err)
	require.NotContains(t, string(data), "scanner_version")

	report.ScannerVersion = "0.76.2"
	scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) { return report, nil }}
	_, client, _ := serve(t, scanner, 1)
	got, _, err := client.Scan(t.Context(), fileRequest([]byte("content")))
	require.NoError(t, err)
	require.Equal(t, "0.76.2", got.ScannerVersion)
}

// TestChangesNeedANextCursor: an empty next cursor would start the caller's feed over
// without anybody noticing. It is a failure where the feed runs, and a broken answer
// where a scanner service of another making sends it.
func TestChangesNeedANextCursor(t *testing.T) {
	tests := []struct {
		name        string
		digests     []string
		next        string
		wantMessage string
	}{
		{"no next cursor", []string{"sha256:aa"}, "", "the change feed returned no next cursor"},
		{"empty digest", []string{"sha256:aa", ""}, "c2", "the change feed returned an empty digest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &feedScanner{changes: func(string) ([]string, string, error) { return tt.digests, tt.next, nil }}
			_, client, _ := serve(t, scanner, 1)
			_, _, err := client.Changes(t.Context(), "c1")
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, http.StatusInternalServerError, answer.Status)
			require.Equal(t, CodeInternal, answer.Code)
			require.Contains(t, answer.Message, tt.wantMessage)

			body, err := plugins.MarshalJSON(servicev1.Changes{Digests: tt.digests, NextCursor: tt.next})
			require.NoError(t, err)
			_, _, err = answering(t, http.StatusOK, "application/json", string(body)).Changes(t.Context(), "c1")
			require.ErrorContains(t, err, "the scanner answered with invalid changes")
			require.ErrorContains(t, err, tt.wantMessage)
			require.NotErrorAs(t, err, &answer)
			require.NotErrorIs(t, err, ErrNoAnswer)
		})
	}

	t.Run("a feed that is busy or not ready says so", func(t *testing.T) {
		for status, feedErr := range map[int]error{
			http.StatusTooManyRequests:     fmt.Errorf("source: %w", scan.ErrBusy),
			http.StatusServiceUnavailable:  fmt.Errorf("source: %w", scan.ErrNotReady),
			http.StatusGatewayTimeout:      fmt.Errorf("source: %w", context.DeadlineExceeded),
			http.StatusInternalServerError: errors.New("source broke"),
		} {
			scanner := &feedScanner{changes: func(string) ([]string, string, error) { return nil, "", feedErr }}
			_, client, _ := serve(t, scanner, 1)
			_, _, err := client.Changes(t.Context(), "c1")
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, status, answer.Status)
		}
	})
}

// TestRemoteChecksAPolledReportAgainstTheRequest: a report that is fetched later is
// held to the request like one that is answered at once.
func TestRemoteChecksAPolledReportAgainstTheRequest(t *testing.T) {
	// The asynchronous scanner answers every scan with the report of an sbom target.
	remote := remoteFor(t, &asyncScanner{t: t, pollsUntilRun: 1})
	_, err := remote.Scan(t.Context(), fileRequest([]byte("content")))
	require.ErrorContains(t, err, `the scanner answered with an invalid report: the report is for a target of kind "sbom", the request was for one of kind "file"`)
}
