package triage_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

var (
	discovered = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	created    = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
)

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// usage is the resource the assessment tests look at.
func usage() scan.Resource {
	return scan.Resource{
		ComponentName:    "example.org/app",
		ComponentVersion: "1.1.0",
		Name:             "img",
		Version:          "1.1.0",
		Type:             "ociImage",
		ExtraIdentity:    map[string]string{"architecture": "amd64", "version": "1.1.0"},
	}
}

// critical is a vulnerability the built-in policy categorises as CRITICAL.
func critical() triage.Finding {
	return triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
		"package_name": "openssl", "package_version": "1.1.1", "purl": "pkg:apk/alpine/openssl@1.1.1",
		"cve": "CVE-2024-0001", "aliases": []any{}, "cvss_score": 9.8,
	}}
}

func defaultPolicy(t *testing.T) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	return policy
}

// rescoring returns a rescoring of the critical finding at the given scope of usage().
func rescoring(t *testing.T, id string, scope triage.Scope, severity string, createdAt time.Time) triage.Rescoring {
	t.Helper()
	subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"})
	require.NoError(t, err)
	return triage.Rescoring{
		ID:          id,
		FindingType: scan.FindingTypeVulnerability,
		Subject:     subject,
		Scope:       triage.ScopeFor(usage(), scope),
		Severity:    severity,
		CreatedAt:   createdAt,
	}
}

func TestAssessWithoutRescoring(t *testing.T) {
	policy := defaultPolicy(t)

	assessment, ok, err := policy.Assess(usage(), critical(), nil, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, triage.Assessment{
		Severity:          "CRITICAL",
		SeverityValue:     8,
		EffectiveSeverity: "CRITICAL",
		EffectiveValue:    8,
		DueDate:           discovered.Add(days(30)),
	}, assessment)
}

func TestAssessReportsNothing(t *testing.T) {
	policy := defaultPolicy(t)
	tests := []struct {
		name    string
		finding triage.Finding
	}{
		{name: "a type the policy has no configuration for", finding: triage.Finding{Type: triage.FindingTypeLicense, Data: map[string]any{"license": map[string]any{"name": "MIT"}}}},
		{name: "a finding that fits no categorisation", finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{"package_name": "a", "cve": "b", "severity": "UNKNOWN"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assessment, ok, err := policy.Assess(usage(), tt.finding, nil, nil, discovered)
			require.NoError(t, err)
			assert.False(t, ok)
			assert.Zero(t, assessment)
		})
	}

	t.Run("a resource the filter of the configuration leaves out", func(t *testing.T) {
		cfgs := triage.DefaultConfig()
		cfgs[0].Filter = []triage.ResourceFilter{{Semantics: triage.FilterExclude, ArtefactName: triage.StringList{"img"}}}
		filtered, err := triage.NewPolicy(cfgs, nil)
		require.NoError(t, err)

		_, ok, err := filtered.Assess(usage(), critical(), nil, nil, discovered)
		require.NoError(t, err)
		assert.False(t, ok)

		other := usage()
		other.Name = "other"
		_, ok, err = filtered.Assess(other, critical(), nil, nil, discovered)
		require.NoError(t, err)
		assert.True(t, ok)
	})
}

func TestAssessUnscoredVulnerabilityBySeverityLiteral(t *testing.T) {
	policy := defaultPolicy(t)
	finding := triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
		"package_name": "busybox", "package_version": "1.36", "cve": "CVE-2024-58251", "cvss_score": nil, "severity": "MEDIUM",
	}}
	assessment, ok, err := policy.Assess(usage(), finding, nil, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "MEDIUM", assessment.Severity)
	assert.Equal(t, 2, assessment.EffectiveValue)
	assert.Equal(t, discovered.Add(days(90)), assessment.DueDate)
}

// TestRescoringPrecedence: the most specific scope wins, then the newest.
func TestRescoringPrecedence(t *testing.T) {
	policy := defaultPolicy(t)
	older, newer := created, created.Add(time.Hour)

	tests := []struct {
		name       string
		candidates []triage.Rescoring
		want       string
	}{
		{
			name: "single beats everything, however old",
			candidates: []triage.Rescoring{
				rescoring(t, "global", triage.ScopeGlobal, "NONE", newer),
				rescoring(t, "component", triage.ScopeComponent, "LOW", newer),
				rescoring(t, "artefact", triage.ScopeArtefact, "MEDIUM", newer),
				rescoring(t, "single", triage.ScopeSingle, "HIGH", older),
			},
			want: "single",
		},
		{
			name: "artefact beats component and global",
			candidates: []triage.Rescoring{
				rescoring(t, "artefact", triage.ScopeArtefact, "MEDIUM", older),
				rescoring(t, "global", triage.ScopeGlobal, "NONE", newer),
				rescoring(t, "component", triage.ScopeComponent, "LOW", newer),
			},
			want: "artefact",
		},
		{
			name: "a component rescoring beats a later global one",
			candidates: []triage.Rescoring{
				rescoring(t, "component", triage.ScopeComponent, "MEDIUM", older),
				rescoring(t, "global", triage.ScopeGlobal, "NONE", newer),
			},
			want: "component",
		},
		{
			name: "of two with the same scope the newer wins",
			candidates: []triage.Rescoring{
				rescoring(t, "new", triage.ScopeArtefact, "LOW", newer),
				rescoring(t, "old", triage.ScopeArtefact, "MEDIUM", older),
			},
			want: "new",
		},
		{
			name: "the order of the candidates does not matter",
			candidates: []triage.Rescoring{
				rescoring(t, "old", triage.ScopeArtefact, "MEDIUM", older),
				rescoring(t, "new", triage.ScopeArtefact, "LOW", newer),
			},
			want: "new",
		},
		{
			name: "created at the same instant: the greater id, so that the outcome is stable",
			candidates: []triage.Rescoring{
				rescoring(t, "b", triage.ScopeGlobal, "LOW", older),
				rescoring(t, "a", triage.ScopeGlobal, "MEDIUM", older),
			},
			want: "b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selected, err := triage.SelectRescoring(usage(), critical(), tt.candidates)
			require.NoError(t, err)
			require.NotNil(t, selected)
			assert.Equal(t, tt.want, selected.ID)

			assessment, ok, err := policy.Assess(usage(), critical(), tt.candidates, nil, discovered)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Same(t, selected, assessment.Rescoring)
			assert.Equal(t, selected.Severity, assessment.EffectiveSeverity)
			assert.Equal(t, "CRITICAL", assessment.Severity, "the severity of the source is kept beside the effective one")
		})
	}
}

func TestSelectRescoringLeavesOut(t *testing.T) {
	other := usage()
	other.ComponentName = "example.org/other"

	otherType := rescoring(t, "type", triage.ScopeGlobal, "NONE", created)
	otherType.FindingType = triage.FindingTypeLicense
	otherSubject := rescoring(t, "subject", triage.ScopeGlobal, "NONE", created)
	otherSubject.Subject = triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-9999"}}
	otherScope := rescoring(t, "scope", triage.ScopeComponent, "NONE", created)
	otherScope.Scope = triage.ScopeFor(other, triage.ScopeComponent)

	selected, err := triage.SelectRescoring(usage(), critical(), []triage.Rescoring{otherType, otherSubject, otherScope})
	require.NoError(t, err)
	assert.Nil(t, selected)

	selected, err = triage.SelectRescoring(usage(), critical(), nil)
	require.NoError(t, err)
	assert.Nil(t, selected)

	broken := triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{"cvss_score": 9.8}}
	_, err = triage.SelectRescoring(usage(), broken, []triage.Rescoring{rescoring(t, "x", triage.ScopeGlobal, "NONE", created)})
	require.ErrorContains(t, err, "without package_name")
}

func TestDueDateRules(t *testing.T) {
	policy := defaultPolicy(t)
	fixed := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		change func(r *triage.Rescoring)
		want   time.Time
	}{
		{
			name:   "a rescoring without dates: the processing time of the effective categorisation",
			change: func(r *triage.Rescoring) { r.Severity = "MEDIUM" },
			want:   discovered.Add(days(90)),
		},
		{
			name: "the processing time of the rescoring replaces the one of the categorisation",
			change: func(r *triage.Rescoring) {
				r.Severity = "MEDIUM"
				r.AllowedProcessingTime = new(days(7))
			},
			want: discovered.Add(days(7)),
		},
		{
			name: "a processing time of zero is due at once",
			change: func(r *triage.Rescoring) {
				r.Severity = "HIGH"
				r.AllowedProcessingTime = new(time.Duration(0))
			},
			want: discovered,
		},
		{
			name: "the due date of the rescoring beats everything",
			change: func(r *triage.Rescoring) {
				r.Severity = "MEDIUM"
				r.AllowedProcessingTime = new(days(7))
				r.DueDate = new(fixed)
			},
			want: fixed,
		},
		{
			name:   "a categorisation whose processing time is given by its author, without one",
			change: func(r *triage.Rescoring) { r.Severity = "postpone" },
			want:   time.Time{},
		},
		{
			name: "the same with a due date",
			change: func(r *triage.Rescoring) {
				r.Severity = "postpone"
				r.DueDate = new(fixed)
			},
			want: fixed,
		},
		{
			name: "nothing is due for an effective value of zero, whatever the rescoring says",
			change: func(r *triage.Rescoring) {
				r.Severity = "NONE"
				r.DueDate = new(fixed)
				r.AllowedProcessingTime = new(days(7))
			},
			want: time.Time{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := rescoring(t, "r", triage.ScopeArtefact, "", created)
			tt.change(&candidate)

			assessment, ok, err := policy.Assess(usage(), critical(), []triage.Rescoring{candidate}, nil, discovered)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tt.want, assessment.DueDate)
			assert.Equal(t, tt.want.IsZero(), assessment.DueDate.IsZero())
		})
	}
}

func TestAssessWithARescoringToAnUnknownCategorisation(t *testing.T) {
	policy := defaultPolicy(t)
	candidate := rescoring(t, "r", triage.ScopeGlobal, "BLOCKER", created)

	_, ok, err := policy.Assess(usage(), critical(), []triage.Rescoring{candidate}, nil, discovered)
	require.ErrorIs(t, err, triage.ErrUnknownCategorisation)
	require.ErrorContains(t, err, `"BLOCKER"`)
	assert.False(t, ok)
}

func TestPolicyCategorise(t *testing.T) {
	policy := defaultPolicy(t)
	categorisation, ok := policy.Categorise(critical())
	require.True(t, ok)
	assert.Equal(t, "CRITICAL", categorisation.ID)

	_, ok = policy.Categorise(triage.Finding{Type: "finding/custom", Data: map[string]any{"severity": "HIGH"}})
	assert.False(t, ok)
}

// TestAssessLicences is the licence case of the plan: a policy with a GPL selector on
// BLOCKER reports the GPL licence and records, but does not report, MIT.
func TestAssessLicences(t *testing.T) {
	cfgs, err := triage.Load(strings.NewReader(`
- type: finding/license
  categorisations:
    - {id: OK, display_name: OK, value: 0, rescoring: manual}
    - id: BLOCKER
      display_name: Blocker
      value: 16
      allowed_processing_time: 0
      rescoring: manual
      selector: {license_names: ["GPL-.*"]}
`))
	require.NoError(t, err)
	policy, err := triage.NewPolicy(cfgs, nil)
	require.NoError(t, err)

	licence := func(name string) triage.Finding {
		return triage.Finding{Type: triage.FindingTypeLicense, Data: map[string]any{
			"package_name": "readline", "package_version": "8.2", "license": map[string]any{"name": name},
		}}
	}
	gpl, ok, err := policy.Assess(usage(), licence("gpl-2.0-only"), nil, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "BLOCKER", gpl.EffectiveSeverity)
	assert.Equal(t, 16, gpl.EffectiveValue)
	assert.Equal(t, discovered, gpl.DueDate)

	_, ok, err = policy.Assess(usage(), licence("MIT"), nil, nil, discovered)
	require.NoError(t, err)
	assert.False(t, ok)

	// A rescoring of the licence finding applies like any other.
	subject, err := triage.RescoringSubject(triage.FindingTypeLicense, licence("gpl-2.0-only").Data)
	require.NoError(t, err)
	accepted := triage.Rescoring{
		FindingType: triage.FindingTypeLicense, Subject: subject, Scope: triage.ScopeFor(usage(), triage.ScopeComponent),
		Severity: "OK", CreatedAt: created,
	}
	rescored, ok, err := policy.Assess(usage(), licence("gpl-2.0-only"), []triage.Rescoring{accepted}, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "OK", rescored.EffectiveSeverity)
	assert.True(t, rescored.DueDate.IsZero())
}

// TestAssessBySourceKind uses the filter odg-core's findings configuration has for CodeQL
// findings: they are about sources. A finding reported for a source is assessed, the
// same finding on a resource of the same name is not.
func TestAssessBySourceKind(t *testing.T) {
	cfgs, err := triage.Load(strings.NewReader(`
- type: finding/codeql
  filter:
    - semantics: include
      artefact_kind: source
  issues:
    enable_issues: False
  categorisations:
    - id: accepted
      display_name: Accepted
      value: 0
      rescoring: manual
      allowed_processing_time: ~
    - id: not-enabled
      display_name: Not Enabled
      value: 16
      allowed_processing_time: 0
      rescoring: [manual, automatic]
      selector:
        codeql_status:
          - .*
- type: finding/inventory
  filter:
    - semantics: include
      artefact_kind: runtime
  categorisations:
    - {id: accepted, display_name: Accepted, value: 0, rescoring: manual}
    - {id: orphan, display_name: Orphan, value: 4, allowed_processing_time: 30}
`))
	require.NoError(t, err)
	policy, err := triage.NewPolicy(cfgs, nil)
	require.NoError(t, err)

	repository := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.1.0", Name: "repo", Version: "1.1.0", Type: "git", Kind: scan.KindSource}
	codeql := triage.Finding{Type: triage.FindingTypeCodeQL, Data: map[string]any{
		"codeql_status": "not-enabled", "repo_url": "github.com/org/repo", "language": "go", "severity": "not-enabled",
	}}

	assessment, ok, err := policy.Assess(repository, codeql, nil, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok, "a source is assessed")
	assert.Equal(t, "not-enabled", assessment.EffectiveSeverity)
	assert.Equal(t, 16, assessment.EffectiveValue)

	for _, other := range []string{"", scan.KindResource, scan.KindRuntime} {
		artefact := repository
		artefact.Kind = other
		_, ok, err = policy.Assess(artefact, codeql, nil, nil, discovered)
		require.NoError(t, err)
		assert.False(t, ok, "kind %q", other)
	}

	// A rescoring made for the source applies to it and not to a resource of its name.
	subject, err := triage.RescoringSubject(triage.FindingTypeCodeQL, codeql.Data)
	require.NoError(t, err)
	accepted := []triage.Rescoring{{
		ID: "r", FindingType: triage.FindingTypeCodeQL, Subject: subject,
		Scope: triage.ScopeFor(repository, triage.ScopeArtefact), Severity: "accepted", CreatedAt: created,
	}}
	assessment, ok, err = policy.Assess(repository, codeql, accepted, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "accepted", assessment.EffectiveSeverity)

	asResource := repository
	asResource.Kind = scan.KindResource
	selected, err := triage.SelectRescoring(asResource, codeql, accepted)
	require.NoError(t, err)
	assert.Nil(t, selected)

	// The same for what runs: an inventory finding is about a runtime artefact.
	machine := scan.Resource{ComponentName: "landscape", Name: "i-0abc", Type: "vm", Kind: scan.KindRuntime}
	orphan := triage.Finding{Type: triage.FindingTypeInventory, Data: map[string]any{
		"provider_name": "aws", "resource_kind": "vm", "resource_name": "i-0abc", "severity": "orphan",
	}}
	_, ok, err = policy.Assess(machine, orphan, nil, nil, discovered)
	require.NoError(t, err)
	assert.True(t, ok)
	machine.Kind = scan.KindSource
	_, ok, err = policy.Assess(machine, orphan, nil, nil, discovered)
	require.NoError(t, err)
	assert.False(t, ok)
}
