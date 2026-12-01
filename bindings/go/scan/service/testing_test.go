package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// stubScanner is a scan.Scanner made of functions. Unset functions succeed.
type stubScanner struct {
	capabilities func() (scan.Capabilities, error)
	scan         func(ctx context.Context, req scan.Request) (*scan.Report, error)
	scans        atomic.Int64
}

func (s *stubScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	if s.capabilities != nil {
		return s.capabilities()
	}
	return scan.Capabilities{
		Name:         "stub",
		Version:      "1.2.3",
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense},
	}, nil
}

func (s *stubScanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	s.scans.Add(1)
	if s.scan != nil {
		return s.scan(ctx, req)
	}
	return minimalReport(req.Target.Kind), nil
}

// feedScanner is a stubScanner with a change feed.
type feedScanner struct {
	stubScanner
	changes func(cursor string) ([]string, string, error)
}

func (s *feedScanner) Changes(_ context.Context, cursor string) ([]string, string, error) {
	return s.changes(cursor)
}

var testTime = time.Date(2026, 11, 27, 10, 30, 0, 0, time.UTC)

func minimalReport(kind scan.TargetKind) *scan.Report {
	return &scan.Report{
		Target:     kind,
		Results:    []scan.PlatformResult{{}},
		StartedAt:  testTime,
		FinishedAt: testTime.Add(time.Second),
	}
}

// fullReport uses every member of a report: two platforms, a scored vulnerability with
// an assessment, an unscored one, a finding of another type and an SBOM.
func fullReport() *scan.Report {
	score := 9.8
	return &scan.Report{
		Target: scan.TargetKindSBOM,
		Results: []scan.PlatformResult{
			{
				Platform: "linux/amd64",
				Digest:   "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Vulnerabilities: []scan.VulnerabilityFinding{
					{
						PackageName:    "openssl",
						PackageVersion: "1.1.1",
						PURL:           "pkg:apk/alpine/openssl@1.1.1",
						CVE:            "CVE-2024-0001",
						Aliases:        []string{"GHSA-aaaa-bbbb-cccc"},
						CVSSScore:      &score,
						CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
						Severity:       "CRITICAL",
						RatingSource:   "nvd",
						Summary:        "a summary",
						Recommendation: "upgrade",
						URLs:           []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
						Assessment: &scan.SourceAssessment{
							Status:    "NOT_AFFECTED",
							Comment:   "not reachable",
							Automated: true,
							UpdatedAt: testTime.Add(-time.Hour),
							Raw:       jsontext.Value(`{"remediationStatus":"NOT_AFFECTED","nested":{"n":1}}`),
						},
					},
					{
						PackageName:    "busybox",
						PackageVersion: "1.36.1-r2",
						CVE:            "CVE-2024-58251",
						Severity:       "MEDIUM",
						RatingSource:   "ubuntu",
					},
				},
				Other: []scan.Finding{{
					Type: "finding/license",
					Data: jsontext.Value(`{"package_name":"zlib","package_version":"1.3","license":{"name":"Zlib"}}`),
					Assessment: &scan.SourceAssessment{
						Status: "IGNORED",
					},
				}},
				SBOM: &scan.SBOM{
					Format:   scan.SBOMFormatCycloneDX,
					Document: []byte(`{"bomFormat":"CycloneDX","components":[{"name":"openssl","version":"1.1.1"}]}`),
				},
			},
			{
				Platform: "linux/arm64",
				SBOM:     &scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(`{"spdxVersion":"SPDX-2.3"}`)},
			},
		},
		ScannerVersion: "1.2.3",
		DBUpdatedAt:    testTime.Add(-6 * time.Hour),
		Details:        map[string]string{"unrated_vulnerabilities": "4"},
		StartedAt:      testTime,
		FinishedAt:     testTime.Add(42 * time.Second),
	}
}

// serve serves s with NewHandler and returns the server, a client for it and the
// directory uploads go to.
func serve(t *testing.T, s scan.Scanner, maxConcurrent int, opts ...HandlerOption) (*httptest.Server, *Client, string) {
	t.Helper()
	dir := t.TempDir()
	server := httptest.NewServer(NewHandler(s, maxConcurrent, dir, opts...))
	t.Cleanup(server.Close)
	return server, clientFor(t, server.URL), dir
}

// clientFor returns a client as the service builds it: HTTP/1.1 only, one connection per
// request.
func clientFor(t *testing.T, url string) *Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{Protocols: protocols, DisableKeepAlives: true}
	t.Cleanup(transport.CloseIdleConnections)
	client, err := NewClient(url, &http.Client{Transport: transport}, WithUserAgent("ocm-odg-test"))
	require.NoError(t, err)
	return client
}

func fileRequest(content []byte) scan.Request {
	return scan.Request{
		Resource: scan.Resource{Name: "app", Type: "blob"},
		Target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{
			Content: direct.NewFromBytes(content),
		}}},
	}
}

func readContent(tb testing.TB, content blob.ReadOnlyBlob) []byte {
	tb.Helper()
	reader, err := content.ReadCloser()
	require.NoError(tb, err)
	defer reader.Close()
	data, err := io.ReadAll(reader)
	require.NoError(tb, err)
	return data
}

// requireEmptyDir fails unless the upload directory is empty again.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "upload directory must be empty after a request")
}

// rawPart is one part of a hand-made upload.
type rawPart struct {
	name string
	body []byte
}

// upload posts a hand-made multipart body and returns the status, the response headers
// and the decoded error (zero for a success).
func upload(t *testing.T, url string, parts ...rawPart) (int, http.Header, servicev1.ErrorDetail) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, part := range parts {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="`+part.name+`"`)
		writer, err := form.CreatePart(header)
		require.NoError(t, err)
		_, err = writer.Write(part.body)
		require.NoError(t, err)
	}
	require.NoError(t, form.Close())
	return post(t, url, form.FormDataContentType(), &body)
}

func post(t *testing.T, url, contentType string, body io.Reader) (int, http.Header, servicev1.ErrorDetail) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/scans", body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	rsp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	data, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	if rsp.StatusCode == http.StatusOK {
		return rsp.StatusCode, rsp.Header, servicev1.ErrorDetail{}
	}
	require.Equal(t, "application/json", rsp.Header.Get("Content-Type"), "body: %s", data)
	var wireError servicev1.Error
	require.NoError(t, json.Unmarshal(data, &wireError, json.RejectUnknownMembers(true)), "body: %s", data)
	return rsp.StatusCode, rsp.Header, wireError.Error
}

// get returns the status and the body of a GET.
func get(t *testing.T, url string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	rsp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	data, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	return rsp.StatusCode, rsp.Header, data
}
