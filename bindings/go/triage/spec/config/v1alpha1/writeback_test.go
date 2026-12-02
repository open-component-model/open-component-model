package v1alpha1_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
	triagespec "ocm.software/open-component-model/bindings/go/triage/spec/config/v1alpha1"
)

const (
	configHead = "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: triage.config.ocm.software/v1alpha1"

	customWriteback = `
    writeback:
      - source: blackduck
        open: NEW
        statuses: {NONE: NOT_AFFECTED}
      - source: bdba
        open: ""
        statuses: {NONE: not_affected}
`
)

func TestLookupConfigReadsWriteback(t *testing.T) {
	cfg, err := lookup(t, configHead+customFindings+customExternal+customWriteback)
	require.NoError(t, err)

	sources, err := cfg.WritebackSources()
	require.NoError(t, err)
	assert.Equal(t, []triage.WritebackSource{
		{Source: "blackduck", Open: "NEW", Statuses: map[string]string{"NONE": "NOT_AFFECTED"}},
		{Source: "bdba", Statuses: map[string]string{"NONE": "not_affected"}},
	}, sources)

	policy, err := cfg.Policy()
	require.NoError(t, err)
	require.Len(t, policy.Writeback, 2)
	assert.Equal(t, "bdba", policy.Writeback[0].Source, "ordered by source in the policy")
	state, ok := policy.WritebackFor("blackduck", []triage.WritebackUsage{{EffectiveSeverity: "NONE", RescoringID: "r"}})
	require.True(t, ok)
	assert.Equal(t, "NOT_AFFECTED", state.Status)

	without, err := lookup(t, configHead+customFindings+customExternal)
	require.NoError(t, err)
	plain, err := without.Policy()
	require.NoError(t, err)
	assert.NotEqual(t, plain.Hash, policy.Hash, "the sources are part of what is proposed")
	assert.Empty(t, plain.Writeback, "nothing is written back unless it is configured")

	t.Run("it survives a round trip and a deep copy", func(t *testing.T) {
		data, err := json.Marshal(cfg, runtime.JSONOptions)
		require.NoError(t, err)
		var back triagespec.Config
		require.NoError(t, json.Unmarshal(data, &back))
		got, err := back.Policy()
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, got.Hash)

		clone := cfg.DeepCopy()
		clone.Writeback[0] = ' '
		assert.NotEqual(t, cfg.Writeback[0], clone.Writeback[0], "a deep copy shares nothing")
	})
}

func TestLookupConfigRejectsWriteback(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "sources that are not a list",
			yaml:    configHead + customFindings + "    writeback: {source: blackduck}\n",
			wantErr: "invalid writeback",
		},
		{
			name:    "a source without name",
			yaml:    configHead + customFindings + "    writeback:\n      - open: NEW\n",
			wantErr: "writeback source without source",
		},
		{
			name:    "a decision mapped to the status for undecided",
			yaml:    configHead + customFindings + "    writeback:\n      - source: blackduck\n        open: NEW\n        statuses: {NONE: NEW}\n",
			wantErr: `mapped to "NEW", the status of a finding nobody decided about`,
		},
		{
			name:    "a decision for a categorisation the findings do not have",
			yaml:    configHead + customFindings + "    writeback:\n      - source: blackduck\n        open: NEW\n        statuses: {LOW: NOT_AFFECTED}\n",
			wantErr: `"LOW" is no categorisation of a finding configuration of the policy`,
		},
		{
			name:    "the same source twice",
			yaml:    configHead + customFindings + "    writeback:\n      - source: a\n      - source: a\n",
			wantErr: `more than one writeback source "a"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := lookup(t, tt.yaml)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestMergeWriteback(t *testing.T) {
	writeback := func(source string) *triagespec.Config {
		return &triagespec.Config{Writeback: []byte(`[{"source":"` + source + `","open":"NEW"}]`)}
	}
	merged := triagespec.Merge(writeback("a"), &triagespec.Config{External: []byte(`[{"source":"x"}]`)}, writeback("b"), &triagespec.Config{Writeback: []byte(`[]`)})
	sources, err := merged.WritebackSources()
	require.NoError(t, err)
	require.Len(t, sources, 1, "the last config with sources wins as a whole")
	assert.Equal(t, "b", sources[0].Source)
	external, err := merged.ExternalAssessments()
	require.NoError(t, err)
	assert.Len(t, external, 1, "and the other lists are merged independently of it")

	assert.Empty(t, triagespec.Merge().Writeback)
}
