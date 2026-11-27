package cyclonedx_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return data
}

func keys(findings []scan.VulnerabilityFinding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Key())
	}
	return out
}

func TestParseVulnerabilities_Handcrafted(t *testing.T) {
	r := require.New(t)

	// One vulnerability affecting two components, one that is not_affected and one with
	// neither a score nor a severity.
	findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(fixture(t, "handcrafted.cdx.json")))
	r.NoError(err)
	r.Equal(1, skipped)
	r.Equal([]string{"openssl|1.1.1|CVE-2024-0001", "libssl|1.1.1|CVE-2024-0001"}, keys(findings))

	r.Equal(scan.VulnerabilityFinding{
		PackageName:    "openssl",
		PackageVersion: "1.1.1",
		PURL:           "pkg:apk/alpine/openssl@1.1.1",
		CVE:            "CVE-2024-0001",
		CVSSScore:      new(float64(9.8)),
		CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		Severity:       "CRITICAL",
		RatingSource:   "nvd",
		Summary:        "Buffer overflow in the handshake.",
		Recommendation: "Upgrade openssl to version 1.1.1a",
		URLs: []string{
			"https://advisories.example.org/CVE-2024-0001",
			"https://nvd.nist.gov/vuln/detail/CVE-2024-0001",
		},
	}, findings[0])
	r.Equal("pkg:apk/alpine/libssl@1.1.1", findings[1].PURL)
}

// TestParseVulnerabilities_RealOutput reads output of Trivy 0.76.2 and Grype v0.122.1,
// reduced to the listed vulnerabilities and the components they affect.
func TestParseVulnerabilities_RealOutput(t *testing.T) {
	type expectation struct {
		score        *float64
		vector       string
		severity     string
		ratingSource string
	}
	const availabilityHigh = "AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H"
	tests := []struct {
		name    string
		fixture string
		skipped int
		want    map[string]expectation
	}{
		{
			// Ratings sorted by source, most without score: nvd wins among the CVSS v3 ones,
			// also where redhat scores differently.
			name:    "trivy, alpine 3.15.0",
			fixture: "trivy-alpine-3.15.0-amd64.cdx.json",
			want: map[string]expectation{
				"zlib|1.2.11-r3|CVE-2018-25032":        {new(float64(7.5)), availabilityHigh, "HIGH", "nvd"},
				"libcrypto1.1|1.1.1l-r7|CVE-2022-0778": {new(float64(7.5)), availabilityHigh, "HIGH", "nvd"},
				"libretls|3.3.4-r2|CVE-2022-0778":      {new(float64(7.5)), availabilityHigh, "HIGH", "nvd"},
				"libssl1.1|1.1.1l-r7|CVE-2022-0778":    {new(float64(7.5)), availabilityHigh, "HIGH", "nvd"},
				"busybox|1.34.1-r3|CVE-2022-28391":     {new(float64(8.8)), "AV:N/AC:L/PR:N/UI:R/S:U/C:H/I:H/A:H", "HIGH", "nvd"},
				"ssl_client|1.34.1-r3|CVE-2022-28391":  {new(float64(8.8)), "AV:N/AC:L/PR:N/UI:R/S:U/C:H/I:H/A:H", "HIGH", "nvd"},
			},
		},
		{
			// CVE-2024-58251 has only a severity; CVE-2026-39824 has no rating at all (skipped);
			// CVE-2025-58188 has its only CVSS v3 score from bitnami; CVE-2026-4738 has only
			// CVSS v4 scores; CVE-2026-61801 has ghsa and redhat, redhat is preferred.
			name:    "trivy, postgres 13.22",
			fixture: "trivy-postgres-13.22-alpine-arm64.cdx.json",
			skipped: 1,
			want: map[string]expectation{
				"busybox-binsh|1.37.0-r19|CVE-2024-58251":        {nil, "", "MEDIUM", "ubuntu"},
				"busybox|1.37.0-r19|CVE-2024-58251":              {nil, "", "MEDIUM", "ubuntu"},
				"ssl_client|1.37.0-r19|CVE-2024-58251":           {nil, "", "MEDIUM", "ubuntu"},
				"stdlib|v1.24.6|CVE-2025-58188":                  {new(float64(7.5)), availabilityHigh, "HIGH", "bitnami"},
				"xz-libs|5.8.1-r0|CVE-2026-34743":                {new(float64(5.3)), "AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:L", "MEDIUM", "nvd"},
				"zlib|1.3.1-r2|CVE-2026-4738":                    {new(float64(9.4)), "", "CRITICAL", "bitnami"},
				"github.com/moby/sys/user|v0.1.0|CVE-2026-61801": {new(float64(5.5)), "AV:L/AC:L/PR:L/UI:N/S:U/C:N/I:N/A:H", "MEDIUM", "redhat"},
			},
		},
		{
			// CVE-2010-4756: the first rating has no score, the scored ones are CVSS v2.
			// CVE-2026-121758 has no rating at all (skipped).
			name:    "trivy, zot 2.1.23",
			fixture: "trivy-zot-2.1.23-arm64.cdx.json",
			skipped: 1,
			want: map[string]expectation{
				"libc6|2.41-12+deb13u4|CVE-2010-4756": {new(float64(4)), "", "MEDIUM", "nvd"},
			},
		},
		{
			// One entry per match, the CVSS rating has no source, an EPSS rating follows.
			name:    "grype, alpine 3.15.0",
			fixture: "grype-alpine-3.15.0-amd64.cdx.json",
			want: map[string]expectation{
				"zlib|1.2.11-r3|CVE-2018-25032":        {new(float64(7.5)), availabilityHigh, "HIGH", "alpine-distro-alpine-3.15"},
				"libcrypto1.1|1.1.1l-r7|CVE-2022-0778": {new(float64(7.5)), availabilityHigh, "HIGH", "alpine-distro-alpine-3.15"},
				"libretls|3.3.4-r2|CVE-2022-0778":      {new(float64(7.5)), availabilityHigh, "HIGH", "alpine-distro-alpine-3.15"},
				"libssl1.1|1.1.1l-r7|CVE-2022-0778":    {new(float64(7.5)), availabilityHigh, "HIGH", "alpine-distro-alpine-3.15"},
				"busybox|1.34.1-r3|CVE-2022-28391":     {new(float64(8.8)), "AV:N/AC:L/PR:N/UI:R/S:U/C:H/I:H/A:H", "HIGH", "alpine-distro-alpine-3.15"},
				"ssl_client|1.34.1-r3|CVE-2022-28391":  {new(float64(8.8)), "AV:N/AC:L/PR:N/UI:R/S:U/C:H/I:H/A:H", "HIGH", "alpine-distro-alpine-3.15"},
			},
		},
		{
			// CVE-2025-57833 is reported twice for django (the first has two CVSS v3 ratings);
			// CVE-2018-16487 has a severity and no score; CVE-2020-7471 has a CVSS v3 and a
			// CVSS v4 rating.
			name:    "grype, language packages",
			fixture: "grype-built-amd64.cdx.json",
			want: map[string]expectation{
				"django|2.0|CVE-2020-7471":     {new(float64(9.8)), "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", "CRITICAL", "github-language-python"},
				"lodash|4.17.4|CVE-2018-16487": {nil, "", "HIGH", "github-language-javascript"},
				"django|2.0|CVE-2025-57833":    {new(float64(8.1)), "AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H", "HIGH", "nvd-language-python"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			findings, skipped, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(fixture(t, tt.fixture)))
			r.NoError(err)
			r.Equal(tt.skipped, skipped)
			r.Len(findings, len(tt.want))

			for _, f := range findings {
				r.NotEmpty(f.PackageName)
				r.NotEmpty(f.PackageVersion)
				r.NotEmpty(f.CVE)
				r.NotEqual("FIRST", f.RatingSource)
				r.True(strings.HasPrefix(f.PURL, "pkg:"), "purl %q", f.PURL)
				r.NotContains(f.PURL, "package-id=", "the purl is the component's, not its bom-ref")
				r.Empty(f.Aliases, "neither tool reports aliases")
				r.Contains(f.URLs, "https://nvd.nist.gov/vuln/detail/"+f.CVE)
				r.Nil(f.Assessment)

				want, ok := tt.want[f.Key()]
				r.True(ok, "unexpected finding %s", f.Key())
				r.Equal(want.score, f.CVSSScore, f.Key())
				r.Equal(want.vector, f.CVSSVector, f.Key())
				r.Equal(want.severity, f.Severity, f.Key())
				r.Equal(want.ratingSource, f.RatingSource, f.Key())
			}
		})
	}
}

// document wraps vulnerabilities into a document with the components a, b and c.
func document(vulnerabilities string) string {
	return `{
  "components": [
    {"bom-ref": "ref-a", "name": "a", "version": "1", "purl": "pkg:generic/a@1"},
    {"bom-ref": "ref-b", "name": "b", "version": "2", "purl": "pkg:generic/b@2"},
    {"bom-ref": "ref-c", "name": "c", "version": "3"}
  ],
  "vulnerabilities": [` + vulnerabilities + `]
}`
}

func TestParseVulnerabilities_Rating(t *testing.T) {
	const (
		v3     = `"method": "CVSSv31", "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"`
		vector = "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"
	)
	tests := []struct {
		name         string
		source       string
		ratings      string
		score        *float64
		vector       string
		severity     string
		ratingSource string
		skipped      bool
	}{
		{
			name: "nvd is preferred among the CVSS v3 ratings",
			ratings: `{"source": {"name": "ghsa"}, "score": 1, ` + v3 + `},
			          {"source": {"name": "redhat"}, "score": 2, ` + v3 + `},
			          {"source": {"name": "nvd"}, "score": 3, "severity": "low", ` + v3 + `}`,
			score: new(float64(3)), vector: vector, severity: "LOW", ratingSource: "nvd",
		},
		{
			name: "redhat is preferred over ghsa",
			ratings: `{"source": {"name": "ghsa"}, "score": 1, ` + v3 + `},
			          {"source": {"name": "redhat"}, "score": 2, ` + v3 + `}`,
			score: new(float64(2)), vector: vector, ratingSource: "redhat",
		},
		{
			name: "ghsa is preferred over other sources",
			ratings: `{"source": {"name": "bitnami"}, "score": 1, ` + v3 + `},
			          {"source": {"name": "ghsa"}, "score": 2, ` + v3 + `}`,
			score: new(float64(2)), vector: vector, ratingSource: "ghsa",
		},
		{
			name: "source names are matched without case",
			ratings: `{"source": {"name": "bitnami"}, "score": 1, ` + v3 + `},
			          {"source": {"name": "NVD"}, "score": 2, "method": "cvssV3", "vector": "CVSS:3.0/AV:L"}`,
			score: new(float64(2)), vector: "AV:L", ratingSource: "NVD",
		},
		{
			name: "the first CVSS v3 rating without a preferred source",
			ratings: `{"source": {"name": "nvd"}, "score": 5, "method": "CVSSv2", "vector": "AV:N/AC:L/Au:N/C:N/I:N/A:P"},
			          {"source": {"name": "bitnami"}, "score": 1, ` + v3 + `},
			          {"source": {"name": "julia"}, "score": 2, ` + v3 + `}`,
			score: new(float64(1)), vector: vector, ratingSource: "bitnami",
		},
		{
			name: "the first scored rating without a CVSS v3 rating, and no vector",
			ratings: `{"source": {"name": "debian"}, "severity": "low"},
			          {"source": {"name": "nvd"}, "score": 4, "severity": "medium", "method": "CVSSv2", "vector": "AV:N/AC:L/Au:N/C:N/I:N/A:P"},
			          {"source": {"name": "redhat"}, "score": 5, "severity": "low", "method": "CVSSv2"}`,
			score: new(float64(4)), severity: "MEDIUM", ratingSource: "nvd",
		},
		{
			name:    "a CVSS v4 vector is not kept",
			ratings: `{"source": {"name": "bitnami"}, "score": 9.4, "severity": "critical", "method": "CVSSv4", "vector": "CVSS:4.0/AV:N/AC:L"}`,
			score:   new(float64(9.4)), severity: "CRITICAL", ratingSource: "bitnami",
		},
		{
			name: "epss is no score",
			ratings: `{"source": {"name": "FIRST"}, "score": 0.9, "method": "other"},
			          {"score": 7.5, "severity": "high", ` + v3 + `}`,
			source: "alpine-distro",
			score:  new(float64(7.5)), vector: vector, severity: "HIGH", ratingSource: "alpine-distro",
		},
		{
			name:    "a score of zero is a score",
			ratings: `{"source": {"name": "nvd"}, "score": 0, "severity": "none", ` + v3 + `}`,
			score:   new(float64(0)), vector: vector, severity: "NONE", ratingSource: "nvd",
		},
		{
			name: "the severity of the scored rating wins over an earlier one",
			ratings: `{"source": {"name": "alma"}, "severity": "low"},
			          {"source": {"name": "nvd"}, "score": 7.5, "severity": "high", ` + v3 + `}`,
			score: new(float64(7.5)), vector: vector, severity: "HIGH", ratingSource: "nvd",
		},
		{
			name: "a scored rating without severity takes the first severity there is",
			ratings: `{"source": {"name": "nvd"}, "score": 7.5, ` + v3 + `},
			          {"source": {"name": "ubuntu"}, "severity": "medium"}`,
			score: new(float64(7.5)), vector: vector, severity: "MEDIUM", ratingSource: "nvd",
		},
		{
			name: "without a score the first severity and its source",
			ratings: `{"source": {"name": "FIRST"}, "score": 0.1, "method": "other"},
			          {"source": {"name": "ubuntu"}, "severity": "medium"},
			          {"source": {"name": "debian"}, "severity": "low"}`,
			severity: "MEDIUM", ratingSource: "ubuntu",
		},
		{
			name:     "without a score and without a rating source the source of the vulnerability",
			ratings:  `{"severity": "high", "method": "other"}`,
			source:   "github-language-javascript",
			severity: "HIGH", ratingSource: "github-language-javascript",
		},
		{
			name:    "neither score nor severity is skipped",
			ratings: `{"source": {"name": "FIRST"}, "score": 0.1, "method": "other"}`,
			skipped: true,
		},
		{
			name:    "an epss rating gives no severity either",
			ratings: `{"source": {"name": "FIRST"}, "score": 0.1, "severity": "high", "method": "other"}`,
			skipped: true,
		},
		{
			name:    "no rating is skipped",
			ratings: ``,
			skipped: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			doc := document(`{"id": "GHSA-1", "source": {"name": "` + tt.source + `"}, "ratings": [` + tt.ratings + `], "affects": [{"ref": "ref-a"}]}`)
			findings, skipped, err := cyclonedx.ParseVulnerabilities(strings.NewReader(doc))
			r.NoError(err)
			if tt.skipped {
				r.Equal(1, skipped)
				r.Empty(findings)
				return
			}
			r.Zero(skipped)
			r.Len(findings, 1)
			r.Equal(tt.score, findings[0].CVSSScore)
			r.Equal(tt.vector, findings[0].CVSSVector)
			r.Equal(tt.severity, findings[0].Severity)
			r.Equal(tt.ratingSource, findings[0].RatingSource)
		})
	}
}

func TestParseVulnerabilities_Structure(t *testing.T) {
	const rated = `"ratings": [{"score": 5, "method": "CVSSv31"}]`

	tests := []struct {
		name    string
		doc     string
		want    []string
		skipped int
		check   func(r *require.Assertions, findings []scan.VulnerabilityFinding)
	}{
		{
			name: "an empty result has neither components nor vulnerabilities",
			doc:  `{"bomFormat": "CycloneDX", "specVersion": "1.6"}`,
		},
		{
			name: "null lists are empty",
			doc:  `{"components": null, "metadata": null, "vulnerabilities": null}`,
		},
		{
			name: "vulnerabilities in front of the components",
			doc: `{"vulnerabilities": [{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}]}],
			       "components": [{"bom-ref": "ref-a", "name": "a", "version": "1"}]}`,
			want: []string{"a|1|CVE-1"},
		},
		{
			name: "nested components and the metadata component can be affected",
			doc: `{"metadata": {"component": {"bom-ref": "root", "name": "app", "version": "9",
			         "components": [{"bom-ref": "inner", "name": "inner", "version": "8"}]}},
			       "components": [{"bom-ref": "ref-a", "name": "a", "version": "1",
			         "components": [{"bom-ref": "ref-n", "name": "n", "version": "2"}]}],
			       "vulnerabilities": [{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-n"}, {"ref": "root"}, {"ref": "inner"}]}]}`,
			want: []string{"n|2|CVE-1", "app|9|CVE-1", "inner|8|CVE-1"},
		},
		{
			name: "a listed component wins over the metadata component of the same ref",
			doc: `{"metadata": {"component": {"bom-ref": "ref-a", "name": "root", "version": "9"}},
			       "components": [{"bom-ref": "ref-a", "name": "a", "version": "1"}],
			       "vulnerabilities": [{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}]}]}`,
			want: []string{"a|1|CVE-1"},
		},
		{
			name: "the same id for the same component is reported once, the first time",
			doc: document(`{"id": "CVE-1", "ratings": [{"score": 8.1, "method": "CVSSv31"}], "affects": [{"ref": "ref-a"}]},
			               {"id": "CVE-1", "ratings": [{"score": 7.1, "method": "CVSSv31"}], "affects": [{"ref": "ref-a"}, {"ref": "ref-b"}]},
			               {"id": "CVE-2", ` + rated + `, "affects": [{"ref": "ref-a"}, {"ref": "ref-a"}]}`),
			want: []string{"a|1|CVE-1", "b|2|CVE-1", "a|1|CVE-2"},
			check: func(r *require.Assertions, findings []scan.VulnerabilityFinding) {
				r.InDelta(8.1, *findings[0].CVSSScore, 0)
				r.InDelta(7.1, *findings[1].CVSSScore, 0)
			},
		},
		{
			name: "not_affected is no finding and not skipped",
			doc:  document(`{"id": "CVE-1", ` + rated + `, "analysis": {"state": "not_affected"}, "affects": [{"ref": "ref-a"}]}`),
		},
		{
			name: "other analysis states are findings",
			doc:  document(`{"id": "CVE-1", ` + rated + `, "analysis": {"state": "exploitable"}, "affects": [{"ref": "ref-a"}]}`),
			want: []string{"a|1|CVE-1"},
		},
		{
			name:    "a vulnerability that affects nothing is skipped",
			doc:     document(`{"id": "CVE-1", ` + rated + `, "affects": []}, {"id": "CVE-2", ` + rated + `}`),
			skipped: 2,
		},
		{
			name: "aliases are the other ids among the references",
			doc: document(`{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}],
			                "references": [{"id": "CVE-1"}, {"id": "GHSA-1"}, {"id": "GHSA-1"}, {"id": ""}, {"id": "GO-1"}]}`),
			want: []string{"a|1|CVE-1"},
			check: func(r *require.Assertions, findings []scan.VulnerabilityFinding) {
				r.Equal([]string{"GHSA-1", "GO-1"}, findings[0].Aliases)
			},
		},
		{
			name: "urls are the advisories and, for a CVE, its NVD page, each once",
			doc: document(`{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}],
			                "advisories": [{"url": "https://x/1"}, {"url": ""}, {"url": "https://x/1"}, {"url": "https://nvd.nist.gov/vuln/detail/CVE-1"}]},
			               {"id": "GHSA-2", ` + rated + `, "affects": [{"ref": "ref-a"}], "advisories": [{"url": "https://x/2"}]},
			               {"id": "GHSA-3", ` + rated + `, "affects": [{"ref": "ref-a"}]}`),
			want: []string{"a|1|CVE-1", "a|1|GHSA-2", "a|1|GHSA-3"},
			check: func(r *require.Assertions, findings []scan.VulnerabilityFinding) {
				r.Equal([]string{"https://x/1", "https://nvd.nist.gov/vuln/detail/CVE-1"}, findings[0].URLs)
				r.Equal([]string{"https://x/2"}, findings[1].URLs)
				r.Empty(findings[2].URLs)
			},
		},
		{
			name: "nothing of a vulnerability leaks into the next one",
			doc: document(`{"id": "CVE-1", "source": {"name": "one"}, "description": "d", "recommendation": "r",
			                "ratings": [{"source": {"name": "nvd"}, "score": 9, "severity": "critical", "method": "CVSSv31", "vector": "CVSS:3.1/AV:N"},
			                            {"source": {"name": "redhat"}, "score": 8, "severity": "high", "method": "CVSSv31", "vector": "CVSS:3.1/AV:L"}],
			                "advisories": [{"url": "https://x/1"}, {"url": "https://x/2"}], "references": [{"id": "GHSA-1"}],
			                "analysis": {"state": "exploitable"}, "affects": [{"ref": "ref-a"}, {"ref": "ref-b"}]},
			               {"id": "GHSA-2", "ratings": [{"severity": "low"}, {}], "advisories": [{}], "references": [{}], "affects": [{"ref": "ref-c"}]}`),
			want: []string{"a|1|CVE-1", "b|2|CVE-1", "c|3|GHSA-2"},
			check: func(r *require.Assertions, findings []scan.VulnerabilityFinding) {
				r.Equal(scan.VulnerabilityFinding{
					PackageName:    "c",
					PackageVersion: "3",
					CVE:            "GHSA-2",
					Severity:       "LOW",
				}, findings[2])
			},
		},
		{
			name: "the findings of one vulnerability share nothing",
			doc: document(`{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}, {"ref": "ref-b"}],
			                "advisories": [{"url": "https://x/1"}], "references": [{"id": "GHSA-1"}]}`),
			want: []string{"a|1|CVE-1", "b|2|CVE-1"},
			check: func(r *require.Assertions, findings []scan.VulnerabilityFinding) {
				findings[0].URLs[0] = "changed"
				findings[0].Aliases[0] = "changed"
				*findings[0].CVSSScore = 0
				r.Equal("https://x/1", findings[1].URLs[0])
				r.Equal("GHSA-1", findings[1].Aliases[0])
				r.InDelta(5, *findings[1].CVSSScore, 0)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			findings, skipped, err := cyclonedx.ParseVulnerabilities(strings.NewReader(tt.doc))
			r.NoError(err)
			r.Equal(tt.skipped, skipped)
			if len(tt.want) == 0 {
				r.Empty(findings)
			} else {
				r.Equal(tt.want, keys(findings))
			}
			if tt.check != nil {
				tt.check(r, findings)
			}
		})
	}
}

func TestParseVulnerabilities_Errors(t *testing.T) {
	const rated = `"ratings": [{"score": 5, "method": "CVSSv31"}]`

	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{name: "empty input", doc: ``, wantErr: "failed to read cyclonedx document"},
		{name: "not an object", doc: `[]`, wantErr: "not a JSON object"},
		{name: "truncated", doc: `{"components": [{"bom-ref": "ref-a"`, wantErr: "failed to read cyclonedx components"},
		{name: "data after the document", doc: `{} {}`, wantErr: "unexpected data after the document"},
		{name: "components is no list", doc: `{"components": {}}`, wantErr: "failed to read cyclonedx components: expected an array"},
		{name: "vulnerabilities is no list", doc: `{"vulnerabilities": "none"}`, wantErr: "failed to read cyclonedx vulnerabilities: expected an array"},
		{name: "a score that is no number", doc: document(`{"id": "CVE-1", "ratings": [{"score": "high"}]}`), wantErr: "failed to read cyclonedx vulnerabilities"},
		{name: "vulnerability without id", doc: document(`{` + rated + `, "affects": [{"ref": "ref-a"}]}`), wantErr: "vulnerability without id"},
		{name: "affected component is unknown", doc: document(`{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-x"}]}`), wantErr: `CVE-1 affects "ref-x", which is no component of the document`},
		{
			name: "affected component has no name",
			doc: `{"components": [{"bom-ref": "ref-a", "version": "1"}],
			       "vulnerabilities": [{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "ref-a"}]}]}`,
			wantErr: `CVE-1 affects component "ref-a", which has no name`,
		},
		{
			name: "affected component has no version",
			doc: `{"metadata": {"component": {"bom-ref": "root", "name": "app"}},
			       "vulnerabilities": [{"id": "CVE-1", ` + rated + `, "affects": [{"ref": "root"}]}]}`,
			wantErr: `CVE-1 affects component "root", which has no version`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			findings, skipped, err := cyclonedx.ParseVulnerabilities(strings.NewReader(tt.doc))
			r.ErrorContains(err, tt.wantErr)
			r.Nil(findings)
			r.Zero(skipped)
		})
	}
}
