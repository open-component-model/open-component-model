package triage_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	blackduck = "blackduck"
	bdba      = "bdba"
)

// builtInSource returns the built-in external source for the findings of a datasource.
func builtInSource(t *testing.T, source string) triage.ExternalSource {
	t.Helper()
	for _, entry := range triage.DefaultExternalSources() {
		if entry.Source == source {
			return entry
		}
	}
	require.FailNow(t, "no built-in external source", source)
	return triage.ExternalSource{}
}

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
	entry := builtInSource(t, blackduck)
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
		entry := builtInSource(t, blackduck)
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
		{name: "built-in: fixed by a person", accept: builtInSource(t, blackduck).Accept, status: "PATCHED", applied: true},
		{name: "built-in: fixed by automation", accept: builtInSource(t, blackduck).Accept, status: "REMEDIATION_COMPLETE", automated: true},
		{name: "built-in: mitigated by a person", accept: builtInSource(t, blackduck).Accept, status: "MITIGATED", applied: true},
		{name: "built-in: a duplicate is a suppression", accept: builtInSource(t, blackduck).Accept, status: "DUPLICATE"},
		{name: "built-in: an open status", accept: builtInSource(t, blackduck).Accept, status: "NEEDS_REVIEW"},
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
		{name: "valid", source: builtInSource(t, blackduck)},
		{name: "valid, with the status of something nobody triaged", source: builtInSource(t, bdba)},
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

// TestBuiltInSources pins the built-in external sources: which there are, in which
// order, and what the one for BDBA says. They are part of every new policy and of its
// hash; the one for Black Duck is pinned with the default policy.
func TestBuiltInSources(t *testing.T) {
	sources := triage.DefaultExternalSources()
	require.Len(t, sources, 2)
	assert.Equal(t, []string{bdba, blackduck}, []string{sources[0].Source, sources[1].Source}, "ordered by source, as a policy keeps them")
	for _, source := range sources {
		require.NoError(t, source.Validate(), source.Source)
	}

	assert.Equal(t, triage.ExternalSource{
		Source: bdba,
		Statuses: map[string]triage.ExternalMeaning{
			"":   triage.ExternalOpen,
			"CO": triage.ExternalOpen,
			"NA": triage.ExternalNotAffected,
			"FP": triage.ExternalNotAffected,
			"FD": triage.ExternalNotAffected,
			"MI": triage.ExternalNotAffected,
			"OT": triage.ExternalNotAffected,
			"PA": triage.ExternalFixed,
			"VP": triage.ExternalFixed,
			"IG": triage.ExternalSuppressed,
			"WF": triage.ExternalSuppressed,

			"exploitable":            triage.ExternalOpen,
			"in_triage":              triage.ExternalOpen,
			"not_affected":           triage.ExternalNotAffected,
			"false_positive":         triage.ExternalNotAffected,
			"resolved":               triage.ExternalFixed,
			"resolved_with_pedigree": triage.ExternalFixed,
		},
		Accept: []triage.ExternalAccept{
			{Meaning: triage.ExternalFixed, Automated: false},
			{Meaning: triage.ExternalNotAffected, Automated: false},
		},
	}, sources[0])
	assert.Equal(t, sources[0].Accept, sources[1].Accept, "both accept what a person says is fixed or does not affect the artifact")

	// The function returns a copy: a caller may change it.
	sources[0].Statuses["OT"] = triage.ExternalOpen
	assert.Equal(t, triage.ExternalNotAffected, triage.DefaultExternalSources()[0].Statuses["OT"])
}

// triaged is a triage as the BDBA scanner reports it: the status is the state of the
// analysis BDBA exports or the reason of the triage, "" for a vulnerability nobody
// triaged.
func triaged(reason string, automated bool) *scan.SourceAssessment {
	return &scan.SourceAssessment{
		Status:    reason,
		Comment:   "see ticket 42",
		Automated: automated,
		UpdatedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC),
		Raw:       []byte(`{"triage":[]}`),
	}
}

func TestBuiltInBDBASource(t *testing.T) {
	policy := defaultPolicy(t)
	_, ok := policy.ExternalSourceFor(bdba)
	require.True(t, ok, "the built-in source is part of a new policy")

	tests := []struct {
		name      string
		reason    string
		automated bool
		meaning   triage.ExternalMeaning
		applied   bool
	}{
		{name: "nobody triaged it", reason: "", automated: true, meaning: triage.ExternalOpen},
		{name: "triaged for another reason by a person", reason: "OT", meaning: triage.ExternalNotAffected, applied: true},
		{name: "triaged for another reason by automation, as what open delivery gear writes itself", reason: "OT", automated: true, meaning: triage.ExternalNotAffected},
		{name: "patched by the vendor, says a person", reason: "VP", meaning: triage.ExternalFixed, applied: true},
		{name: "patched by the vendor, says automation", reason: "VP", automated: true, meaning: triage.ExternalFixed},
		{name: "patched, says a person", reason: "PA", meaning: triage.ExternalFixed, applied: true},
		{name: "not affected, says a person", reason: "NA", meaning: triage.ExternalNotAffected, applied: true},
		{name: "a false positive, says a person", reason: "FP", meaning: triage.ExternalNotAffected, applied: true},
		{name: "the feature is disabled, says a person", reason: "FD", meaning: triage.ExternalNotAffected, applied: true},
		{name: "mitigated, says a person", reason: "MI", meaning: triage.ExternalNotAffected, applied: true},
		{name: "ignored: a suppression, which changes nothing", reason: "IG", meaning: triage.ExternalSuppressed},
		{name: "will not be fixed: a suppression, which changes nothing", reason: "WF", meaning: triage.ExternalSuppressed},
		{name: "a comment decides nothing", reason: "CO", meaning: triage.ExternalOpen},
		{name: "a reason the table does not list", reason: "XX", meaning: triage.ExternalOpen},
		{name: "a status of black duck is none of bdba", reason: "NOT_AFFECTED", meaning: triage.ExternalOpen},
		{name: "reasons are literals: another case is another literal", reason: "ot", meaning: triage.ExternalOpen},
		{name: "exported as not affected, by a person", reason: "not_affected", meaning: triage.ExternalNotAffected, applied: true},
		{name: "exported as not affected, by bdba itself", reason: "not_affected", automated: true, meaning: triage.ExternalNotAffected},
		{name: "exported as a false positive, by a person", reason: "false_positive", meaning: triage.ExternalNotAffected, applied: true},
		{name: "exported as resolved, by a person", reason: "resolved", meaning: triage.ExternalFixed, applied: true},
		{name: "exported as resolved, by automation", reason: "resolved", automated: true, meaning: triage.ExternalFixed},
		{name: "exported as resolved with pedigree, by a person", reason: "resolved_with_pedigree", meaning: triage.ExternalFixed, applied: true},
		{name: "exported as exploitable: nothing that takes the finding away", reason: "exploitable", meaning: triage.ExternalOpen},
		{name: "exported as in triage: nothing is decided", reason: "in_triage", meaning: triage.ExternalOpen},
		{name: "a state CycloneDX does not know", reason: "ignored", meaning: triage.ExternalOpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			external := policy.ExternalFor(bdba, triaged(tt.reason, tt.automated))
			require.NotNil(t, external)
			assert.Equal(t, tt.meaning, external.Meaning)
			assert.Equal(t, tt.reason, external.Status)

			assessment, ok, err := policy.Assess(usage(), critical(), nil, external, discovered)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tt.applied, assessment.ExternalApplied)
			if tt.applied {
				assert.Zero(t, assessment.EffectiveValue)
			} else {
				assert.Equal(t, 8, assessment.EffectiveValue, "recorded and shown, and changes nothing")
			}
			assert.Same(t, external, assessment.External)
		})
	}

	t.Run("an own rescoring wins over a triage in bdba", func(t *testing.T) {
		external := policy.ExternalFor(bdba, triaged("OT", false))
		candidates := []triage.Rescoring{rescoring(t, "own", triage.ScopeArtefact, "MEDIUM", created)}
		assessment, ok, err := policy.Assess(usage(), critical(), candidates, external, discovered)
		require.NoError(t, err)
		require.True(t, ok)
		assert.False(t, assessment.ExternalApplied)
		assert.Equal(t, "MEDIUM", assessment.EffectiveSeverity)
	})

	t.Run("an entry of the configuration replaces the built-in one, for bdba alone", func(t *testing.T) {
		own := triage.ExternalSource{Source: bdba, Statuses: map[string]triage.ExternalMeaning{"OT": triage.ExternalSuppressed}}
		configured, err := triage.NewPolicy(triage.DefaultConfig(), []triage.ExternalSource{own})
		require.NoError(t, err)
		assert.NotEqual(t, policy.Hash, configured.Hash)
		assert.Equal(t, triage.ExternalSuppressed, configured.ExternalFor(bdba, triaged("OT", false)).Meaning)
		assert.Equal(t, triage.ExternalOpen, configured.ExternalFor(bdba, triaged("VP", false)).Meaning)
		kept, ok := configured.ExternalSourceFor(blackduck)
		require.True(t, ok)
		assert.Equal(t, builtInSource(t, blackduck).Statuses, kept.Statuses)
	})
}
