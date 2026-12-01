package triage_test

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func ids(rescorings []*triage.Rescoring) []string {
	out := make([]string, len(rescorings))
	for i, r := range rescorings {
		out[i] = r.ID
	}
	return out
}

// TestApplicableRescoringsInPrecedenceOrder: every rescoring that applies, the one that
// decides first: by scope, then by creation time, then by id.
func TestApplicableRescoringsInPrecedenceOrder(t *testing.T) {
	other := usage()
	other.ComponentName = "example.org/other"
	elsewhere := rescoring(t, "elsewhere", triage.ScopeComponent, "NONE", created.Add(time.Hour))
	elsewhere.Scope = triage.ScopeFor(other, triage.ScopeComponent)
	otherIssue := rescoring(t, "other-issue", triage.ScopeSingle, "NONE", created)
	otherIssue.Subject = triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-9999"}}
	licence := rescoring(t, "licence", triage.ScopeSingle, "NONE", created)
	licence.FindingType = triage.FindingTypeLicense

	candidates := []triage.Rescoring{
		rescoring(t, "global-new", triage.ScopeGlobal, "NONE", created.Add(48*time.Hour)),
		elsewhere,
		rescoring(t, "component", triage.ScopeComponent, "LOW", created),
		rescoring(t, "artefact-old", triage.ScopeArtefact, "MEDIUM", created),
		otherIssue,
		rescoring(t, "artefact-new", triage.ScopeArtefact, "HIGH", created.Add(time.Hour)),
		rescoring(t, "single-a", triage.ScopeSingle, "LOW", created),
		licence,
		rescoring(t, "single-b", triage.ScopeSingle, "NONE", created),
		rescoring(t, "global-old", triage.ScopeGlobal, "LOW", created),
	}
	want := []string{"single-b", "single-a", "artefact-new", "artefact-old", "component", "global-new", "global-old"}

	applicable, err := triage.ApplicableRescorings(usage(), critical(), candidates)
	require.NoError(t, err)
	require.Equal(t, want, ids(applicable))
	for _, r := range applicable {
		found := false
		for i := range candidates {
			found = found || r == &candidates[i]
		}
		assert.True(t, found, "%s points into the candidates", r.ID)
	}

	// The order does not depend on the order of the candidates, and its first element is
	// what SelectRescoring returns and Assess applies. Every rotation of the candidates
	// is tried, forwards and backwards.
	policy := defaultPolicy(t)
	for i := range 2 * len(candidates) {
		candidates = append(candidates[1:], candidates[0])
		if i == len(candidates) {
			slices.Reverse(candidates)
		}
		applicable, err := triage.ApplicableRescorings(usage(), critical(), candidates)
		require.NoError(t, err)
		require.Equal(t, want, ids(applicable))

		selected, err := triage.SelectRescoring(usage(), critical(), candidates)
		require.NoError(t, err)
		require.Same(t, applicable[0], selected)

		assessment, ok, err := policy.Assess(usage(), critical(), candidates, nil, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		require.Same(t, applicable[0], assessment.Rescoring)
	}
}

func TestApplicableRescoringsWithoutAny(t *testing.T) {
	applicable, err := triage.ApplicableRescorings(usage(), critical(), nil)
	require.NoError(t, err)
	require.Empty(t, applicable)

	licence := rescoring(t, "licence", triage.ScopeGlobal, "NONE", created)
	licence.FindingType = triage.FindingTypeLicense
	applicable, err = triage.ApplicableRescorings(usage(), critical(), []triage.Rescoring{licence})
	require.NoError(t, err)
	require.Empty(t, applicable)

	broken := triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{"cvss_score": 9.8}}
	_, err = triage.ApplicableRescorings(usage(), broken, []triage.Rescoring{rescoring(t, "x", triage.ScopeGlobal, "NONE", created)})
	require.ErrorContains(t, err, "without package_name")
}

// TestApplicableRescoringsKeepTheOrderOfEquals: candidates that are equal in scope,
// creation time and id keep the order they were given in, and the first of them is the
// one SelectRescoring takes.
func TestApplicableRescoringsKeepTheOrderOfEquals(t *testing.T) {
	first := rescoring(t, "same", triage.ScopeGlobal, "LOW", created)
	second := rescoring(t, "same", triage.ScopeGlobal, "NONE", created)
	candidates := []triage.Rescoring{first, second}

	applicable, err := triage.ApplicableRescorings(usage(), critical(), candidates)
	require.NoError(t, err)
	require.Len(t, applicable, 2)
	require.Same(t, &candidates[0], applicable[0])
	require.Same(t, &candidates[1], applicable[1])

	selected, err := triage.SelectRescoring(usage(), critical(), candidates)
	require.NoError(t, err)
	require.Same(t, &candidates[0], selected)
}

func TestObserve(t *testing.T) {
	tests := []struct {
		name    string
		finding triage.Finding
		wantKey string
		wantOK  bool
		wantErr string
	}{
		{
			name:    "a stored vulnerability with a score",
			finding: critical(),
			wantKey: "openssl|1.1.1|CVE-2024-0001",
			wantOK:  true,
		},
		{
			name: "a legacy vulnerability with a severity and no score",
			finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
				"package_name": "busybox", "package_version": "1.36", "cve": "CVE-2024-58251", "severity": "MEDIUM",
			}},
			wantKey: "busybox|1.36|CVE-2024-58251",
			wantOK:  true,
		},
		{
			name: "a vulnerability with neither score nor severity can never be categorised",
			finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
				"package_name": "busybox", "package_version": "1.36", "cve": "CVE-2024-58251", "cvss_score": nil,
			}},
		},
		{
			name: "a licence is categorised by its name",
			finding: triage.Finding{Type: triage.FindingTypeLicense, Data: map[string]any{
				"package_name": "zlib", "package_version": "1.3", "license": map[string]any{"name": "Zlib"},
			}},
			wantKey: "zlib|1.3|Zlib",
			wantOK:  true,
		},
		{
			name:    "a licence without name and severity",
			finding: triage.Finding{Type: triage.FindingTypeLicense, Data: map[string]any{"package_name": "zlib"}},
		},
		{
			name:    "a finding of another type with a severity",
			finding: triage.Finding{Type: "finding/custom", Data: map[string]any{"key": "rule-7", "severity": "HIGH"}},
			wantKey: "rule-7",
			wantOK:  true,
		},
		{
			name:    "a finding of another type without a severity",
			finding: triage.Finding{Type: "finding/custom", Data: map[string]any{"key": "rule-7"}},
		},
		{
			name:    "a finding of another type without a key",
			finding: triage.Finding{Type: "finding/custom", Data: map[string]any{"severity": "HIGH"}},
			wantErr: "finding of type finding/custom has no key",
		},
		{
			name:    "a vulnerability without package",
			finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{"cve": "CVE-1", "severity": "HIGH"}},
			wantErr: "finding of type finding/vulnerability",
		},
		{
			name:    "no type",
			finding: triage.Finding{Data: map[string]any{"severity": "HIGH"}},
			wantErr: "finding has no type",
		},
		{
			name:    "no data",
			finding: triage.Finding{Type: "finding/custom"},
			wantErr: "finding of type finding/custom has no data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observation, ok, err := triage.Observe(tt.finding)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantOK, ok)
			if !ok {
				require.Zero(t, observation)
				return
			}
			require.Equal(t, tt.wantKey, observation.Key)
			require.Equal(t, tt.finding, observation.Finding, "the data is used as it is")
			require.Empty(t, observation.Platforms)
			require.Nil(t, observation.Assessment)
		})
	}
}

// TestObserveIsTheRuleOfObservations: what Observations makes of the findings of a
// report is what Observe makes of each of them, and what Observe leaves out is what
// Observations counts as skipped.
func TestObserveIsTheRuleOfObservations(t *testing.T) {
	score := 7.5
	report := &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{{
		Vulnerabilities: []scan.VulnerabilityFinding{
			{PackageName: "openssl", PackageVersion: "1.1.1", CVE: "CVE-2024-0001", CVSSScore: &score, CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:N/A:N"},
			{PackageName: "busybox", PackageVersion: "1.36", CVE: "CVE-2024-58251", Severity: "MEDIUM"},
			{PackageName: "musl", PackageVersion: "1.2", CVE: "CVE-2025-0001"},
		},
		Other: []scan.Finding{
			{Type: triage.FindingTypeLicense, Data: []byte(`{"package_name":"zlib","package_version":"1.3","license":{"name":"Zlib"}}`)},
			{Type: triage.FindingTypeLicense, Data: []byte(`{"package_name":"zlib","package_version":"1.3"}`)},
			{Type: "finding/custom", Data: []byte(`{"key":"rule-7","severity":"HIGH"}`)},
			{Type: "finding/custom", Data: []byte(`{"key":"rule-8"}`)},
		},
	}}}

	observations, skipped, err := triage.Observations(report)
	require.NoError(t, err)
	require.Len(t, observations, 4)
	require.Equal(t, 3, skipped)

	for _, observation := range observations {
		// A finding that was observed is observed again, the same, from its stored data.
		again, ok, err := triage.Observe(observation.Finding)
		require.NoError(t, err)
		require.True(t, ok, "%s %s", observation.Type, observation.Key)
		require.Equal(t, observation.Key, again.Key)
		require.Equal(t, observation.Finding, again.Finding)
	}
}
