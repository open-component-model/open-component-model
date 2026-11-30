package triage_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

const blackduck = "blackduck"

// sourceAssessment is a remediation as the Black Duck scanner reports it.
func sourceAssessment(status string, automated bool) *scan.SourceAssessment {
	return &scan.SourceAssessment{
		Status:    status,
		Comment:   "see ticket 42",
		Automated: automated,
		UpdatedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC),
		Raw:       []byte(`{"remediationStatus":"` + status + `"}`),
	}
}

// policyAccepting returns the built-in policy with a Black Duck entry that accepts the
// given meanings in addition to how the built-in entry reads statuses.
func policyAccepting(t *testing.T, accept ...triage.ExternalAccept) triage.Policy {
	t.Helper()
	entry := triage.DefaultExternalSources()[0]
	entry.Accept = accept
	policy, err := triage.NewPolicy(triage.DefaultConfig(), []triage.ExternalSource{entry})
	require.NoError(t, err)
	return policy
}

// TestExternalAssessments holds the cases of the plan for external assessments.
func TestExternalAssessments(t *testing.T) {
	builtIn := defaultPolicy(t)

	t.Run("a not-affected set by a person is applied", func(t *testing.T) {
		external := builtIn.ExternalFor(blackduck, sourceAssessment("NOT_AFFECTED", false))
		require.NotNil(t, external)
		assert.Equal(t, triage.ExternalNotAffected, external.Meaning)

		assessment, ok, err := builtIn.Assess(usage(), critical(), nil, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, assessment.ExternalApplied)
		assert.Equal(t, "NONE", assessment.EffectiveSeverity)
		assert.Zero(t, assessment.EffectiveValue)
		assert.True(t, assessment.DueDate.IsZero())
		assert.Equal(t, "CRITICAL", assessment.Severity)
		assert.Same(t, external, assessment.External)
	})

	t.Run("an automated suppression changes nothing under the built-in entry", func(t *testing.T) {
		external := builtIn.ExternalFor(blackduck, sourceAssessment("IGNORED", true))
		require.NotNil(t, external)
		assert.Equal(t, triage.ExternalSuppressed, external.Meaning)
		assert.True(t, external.Automated)

		assessment, ok, err := builtIn.Assess(usage(), critical(), nil, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, assessment.ExternalApplied)
		assert.Equal(t, 8, assessment.EffectiveValue)
		assert.Equal(t, discovered.Add(days(30)), assessment.DueDate)
		assert.Same(t, external, assessment.External, "it is still returned, so that it can be shown")
	})

	t.Run("an automated suppression is applied when the policy accepts it", func(t *testing.T) {
		policy := policyAccepting(t, triage.ExternalAccept{Meaning: triage.ExternalSuppressed, Automated: true})
		external := policy.ExternalFor(blackduck, sourceAssessment("IGNORED", true))

		assessment, ok, err := policy.Assess(usage(), critical(), nil, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, assessment.ExternalApplied)
		assert.Zero(t, assessment.EffectiveValue)
	})

	t.Run("an own rescoring wins over an external assessment", func(t *testing.T) {
		external := builtIn.ExternalFor(blackduck, sourceAssessment("NOT_AFFECTED", false))
		candidates := []triage.Rescoring{rescoring(t, "own", triage.ScopeArtefact, "MEDIUM", created)}

		assessment, ok, err := builtIn.Assess(usage(), critical(), candidates, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, assessment.ExternalApplied)
		assert.Equal(t, "MEDIUM", assessment.EffectiveSeverity)
		assert.Equal(t, "own", assessment.Rescoring.ID)
		assert.Same(t, external, assessment.External)
	})

	t.Run("a status the policy does not list means open", func(t *testing.T) {
		external := builtIn.ExternalFor(blackduck, sourceAssessment("SOMETHING_NEW", false))
		require.NotNil(t, external)
		assert.Equal(t, triage.ExternalOpen, external.Meaning)
		assert.Equal(t, "SOMETHING_NEW", external.Status)

		assessment, ok, err := builtIn.Assess(usage(), critical(), nil, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, assessment.ExternalApplied)
		assert.Equal(t, 8, assessment.EffectiveValue)
	})

	t.Run("changing one status mapping changes the hash of the policy", func(t *testing.T) {
		entry := triage.DefaultExternalSources()[0]
		entry.Statuses["MITIGATED"] = triage.ExternalSuppressed
		changed, err := triage.NewPolicy(triage.DefaultConfig(), []triage.ExternalSource{entry})
		require.NoError(t, err)
		assert.NotEqual(t, builtIn.Hash, changed.Hash)
	})
}

func TestExternalAcceptRules(t *testing.T) {
	tests := []struct {
		name      string
		accept    []triage.ExternalAccept
		status    string
		automated bool
		applied   bool
	}{
		{name: "built-in: fixed by a person", accept: triage.DefaultExternalSources()[0].Accept, status: "PATCHED", applied: true},
		{name: "built-in: fixed by automation", accept: triage.DefaultExternalSources()[0].Accept, status: "REMEDIATION_COMPLETE", automated: true},
		{name: "built-in: mitigated by a person", accept: triage.DefaultExternalSources()[0].Accept, status: "MITIGATED", applied: true},
		{name: "built-in: a duplicate is a suppression", accept: triage.DefaultExternalSources()[0].Accept, status: "DUPLICATE"},
		{name: "built-in: an open status", accept: triage.DefaultExternalSources()[0].Accept, status: "NEEDS_REVIEW"},
		{name: "accepting automation also accepts a person", accept: []triage.ExternalAccept{{Meaning: triage.ExternalFixed, Automated: true}}, status: "PATCHED", applied: true},
		{name: "nothing accepted", status: "NOT_AFFECTED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := policyAccepting(t, tt.accept...)
			external := policy.ExternalFor(blackduck, sourceAssessment(tt.status, tt.automated))
			assessment, ok, err := policy.Assess(usage(), critical(), nil, external, discovered)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tt.applied, assessment.ExternalApplied)
		})
	}
}

func TestExternalFor(t *testing.T) {
	policy := defaultPolicy(t)
	assert.Nil(t, policy.ExternalFor(blackduck, nil), "a scanner without triage")
	assert.Nil(t, policy.ExternalFor("trivy", sourceAssessment("NOT_AFFECTED", false)), "a source the policy has no entry for")

	in := sourceAssessment("PATCHED", true)
	assert.Equal(t, &triage.ExternalAssessment{
		Source:    blackduck,
		Status:    "PATCHED",
		Meaning:   triage.ExternalFixed,
		Comment:   in.Comment,
		Automated: true,
		UpdatedAt: in.UpdatedAt,
	}, policy.ExternalFor(blackduck, in))
}

// TestExternalAssessmentWithoutEntry: an assessment is about the finding
// of the source that made it; a policy without an entry for that source ignores it.
func TestExternalAssessmentWithoutEntry(t *testing.T) {
	policy := defaultPolicy(t)
	foreign := &triage.ExternalAssessment{Source: "other", Status: "NOT_AFFECTED", Meaning: triage.ExternalNotAffected}
	assessment, ok, err := policy.Assess(usage(), critical(), nil, foreign, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, assessment.ExternalApplied)
}

func TestExternalAppliedNeedsACategorisationOfValueZero(t *testing.T) {
	cfg := triage.FindingConfig{
		Type: "finding/custom",
		Categorisations: []triage.Categorisation{
			{ID: "HIGH", Value: 4},
		},
	}
	policy, err := triage.NewPolicy([]triage.FindingConfig{cfg}, nil)
	require.NoError(t, err)
	finding := triage.Finding{Type: "finding/custom", Data: map[string]any{"key": "k", "severity": "HIGH"}}
	external := policy.ExternalFor(blackduck, sourceAssessment("NOT_AFFECTED", false))

	_, ok, err := policy.Assess(usage(), finding, nil, external, discovered)
	require.ErrorIs(t, err, triage.ErrUnknownCategorisation)
	assert.False(t, ok)
}

func TestExternalSourceValidate(t *testing.T) {
	tests := []struct {
		name    string
		source  triage.ExternalSource
		wantErr string
	}{
		{name: "valid", source: triage.DefaultExternalSources()[0]},
		{name: "without source", source: triage.ExternalSource{}, wantErr: "without source"},
		{
			name:    "a meaning that does not exist",
			source:  triage.ExternalSource{Source: "x", Statuses: map[string]triage.ExternalMeaning{"DONE": "done"}},
			wantErr: `status "DONE": unknown meaning "done"`,
		},
		{
			name:    "open cannot be accepted",
			source:  triage.ExternalSource{Source: "x", Accept: []triage.ExternalAccept{{Meaning: triage.ExternalOpen}}},
			wantErr: `meaning "open" cannot be accepted`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.source.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err := triage.NewPolicy(nil, []triage.ExternalSource{{Source: "x"}, {Source: "x"}})
	require.ErrorContains(t, err, `more than one external source "x"`)
}
