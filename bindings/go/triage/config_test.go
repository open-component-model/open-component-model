package triage_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// legacyConfig is a findings configuration in the format of odg-core, with the spellings
// it allows: a single rescoring mode, null processing times, filters with single values
// and lists, members this package does not interpret.
const legacyConfig = `
- type: finding/vulnerability
  issues:
    enable_assignees: False
  sprint_assignment_offset: -1
  reuse_discovery_date:
    enabled: false
    max_reuse_time: 30
  default_scope: component
  filter:
    - semantics: exclude
      name: no-test-images
      artefact_name: [test-.*, .*-e2e]
    - semantics: include
      component_name: example.org/.*
      artefact_type: ociImage
  categorisations:
    - id: NONE
      display_name: None
      value: 0
      allowed_processing_time: ~
      rescoring: manual
    - id: MEDIUM
      display_name: Medium
      value: 2
      allowed_processing_time: 90
      rescoring: [manual, automatic]
      selector:
        cve_score_range:
          min: 0
          max: 6.9
    - id: CRITICAL
      display_name: Critical
      value: 8
      allowed_processing_time: 30d
      selector:
        cve_score_range:
          min: 7.0
          max: 10.0
  rescoring_ruleset:
    name: my-cve-rescoring
    description: this is a very good description
    operations:
      reduce:
        order: [CRITICAL, MEDIUM, NONE]
      not-exploitable: set-to-NONE
    rules:
      - category_value: network_exposure:public
        name: network-exposure-public
        rules:
          - cve_values: [AV:A]
            operation: reduce
          - cve_values: [AV:L, AV:P]
            operation: not-exploitable
- type: finding/license
  categorisations:
    - id: NONE
      display_name: NONE
      value: 0
      rescoring: manual
    - id: BLOCKER
      display_name: BLOCKER
      value: 16
      allowed_processing_time: 0
      rescoring: manual
      selector:
        license_names:
          - GPL-.*
          - sleepycat
- type: finding/sast
  rescoring_ruleset:
    name: sast-rescoring-v1
    rules:
      - name: local-linting-is-optional-for-internal-components
        match:
          - component_name: github.internal/.*
        sub_types:
          - local-linting
        sast_status: no-linter
        operation: set-to-NONE
  categorisations:
    - id: NONE
      display_name: NONE
      value: 0
      rescoring: manual
    - id: BLOCKER
      display_name: BLOCKER
      value: 16
      allowed_processing_time: 0
      rescoring: [manual, automatic]
      selector:
        sub_types:
          - .*
`

func loadLegacyConfig(t *testing.T) []triage.FindingConfig {
	t.Helper()
	cfgs, err := triage.Load(strings.NewReader(legacyConfig))
	require.NoError(t, err)
	require.Len(t, cfgs, 3)
	return cfgs
}

func TestLoadReadsTheLegacyFormat(t *testing.T) {
	cfgs := loadLegacyConfig(t)

	vulnerability := cfgs[0]
	assert.Equal(t, scan.FindingTypeVulnerability, vulnerability.Type)
	assert.Equal(t, triage.ScopeComponent, vulnerability.DefaultScope)
	assert.False(t, vulnerability.ReuseDiscoveryDate.Enabled)
	assert.Equal(t, map[string]any{
		"issues":                   map[string]any{"enable_assignees": false},
		"sprint_assignment_offset": float64(-1),
	}, vulnerability.Extra, "members that are not interpreted are kept")

	require.Len(t, vulnerability.Categorisations, 3)
	none, medium, critical := vulnerability.Categorisations[0], vulnerability.Categorisations[1], vulnerability.Categorisations[2]
	assert.True(t, none.AllowedProcessingTime.IsZero())
	assert.Equal(t, triage.RescoringModes{triage.RescoringManual}, none.Rescoring, "a single mode is a list of one")
	assert.Nil(t, none.Selector)
	assert.True(t, none.AllowsRescoring(triage.RescoringManual))
	assert.False(t, none.AllowsRescoring(triage.RescoringAutomatic))
	assert.Equal(t, triage.APTSeconds(90*day), medium.AllowedProcessingTime)
	assert.Equal(t, triage.RescoringModes{triage.RescoringManual, triage.RescoringAutomatic}, medium.Rescoring)
	assert.Equal(t, &triage.ScoreRange{Min: 0, Max: 6.9}, medium.Selector.CVEScoreRange)
	assert.Equal(t, triage.APTSeconds(30*day), critical.AllowedProcessingTime)
	assert.Empty(t, critical.Rescoring)

	require.Len(t, vulnerability.Filter, 2)
	assert.Equal(t, triage.FilterExclude, vulnerability.Filter[0].Semantics)
	assert.Equal(t, triage.StringList{"test-.*", ".*-e2e"}, vulnerability.Filter[0].ArtefactName)
	assert.Equal(t, triage.StringList{"example.org/.*"}, vulnerability.Filter[1].ComponentName, "a single value is a list of one")

	ruleSet := vulnerability.RescoringRuleSet
	require.NotNil(t, ruleSet)
	assert.Equal(t, "my-cve-rescoring", ruleSet.Name)
	assert.Equal(t, triage.Operation{Order: []string{"CRITICAL", "MEDIUM", "NONE"}, Value: 1}, ruleSet.Operations["reduce"], "the step defaults to 1")
	assert.Equal(t, triage.Operation{Ref: "set-to-NONE"}, ruleSet.Operations["not-exploitable"])
	require.Len(t, ruleSet.Rules, 1)
	assert.Equal(t, "network_exposure:public", ruleSet.Rules[0].CategoryValue)
	assert.Equal(t, []triage.CVSSRule{
		{CVEValues: []string{"AV:A"}, Operation: triage.Operation{Ref: "reduce"}},
		{CVEValues: []string{"AV:L", "AV:P"}, Operation: triage.Operation{Ref: "not-exploitable"}},
	}, ruleSet.Rules[0].Rules)

	license := cfgs[1]
	assert.Equal(t, triage.ScopeArtefact, license.DefaultScope, "the default scope")
	assert.True(t, license.ReuseDiscoveryDate.Enabled, "discovery dates are reused by default")
	assert.Equal(t, []string{"GPL-.*", "sleepycat"}, license.Categorisations[1].Selector.LicenseNames)
	assert.Equal(t, triage.APTSeconds(0), license.Categorisations[1].AllowedProcessingTime)

	sast := cfgs[2]
	assert.Equal(t, map[string]any{"sub_types": []any{".*"}}, sast.Categorisations[1].Selector.Other, "a selector of another kind is kept")
	require.Len(t, sast.RescoringRuleSet.Rules, 1)
	assert.Equal(t, &triage.Operation{Ref: "set-to-NONE"}, sast.RescoringRuleSet.Rules[0].Operation)
	assert.Equal(t, "no-linter", sast.RescoringRuleSet.Rules[0].Other["sast_status"])
}

func TestLoadOfAnEmptyDocument(t *testing.T) {
	for _, doc := range []string{"", "\n", "[]", "null", "# nothing\n"} {
		cfgs, err := triage.Load(strings.NewReader(doc))
		require.NoError(t, err, doc)
		assert.Empty(t, cfgs, doc)
	}
}

func TestLoadRejects(t *testing.T) {
	categorisations := `
  categorisations:
    - {id: NONE, display_name: None, value: 0}
`
	tests := []struct {
		name    string
		doc     string
		wantErr string
		wantIs  error
	}{
		{
			name:    "a shared configuration for the categorisations",
			doc:     "- type: finding/vulnerability\n  categorisations:\n    cfg_name: gardener\n    ref:\n      path: odg/defaults.yaml\n",
			wantErr: "shared cfg references are not supported; inline the categorisations",
			wantIs:  triage.ErrSharedConfigReference,
		},
		{
			name:    "a shared configuration for the rule set",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    cfg_name: gardener\n    ref:\n      path: odg/defaults.yaml\n",
			wantErr: "shared cfg references are not supported; inline the rescoring ruleset",
			wantIs:  triage.ErrSharedConfigReference,
		},
		{
			name:    "a categorisation id that looks like an operation",
			doc:     "- type: finding/sast\n  categorisations:\n    - {id: set-to-NONE, display_name: x, value: 0}\n",
			wantErr: `the prefix "set-to-" is reserved`,
		},
		{
			name:    "a categorisation without id",
			doc:     "- type: finding/sast\n  categorisations:\n    - {display_name: x, value: 0}\n",
			wantErr: "id is required",
		},
		{
			name:    "a categorisation without value",
			doc:     "- type: finding/sast\n  categorisations:\n    - {id: A, display_name: x}\n",
			wantErr: `categorisation "A": value is required`,
		},
		{
			name:    "the same categorisation id twice",
			doc:     "- type: finding/sast\n  categorisations:\n    - {id: A, display_name: first, value: 0}\n    - {id: A, display_name: second, value: 1}\n",
			wantErr: `duplicate categorisation id "A"`,
		},
		{
			name:    "a finding type twice",
			doc:     "- type: finding/sast" + categorisations + "- type: finding/sast" + categorisations,
			wantErr: `more than one finding config of type "finding/sast"`,
		},
		{
			name:    "no finding type",
			doc:     "- categorisations: []\n",
			wantErr: "finding config without type",
		},
		{
			name:    "an unknown rescoring mode",
			doc:     "- type: finding/sast\n  categorisations:\n    - {id: A, display_name: x, value: 0, rescoring: sometimes}\n",
			wantErr: `unknown rescoring mode "sometimes"`,
		},
		{
			name:    "an unknown default scope",
			doc:     "- type: finding/sast\n  default_scope: universe" + categorisations,
			wantErr: `unknown default_scope "universe"`,
		},
		{
			name:    "vulnerabilities without a categorisation of value 0",
			doc:     "- type: finding/vulnerability\n  categorisations:\n    - {id: HIGH, display_name: High, value: 4}\n",
			wantErr: "there must be a categorisation with value 0",
		},
		{
			name:    "a vulnerability selector of another kind",
			doc:     "- type: finding/vulnerability\n  categorisations:\n    - {id: NONE, display_name: None, value: 0, selector: {license_names: [MIT]}}\n",
			wantErr: "must be a cve_score_range",
		},
		{
			name:    "a score range upside down",
			doc:     "- type: finding/vulnerability\n  categorisations:\n    - {id: NONE, display_name: None, value: 0, selector: {cve_score_range: {min: 5, max: 1}}}\n",
			wantErr: "min 5 is greater than max 1",
		},
		{
			name:    "a licence selector of another kind",
			doc:     "- type: finding/license\n  categorisations:\n    - {id: NONE, display_name: None, value: 0, selector: {cve_score_range: {min: 0, max: 1}}}\n",
			wantErr: "must be license_names",
		},
		{
			name:    "a licence name that is no regular expression",
			doc:     "- type: finding/license\n  categorisations:\n    - {id: X, display_name: x, value: 1, selector: {license_names: ['GPL-(']}}\n",
			wantErr: `invalid regular expression "GPL-("`,
		},
		{
			name:    "a filter pattern that is no regular expression",
			doc:     "- type: finding/sast\n  filter:\n    - {semantics: include, component_name: '['}" + categorisations,
			wantErr: "component_name: invalid regular expression",
		},
		{
			name:    "a filter without semantics",
			doc:     "- type: finding/sast\n  filter:\n    - {component_name: x}" + categorisations,
			wantErr: `unknown semantics ""`,
		},
		{
			name:    "a filter for an artefact kind that does not exist",
			doc:     "- type: finding/sast\n  filter:\n    - {semantics: include, artefact_kind: binary}" + categorisations,
			wantErr: `artefact_kind: unknown kind "binary"`,
		},
		{
			name:    "an allowed processing time with an unknown unit",
			doc:     "- type: finding/sast\n  categorisations:\n    - {id: A, display_name: x, value: 1, allowed_processing_time: 3 moons}\n",
			wantErr: "unknown unit",
		},
		{
			name:    "a rule that sets a categorisation that does not exist",
			doc:     "- type: finding/sast" + categorisations + "  rescoring_ruleset:\n    name: r\n    rules:\n      - {name: a, operation: set-to-GONE}\n",
			wantErr: `no categorisation matches operation "set-to-GONE"`,
		},
		{
			name:    "an order with a categorisation that does not exist",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    name: r\n    operations:\n      reduce: {order: [HIGH, NONE]}\n    rules: []\n",
			wantErr: `no categorisation matches "HIGH"`,
		},
		{
			name:    "a rule on an unknown risk profile member",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    name: r\n    rules:\n      - {category_value: 'weather:rainy', name: a, rules: [{cve_values: [AV:N], operation: set-to-NONE}]}\n",
			wantErr: `unknown risk profile member "weather"`,
		},
		{
			name:    "a rule on an unknown risk profile value",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    name: r\n    rules:\n      - {category_value: 'network_exposure:everywhere', name: a, rules: [{cve_values: [AV:N], operation: set-to-NONE}]}\n",
			wantErr: `invalid network_exposure "everywhere"`,
		},
		{
			name:    "a rule on an unknown CVSS metric",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    name: r\n    rules:\n      - {category_value: 'network_exposure:public', name: a, rules: [{cve_values: [S:C], operation: set-to-NONE}]}\n",
			wantErr: `unknown CVSS metric "S"`,
		},
		{
			name:    "a rule on an unknown CVSS value",
			doc:     "- type: finding/vulnerability" + categorisations + "  rescoring_ruleset:\n    name: r\n    rules:\n      - {category_value: 'network_exposure:public', name: a, rules: [{cve_values: [AV:X], operation: set-to-NONE}]}\n",
			wantErr: `"X" is not a value of AV`,
		},
		{
			name:    "something that is not a list",
			doc:     "type: finding/sast\n",
			wantErr: "failed to decode finding configs",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := triage.Load(strings.NewReader(tt.doc))
			require.ErrorContains(t, err, tt.wantErr)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
		})
	}
}

// TestDefaultConfigEqualsTheLegacyDefaults pins the built-in configuration for
// vulnerabilities to the "gardener" entries of odg-core's src/odg/defaults.yaml.
func TestDefaultConfigEqualsTheLegacyDefaults(t *testing.T) {
	cfgs := triage.DefaultConfig()
	require.Len(t, cfgs, 2, "vulnerabilities, and what external tools report as SARIF logs")
	cfg := cfgs[0]
	assert.Equal(t, scan.FindingTypeVulnerability, cfg.Type)
	assert.Equal(t, triage.ScopeArtefact, cfg.DefaultScope)
	assert.True(t, cfg.ReuseDiscoveryDate.Enabled)
	assert.Empty(t, cfg.Filter)

	manual := triage.RescoringModes{triage.RescoringManual}
	both := triage.RescoringModes{triage.RescoringManual, triage.RescoringAutomatic}
	scores := func(low, high float64) *triage.Selector {
		return &triage.Selector{CVEScoreRange: &triage.ScoreRange{Min: low, Max: high}}
	}
	type row struct {
		ID, DisplayName string
		Value           int
		APT             triage.APT
		Rescoring       triage.RescoringModes
		Range           *triage.ScoreRange
	}
	want := []row{
		{"NONE", "Not Exploitable / Accept", 0, triage.APT{}, manual, nil},
		{"postpone", "Postpone", 1, triage.APTInput(), manual, nil},
		{"LOW", "Low", 1, triage.APTSeconds(120 * day), both, scores(0.0, 3.9).CVEScoreRange},
		{"MEDIUM", "Medium", 2, triage.APTSeconds(90 * day), both, scores(4.0, 6.9).CVEScoreRange},
		{"HIGH", "High", 4, triage.APTSeconds(30 * day), manual, scores(7.0, 8.9).CVEScoreRange},
		{"CRITICAL", "Critical", 8, triage.APTSeconds(30 * day), manual, scores(9.0, 10.0).CVEScoreRange},
	}
	got := make([]row, 0, len(cfg.Categorisations))
	for _, c := range cfg.Categorisations {
		r := row{c.ID, c.DisplayName, c.Value, c.AllowedProcessingTime, c.Rescoring, nil}
		if c.Selector != nil {
			r.Range = c.Selector.CVEScoreRange
		}
		got = append(got, r)
	}
	assert.Equal(t, want, got)

	ruleSet := cfg.RescoringRuleSet
	require.NotNil(t, ruleSet)
	assert.Equal(t, "vulnerability-rescoring-v1", ruleSet.Name)
	assert.Equal(t, map[string]triage.Operation{
		"reduce": {Order: []string{"CRITICAL", "HIGH", "MEDIUM", "LOW", "NONE"}, Value: 1},
	}, ruleSet.Operations)

	reduce, setToNone := triage.Operation{Ref: "reduce"}, triage.Operation{Ref: "set-to-NONE"}
	wantRules := []triage.Rule{
		{Name: "network-exposure-public", CategoryValue: "network_exposure:public", Rules: []triage.CVSSRule{
			{CVEValues: []string{"AV:A"}, Operation: reduce},
			{CVEValues: []string{"AV:L", "AV:P"}, Operation: setToNone},
		}},
		{Name: "network-exposure-protected", CategoryValue: "network_exposure:protected", Rules: []triage.CVSSRule{
			{CVEValues: []string{"AV:N"}, Operation: reduce},
			{CVEValues: []string{"AV:A", "AV:L", "AV:P"}, Operation: setToNone},
		}},
		{Name: "network-exposure-private", CategoryValue: "network_exposure:private", Rules: []triage.CVSSRule{
			{CVEValues: []string{"AV:N", "AV:A", "AV:L", "AV:P"}, Operation: setToNone},
		}},
		{Name: "authentication-enforced", CategoryValue: "authentication_enforced:true", Rules: []triage.CVSSRule{
			{CVEValues: []string{"PR:L", "PR:H"}, Operation: reduce},
		}},
		{Name: "user-interaction-operator", CategoryValue: "user_interaction:operator", Rules: []triage.CVSSRule{
			{CVEValues: []string{"UI:R"}, Operation: reduce},
		}},
		{Name: "confidentiality-requirement-none", CategoryValue: "confidentiality_requirement:none", Rules: []triage.CVSSRule{
			{CVEValues: []string{"C:H", "C:L"}, Operation: reduce},
		}},
		{Name: "integrity-requirement-none", CategoryValue: "integrity_requirement:none", Rules: []triage.CVSSRule{
			{CVEValues: []string{"I:H", "I:L"}, Operation: reduce},
		}},
		{Name: "availability-requirement-none", CategoryValue: "availability_requirement:none", Rules: []triage.CVSSRule{
			{CVEValues: []string{"A:H", "A:L"}, Operation: reduce},
		}},
	}
	assert.Equal(t, wantRules, ruleSet.Rules)
}

// TestDefaultConfigAssessesSARIF pins the built-in configuration for the findings
// external tools report as SARIF logs: every severity literal the reader of that format
// gives a result is a categorisation, and a person may choose each.
func TestDefaultConfigAssessesSARIF(t *testing.T) {
	cfg := triage.DefaultConfig()[1]
	require.Equal(t, scan.FindingType("finding/sarif"), cfg.Type)
	values := map[string]int{}
	for _, c := range cfg.Categorisations {
		values[c.ID] = c.Value
		assert.True(t, c.AllowsRescoring(triage.RescoringManual), c.ID)
		assert.Equal(t, c.Value > 0, c.AllowedProcessingTime != triage.APT{}, "%s: a deadline for what is to be dealt with, and for nothing else", c.ID)
	}
	assert.Equal(t, map[string]int{"NONE": 0, "LOW": 1, "MEDIUM": 2, "HIGH": 4, "CRITICAL": 8}, values)
	none, ok := cfg.NoneCategorisation()
	require.True(t, ok)
	assert.Equal(t, "NONE", none.ID)

	for literal, want := range values {
		got, ok := cfg.Categorise(map[string]any{"key": "k", "severity": literal})
		require.True(t, ok, literal)
		assert.Equal(t, want, got.Value, literal)
	}
	_, ok = cfg.Categorise(map[string]any{"key": "k"})
	assert.False(t, ok, "a finding without severity has no categorisation")
}

func TestDefaultConfigReturnsACopy(t *testing.T) {
	first := triage.DefaultConfig()
	first[0].Categorisations[0].ID = "changed"
	assert.Equal(t, "NONE", triage.DefaultConfig()[0].Categorisations[0].ID)
}

func TestCategoriseVulnerabilities(t *testing.T) {
	cfg := triage.DefaultConfig()[0]
	tests := []struct {
		name string
		data map[string]any
		want string
	}{
		{name: "the lowest score", data: map[string]any{"cvss_score": 0.0}, want: "LOW"},
		{name: "the upper end of a range is part of it", data: map[string]any{"cvss_score": 3.9}, want: "LOW"},
		{name: "the lower end of a range is part of it", data: map[string]any{"cvss_score": 4.0}, want: "MEDIUM"},
		{name: "high", data: map[string]any{"cvss_score": 8.9}, want: "HIGH"},
		{name: "critical", data: map[string]any{"cvss_score": 9.8}, want: "CRITICAL"},
		{name: "a score between two ranges", data: map[string]any{"cvss_score": 3.95}, want: ""},
		{name: "a score above every range", data: map[string]any{"cvss_score": 10.5}, want: ""},
		{name: "the score counts, not the severity beside it", data: map[string]any{"cvss_score": 9.8, "severity": "LOW"}, want: "CRITICAL"},
		{name: "a score outside every range is not rescued by a severity", data: map[string]any{"cvss_score": 11.0, "severity": "LOW"}, want: ""},
		{name: "no score: the severity literal", data: map[string]any{"cvss_score": nil, "severity": "HIGH"}, want: "HIGH"},
		{name: "no score: the severity literal in another case", data: map[string]any{"severity": "medium"}, want: "MEDIUM"},
		{name: "no score: a literal that is spelled like an id", data: map[string]any{"severity": "POSTPONE"}, want: "postpone"},
		{name: "no score: a literal no categorisation is named like", data: map[string]any{"severity": "UNKNOWN"}, want: ""},
		{name: "no score: another such literal", data: map[string]any{"severity": "INFO"}, want: ""},
		{name: "neither score nor severity", data: map[string]any{"cve": "CVE-1"}, want: ""},
		{name: "a whole number as it may be built in code", data: map[string]any{"cvss_score": 7}, want: "HIGH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := cfg.Categorise(tt.data)
			if tt.want == "" {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tt.want, got.ID)
		})
	}
}

// TestSeverityLiteralThatNamesNoCategorisation: Grype reports "NONE" for what
// Debian calls negligible. The built-in configuration has a NONE; a policy without one
// leaves such a finding uncategorised.
func TestSeverityLiteralThatNamesNoCategorisation(t *testing.T) {
	cfgs, err := triage.Load(strings.NewReader(`
- type: finding/vulnerability
  categorisations:
    - {id: accepted, display_name: Accepted, value: 0}
    - {id: HIGH, display_name: High, value: 4, selector: {cve_score_range: {min: 7, max: 10}}}
`))
	require.NoError(t, err)
	_, ok := cfgs[0].Categorise(map[string]any{"severity": "NONE"})
	assert.False(t, ok)
	high, ok := cfgs[0].Categorise(map[string]any{"severity": "High"})
	require.True(t, ok)
	assert.Equal(t, "HIGH", high.ID)
}

func TestCategoriseLicences(t *testing.T) {
	cfg := loadLegacyConfig(t)[1]
	tests := []struct {
		name string
		data map[string]any
		want string
	}{
		{name: "a name a pattern matches, whatever the case", data: map[string]any{"license": map[string]any{"name": "gpl-2.0-only"}}, want: "BLOCKER"},
		{name: "the second pattern of the selector", data: map[string]any{"license": map[string]any{"name": "Sleepycat"}}, want: "BLOCKER"},
		{name: "a pattern has to match the whole name", data: map[string]any{"license": map[string]any{"name": "LGPL-2.1"}}, want: ""},
		{name: "a licence no pattern matches", data: map[string]any{"license": map[string]any{"name": "MIT"}}, want: ""},
		{name: "a severity given by the source wins", data: map[string]any{"severity": "NONE", "license": map[string]any{"name": "GPL-3.0"}}, want: "NONE"},
		{name: "a severity that names no categorisation", data: map[string]any{"severity": "violation", "license": map[string]any{"name": "GPL-3.0"}}, want: ""},
		{name: "no licence at all", data: map[string]any{"package_name": "x"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := cfg.Categorise(tt.data)
			if tt.want == "" {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tt.want, got.ID)
		})
	}
}

func TestCategoriseOtherTypesBySeverity(t *testing.T) {
	cfg := loadLegacyConfig(t)[2]
	blocker, ok := cfg.Categorise(map[string]any{"severity": "BLOCKER", "sub_type": "local-linting"})
	require.True(t, ok)
	assert.Equal(t, 16, blocker.Value)

	_, ok = cfg.Categorise(map[string]any{"severity": "blocker"})
	assert.False(t, ok, "the id of a categorisation is matched as it is")
	_, ok = cfg.Categorise(map[string]any{"sub_type": "local-linting"})
	assert.False(t, ok, "the selector of another kind is not interpreted")
}

func TestCategorisationLookups(t *testing.T) {
	cfg := triage.DefaultConfig()[0]
	none, ok := cfg.NoneCategorisation()
	require.True(t, ok)
	assert.Equal(t, "NONE", none.ID)

	high, ok := cfg.CategorisationByID("HIGH")
	require.True(t, ok)
	assert.Equal(t, 4, high.Value)
	_, ok = cfg.CategorisationByID("high")
	assert.False(t, ok)

	critical, ok := cfg.CategoriseScore(10)
	require.True(t, ok)
	assert.Equal(t, "CRITICAL", critical.ID)
}

// TestAConfigBuiltInCode covers what the benchmarks and the consumers'
// tests do: build a configuration without a document.
func TestAConfigBuiltInCode(t *testing.T) {
	cfg := triage.FindingConfig{
		Type: triage.FindingTypeLicense,
		Categorisations: []triage.Categorisation{
			{ID: "OK", Value: 0},
			{ID: "BLOCKER", Value: 16, Selector: &triage.Selector{LicenseNames: []string{"GPL-.*"}}},
		},
		Filter: []triage.ResourceFilter{{Semantics: triage.FilterInclude, ArtefactType: triage.StringList{"ociImage"}}},
	}
	image := scan.Resource{Name: "a", Type: "ociImage"}
	blob := scan.Resource{Name: "b", Type: "blob"}

	// Before Validate the patterns are compiled on every call; the result is the same.
	for _, validated := range []bool{false, true} {
		if validated {
			require.NoError(t, cfg.Validate())
			assert.Equal(t, triage.ScopeArtefact, cfg.DefaultScope)
		}
		got, ok := cfg.Categorise(map[string]any{"license": map[string]any{"name": "GPL-3.0"}})
		require.True(t, ok, "validated: %v", validated)
		assert.Equal(t, "BLOCKER", got.ID)
		assert.True(t, cfg.Matches(image), "validated: %v", validated)
		assert.False(t, cfg.Matches(blob), "validated: %v", validated)
	}

	cfg.Categorisations[1].Selector.LicenseNames = []string{"("}
	require.ErrorContains(t, cfg.Validate(), "invalid regular expression")
}

func TestConfigIsWrittenAsItIsRead(t *testing.T) {
	cfgs := loadLegacyConfig(t)
	data, err := json.Marshal(cfgs, runtime.JSONOptions)
	require.NoError(t, err)

	back, err := triage.Load(strings.NewReader(string(data)))
	require.NoError(t, err)
	again, err := json.Marshal(back, runtime.JSONOptions)
	require.NoError(t, err)
	assert.JSONEq(t, string(data), string(again))

	// Spot checks of the written form: it is the legacy shape with everything spelled out.
	var written []map[string]any
	require.NoError(t, json.Unmarshal(data, &written))
	vulnerability := written[0]
	assert.Equal(t, "component", vulnerability["default_scope"])
	assert.Equal(t, map[string]any{"enabled": false}, vulnerability["reuse_discovery_date"], "max_reuse_time is accepted and dropped")
	assert.Equal(t, map[string]any{"enable_assignees": false}, vulnerability["issues"])
	medium := vulnerability["categorisations"].([]any)[1].(map[string]any)
	assert.Equal(t, "7776000s", medium["allowed_processing_time"], "a duration is written so that it reads back the same")
	assert.Equal(t, []any{"manual", "automatic"}, medium["rescoring"])
	none := vulnerability["categorisations"].([]any)[0].(map[string]any)
	assert.Nil(t, none["allowed_processing_time"])
	assert.Nil(t, none["selector"])
	assert.Equal(t, []any{"manual"}, none["rescoring"])
	ruleSet := vulnerability["rescoring_ruleset"].(map[string]any)
	assert.Equal(t, "set-to-NONE", ruleSet["operations"].(map[string]any)["not-exploitable"])
	assert.Equal(t, map[string]any{"order": []any{"CRITICAL", "MEDIUM", "NONE"}, "value": float64(1)}, ruleSet["operations"].(map[string]any)["reduce"])
	assert.Nil(t, written[1]["filter"])
	assert.Nil(t, written[1]["rescoring_ruleset"])
}

// TestMarshalFeatures pins the form the legacy /features route emits: the user interface
// computes with the allowed processing time as a number of seconds.
func TestMarshalFeatures(t *testing.T) {
	data, err := triage.MarshalFeatures(triage.DefaultConfig())
	require.NoError(t, err)

	var written []map[string]any
	require.NoError(t, json.Unmarshal(data, &written))
	require.Len(t, written, 2)
	times := map[string]any{}
	for _, c := range written[0]["categorisations"].([]any) {
		times[c.(map[string]any)["id"].(string)] = c.(map[string]any)["allowed_processing_time"]
	}
	assert.Equal(t, map[string]any{
		"NONE":     nil,
		"postpone": "input",
		"LOW":      float64(120 * day),
		"MEDIUM":   float64(90 * day),
		"HIGH":     float64(30 * day),
		"CRITICAL": float64(30 * day),
	}, times)

	empty, err := triage.MarshalFeatures(nil)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(empty))

	// The form is for the user interface. Reading it as a configuration would turn
	// seconds into days, so it is rejected instead.
	_, err = triage.Load(strings.NewReader(string(data)))
	require.ErrorContains(t, err, `for a number of seconds write "10368000s"`)
}
