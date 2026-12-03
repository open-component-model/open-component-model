package cyclonedx_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// triaged is a document as a source with triage writes it: one vulnerability that is
// open, one somebody found not to affect two components, one without any rating, and one
// of a component without a version.
const triaged = `{
  "bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
  "components": [
    {"type": "library", "bom-ref": "openssl", "name": "openssl", "version": "1.1.1k"},
    {"type": "library", "bom-ref": "libssl", "name": "libssl", "version": "1.1.1k"},
    {"type": "library", "bom-ref": "heimdal", "name": "heimdal"}
  ],
  "vulnerabilities": [
    {"id": "CVE-2021-3711", "source": {"name": "NVD"},
     "ratings": [{"source": {"name": "NVD"}, "score": 9.8, "severity": "critical", "method": "CVSSv31", "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}],
     "affects": [{"ref": "openssl"}]},
    {"id": "CVE-2022-0778", "source": {"name": "NVD"},
     "ratings": [{"source": {"name": "NVD"}, "score": 7.5, "severity": "high", "method": "CVSSv31"}],
     "analysis": {"state": "not_affected", "justification": "code_not_reachable", "response": ["will_not_fix", "update"],
                  "detail": "the parser is never given untrusted input", "firstIssued": "2026-11-01T08:00:00Z", "lastUpdated": "2026-11-02T09:30:00+01:00"},
     "affects": [{"ref": "openssl"}, {"ref": "libssl"}]},
    {"id": "CVE-2023-0001", "analysis": {"state": "in_triage"}, "affects": [{"ref": "libssl"}]},
    {"id": "CVE-2019-12098", "source": {"name": "NVD"},
     "ratings": [{"source": {"name": "NVD"}, "score": 7.4, "severity": "high", "method": "CVSSv30"}],
     "analysis": {"state": "exploitable", "lastUpdated": "yesterday"},
     "affects": [{"ref": "heimdal"}]}
  ]
}`

// withoutVersionless is triaged without the vulnerability of the component that has no
// version.
func withoutVersionless(t *testing.T) string {
	t.Helper()
	start := strings.Index(triaged, `    {"id": "CVE-2019-12098"`)
	require.Positive(t, start)
	return strings.TrimRight(triaged[:start], ", \n") + "\n  ]\n}"
}

func TestParseVulnerabilitiesWithAnalysisAgreesWithParseVulnerabilities(t *testing.T) {
	// Documents of scanners without triage: no analysis, every component has a version.
	documents, err := filepath.Glob(filepath.Join("testdata", "*.cdx.json"))
	require.NoError(t, err)
	compared := 0
	for _, path := range documents {
		if filepath.Base(path) == "handcrafted.cdx.json" {
			// It has an analysis, which is what the two functions differ in.
			continue
		}
		t.Run(filepath.Base(path), func(t *testing.T) {
			document, err := os.ReadFile(path)
			require.NoError(t, err)
			plain, plainSkipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(document))
			require.NoError(t, err)
			analysed, analysedSkipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(document))
			require.NoError(t, err)

			require.Len(t, analysed, len(plain))
			require.Equal(t, plainSkipped, analysedSkipped)
			for i := range plain {
				require.Equal(t, plain[i], analysed[i].VulnerabilityFinding, "finding %d", i)
				require.Nil(t, analysed[i].Analysis, "finding %d: the document has no analysis", i)
			}
		})
		compared++
	}
	require.GreaterOrEqual(t, compared, 4, "the documents of real scanners")
}

func TestParseVulnerabilitiesWithAnalysis(t *testing.T) {
	document := withoutVersionless(t)
	findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(document))
	require.NoError(t, err)
	require.Equal(t, 1, skipped, "the vulnerability without a rating")

	keys := make([]string, 0, len(findings))
	for _, finding := range findings {
		keys = append(keys, finding.Key())
	}
	require.Equal(t, []string{"openssl|1.1.1k|CVE-2021-3711", "openssl|1.1.1k|CVE-2022-0778", "libssl|1.1.1k|CVE-2022-0778"}, keys,
		"a vulnerability that does not affect its component is a finding here, with its analysis")

	assert.Nil(t, findings[0].Analysis, "no analysis member")
	want := &cyclonedx.Analysis{
		State:         cyclonedx.AnalysisNotAffected,
		Justification: "code_not_reachable",
		Detail:        "the parser is never given untrusted input",
		Response:      []string{"will_not_fix", "update"},
		FirstIssued:   time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC),
		LastUpdated:   time.Date(2026, 11, 2, 8, 30, 0, 0, time.UTC),
	}
	for _, finding := range findings[1:] {
		require.NotNil(t, finding.Analysis)
		assert.Equal(t, want.State, finding.Analysis.State)
		assert.Equal(t, want.Justification, finding.Analysis.Justification)
		assert.Equal(t, want.Detail, finding.Analysis.Detail)
		assert.Equal(t, want.Response, finding.Analysis.Response)
		assert.True(t, want.FirstIssued.Equal(finding.Analysis.FirstIssued))
		assert.True(t, want.LastUpdated.Equal(finding.Analysis.LastUpdated))
		assert.InDelta(t, 7.5, *finding.CVSSScore, 0, "rated by the rules of ParseVulnerabilities")
		assert.Equal(t, "HIGH", finding.Severity)
		assert.Equal(t, []string{"https://nvd.nist.gov/vuln/detail/CVE-2022-0778"}, finding.URLs)
	}

	// Every finding has an analysis of its own.
	findings[1].Analysis.Response[0] = "changed"
	findings[1].Analysis.State = "changed"
	assert.Equal(t, "will_not_fix", findings[2].Analysis.Response[0])
	assert.Equal(t, cyclonedx.AnalysisNotAffected, findings[2].Analysis.State)

	t.Run("ParseVulnerabilities leaves out what does not affect, as before", func(t *testing.T) {
		plain, skipped, err := cyclonedx.ParseVulnerabilities(strings.NewReader(document))
		require.NoError(t, err)
		require.Equal(t, 1, skipped)
		require.Len(t, plain, 1)
		require.Equal(t, findings[0].VulnerabilityFinding, plain[0])
	})
}

func TestParseVulnerabilitiesWithAnalysisOptions(t *testing.T) {
	t.Run("a component without a version is refused unless it is allowed", func(t *testing.T) {
		_, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(triaged))
		require.ErrorContains(t, err, `cyclonedx vulnerability CVE-2019-12098 affects component "heimdal", which has no version`)
		_, _, err = cyclonedx.ParseVulnerabilities(strings.NewReader(triaged))
		require.ErrorContains(t, err, "which has no version", "ParseVulnerabilities refuses it always")

		findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(triaged), cyclonedx.AllowMissingVersions())
		require.NoError(t, err)
		require.Equal(t, 1, skipped)
		require.Len(t, findings, 4)
		versionless := findings[3]
		assert.Equal(t, "heimdal", versionless.PackageName)
		assert.Empty(t, versionless.PackageVersion, "the caller decides what the finding is reported as")
		assert.Equal(t, "CVE-2019-12098", versionless.CVE)
		require.NotNil(t, versionless.Analysis)
		assert.Equal(t, cyclonedx.AnalysisExploitable, versionless.Analysis.State)
		assert.True(t, versionless.Analysis.LastUpdated.IsZero(), "what is no instant is none")
	})

	t.Run("a component without a name is refused whatever is allowed", func(t *testing.T) {
		nameless := strings.Replace(triaged, `"bom-ref": "heimdal", "name": "heimdal"`, `"bom-ref": "heimdal"`, 1)
		_, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(nameless), cyclonedx.AllowMissingVersions())
		require.ErrorContains(t, err, "which has no name")
	})

	t.Run("a vulnerability without a rating is a finding when asked for", func(t *testing.T) {
		findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(triaged),
			cyclonedx.AllowMissingVersions(), cyclonedx.IncludeUnrated())
		require.NoError(t, err)
		require.Zero(t, skipped)
		require.Len(t, findings, 5)
		unrated := findings[3]
		assert.Equal(t, "libssl|1.1.1k|CVE-2023-0001", unrated.Key())
		assert.Nil(t, unrated.CVSSScore)
		assert.Empty(t, unrated.Severity)
		require.NotNil(t, unrated.Analysis)
		assert.Equal(t, cyclonedx.AnalysisInTriage, unrated.Analysis.State)
	})

	t.Run("a document of statements only", func(t *testing.T) {
		// A VEX document: what was concluded about vulnerabilities, and the components
		// the conclusions are about.
		const vex = `{"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
			"components": [{"type": "library", "bom-ref": "zlib@1.2.11", "name": "zlib", "version": "1.2.11"}],
			"vulnerabilities": [{"id": "CVE-2018-25032", "analysis": {"state": "false_positive", "detail": "another zlib"}, "affects": [{"ref": "zlib@1.2.11"}]},
			                    {"id": "CVE-2022-37434", "analysis": {"state": "resolved"}}]}`
		findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(vex), cyclonedx.IncludeUnrated())
		require.NoError(t, err)
		require.Equal(t, 1, skipped, "the statement that names no component")
		require.Len(t, findings, 1)
		assert.Equal(t, "zlib|1.2.11|CVE-2018-25032", findings[0].Key())
		assert.Equal(t, &cyclonedx.Analysis{State: cyclonedx.AnalysisFalsePositive, Detail: "another zlib"}, findings[0].Analysis)

		plain, skipped, err := cyclonedx.ParseVulnerabilities(strings.NewReader(vex))
		require.NoError(t, err)
		require.Empty(t, plain)
		require.Equal(t, 2, skipped)
	})

	t.Run("no document", func(t *testing.T) {
		_, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(`[]`))
		require.ErrorContains(t, err, "not a JSON object")
		findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(`{}`))
		require.NoError(t, err)
		require.Nil(t, findings)
		require.Zero(t, skipped)
	})
}
