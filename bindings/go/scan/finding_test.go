package scan_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

func TestVulnerabilityFinding_Key(t *testing.T) {
	f := scan.VulnerabilityFinding{PackageName: "openssl", PackageVersion: "1.1.1", CVE: "CVE-2024-0001", PURL: "pkg:apk/alpine/openssl@1.1.1"}
	require.Equal(t, "openssl|1.1.1|CVE-2024-0001", f.Key())
}

// The JSON form is the data object of a vulnerability finding in the scanner contract.
func TestVulnerabilityFinding_JSON(t *testing.T) {
	tests := []struct {
		name    string
		finding scan.VulnerabilityFinding
		want    string
	}{
		{
			name: "scored",
			finding: scan.VulnerabilityFinding{
				PackageName:    "openssl",
				PackageVersion: "1.1.1",
				PURL:           "pkg:apk/alpine/openssl@1.1.1",
				CVE:            "CVE-2024-0001",
				Aliases:        []string{"GHSA-xxxx"},
				CVSSScore:      new(9.8),
				CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
				Severity:       "CRITICAL",
				RatingSource:   "nvd",
				Summary:        "summary",
				Recommendation: "upgrade",
				URLs:           []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
				Assessment:     &scan.SourceAssessment{Status: "IGNORED"},
			},
			want: `{
				"package_name": "openssl",
				"package_version": "1.1.1",
				"purl": "pkg:apk/alpine/openssl@1.1.1",
				"cve": "CVE-2024-0001",
				"aliases": ["GHSA-xxxx"],
				"cvss_score": 9.8,
				"cvss_vector": "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
				"severity": "CRITICAL",
				"rating_source": "nvd",
				"summary": "summary",
				"recommendation": "upgrade",
				"urls": ["https://nvd.nist.gov/vuln/detail/CVE-2024-0001"]
			}`,
		},
		{
			name:    "a score of zero is written",
			finding: scan.VulnerabilityFinding{PackageName: "a", PackageVersion: "1", CVE: "CVE-1", CVSSScore: new(0.0)},
			want:    `{"package_name": "a", "package_version": "1", "cve": "CVE-1", "cvss_score": 0}`,
		},
		{
			name:    "without a score there is no cvss_score",
			finding: scan.VulnerabilityFinding{PackageName: "a", PackageVersion: "1", CVE: "GO-2026-0001", Severity: "HIGH"},
			want:    `{"package_name": "a", "package_version": "1", "cve": "GO-2026-0001", "severity": "HIGH"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			data, err := json.Marshal(tt.finding, runtime.JSONOptions)
			r.NoError(err)
			r.JSONEq(tt.want, string(data))

			var back scan.VulnerabilityFinding
			r.NoError(json.Unmarshal(data, &back))
			want := tt.finding
			want.Assessment = nil
			r.Equal(want, back)
		})
	}
}

// The names of the finding types are stored with every finding and are part of the
// triage configuration: they do not change.
func TestFindingTypes(t *testing.T) {
	require.Equal(t, "finding/vulnerability", string(scan.FindingTypeVulnerability))
	require.Equal(t, "finding/license", string(scan.FindingTypeLicense))
	require.Equal(t, "finding/malware", string(scan.FindingTypeMalware))
}
