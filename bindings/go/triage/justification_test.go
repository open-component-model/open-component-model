package triage_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/triage"
)

func TestJustificationValidate(t *testing.T) {
	// The five status justifications of VEX, spelled as VEX spells them.
	assert.Equal(t, []triage.Justification{
		"component_not_present",
		"vulnerable_code_not_present",
		"vulnerable_code_not_in_execute_path",
		"vulnerable_code_cannot_be_controlled_by_adversary",
		"inline_mitigations_already_exist",
	}, triage.Justifications())
	for _, justification := range triage.Justifications() {
		require.NoError(t, justification.Validate(), justification)
	}
	require.NoError(t, triage.Justification("").Validate(), "no justification is valid")

	err := triage.Justification("code_not_reachable").Validate()
	require.ErrorContains(t, err, `unknown justification "code_not_reachable", must be one of component_not_present, `)
	require.Error(t, triage.Justification("Component_Not_Present").Validate(), "the codes are case-sensitive")
}

func TestLoadRescoringsReadsTheJustification(t *testing.T) {
	const entry = `
- finding_type: finding/vulnerability
  subject: {package_name: openssl, cve: CVE-2024-0001}
  scope: global
  severity: NONE
  comment: the function is never called
`
	rescorings, err := triage.LoadRescorings(strings.NewReader(entry + "  justification: vulnerable_code_not_in_execute_path\n"))
	require.NoError(t, err)
	require.Len(t, rescorings, 1)
	assert.Equal(t, triage.JustificationVulnerableCodeNotInExecutePath, rescorings[0].Justification)

	rescorings, err = triage.LoadRescorings(strings.NewReader(entry))
	require.NoError(t, err)
	assert.Empty(t, rescorings[0].Justification, "a rescoring needs none")

	_, err = triage.LoadRescorings(strings.NewReader(entry + "  justification: because\n"))
	require.ErrorContains(t, err, `rescorings[0]: unknown justification "because"`)
}

// TestAssessCarriesTheJustification: the assessment says why the finding does not count,
// in the words of the rescoring that decided, and of no other.
func TestAssessCarriesTheJustification(t *testing.T) {
	policy := defaultPolicy(t)

	decides := rescoring(t, "specific", triage.ScopeArtefact, "NONE", created)
	decides.Justification = triage.JustificationComponentNotPresent
	loses := rescoring(t, "general", triage.ScopeGlobal, "NONE", created)
	loses.Justification = triage.JustificationInlineMitigationsAlreadyExist

	assessment, ok, err := policy.Assess(usage(), critical(), []triage.Rescoring{loses, decides}, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, assessment.Rescoring)
	assert.Equal(t, "specific", assessment.Rescoring.ID)
	assert.Equal(t, triage.JustificationComponentNotPresent, assessment.Justification)

	unjustified := rescoring(t, "plain", triage.ScopeGlobal, "LOW", created)
	assessment, ok, err = policy.Assess(usage(), critical(), []triage.Rescoring{unjustified}, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, assessment.Justification)

	assessment, ok, err = policy.Assess(usage(), critical(), nil, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, assessment.Justification, "nothing decided, nothing justified")
}
