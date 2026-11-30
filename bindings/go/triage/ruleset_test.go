package triage_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

// legacyRuleSetConfig is the configuration of odg-core's rescoring tests
// (src/test/test_rescore_utility.py): the order of "reduce" has no HIGH and no LOW.
const legacyRuleSetConfig = `
- type: finding/vulnerability
  categorisations:
    - {id: NONE, display_name: NONE, value: 0}
    - id: MEDIUM
      display_name: MEDIUM
      value: 2
      allowed_processing_time: 90
      rescoring: automatic
      selector: {cve_score_range: {min: 4.0, max: 6.9}}
    - id: CRITICAL
      display_name: CRITICAL
      value: 8
      allowed_processing_time: 30
      rescoring: automatic
      selector: {cve_score_range: {min: 9.0, max: 10.0}}
  rescoring_ruleset:
    name: test-ruleset
    operations:
      not-exploitable: set-to-NONE
      reduce: {order: [CRITICAL, MEDIUM, NONE]}
    rules:
      - category_value: network_exposure:public
        name: local-only
        rules: [{cve_values: [AV:L], operation: not-exploitable}]
      - category_value: network_exposure:public
        name: adjacent-reduces
        rules: [{cve_values: [AV:A], operation: reduce}]
`

// legacyRiskProfile is the risk profile of the same tests.
func legacyRiskProfile() triage.RiskProfile {
	return triage.RiskProfile{
		NetworkExposure:            triage.NetworkExposurePublic,
		AuthenticationEnforced:     new(true),
		UserInteraction:            triage.UserInteractionOperator,
		ConfidentialityRequirement: triage.RequirementHigh,
		IntegrityRequirement:       triage.RequirementHigh,
		AvailabilityRequirement:    triage.RequirementLow,
	}
}

// TestRescoreLegacyVectors are the vectors of odg-core's test_rescore_finding.
func TestRescoreLegacyVectors(t *testing.T) {
	cfgs, err := triage.Load(strings.NewReader(legacyRuleSetConfig))
	require.NoError(t, err)
	cfg := cfgs[0]

	tests := []struct {
		name        string
		vector      string
		score       float64
		want        string
		wantMatched []string
	}{
		{name: "AV:L is not exploitable", vector: "CVSS:3.1/AV:L/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", score: 5.0, want: "NONE", wantMatched: []string{"local-only"}},
		{name: "AV:N matches no rule", vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", score: 5.0, want: "MEDIUM"},
		{name: "AV:A reduces CRITICAL to MEDIUM", vector: "CVSS:3.1/AV:A/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", score: 9.5, want: "MEDIUM", wantMatched: []string{"adjacent-reduces"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current, ok := cfg.CategoriseScore(tt.score)
			require.True(t, ok)
			cvss, err := triage.ParseCVSSv3(tt.vector)
			require.NoError(t, err)

			severity, matched, err := cfg.RescoringRuleSet.Rescore(legacyRiskProfile(), cvss, current.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.want, severity)
			assert.Equal(t, tt.wantMatched, matched)
		})
	}
}

func TestRescoreWithTheBuiltInRuleSet(t *testing.T) {
	ruleSet := triage.DefaultConfig()[0].RescoringRuleSet
	vector := func(s string) triage.CVSSv3 {
		t.Helper()
		cvss, err := triage.ParseCVSSv3(s)
		require.NoError(t, err)
		return cvss
	}
	tests := []struct {
		name        string
		profile     triage.RiskProfile
		vector      string
		current     string
		want        string
		wantMatched []string
	}{
		{
			name:    "an empty profile matches nothing",
			profile: triage.RiskProfile{},
			vector:  "AV:L/AC:L/PR:L/UI:R/S:U/C:H/I:H/A:H", current: "HIGH", want: "HIGH",
		},
		{
			name:    "rules are applied one after the other",
			profile: triage.RiskProfile{NetworkExposure: triage.NetworkExposureProtected, AuthenticationEnforced: new(true), UserInteraction: triage.UserInteractionOperator},
			vector:  "AV:N/AC:L/PR:L/UI:R/S:U/C:H/I:H/A:H", current: "CRITICAL", want: "LOW",
			wantMatched: []string{"network-exposure-protected", "authentication-enforced", "user-interaction-operator"},
		},
		{
			name:    "a move stops at the end of the order",
			profile: triage.RiskProfile{ConfidentialityRequirement: triage.RequirementNone, IntegrityRequirement: triage.RequirementNone, AvailabilityRequirement: triage.RequirementNone},
			vector:  "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:L/A:H", current: "LOW", want: "NONE",
			wantMatched: []string{"confidentiality-requirement-none", "integrity-requirement-none", "availability-requirement-none"},
		},
		{
			name:    "authentication that is not enforced matches no rule",
			profile: triage.RiskProfile{AuthenticationEnforced: new(false)},
			vector:  "AV:N/AC:L/PR:H/UI:N/S:U/C:H/I:H/A:H", current: "HIGH", want: "HIGH",
		},
		{
			name:    "a private resource is not reachable at all",
			profile: triage.RiskProfile{NetworkExposure: triage.NetworkExposurePrivate},
			vector:  "AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H", current: "CRITICAL", want: "NONE",
			wantMatched: []string{"network-exposure-private"},
		},
		{
			name:    "a setting rule works on a categorisation outside every order",
			profile: triage.RiskProfile{NetworkExposure: triage.NetworkExposurePublic},
			vector:  "AV:P/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", current: "postpone", want: "NONE",
			wantMatched: []string{"network-exposure-public"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			severity, matched, err := ruleSet.Rescore(tt.profile, vector(tt.vector), tt.current)
			require.NoError(t, err)
			assert.Equal(t, tt.want, severity)
			assert.Equal(t, tt.wantMatched, matched)
		})
	}

	t.Run("a move from a categorisation that is not part of the order is an error", func(t *testing.T) {
		_, _, err := ruleSet.Rescore(triage.RiskProfile{NetworkExposure: triage.NetworkExposurePublic},
			vector("AV:A/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"), "postpone")
		require.ErrorContains(t, err, `categorisation "postpone" is not part of the order`)
	})
}

func TestRescoreWithARuleSetBuiltInCode(t *testing.T) {
	ruleSet := &triage.RuleSet{
		Name: "by-hand",
		Operations: map[string]triage.Operation{
			"raise": {Order: []string{"HIGH", "LOW"}, Value: -1},
		},
		Rules: []triage.Rule{{
			Name:          "legacy-operator",
			CategoryValue: "user_interaction:gardener-operator",
			Rules:         []triage.CVSSRule{{CVEValues: []string{"UI:N"}, Operation: triage.Operation{Ref: "raise"}}},
		}},
	}
	cvss, err := triage.ParseCVSSv3("AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H")
	require.NoError(t, err)

	severity, matched, err := ruleSet.Rescore(triage.RiskProfile{UserInteraction: triage.UserInteractionOperator}, cvss, "LOW")
	require.NoError(t, err)
	assert.Equal(t, "HIGH", severity, "a negative step moves towards the start of the order")
	assert.Equal(t, []string{"legacy-operator"}, matched)

	ruleSet.Rules[0].Rules[0].Operation = triage.Operation{Ref: "unknown"}
	_, _, err = ruleSet.Rescore(triage.RiskProfile{}, cvss, "LOW")
	require.ErrorContains(t, err, `no categorisation matches operation "unknown"`)
}

func TestRiskProfileFromLabels(t *testing.T) {
	label := func(name, value string) descriptor.Label {
		return descriptor.Label{Name: name, Value: []byte(value)}
	}
	const enforced = `{"network_exposure": "public", "authentication_enforced": true, "user_interaction": "end-user",
		"confidentiality_requirement": "high", "integrity_requirement": "low", "availability_requirement": "none", "comment": "why"}`
	const notEnforced = `{"network_exposure": "private", "authentication_enforced": false}`

	tests := []struct {
		name      string
		resource  []descriptor.Label
		component []descriptor.Label
		found     bool
		want      triage.RiskProfile
		wantErr   string
	}{
		{name: "no label"},
		{
			name:     "on the resource",
			resource: []descriptor.Label{label("other", `"x"`), label(triage.LabelRiskProfile, enforced)},
			found:    true,
			want: triage.RiskProfile{
				NetworkExposure: "public", AuthenticationEnforced: new(true), UserInteraction: "end-user",
				ConfidentialityRequirement: "high", IntegrityRequirement: "low", AvailabilityRequirement: "none", Comment: "why",
			},
		},
		{
			name:      "the component is the fallback",
			component: []descriptor.Label{label(triage.LabelRiskProfile, notEnforced)},
			found:     true,
			want:      triage.RiskProfile{NetworkExposure: "private", AuthenticationEnforced: new(false)},
		},
		{
			name:      "the resource takes precedence",
			resource:  []descriptor.Label{label(triage.LabelRiskProfile, notEnforced)},
			component: []descriptor.Label{label(triage.LabelRiskProfile, enforced)},
			found:     true,
			want:      triage.RiskProfile{NetworkExposure: "private", AuthenticationEnforced: new(false)},
		},
		{
			name:     "the former label name",
			resource: []descriptor.Label{label(triage.LabelRiskProfileLegacy, notEnforced)},
			found:    true,
			want:     triage.RiskProfile{NetworkExposure: "private", AuthenticationEnforced: new(false)},
		},
		{
			name:      "the former name on the resource beats the current name on the component",
			resource:  []descriptor.Label{label(triage.LabelRiskProfileLegacy, notEnforced)},
			component: []descriptor.Label{label(triage.LabelRiskProfile, enforced)},
			found:     true,
			want:      triage.RiskProfile{NetworkExposure: "private", AuthenticationEnforced: new(false)},
		},
		{
			name:     "the current name beats the former one on the same object",
			resource: []descriptor.Label{label(triage.LabelRiskProfileLegacy, enforced), label(triage.LabelRiskProfile, notEnforced)},
			found:    true,
			want:     triage.RiskProfile{NetworkExposure: "private", AuthenticationEnforced: new(false)},
		},
		{
			name:     "the former spelling of the operator",
			resource: []descriptor.Label{label(triage.LabelRiskProfile, `{"user_interaction": "gardener-operator"}`)},
			found:    true,
			want:     triage.RiskProfile{UserInteraction: triage.UserInteractionOperator},
		},
		{
			name:     "members that are null say nothing",
			resource: []descriptor.Label{label(triage.LabelRiskProfile, `{"network_exposure": null, "comment": null}`)},
			found:    true,
			want:     triage.RiskProfile{},
		},
		{
			name:      "a value that does not exist is an error, not a fallback to the component",
			resource:  []descriptor.Label{label(triage.LabelRiskProfile, `{"network_exposure": "internet"}`)},
			component: []descriptor.Label{label(triage.LabelRiskProfile, enforced)},
			wantErr:   `invalid network_exposure "internet"`,
		},
		{
			name:     "a value that is not an object",
			resource: []descriptor.Label{label(triage.LabelRiskProfile, `"public"`)},
			wantErr:  "invalid value of label security.ocm.software/risk-profile",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found, err := triage.RiskProfileFromLabels(tt.resource, tt.component)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.False(t, found)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.found, found)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRiskProfileValidate(t *testing.T) {
	require.NoError(t, legacyRiskProfile().Validate())
	require.NoError(t, triage.RiskProfile{}.Validate())
	err := triage.RiskProfile{UserInteraction: "nobody", AvailabilityRequirement: "medium"}.Validate()
	require.ErrorContains(t, err, `invalid user_interaction "nobody"`)
	require.ErrorContains(t, err, `invalid availability_requirement "medium"`)
}
