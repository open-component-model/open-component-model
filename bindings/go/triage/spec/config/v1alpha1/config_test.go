package v1alpha1_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	triagespec "ocm.software/open-component-model/bindings/go/triage/spec/config/v1alpha1"
)

func lookup(t *testing.T, yaml string) (*triagespec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return triagespec.LookupConfig(&generic)
}

// builtInHash is the hash of the policy a configuration without anything proposes.
func builtInHash(t *testing.T) string {
	t.Helper()
	hash, err := triage.Hash(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	return hash
}

const customFindings = `
    findings:
      - type: finding/vulnerability
        categorisations:
          - {id: NONE, display_name: None, value: 0, rescoring: manual}
          - id: HIGH
            display_name: High
            value: 4
            allowed_processing_time: 30d
            rescoring: manual
            selector:
              cve_score_range: {min: 7.0, max: 10.0}
      - type: finding/license
        categorisations:
          - {id: OK, display_name: OK, value: 0}
          - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 0, selector: {license_names: ["GPL-.*"]}}
`

const customExternal = `
    external_assessments:
      - source: blackduck
        statuses: {NOT_AFFECTED: not_affected, IGNORED: suppressed}
        accept:
          - {meaning: suppressed, automated: true}
`

func TestLookupConfigWithoutConfiguration(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{name: "no entry", yaml: "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: http.config.ocm.software/v1alpha1\n"},
		{name: "an empty entry", yaml: "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software/v1alpha1\n"},
		{name: "empty lists", yaml: "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software\n    findings: []\n    external_assessments: []\n"},
		{name: "null lists", yaml: "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software\n    findings: ~\n    external_assessments: ~\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := lookup(t, tt.yaml)
			require.NoError(t, err)
			require.NotNil(t, cfg)
			assert.Equal(t, runtime.NewVersionedType(triagespec.ConfigType, triagespec.Version), cfg.Type)

			cfgs, err := cfg.FindingConfigs()
			require.NoError(t, err)
			require.Len(t, cfgs, 2, "the built-in finding configurations")
			assert.Equal(t, scan.FindingTypeVulnerability, cfgs[0].Type)
			assert.Equal(t, scan.FindingType("finding/sarif"), cfgs[1].Type)

			external, err := cfg.ExternalAssessments()
			require.NoError(t, err)
			assert.Empty(t, external)

			policy, err := cfg.Policy()
			require.NoError(t, err)
			assert.Equal(t, builtInHash(t), policy.Hash)
			assert.Equal(t, triage.DefaultExternalSources(), policy.External)
		})
	}

	t.Run("nil config", func(t *testing.T) {
		cfg, err := triagespec.LookupConfig(nil)
		require.NoError(t, err)
		policy, err := cfg.Policy()
		require.NoError(t, err)
		assert.Equal(t, builtInHash(t), policy.Hash)
	})

	t.Run("nil receiver", func(t *testing.T) {
		var cfg *triagespec.Config
		policy, err := cfg.Policy()
		require.NoError(t, err)
		assert.Equal(t, builtInHash(t), policy.Hash)
	})
}

func TestLookupConfigReadsAPolicy(t *testing.T) {
	cfg, err := lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software/v1alpha1"+customFindings+customExternal)
	require.NoError(t, err)

	cfgs, err := cfg.FindingConfigs()
	require.NoError(t, err)
	require.Len(t, cfgs, 2)
	assert.Equal(t, scan.FindingTypeVulnerability, cfgs[0].Type)
	assert.Equal(t, triage.APTSeconds(30*24*60*60), cfgs[0].Categorisations[1].AllowedProcessingTime)
	blocker, ok := cfgs[1].Categorise(map[string]any{"license": map[string]any{"name": "gpl-2.0-only"}})
	require.True(t, ok, "the configurations are ready for use")
	assert.Equal(t, "BLOCKER", blocker.ID)

	external, err := cfg.ExternalAssessments()
	require.NoError(t, err)
	assert.Equal(t, []triage.ExternalSource{{
		Source:   "blackduck",
		Statuses: map[string]triage.ExternalMeaning{"NOT_AFFECTED": triage.ExternalNotAffected, "IGNORED": triage.ExternalSuppressed},
		Accept:   []triage.ExternalAccept{{Meaning: triage.ExternalSuppressed, Automated: true}},
	}}, external)

	policy, err := cfg.Policy()
	require.NoError(t, err)
	assert.NotEqual(t, builtInHash(t), policy.Hash)
	require.Len(t, policy.External, 2, "the configured entry replaces the built-in one of its source; the built-in one of the other source stays")
	assert.Equal(t, "bdba", policy.External[0].Source)
	assert.Equal(t, external[0], policy.External[1])
	want, err := triage.NewPolicy(cfgs, external)
	require.NoError(t, err)
	assert.Equal(t, want.Hash, policy.Hash)
}

func TestLookupConfigRejects(t *testing.T) {
	const head = "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software/v1alpha1\n"
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "a shared configuration reference",
			yaml:    head + "    findings:\n      - type: finding/vulnerability\n        categorisations: {cfg_name: gardener, ref: {path: odg/defaults.yaml}}\n",
			wantErr: "shared cfg references are not supported; inline the categorisations",
		},
		{
			name:    "findings that are not a list",
			yaml:    head + "    findings: {type: finding/vulnerability}\n",
			wantErr: "invalid findings",
		},
		{
			name:    "an invalid finding configuration",
			yaml:    head + "    findings:\n      - type: finding/vulnerability\n        categorisations: [{id: HIGH, display_name: High, value: 4}]\n",
			wantErr: "there must be a categorisation with value 0",
		},
		{
			name:    "an external source with a meaning that does not exist",
			yaml:    head + "    external_assessments:\n      - source: blackduck\n        statuses: {IGNORED: gone}\n",
			wantErr: `unknown meaning "gone"`,
		},
		{
			name:    "external sources that are not a list",
			yaml:    head + "    external_assessments: {source: blackduck}\n",
			wantErr: "invalid external_assessments",
		},
		{
			name:    "the same external source twice",
			yaml:    head + "    external_assessments:\n      - source: a\n      - source: a\n",
			wantErr: `more than one external source "a"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := lookup(t, tt.yaml)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestMerge(t *testing.T) {
	findings := func(id string) *triagespec.Config {
		return &triagespec.Config{Findings: []byte(`[{"type":"finding/custom","categorisations":[{"id":"` + id + `","display_name":"x","value":0}]}]`)}
	}
	external := func(source string) *triagespec.Config {
		return &triagespec.Config{External: []byte(`[{"source":"` + source + `"}]`)}
	}
	firstID := func(t *testing.T, c *triagespec.Config) string {
		t.Helper()
		cfgs, err := c.FindingConfigs()
		require.NoError(t, err)
		return cfgs[0].Categorisations[0].ID
	}

	t.Run("no config", func(t *testing.T) {
		merged := triagespec.Merge()
		assert.Equal(t, runtime.NewVersionedType(triagespec.ConfigType, triagespec.Version), merged.Type)
		assert.Empty(t, merged.Findings)
		assert.Empty(t, merged.External)
	})

	t.Run("the last config with findings wins as a whole", func(t *testing.T) {
		merged := triagespec.Merge(findings("FIRST"), nil, findings("SECOND"), external("a"), &triagespec.Config{Findings: []byte(`[]`)})
		assert.Equal(t, "SECOND", firstID(t, merged))
		sources, err := merged.ExternalAssessments()
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, "a", sources[0].Source)
	})

	t.Run("findings and external sources are merged independently", func(t *testing.T) {
		merged := triagespec.Merge(external("a"), findings("ONLY"), external("b"))
		assert.Equal(t, "ONLY", firstID(t, merged))
		sources, err := merged.ExternalAssessments()
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, "b", sources[0].Source)
	})

	t.Run("later entries of a generic config win", func(t *testing.T) {
		cfg, err := lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n"+
			"  - type: triage.config.ocm.software/v1alpha1"+customFindings+
			"  - type: triage.config.ocm.software/v1alpha1"+customExternal+
			"  - type: triage.config.ocm.software\n    findings:\n      - type: finding/custom\n        categorisations: [{id: LAST, display_name: Last, value: 0}]\n")
		require.NoError(t, err)
		assert.Equal(t, "LAST", firstID(t, cfg))
		sources, err := cfg.ExternalAssessments()
		require.NoError(t, err)
		assert.Len(t, sources, 1)
	})
}

func TestConfigRoundTrip(t *testing.T) {
	cfg, err := lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software/v1alpha1"+customFindings+customExternal)
	require.NoError(t, err)
	want, err := cfg.Policy()
	require.NoError(t, err)

	data, err := json.Marshal(cfg, runtime.JSONOptions)
	require.NoError(t, err)
	var back triagespec.Config
	require.NoError(t, json.Unmarshal(data, &back))
	got, err := back.Policy()
	require.NoError(t, err)
	assert.Equal(t, want.Hash, got.Hash)

	clone := cfg.DeepCopy()
	clone.Findings[0] = ' '
	assert.NotEqual(t, cfg.Findings[0], clone.Findings[0], "a deep copy shares nothing")

	assert.NotEmpty(t, triagespec.Config{}.JSONSchema())
	require.NoError(t, cfg.Validate())
}
