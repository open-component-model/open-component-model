package triage_test

import (
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	amd64 = "linux/amd64"
	arm64 = "linux/arm64"
)

func scored(name, version, id string, score float64) scan.VulnerabilityFinding {
	return scan.VulnerabilityFinding{PackageName: name, PackageVersion: version, CVE: id, CVSSScore: new(score)}
}

// multiPlatformReport is the report of the plan's multi-platform case: one CVE on both
// platforms, one on arm64 only. The results are in the order a scanner may return them,
// which is not the order of the platforms.
func multiPlatformReport() *scan.Report {
	both := scored("openssl", "1.1.1", "CVE-2024-0001", 9.8)
	onlyARM := scored("libssl", "1.1.1", "CVE-2024-0002", 5.0)
	return &scan.Report{
		Target: scan.TargetKindOCILayout,
		Results: []scan.PlatformResult{
			{Platform: arm64, Digest: "sha256:02", Vulnerabilities: []scan.VulnerabilityFinding{onlyARM, both}},
			{Platform: amd64, Digest: "sha256:01", Vulnerabilities: []scan.VulnerabilityFinding{both}},
		},
	}
}

func TestObservationsMergePlatforms(t *testing.T) {
	obs, skipped, err := triage.Observations(multiPlatformReport())
	require.NoError(t, err)
	assert.Zero(t, skipped)
	require.Len(t, obs, 2)

	assert.Equal(t, "libssl|1.1.1|CVE-2024-0002", obs[0].Key, "observations are ordered by type and key")
	assert.Equal(t, []string{arm64}, obs[0].Platforms)
	assert.Equal(t, "openssl|1.1.1|CVE-2024-0001", obs[1].Key)
	assert.Equal(t, []string{amd64, arm64}, obs[1].Platforms)
	assert.Equal(t, scan.FindingTypeVulnerability, obs[1].Type)
}

func TestObservationsTakeDataFromTheFirstPlatform(t *testing.T) {
	onARM := scored("openssl", "1.1.1", "CVE-2024-0001", 9.8)
	onARM.Summary = "as arm64 tells it"
	onARM.Assessment = &scan.SourceAssessment{Status: "IGNORED"}
	onAMD := scored("openssl", "1.1.1", "CVE-2024-0001", 7.5)
	onAMD.Summary = "as amd64 tells it"
	onAMD.Assessment = &scan.SourceAssessment{Status: "NOT_AFFECTED"}

	report := &scan.Report{Results: []scan.PlatformResult{
		{Platform: arm64, Vulnerabilities: []scan.VulnerabilityFinding{onARM, onARM}},
		{Platform: amd64, Vulnerabilities: []scan.VulnerabilityFinding{onAMD}},
	}}
	obs, _, err := triage.Observations(report)
	require.NoError(t, err)
	require.Len(t, obs, 1)
	assert.Equal(t, "as amd64 tells it", obs[0].Data["summary"])
	assert.InDelta(t, 7.5, obs[0].Data["cvss_score"], 0)
	assert.Equal(t, "NOT_AFFECTED", obs[0].Assessment.Status)
	assert.Equal(t, []string{amd64, arm64}, obs[0].Platforms, "a finding reported twice for a platform counts once")
}

func TestObservationsWithoutPlatform(t *testing.T) {
	report := &scan.Report{
		Target: scan.TargetKindSBOM,
		Results: []scan.PlatformResult{{
			Vulnerabilities: []scan.VulnerabilityFinding{scored("openssl", "1.1.1", "CVE-2024-0001", 9.8), scored("zlib", "1.3", "CVE-2023-0002", 5)},
		}},
	}
	obs, skipped, err := triage.Observations(report)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	require.Len(t, obs, 2)
	for _, o := range obs {
		assert.Empty(t, o.Platforms, "a scanner that attributes nothing to platforms")
	}
}

func TestObservationsVulnerabilityData(t *testing.T) {
	full := scan.VulnerabilityFinding{
		PackageName:    "openssl",
		PackageVersion: "1.1.1",
		PURL:           "pkg:apk/alpine/openssl@1.1.1",
		CVE:            "GHSA-x",
		Aliases:        []string{"CVE-2024-0001"},
		CVSSScore:      new(9.8),
		CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		Severity:       "CRITICAL",
		RatingSource:   "nvd",
		Summary:        "a flaw",
		Recommendation: "upgrade",
		URLs:           []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
	}
	unscored := scan.VulnerabilityFinding{PackageName: "busybox", PackageVersion: "1.36", CVE: "CVE-2024-58251", Severity: "MEDIUM"}
	zero := scored("zlib", "1.3", "CVE-2023-0002", 0)
	zero.CVSSVector = "not a vector"

	obs, skipped, err := triage.Observations(&scan.Report{Results: []scan.PlatformResult{{
		Platform: amd64, Vulnerabilities: []scan.VulnerabilityFinding{full, unscored, zero},
	}}})
	require.NoError(t, err)
	assert.Zero(t, skipped)
	require.Len(t, obs, 3)
	byKey := map[string]triage.Observation{}
	for _, o := range obs {
		byKey[o.Key] = o
	}

	// The data in the shape odg-core stores. The severity of a scored finding is not
	// part of it: it follows from the score and the policy.
	data, err := json.Marshal(byKey[full.Key()].Data, runtime.JSONOptions)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"package_name": "openssl", "package_version": "1.1.1", "purl": "pkg:apk/alpine/openssl@1.1.1",
		"cve": "GHSA-x", "aliases": ["CVE-2024-0001"], "cvss_score": 9.8,
		"cvss": {"access_vector": "N", "attack_complexity": "L", "privileges_required": "N", "user_interaction": "N",
		         "scope": "U", "confidentiality": "H", "integrity": "H", "availability": "H"},
		"rating_source": "nvd", "summary": "a flaw", "recommendation": "upgrade",
		"urls": ["https://nvd.nist.gov/vuln/detail/CVE-2024-0001"]
	}`, string(data))

	// A finding without score carries the severity literal of its scanner.
	data, err = json.Marshal(byKey[unscored.Key()].Data, runtime.JSONOptions)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"package_name": "busybox", "package_version": "1.36", "purl": null, "cve": "CVE-2024-58251", "aliases": [],
		"cvss_score": null, "severity": "MEDIUM", "cvss": null,
		"rating_source": null, "summary": null, "recommendation": null, "urls": []
	}`, string(data))

	// A score of 0 is a score, and a vector that cannot be read is no vector.
	zeroData := byKey[zero.Key()].Data
	assert.InDelta(t, 0.0, zeroData["cvss_score"], 0)
	assert.NotContains(t, zeroData, "severity")
	assert.Nil(t, zeroData["cvss"])

	// What was observed is what the other functions of the package read.
	for _, o := range obs {
		key, err := triage.ObservationKey(o.Type, o.Data)
		require.NoError(t, err)
		assert.Equal(t, o.Key, key)
	}
	cvss, ok := triage.CVSSv3FromData(byKey[full.Key()].Data)
	require.True(t, ok)
	assert.Equal(t, full.CVSSVector, cvss.String())
	subject, err := triage.FindingSubject(scan.FindingTypeVulnerability, byKey[full.Key()].Data)
	require.NoError(t, err)
	assert.Equal(t, triage.Subject{Keys: []string{"pkg:apk/alpine/openssl", "openssl"}, IDs: []string{"GHSA-x", "CVE-2024-0001"}}, subject)

	// And it reads the same after being stored as JSON.
	var stored map[string]any
	require.NoError(t, json.Unmarshal(data, &stored))
	assert.Equal(t, byKey[unscored.Key()].Data, stored)
}

func TestObservationsOfOtherTypes(t *testing.T) {
	licence := func(pkg, name string) scan.Finding {
		return scan.Finding{Type: triage.FindingTypeLicense, Data: []byte(`{"package_name": "` + pkg + `", "package_version": "1", "license": {"name": "` + name + `"}}`)}
	}
	custom := scan.Finding{
		Type:       "finding/custom",
		Data:       []byte(`{"key": "rule-7", "severity": "HIGH", "detail": {"line": 3}}`),
		Assessment: &scan.SourceAssessment{Status: "OPEN"},
	}
	report := &scan.Report{Results: []scan.PlatformResult{
		{Platform: amd64, Other: []scan.Finding{
			licence("readline", "GPL-3.0"),
			licence("zlib", "MIT"),
			custom,
			{Type: "finding/custom", Data: []byte(`{"key": "rule-8"}`)},
			{Type: triage.FindingTypeSAST, Data: []byte(`{"sast_status": "no-linter", "sub_type": "local-linting"}`)},
		}},
		{Platform: arm64, Other: []scan.Finding{licence("readline", "GPL-3.0"), custom}},
	}}

	obs, skipped, err := triage.Observations(report)
	require.NoError(t, err)
	assert.Equal(t, 2, skipped, "findings of other types without a severity cannot be categorised")

	keys := make([]string, 0, len(obs))
	for _, o := range obs {
		keys = append(keys, string(o.Type)+" "+o.Key)
	}
	assert.Equal(t, []string{
		"finding/custom rule-7",
		"finding/license readline|1|GPL-3.0",
		"finding/license zlib|1|MIT",
	}, keys, "licences are categorised by name and kept without a severity")

	assert.Equal(t, []string{amd64, arm64}, obs[0].Platforms)
	assert.Equal(t, map[string]any{"key": "rule-7", "severity": "HIGH", "detail": map[string]any{"line": float64(3)}}, obs[0].Data)
	assert.Equal(t, "OPEN", obs[0].Assessment.Status)
	assert.Equal(t, []string{amd64}, obs[2].Platforms)
}

func TestObservationsSkipWhatCannotBeCategorised(t *testing.T) {
	unrated := scan.VulnerabilityFinding{PackageName: "a", PackageVersion: "1", CVE: "CVE-1"}
	report := &scan.Report{Results: []scan.PlatformResult{
		{Platform: amd64, Vulnerabilities: []scan.VulnerabilityFinding{unrated}},
		{Platform: arm64, Vulnerabilities: []scan.VulnerabilityFinding{unrated}},
	}}
	obs, skipped, err := triage.Observations(report)
	require.NoError(t, err)
	assert.Empty(t, obs)
	assert.Equal(t, 2, skipped, "once per platform")
}

func TestObservationsErrors(t *testing.T) {
	tests := []struct {
		name    string
		result  scan.PlatformResult
		wantErr string
	}{
		{
			name:    "a vulnerability without id",
			result:  scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{{PackageName: "a", CVSSScore: new(1.0)}}},
			wantErr: "vulnerability 0 has no key",
		},
		{
			name:    "a vulnerability without package",
			result:  scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{{CVE: "CVE-1", Severity: "HIGH"}}},
			wantErr: "vulnerability 0 has no key",
		},
		{
			name:    "a finding of another type without key",
			result:  scan.PlatformResult{Other: []scan.Finding{{Type: "finding/custom", Data: []byte(`{"severity": "HIGH"}`)}}},
			wantErr: "finding 0: finding of type finding/custom has no key",
		},
		{
			name:    "a finding without type",
			result:  scan.PlatformResult{Other: []scan.Finding{{Data: []byte(`{"key": "k", "severity": "HIGH"}`)}}},
			wantErr: "finding 0 has no type",
		},
		{
			name:    "data that is not an object",
			result:  scan.PlatformResult{Other: []scan.Finding{{Type: "finding/custom", Data: []byte(`["HIGH"]`)}}},
			wantErr: "is not a JSON object",
		},
		{
			name:    "data that is null",
			result:  scan.PlatformResult{Other: []scan.Finding{{Type: "finding/custom", Data: []byte(`null`)}}},
			wantErr: "is not a JSON object",
		},
		{
			name:    "a key that cannot be built",
			result:  scan.PlatformResult{Other: []scan.Finding{{Type: triage.FindingTypeSAST, Data: []byte(`{"severity": "x", "sast_status": [1]}`)}}},
			wantErr: "a key cannot be made of",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := triage.Observations(&scan.Report{Results: []scan.PlatformResult{tt.result}})
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	obs, skipped, err := triage.Observations(nil)
	require.NoError(t, err)
	assert.Empty(t, obs)
	assert.Zero(t, skipped)
}

func TestReportHash(t *testing.T) {
	observe := func(t *testing.T, r *scan.Report) []triage.Observation {
		t.Helper()
		obs, _, err := triage.Observations(r)
		require.NoError(t, err)
		return obs
	}
	// base returns a fresh copy of the report every hash is compared with.
	base := func() *scan.Report {
		r := multiPlatformReport()
		r.Results[0].Vulnerabilities[1].Assessment = &scan.SourceAssessment{
			Status: "NOT_AFFECTED", Comment: "c", UpdatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Raw: []byte(`{"a":1}`),
		}
		r.Results[1].Vulnerabilities[0].Assessment = r.Results[0].Vulnerabilities[1].Assessment
		r.Results[0].Other = []scan.Finding{{Type: triage.FindingTypeLicense, Data: []byte(`{"package_name":"readline","license":{"name":"GPL-3.0"}}`)}}
		return r
	}
	want := triage.ReportHash(observe(t, base()))

	t.Run("the same report again", func(t *testing.T) {
		assert.Equal(t, want, triage.ReportHash(observe(t, base())))
	})
	t.Run("results and findings in another order", func(t *testing.T) {
		r := base()
		slices.Reverse(r.Results)
		slices.Reverse(r.Results[1].Vulnerabilities)
		assert.Equal(t, want, triage.ReportHash(observe(t, r)))
	})
	t.Run("observations in another order", func(t *testing.T) {
		obs := observe(t, base())
		slices.Reverse(obs)
		assert.Equal(t, want, triage.ReportHash(obs))
	})
	t.Run("data that went through JSON", func(t *testing.T) {
		obs := observe(t, base())
		for i := range obs {
			data, err := json.Marshal(obs[i].Data, runtime.JSONOptions)
			require.NoError(t, err)
			obs[i].Data = nil
			require.NoError(t, json.Unmarshal(data, &obs[i].Data))
		}
		assert.Equal(t, want, triage.ReportHash(obs))
	})
	t.Run("what the source keeps beside the status does not count", func(t *testing.T) {
		r := base()
		changed := *r.Results[0].Vulnerabilities[1].Assessment
		changed.Raw = []byte(`{"a":2}`)
		r.Results[0].Vulnerabilities[1].Assessment = &changed
		r.Results[1].Vulnerabilities[0].Assessment = &changed
		r.Results[0].Digest = "sha256:ff"
		assert.Equal(t, want, triage.ReportHash(observe(t, r)))
	})

	// assessment replaces the assessment of the finding both platforms report.
	assessment := func(r *scan.Report, change func(a *scan.SourceAssessment)) {
		changed := *r.Results[0].Vulnerabilities[1].Assessment
		change(&changed)
		r.Results[0].Vulnerabilities[1].Assessment = &changed
		r.Results[1].Vulnerabilities[0].Assessment = &changed
	}
	changes := []struct {
		name   string
		change func(r *scan.Report)
	}{
		{name: "a platform no longer reports a finding", change: func(r *scan.Report) { r.Results[1].Vulnerabilities = nil }},
		{name: "a platform has another name", change: func(r *scan.Report) { r.Results[1].Platform = "linux/arm/v7" }},
		{name: "a finding is gone", change: func(r *scan.Report) { r.Results[0].Vulnerabilities = r.Results[0].Vulnerabilities[1:] }},
		{name: "a finding is new", change: func(r *scan.Report) {
			r.Results[0].Vulnerabilities = append(r.Results[0].Vulnerabilities, scored("zlib", "1.3", "CVE-2023-0002", 5))
		}},
		{name: "a score changed", change: func(r *scan.Report) {
			r.Results[0].Vulnerabilities[1].CVSSScore = new(9.9)
			r.Results[1].Vulnerabilities[0].CVSSScore = new(9.9)
		}},
		{name: "a summary changed on the platform the data is taken from", change: func(r *scan.Report) { r.Results[1].Vulnerabilities[0].Summary = "new" }},
		{name: "an URL was added", change: func(r *scan.Report) { r.Results[0].Vulnerabilities[0].URLs = []string{"https://example.org"} }},
		{name: "the data of another finding type changed", change: func(r *scan.Report) {
			r.Results[0].Other[0].Data = []byte(`{"package_name":"readline","license":{"name":"GPL-3.0"},"note":"x"}`)
		}},
		{name: "the status of an assessment changed", change: func(r *scan.Report) {
			assessment(r, func(a *scan.SourceAssessment) { a.Status = "IGNORED" })
		}},
		{name: "the comment of an assessment changed", change: func(r *scan.Report) {
			assessment(r, func(a *scan.SourceAssessment) { a.Comment = "d" })
		}},
		{name: "an assessment became automated", change: func(r *scan.Report) {
			assessment(r, func(a *scan.SourceAssessment) { a.Automated = true })
		}},
		{name: "the time of an assessment changed", change: func(r *scan.Report) {
			assessment(r, func(a *scan.SourceAssessment) { a.UpdatedAt = a.UpdatedAt.Add(time.Nanosecond) })
		}},
		{name: "the time of an assessment is gone", change: func(r *scan.Report) {
			assessment(r, func(a *scan.SourceAssessment) { a.UpdatedAt = time.Time{} })
		}},
		{name: "an assessment is gone", change: func(r *scan.Report) {
			r.Results[0].Vulnerabilities[1].Assessment = nil
			r.Results[1].Vulnerabilities[0].Assessment = nil
		}},
	}
	seen := map[[32]byte]string{want: "the unchanged report"}
	for _, tt := range changes {
		t.Run(tt.name, func(t *testing.T) {
			r := base()
			tt.change(r)
			got := triage.ReportHash(observe(t, r))
			if other, ok := seen[got]; ok {
				t.Fatalf("same hash as %s", other)
			}
			seen[got] = tt.name
		})
	}

	t.Run("nothing observed", func(t *testing.T) {
		assert.Equal(t, triage.ReportHash(nil), triage.ReportHash([]triage.Observation{}))
		assert.NotEqual(t, want, triage.ReportHash(nil))
	})
	t.Run("where one string ends and the next begins counts", func(t *testing.T) {
		a := []triage.Observation{{Finding: triage.Finding{Type: "t"}, Key: "ab", Platforms: []string{"c"}}}
		b := []triage.Observation{{Finding: triage.Finding{Type: "t"}, Key: "a", Platforms: []string{"bc"}}}
		assert.NotEqual(t, triage.ReportHash(a), triage.ReportHash(b))
	})
	t.Run("data built in code hashes like the same data decoded from JSON", func(t *testing.T) {
		with := func(data map[string]any) [32]byte {
			return triage.ReportHash([]triage.Observation{{Finding: triage.Finding{Type: "t", Data: data}, Key: "k"}})
		}
		decoded := with(map[string]any{"list": []any{"a", "b"}, "count": float64(3), "big": float64(1 << 40), "flag": true, "off": false, "none": nil})
		built := with(map[string]any{"list": []string{"a", "b"}, "count": 3, "big": int64(1 << 40), "flag": true, "off": false, "none": nil})
		assert.Equal(t, decoded, built)

		assert.NotEqual(t, decoded, with(map[string]any{"list": []any{"ab"}, "count": float64(3), "big": float64(1 << 40), "flag": true, "off": false, "none": nil}))
		assert.NotEqual(t, with(map[string]any{"a": "1"}), with(map[string]any{"a": float64(1)}), "a string is not the number it spells")
		assert.NotEqual(t, with(map[string]any{"a": nil}), with(map[string]any{}), "a member that is null is not a member that is missing")
		assert.NotEqual(t, with(map[string]any{"a": map[string]any{"b": "c"}}), with(map[string]any{"a": "b", "c": nil}), "nesting counts")

		// Values no JSON document decodes to are told apart by what they are written as.
		type odd struct{ N int }
		first, second := odd{1}, odd{1}
		assert.Equal(t, with(map[string]any{"x": first}), with(map[string]any{"x": second}))
		assert.NotEqual(t, with(map[string]any{"x": odd{1}}), with(map[string]any{"x": odd{2}}))
		assert.NotEqual(t, with(map[string]any{"x": make(chan int)}), with(map[string]any{"x": odd{1}}))
	})
}
