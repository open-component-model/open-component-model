package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

var evidenceTime = time.Date(2026, 12, 1, 8, 30, 0, 123456000, time.UTC)

const (
	evidenceSBOMAmd = `{"bomFormat":"CycloneDX","specVersion":"1.6","components":[{"name":"openssl","version":"3.1.4"}]}`
	evidenceSBOMArm = `{"spdxVersion":"SPDX-2.3","packages":[{"name":"openssl","versionInfo":"3.1.4"}]}`
)

// evidenceReport uses everything a report can carry: three platforms, of which two
// carry the same SBOM document, a vulnerability with what its source says about it, an
// unscored one, a finding of another type whose data looks like a result with an SBOM,
// and details.
func evidenceReport() *scan.Report {
	score := 9.8
	amd := &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(evidenceSBOMAmd)}
	return &scan.Report{
		Target:         scan.TargetKindOCILayout,
		ScannerVersion: "0.76.2",
		DBUpdatedAt:    evidenceTime.Add(-6 * time.Hour),
		StartedAt:      evidenceTime,
		FinishedAt:     evidenceTime.Add(42 * time.Second),
		Details:        map[string]string{"unrated_vulnerabilities": "1", "database": "v2"},
		Results: []scan.PlatformResult{
			{
				Platform: "linux/amd64",
				Digest:   "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Vulnerabilities: []scan.VulnerabilityFinding{
					{
						PackageName: "openssl", PackageVersion: "3.1.4", PURL: "pkg:apk/alpine/openssl@3.1.4", CVE: "CVE-2024-0001",
						Aliases: []string{"GHSA-aaaa-bbbb-cccc"}, CVSSScore: &score, CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
						Severity: "CRITICAL", RatingSource: "nvd", Summary: "a <summary> & more", URLs: []string{"https://example.org/CVE-2024-0001"},
						Assessment: &scan.SourceAssessment{
							Status: "NOT_AFFECTED", Comment: "not reachable", UpdatedAt: evidenceTime.Add(-time.Hour),
							Raw: jsontext.Value(`{"z":1,"a":{"n":[1,2.50,3e2]}}`),
						},
					},
					{PackageName: "busybox", PackageVersion: "1.36.1-r2", CVE: "CVE-2024-58251", Severity: "MEDIUM"},
				},
				Other: []scan.Finding{{
					Type: scan.FindingTypeLicense,
					Data: jsontext.Value(`{"results":[{"sbom":{"document":{"not":"one"}}}],"sbom":{"document":"sha256:none"},"package_name":"zlib","package_version":"1.3","license":{"name":"Zlib"}}`),
				}},
				SBOM: amd,
			},
			{Platform: "linux/arm64", SBOM: &scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(evidenceSBOMArm)}},
			{Platform: "linux/arm/v7"},
			{Platform: "linux/riscv64", SBOM: amd},
		},
	}
}

// decompressed returns the document of a compressed content.
func decompressed(t *testing.T, content []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(content))
	require.NoError(t, err)
	document, err := io.ReadAll(zr)
	require.NoError(t, err)
	require.NoError(t, zr.Close())
	return document
}

// whole puts the documents of an evidence together again: the report with its SBOM
// documents in place.
func whole(t *testing.T, documents []EvidenceDocument) []byte {
	t.Helper()
	require.NotEmpty(t, documents)
	report := documents[0]
	require.Equal(t, EvidenceReport, report.Kind)
	sboms := map[string][]byte{}
	for _, document := range documents[1:] {
		require.Equal(t, EvidenceSBOM, document.Kind)
		sboms[string(document.Digest)] = decompressed(t, document.Content)
	}
	content := decompressed(t, report.Content)
	spans, err := documentSpans(content)
	require.NoError(t, err)
	require.Len(t, spans, len(report.Parts))
	var out bytes.Buffer
	rest := 0
	for i, at := range spans {
		require.Equal(t, string(reference(report.Parts[i])), string(content[at.start:at.end]), "the report names its sbom document by its digest")
		out.Write(content[rest:at.start])
		sbom, ok := sboms[string(report.Parts[i])]
		require.True(t, ok, "sbom document %d is one of the documents", i)
		out.Write(sbom)
		rest = at.end
	}
	out.Write(content[rest:])
	return out.Bytes()
}

func TestReportEvidence(t *testing.T) {
	t.Parallel()
	report := evidenceReport()
	evidence := ReportEvidence(report)
	documents, err := evidence.Documents()
	require.NoError(t, err)

	// The canonical form is the wire type, encoded as everything of OCM is.
	wire, err := service.ReportToWire(report)
	require.NoError(t, err)
	canonical, err := json.Marshal(wire, ocmruntime.JSONOptions)
	require.NoError(t, err)

	t.Run("the documents put together are the report in its canonical form", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, string(canonical), string(whole(t, documents)))
	})
	t.Run("the digest and the size are those of the whole report", func(t *testing.T) {
		t.Parallel()
		sum := sha256.Sum256(canonical)
		assert.Equal(t, sum[:], documents[0].Digest)
		assert.EqualValues(t, len(canonical), documents[0].Size)
		assert.Equal(t, MediaTypeScanReport, documents[0].MediaType)
		digest, err := evidence.Digest()
		require.NoError(t, err)
		assert.Equal(t, formatDigest(sum[:]), digest)
		assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, digest)
	})
	t.Run("an sbom document is a document of its own, stored once", func(t *testing.T) {
		t.Parallel()
		require.Len(t, documents, 3, "the report and two different sbom documents")
		amd, arm := sha256.Sum256([]byte(evidenceSBOMAmd)), sha256.Sum256([]byte(evidenceSBOMArm))
		assert.Equal(t, [][]byte{amd[:], arm[:], amd[:]}, documents[0].Parts, "named in the order they stand in the report")
		for i, want := range []struct {
			document  string
			mediaType string
		}{
			{evidenceSBOMAmd, (scan.SBOM{Format: scan.SBOMFormatCycloneDX}).MediaType()},
			{evidenceSBOMArm, (scan.SBOM{Format: scan.SBOMFormatSPDX}).MediaType()},
		} {
			sbom := documents[i+1]
			sum := sha256.Sum256([]byte(want.document))
			assert.Equal(t, sum[:], sbom.Digest)
			assert.Equal(t, want.document, string(decompressed(t, sbom.Content)))
			assert.EqualValues(t, len(want.document), sbom.Size)
			assert.Equal(t, want.mediaType, sbom.MediaType)
			assert.Empty(t, sbom.Parts)
		}
	})
	t.Run("what is stored of the report is a report without its sbom documents", func(t *testing.T) {
		t.Parallel()
		content := decompressed(t, documents[0].Content)
		var stored servicev1.ScanReport
		require.NoError(t, json.Unmarshal(content, &stored))
		require.Len(t, stored.Results, 4)
		amd := sha256.Sum256([]byte(evidenceSBOMAmd))
		assert.JSONEq(t, `"`+formatDigest(amd[:])+`"`, string(stored.Results[0].Sbom.Document))
		assert.Nil(t, stored.Results[2].Sbom)
		assert.NotContains(t, string(content), "CycloneDX")
		assert.Contains(t, string(content), `"sbom":{"document":"sha256:none"}`, "data that looks like a result with an sbom is data")
	})
	t.Run("it is built once", func(t *testing.T) {
		t.Parallel()
		again, err := evidence.Documents()
		require.NoError(t, err)
		assert.Same(t, &documents[0], &again[0])
	})
}

// recordingTransport keeps the body of the last answer.
type recordingTransport struct {
	next http.RoundTripper
	body bytes.Buffer
}

func (r *recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := r.next.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	r.body.Reset()
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(response.Body, &r.body), response.Body}
	return response, nil
}

// reportingScanner answers every scan with one report.
type reportingScanner struct{ report *scan.Report }

func (s reportingScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{Name: "stub", Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense}}, nil
}

func (s reportingScanner) Scan(context.Context, scan.Request) (*scan.Report, error) {
	return s.report, nil
}

// For a scanner service of this module the canonical form is what was received, byte
// for byte: the evidence is the answer of the scanner.
func TestReportEvidenceIsWhatAScannerServiceAnswered(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(service.NewHandler(reportingScanner{report: evidenceReport()}, 1, t.TempDir()))
	t.Cleanup(server.Close)
	transport := &recordingTransport{next: http.DefaultTransport}
	client, err := service.NewClient(server.URL, &http.Client{Transport: transport})
	require.NoError(t, err)

	received, accepted, err := client.Scan(t.Context(), scan.Request{
		Resource: scan.Resource{Name: "image", Type: "ociImage"},
		Target: scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{
			MediaType: "application/vnd.ocm.software.oci.layout.v1+tar", Content: direct.NewFromBytes([]byte("layout")),
		}}},
	})
	require.NoError(t, err)
	require.Nil(t, accepted)
	answer := bytes.TrimSpace(transport.body.Bytes())
	require.NotEmpty(t, answer)

	documents, err := ReportEvidence(received).Documents()
	require.NoError(t, err)
	assert.Equal(t, string(answer), string(whole(t, documents)))
	sum := sha256.Sum256(answer)
	assert.Equal(t, sum[:], documents[0].Digest)
}

// The same report has the same evidence however a scanner writes it down, and whichever
// way it arrives: it is decoded into the types of the contract first.
func TestReportEvidenceOfTheSameReport(t *testing.T) {
	t.Parallel()
	digestOf := func(t *testing.T, document string) string {
		t.Helper()
		var wire servicev1.ScanReport
		require.NoError(t, json.Unmarshal([]byte(document), &wire))
		report, err := service.ReportFromWire(&wire)
		require.NoError(t, err)
		digest, err := ReportEvidence(report).Digest()
		require.NoError(t, err)
		return digest
	}
	const (
		compact = `{"target":"sbom","results":[{"platform":"linux/amd64","findings":[{"type":"finding/vulnerability",` +
			`"data":{"package_name":"openssl","package_version":"3.1.4","cve":"CVE-2024-0001","cvss_score":9.8}}],` +
			`"sbom":{"format":"cyclonedx","document":{"bomFormat":"CycloneDX","components":[]}}}],` +
			`"started_at":"2026-12-01T08:30:00Z","finished_at":"2026-12-01T08:30:42Z","details":{"a":"1","b":"2"}}`
		// Other white space, another order of the members and of the details, an
		// offset instead of Z.
		spaced = `{
			"details": {"b": "2", "a": "1"},
			"finished_at": "2026-12-01T08:30:42Z", "started_at": "2026-12-01T08:30:00Z",
			"results": [{
				"sbom": {"document": { "bomFormat": "CycloneDX", "components": [ ] }, "format": "cyclonedx"},
				"findings": [{"data": {"cve": "CVE-2024-0001", "cvss_score": 9.8, "package_version": "3.1.4", "package_name": "openssl"},
				              "type": "finding/vulnerability"}],
				"platform": "linux/amd64"
			}],
			"target": "sbom"
		}`
	)
	want := digestOf(t, compact)
	sum := sha256.Sum256([]byte(compact))
	assert.NotEqual(t, want, formatDigest(sum[:]), "the digest is that of the canonical form, not of what any scanner sent")
	assert.Equal(t, want, digestOf(t, spaced))

	for name, other := range map[string]struct{ old, replacement string }{
		"another time":          {`"finished_at":"2026-12-01T08:30:42Z"`, `"finished_at":"2026-12-01T08:30:43Z"`},
		"another sbom document": {`"components":[]`, `"components":[{"name":"zlib"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.NotEqual(t, want, digestOf(t, replaceOnce(t, compact, other.old, other.replacement)))
		})
	}
}

func replaceOnce(t *testing.T, document, old, replacement string) string {
	t.Helper()
	require.Equal(t, 1, bytes.Count([]byte(document), []byte(old)))
	return string(bytes.Replace([]byte(document), []byte(old), []byte(replacement), 1))
}

func TestReportEvidenceOfWhatIsNoReport(t *testing.T) {
	t.Parallel()
	for name, report := range map[string]*scan.Report{
		"no report":             nil,
		"a report of no target": {Results: []scan.PlatformResult{{}}},
		"a report without results": {
			Target: scan.TargetKindSBOM,
		},
		"an sbom that is no document": {
			Target:  scan.TargetKindSBOM,
			Results: []scan.PlatformResult{{SBOM: &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`[]`)}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			evidence := ReportEvidence(report)
			_, err := evidence.Documents()
			require.Error(t, err)
			_, err = evidence.Digest()
			require.Error(t, err)
		})
	}
}

func TestDocumentSpans(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		report string
		want   []string
	}{
		"a report without results":              {report: `{"target":"sbom"}`},
		"results without sbom":                  {report: `{"results":[{"platform":"a","findings":[]},{}]}`},
		"an sbom without document":              {report: `{"results":[{"sbom":{"format":"spdx"}}]}`},
		"the documents of the results in order": {report: `{"results":[{"sbom":{"format":"spdx","document":{"a":[1,{"b":2}]}}},{},{"sbom":{"document":"x"}}]}`, want: []string{`{"a":[1,{"b":2}]}`, `"x"`}},
		"white space is not part of a document": {report: `{ "results" : [ { "sbom" : { "document" :  {"a": 1}  } } ] }`, want: []string{`{"a": 1}`}},
		"only what the report says, not what its findings or details hold": {
			report: `{"details":{"results":"x"},"sbom":{"document":1},"results":[{"findings":[{"data":{"sbom":{"document":2}}}],"sbom":{"document":3,"sbom":{"document":4}}}]}`,
			want:   []string{`3`},
		},
		"results that are no list, an sbom that is no object": {report: `{"results":{"sbom":{"document":1}}}`},
		"an sbom that is null":                                {report: `{"results":[{"sbom":null}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spans, err := documentSpans([]byte(tc.report))
			require.NoError(t, err)
			var got []string
			for _, at := range spans {
				got = append(got, tc.report[at.start:at.end])
			}
			assert.Equal(t, tc.want, got)
		})
	}
	for name, report := range map[string]string{
		"no object":                  `[]`,
		"no json":                    `{"results":[{"sbom":`,
		"a result that is no object": `{"results":[1]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := documentSpans([]byte(report))
			require.Error(t, err)
		})
	}
}

func TestDecompressTo(t *testing.T) {
	t.Parallel()
	content, err := compress([]byte("evidence"))
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, decompressTo(&out, content, 8))
	assert.Equal(t, "evidence", out.String())
	for name, size := range map[string]int64{"a shorter document": 7, "a longer document": 9} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			require.Error(t, decompressTo(&out, content, size))
			assert.LessOrEqual(t, int64(out.Len()), size+1, "no more is decompressed than the document is said to have")
		})
	}
	require.Error(t, decompressTo(io.Discard, []byte("no gzip"), 8))
}
