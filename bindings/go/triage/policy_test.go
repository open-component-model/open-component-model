package triage_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestNewPolicy(t *testing.T) {
	cfgs := loadLegacyConfig(t)
	policy, err := triage.NewPolicy(cfgs, nil)
	require.NoError(t, err)

	types := make([]scan.FindingType, 0, len(policy.Findings))
	for _, cfg := range policy.Findings {
		types = append(types, cfg.Type)
	}
	assert.Equal(t, []scan.FindingType{triage.FindingTypeLicense, triage.FindingTypeSAST, scan.FindingTypeVulnerability}, types, "ordered by type")
	assert.Equal(t, scan.FindingTypeVulnerability, cfgs[0].Type, "the argument keeps its order")

	assert.Equal(t, triage.DefaultExternalSources(), policy.External, "the built-in external sources are part of the policy")
	assert.Len(t, policy.Hash, 64)

	cfg, ok := policy.Config(triage.FindingTypeSAST)
	require.True(t, ok)
	assert.Equal(t, triage.FindingTypeSAST, cfg.Type)
	_, ok = policy.Config(triage.FindingTypeMalware)
	assert.False(t, ok)

	_, ok = policy.ExternalSourceFor("blackduck")
	assert.True(t, ok)
}

func TestNewPolicySharesNothingWithItsArguments(t *testing.T) {
	cfgs := loadLegacyConfig(t)
	external := triage.DefaultExternalSources()
	policy, err := triage.NewPolicy(cfgs, external)
	require.NoError(t, err)

	cfgs[0].Categorisations[2].Selector.CVEScoreRange.Min = 0
	cfgs[0].Filter[0].ArtefactName[0] = "changed"
	cfgs[0].RescoringRuleSet.Rules[0].Name = "changed"
	cfgs[0].Extra["issues"] = "changed"
	external[0].Statuses["NEW"] = triage.ExternalFixed
	external[0].Accept[0].Automated = true

	unchanged, err := triage.NewPolicy(loadLegacyConfig(t), nil)
	require.NoError(t, err)
	data, err := policy.JSON()
	require.NoError(t, err)
	want, err := unchanged.JSON()
	require.NoError(t, err)
	assert.Equal(t, string(want), string(data))
	assert.Equal(t, unchanged.Hash, policy.Hash)
}

func TestCategorisationDefaults(t *testing.T) {
	cfgs, err := triage.Load(strings.NewReader("- type: finding/custom\n  categorisations:\n    - {id: OK, value: 0}\n"))
	require.NoError(t, err)
	assert.Equal(t, "OK", cfgs[0].Categorisations[0].DisplayName, "a categorisation without display name is shown by its id")
}

func TestNewPolicyRejects(t *testing.T) {
	_, err := triage.NewPolicy([]triage.FindingConfig{{Type: scan.FindingTypeVulnerability}}, nil)
	require.ErrorContains(t, err, "invalid triage policy")
	require.ErrorContains(t, err, "there must be a categorisation with value 0")

	_, err = triage.NewPolicy(nil, []triage.ExternalSource{{Source: "x", Statuses: map[string]triage.ExternalMeaning{"A": "b"}}})
	require.ErrorContains(t, err, `unknown meaning "b"`)
}

// TestPolicyHashIsTheHashOfItsJSONForm says exactly what the hash covers.
func TestPolicyHashIsTheHashOfItsJSONForm(t *testing.T) {
	policy, err := triage.NewPolicy(loadLegacyConfig(t), nil)
	require.NoError(t, err)

	data, err := policy.JSON()
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	assert.Equal(t, hex.EncodeToString(sum[:]), policy.Hash)

	hash, err := triage.Hash(loadLegacyConfig(t), nil)
	require.NoError(t, err)
	assert.Equal(t, policy.Hash, hash)

	var document map[string]any
	require.NoError(t, json.Unmarshal(data, &document))
	assert.Len(t, document, 2)
	assert.Len(t, document["findings"], 3)
	assert.Len(t, document["external_assessments"], 2, "the built-in sources: bdba and blackduck")
}

func TestPolicyHashIsStable(t *testing.T) {
	policy, err := triage.NewPolicy(loadLegacyConfig(t), nil)
	require.NoError(t, err)

	t.Run("written and read again", func(t *testing.T) {
		data, err := policy.JSON()
		require.NoError(t, err)
		back, err := triage.ParsePolicy(data)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, back.Hash)

		again, err := back.JSON()
		require.NoError(t, err)
		assert.Equal(t, string(data), string(again))
	})

	t.Run("stored with the members of every object in another order", func(t *testing.T) {
		// A database that stores JSON as a tree gives the members back in its own order.
		data, err := policy.JSON()
		require.NoError(t, err)
		var tree any
		require.NoError(t, json.Unmarshal(data, &tree))
		back, err := triage.ParsePolicy(reorder(t, tree))
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, back.Hash)
	})

	t.Run("the finding configurations written and loaded again", func(t *testing.T) {
		data, err := policy.JSON()
		require.NoError(t, err)
		var parts map[string]any
		require.NoError(t, json.Unmarshal(data, &parts))
		findings := reorder(t, parts["findings"])
		cfgs, err := triage.Load(strings.NewReader(string(findings)))
		require.NoError(t, err)
		hash, err := triage.Hash(cfgs, nil)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, hash)
	})

	t.Run("the configurations in another order", func(t *testing.T) {
		cfgs := loadLegacyConfig(t)
		slices.Reverse(cfgs)
		hash, err := triage.Hash(cfgs, nil)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, hash)
	})

	t.Run("the built-in external sources given explicitly, with their accepted meanings in another order", func(t *testing.T) {
		external := triage.DefaultExternalSources()
		slices.Reverse(external[0].Accept)
		hash, err := triage.Hash(loadLegacyConfig(t), external)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, hash)
	})

	t.Run("the same configuration spelled differently", func(t *testing.T) {
		respelled := strings.NewReplacer(
			"allowed_processing_time: 90", `allowed_processing_time: "7776000 s"`,
			"allowed_processing_time: 30d", "allowed_processing_time: 30",
			"rescoring: manual", "rescoring: [manual]",
			"max: 10.0", "max: 10",
			"semantics: exclude\n      name: no-test-images", "name: no-test-images\n      semantics: exclude",
		).Replace(legacyConfig)
		require.NotEqual(t, legacyConfig, respelled)

		cfgs, err := triage.Load(strings.NewReader(respelled))
		require.NoError(t, err)
		hash, err := triage.Hash(cfgs, nil)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, hash)
	})
}

func TestPolicyHashIsSensitive(t *testing.T) {
	base, err := triage.Hash(loadLegacyConfig(t), nil)
	require.NoError(t, err)

	changes := []struct {
		name   string
		change func(cfgs []triage.FindingConfig, external *[]triage.ExternalSource)
	}{
		{name: "a processing time", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].Categorisations[2].AllowedProcessingTime = triage.APTSeconds(10 * day)
		}},
		{name: "a score range", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].Categorisations[2].Selector.CVEScoreRange.Min = 7.5
		}},
		{name: "the order of the categorisations", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			slices.Reverse(cfgs[0].Categorisations)
		}},
		{name: "a rescoring mode", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].Categorisations[2].Rescoring = triage.RescoringModes{triage.RescoringManual}
		}},
		{name: "a licence pattern", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[1].Categorisations[1].Selector.LicenseNames = []string{"GPL-.*"}
		}},
		{name: "a filter", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].Filter = cfgs[0].Filter[:1]
		}},
		{name: "a rule", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].RescoringRuleSet.Rules[0].Rules[0].CVEValues = []string{"AV:A", "AV:L"}
		}},
		{name: "an operation", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].RescoringRuleSet.Operations["reduce"] = triage.Operation{Order: []string{"CRITICAL", "MEDIUM", "NONE"}, Value: 2}
		}},
		{name: "the default scope", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].DefaultScope = triage.ScopeSingle
		}},
		{name: "the reuse of discovery dates", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[1].ReuseDiscoveryDate.Enabled = false
		}},
		{name: "a member that is not interpreted", change: func(cfgs []triage.FindingConfig, _ *[]triage.ExternalSource) {
			cfgs[0].Extra["sprint_assignment_offset"] = float64(0)
		}},
		{name: "one status mapping", change: func(_ []triage.FindingConfig, external *[]triage.ExternalSource) {
			*external = triage.DefaultExternalSources()
			(*external)[0].Statuses["DUPLICATE"] = triage.ExternalOpen
		}},
		{name: "an accepted meaning", change: func(_ []triage.FindingConfig, external *[]triage.ExternalSource) {
			*external = triage.DefaultExternalSources()
			(*external)[0].Accept = append((*external)[0].Accept, triage.ExternalAccept{Meaning: triage.ExternalSuppressed})
		}},
		{name: "whether automation is accepted", change: func(_ []triage.FindingConfig, external *[]triage.ExternalSource) {
			*external = triage.DefaultExternalSources()
			(*external)[0].Accept[0].Automated = true
		}},
		{name: "another external source", change: func(_ []triage.FindingConfig, external *[]triage.ExternalSource) {
			*external = []triage.ExternalSource{{Source: "other"}}
		}},
	}
	seen := map[string]string{base: "the unchanged policy"}
	for _, tt := range changes {
		t.Run(tt.name, func(t *testing.T) {
			cfgs := loadLegacyConfig(t)
			var external []triage.ExternalSource
			tt.change(cfgs, &external)
			hash, err := triage.Hash(cfgs, external)
			require.NoError(t, err)
			if other, ok := seen[hash]; ok {
				t.Fatalf("same hash as %s", other)
			}
			seen[hash] = tt.name
		})
	}
}

func TestParsePolicy(t *testing.T) {
	policy, err := triage.ParsePolicy([]byte(`{
		"findings": [{"type": "finding/custom", "categorisations": [{"id": "OK", "display_name": "ok", "value": 0, "allowed_processing_time": "86400s"}]}],
		"external_assessments": [{"source": "other", "statuses": {"DONE": "fixed"}, "accept": [{"meaning": "fixed", "automated": true}]}]
	}`))
	require.NoError(t, err)
	cfg, ok := policy.Config("finding/custom")
	require.True(t, ok)
	assert.Equal(t, triage.APTSeconds(day), cfg.Categorisations[0].AllowedProcessingTime)
	require.Len(t, policy.External, 1, "a stored policy is read as it is: nothing is added")
	assert.Equal(t, "other", policy.External[0].Source)

	_, err = triage.ParsePolicy([]byte(`{"findings": [{"categorisations": []}]}`))
	require.ErrorContains(t, err, "finding config without type")
	_, err = triage.ParsePolicy([]byte(`[]`))
	require.ErrorContains(t, err, "failed to decode triage policy")
	_, err = triage.ParsePolicy([]byte(`{"findings": [], "findings": []}`))
	require.Error(t, err, "a member given twice")
}

// defaultPolicyHash is the hash of the policy made of the built-in finding
// configurations and external sources, whose JSON form is testdata/default-policy.json.
//
// Both change when a built-in default changes. That is a new policy for everybody who
// runs with the defaults: it is proposed at the next start and has to be put in force.
// Change them here only together with such a decision.
const defaultPolicyHash = "815380980d0c1d80d910c490d8d6907be142105f8aaa5014b91ba59f3ef1697d"

func goldenDefaultPolicy(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "default-policy.json"))
	require.NoError(t, err)
	return bytes.TrimSpace(data)
}

func TestDefaultPolicyIsPinned(t *testing.T) {
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	data, err := policy.JSON()
	require.NoError(t, err)

	assert.Equal(t, string(goldenDefaultPolicy(t)), string(data), "the JSON form of the default policy")
	assert.Equal(t, defaultPolicyHash, policy.Hash)

	sum := sha256.Sum256(goldenDefaultPolicy(t))
	assert.Equal(t, defaultPolicyHash, hex.EncodeToString(sum[:]), "the hash is the SHA-256 of the JSON form")
}

// TestStoredPolicyKeepsItsHash: what was stored reads back with the hash it was stored
// under, whatever this version of the package would add to a new policy.
func TestStoredPolicyKeepsItsHash(t *testing.T) {
	t.Run("the default policy", func(t *testing.T) {
		policy, err := triage.ParsePolicy(goldenDefaultPolicy(t))
		require.NoError(t, err)
		assert.Equal(t, defaultPolicyHash, policy.Hash)
		data, err := policy.JSON()
		require.NoError(t, err)
		assert.Equal(t, string(goldenDefaultPolicy(t)), string(data))
	})

	t.Run("a policy stored without the entry for blackduck", func(t *testing.T) {
		var document map[string]any
		require.NoError(t, json.Unmarshal(goldenDefaultPolicy(t), &document))
		document["external_assessments"] = []any{}
		stored, err := json.Marshal(document, runtime.JSONOptions)
		require.NoError(t, err)

		policy, err := triage.ParsePolicy(stored)
		require.NoError(t, err)
		assert.Empty(t, policy.External, "the built-in source is not added to a stored policy")
		_, ok := policy.ExternalSourceFor("blackduck")
		assert.False(t, ok)
		assert.Nil(t, policy.ExternalFor("blackduck", sourceAssessment("NOT_AFFECTED", false)), "and its assessments are not read")
		assert.NotEqual(t, defaultPolicyHash, policy.Hash)

		sum := sha256.Sum256(stored)
		assert.Equal(t, hex.EncodeToString(sum[:]), policy.Hash, "the hash it was stored under")
		data, err := policy.JSON()
		require.NoError(t, err)
		assert.Equal(t, string(stored), string(data), "and it is written back as it was read")
	})

	t.Run("a policy stored by a version that knew fewer members and more", func(t *testing.T) {
		// No default_scope, no reuse_discovery_date, no display_name, and a member this
		// version does not know at the top level: none of it changes what is hashed.
		stored := []byte(`{"external_assessments":[],"findings":[{"categorisations":[{"id":"OK","value":0}],"type":"finding/custom"}],"later":{"added":true}}`)
		policy, err := triage.ParsePolicy(stored)
		require.NoError(t, err)
		sum := sha256.Sum256(stored)
		assert.Equal(t, hex.EncodeToString(sum[:]), policy.Hash)

		cfg, ok := policy.Config("finding/custom")
		require.True(t, ok)
		assert.Equal(t, triage.ScopeArtefact, cfg.DefaultScope, "what is not stored reads as its default")

		reformatted := []byte(`{ "later": {"added": true}, "findings": [ {"type": "finding/custom", "categorisations": [{"value": 0, "id": "OK"}]} ], "external_assessments": [] }`)
		again, err := triage.ParsePolicy(reformatted)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, again.Hash, "neither whitespace nor the order of members counts")
	})

	t.Run("a number a store spells differently", func(t *testing.T) {
		respelled := bytes.Replace(goldenDefaultPolicy(t), []byte(`"max":10,`), []byte(`"max":10.0,`), 1)
		require.NotEqual(t, string(goldenDefaultPolicy(t)), string(respelled))
		policy, err := triage.ParsePolicy(respelled)
		require.NoError(t, err)
		assert.Equal(t, defaultPolicyHash, policy.Hash)
	})
}

// reorder writes a decoded JSON value with the members of every object in the reverse
// of their alphabetical order.
func reorder(t *testing.T, value any) []byte {
	t.Helper()
	var b strings.Builder
	var write func(value any)
	write = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			names := make([]string, 0, len(v))
			for name := range v {
				names = append(names, name)
			}
			slices.Sort(names)
			slices.Reverse(names)
			b.WriteByte('{')
			for i, name := range names {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(quote(t, name))
				b.WriteByte(':')
				write(v[name])
			}
			b.WriteByte('}')
		case []any:
			b.WriteByte('[')
			for i, item := range v {
				if i > 0 {
					b.WriteByte(',')
				}
				write(item)
			}
			b.WriteByte(']')
		default:
			b.WriteString(quote(t, v))
		}
	}
	write(value)
	return []byte(b.String())
}

// quote writes a JSON scalar.
func quote(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value, runtime.JSONOptions)
	require.NoError(t, err)
	return string(data)
}
