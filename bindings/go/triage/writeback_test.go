package triage_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func blackDuckWriteback() triage.WritebackSource {
	return triage.WritebackSource{
		Source:   "blackduck",
		Open:     "NEW",
		Statuses: map[string]string{"NONE": "NOT_AFFECTED", "MEDIUM": "MITIGATED", "BLOCKER": "MITIGATED"},
	}
}

// bdbaWriteback is the entry of a source whose undecided state is no triage at all.
func bdbaWriteback() triage.WritebackSource {
	return triage.WritebackSource{Source: "bdba", Statuses: map[string]string{"NONE": "not_affected"}}
}

func writebackPolicy(t *testing.T, sources ...triage.WritebackSource) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(loadLegacyConfig(t), nil, triage.WithWriteback(sources...))
	require.NoError(t, err)
	return policy
}

// TestWritebackFor is the rule of what a source is to hold for a finding: a decision
// only when every usage of the artifact has the finding decided the same way.
func TestWritebackFor(t *testing.T) {
	policy := writebackPolicy(t, blackDuckWriteback(), bdbaWriteback())
	const (
		first  = "0b0f6e7a-3d0b-4d0f-9d6f-2f0b6f1c7a11"
		second = "9a5b7c2d-1e3f-4a6b-8c7d-0e1f2a3b4c5d"
	)
	decided := func(severity, rescoring, comment string) triage.WritebackUsage {
		return triage.WritebackUsage{EffectiveSeverity: severity, RescoringID: rescoring, RescoringComment: comment}
	}
	undecided := triage.WritebackState{Status: "NEW"}
	generic := "[ODG] decided in Open Delivery Gear"

	tests := []struct {
		name   string
		source string
		usages []triage.WritebackUsage
		want   triage.WritebackState
	}{
		{
			name:   "no usage of the artifact",
			source: "blackduck",
			want:   undecided,
		},
		{
			name:   "the one usage decided",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable")},
			want:   triage.WritebackState{Status: "NOT_AFFECTED", Comment: "[ODG] rescoring " + first + ": not reachable", Decided: true},
		},
		{
			name:   "every usage decided by one and the same rescoring",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable"), decided("NONE", first, "not reachable"), decided("NONE", first, "not reachable")},
			want:   triage.WritebackState{Status: "NOT_AFFECTED", Comment: "[ODG] rescoring " + first + ": not reachable", Decided: true},
		},
		{
			name:   "a rescoring without comment",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "")},
			want:   triage.WritebackState{Status: "NOT_AFFECTED", Comment: "[ODG] rescoring " + first, Decided: true},
		},
		{
			name:   "every usage decided the same way by different rescorings: nothing of any of them is said",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "tenant a: not reachable"), decided("NONE", second, "tenant b: no network")},
			want:   triage.WritebackState{Status: "NOT_AFFECTED", Comment: generic, Decided: true},
		},
		{
			name:   "different rescorings that say the same comment are still different rescorings",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "same words"), decided("NONE", second, "same words")},
			want:   triage.WritebackState{Status: "NOT_AFFECTED", Comment: generic, Decided: true},
		},
		{
			name:   "different categorisations that map to the same status are one decision",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("MEDIUM", first, "a"), decided("BLOCKER", second, "b")},
			want:   triage.WritebackState{Status: "MITIGATED", Comment: generic, Decided: true},
		},
		{
			name:   "one usage is not decided",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable"), {EffectiveSeverity: "CRITICAL"}},
			want:   undecided,
		},
		{
			name:   "the undecided usage comes first",
			source: "blackduck",
			usages: []triage.WritebackUsage{{EffectiveSeverity: "CRITICAL"}, decided("NONE", first, "not reachable")},
			want:   undecided,
		},
		{
			name:   "one usage has no open assessment of the finding",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable"), {}},
			want:   undecided,
		},
		{
			name: "one usage has the value of the decision from what the source itself says: that is no decision to write back",
			// The effective categorisation is the mapped one, by an accepted external
			// assessment and not by a rescoring.
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable"), {EffectiveSeverity: "NONE"}},
			want:   undecided,
		},
		{
			name:   "the only usage is decided by what the source itself says",
			source: "blackduck",
			usages: []triage.WritebackUsage{{EffectiveSeverity: "NONE"}},
			want:   undecided,
		},
		{
			name:   "the usages are decided differently",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "a"), decided("MEDIUM", second, "b")},
			want:   undecided,
		},
		{
			name:   "one rescoring, and still two statuses",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "a"), decided("MEDIUM", first, "a")},
			want:   undecided,
		},
		{
			name:   "a decision the policy maps to nothing",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("CRITICAL", first, "it is that bad")},
			want:   undecided,
		},
		{
			name:   "one of two decisions is mapped to nothing",
			source: "blackduck",
			usages: []triage.WritebackUsage{decided("NONE", first, "a"), decided("CRITICAL", second, "b")},
			want:   undecided,
		},
		{
			name:   "a source whose undecided state is no triage: decided",
			source: "bdba",
			usages: []triage.WritebackUsage{decided("NONE", first, "not reachable")},
			want:   triage.WritebackState{Status: "not_affected", Comment: "[ODG] rescoring " + first + ": not reachable", Decided: true},
		},
		{
			name:   "a source whose undecided state is no triage: undecided",
			source: "bdba",
			usages: []triage.WritebackUsage{decided("MEDIUM", first, "mapped for blackduck only")},
			want:   triage.WritebackState{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := policy.WritebackFor(tt.source, tt.usages)
			require.True(t, ok, "the policy has an entry for the source")
			assert.Equal(t, tt.want, got)
			if got.Decided {
				assert.Contains(t, got.Comment, scan.WrittenAssessmentPrefix+" ", "a written state is marked as written back")
			} else {
				assert.Empty(t, got.Comment)
			}

			// Only which assessments there are counts: neither their order nor how many
			// usages have each.
			repeated := append(append([]triage.WritebackUsage{}, tt.usages...), tt.usages...)
			again, _ := policy.WritebackFor(tt.source, repeated)
			assert.Equal(t, got, again, "every usage given twice")
			reversed := append([]triage.WritebackUsage{}, tt.usages...)
			for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
				reversed[i], reversed[j] = reversed[j], reversed[i]
			}
			again, _ = policy.WritebackFor(tt.source, reversed)
			assert.Equal(t, got.Status, again.Status, "the usages in another order")
			assert.Equal(t, got.Decided, again.Decided)
		})
	}

	t.Run("a source the policy has no entry for", func(t *testing.T) {
		got, ok := policy.WritebackFor("trivy", []triage.WritebackUsage{decided("NONE", first, "a")})
		assert.False(t, ok, "nothing is written to it")
		assert.Zero(t, got)
		_, ok = policy.WritebackSourceFor("trivy")
		assert.False(t, ok)
	})

	t.Run("a policy without write-back", func(t *testing.T) {
		plain, err := triage.NewPolicy(loadLegacyConfig(t), nil)
		require.NoError(t, err)
		_, ok := plain.WritebackFor("blackduck", []triage.WritebackUsage{decided("NONE", first, "a")})
		assert.False(t, ok)
	})
}

func TestWritebackIsPartOfThePolicy(t *testing.T) {
	plain, err := triage.NewPolicy(loadLegacyConfig(t), nil)
	require.NoError(t, err)

	t.Run("a policy without it is the policy it was before there was write-back", func(t *testing.T) {
		for name, opts := range map[string][]triage.PolicyOption{
			"no option":                     nil,
			"the option without any source": {triage.WithWriteback()},
		} {
			policy, err := triage.NewPolicy(loadLegacyConfig(t), nil, opts...)
			require.NoError(t, err, name)
			assert.Equal(t, plain.Hash, policy.Hash, name)
			assert.Empty(t, policy.Writeback, name)
			data, err := policy.JSON()
			require.NoError(t, err)
			var document map[string]any
			require.NoError(t, json.Unmarshal(data, &document))
			assert.NotContains(t, document, "writeback", name)
			assert.Len(t, document, 2, name)
		}

		// The policy of the built-in configuration keeps the hash it is pinned with.
		builtIn, err := triage.NewPolicy(triage.DefaultConfig(), nil, triage.WithWriteback())
		require.NoError(t, err)
		assert.Equal(t, defaultPolicyHash, builtIn.Hash)
		assert.Empty(t, builtIn.Writeback, "there are no built-in write-back sources")
	})

	policy := writebackPolicy(t, blackDuckWriteback(), bdbaWriteback())
	t.Run("the entries are part of the document and of the hash", func(t *testing.T) {
		assert.NotEqual(t, plain.Hash, policy.Hash)
		data, err := policy.JSON()
		require.NoError(t, err)
		var document struct {
			Writeback []map[string]any `json:"writeback"`
		}
		require.NoError(t, json.Unmarshal(data, &document))
		require.Len(t, document.Writeback, 2)
		assert.Equal(t, map[string]any{"source": "bdba", "open": "", "statuses": map[string]any{"NONE": "not_affected"}}, document.Writeback[0],
			"ordered by source; the status of a finding nobody decided about is spelled out, also when it is the empty one")
		assert.Equal(t, "blackduck", document.Writeback[1]["source"])

		hash, err := triage.Hash(loadLegacyConfig(t), nil, triage.WithWriteback(blackDuckWriteback(), bdbaWriteback()))
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, hash)
	})

	t.Run("in whatever order the sources are given", func(t *testing.T) {
		reordered := writebackPolicy(t, bdbaWriteback(), blackDuckWriteback())
		assert.Equal(t, policy.Hash, reordered.Hash)
		split, err := triage.NewPolicy(loadLegacyConfig(t), nil, triage.WithWriteback(bdbaWriteback()), triage.WithWriteback(blackDuckWriteback()))
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, split.Hash)
	})

	t.Run("stored and read again", func(t *testing.T) {
		data, err := policy.JSON()
		require.NoError(t, err)
		back, err := triage.ParsePolicy(data)
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, back.Hash)
		assert.Equal(t, policy.Writeback, back.Writeback)
		got, ok := back.WritebackFor("blackduck", []triage.WritebackUsage{{EffectiveSeverity: "NONE", RescoringID: "r"}})
		require.True(t, ok)
		assert.Equal(t, "NOT_AFFECTED", got.Status)

		var tree any
		require.NoError(t, json.Unmarshal(data, &tree))
		reordered, err := triage.ParsePolicy(reorder(t, tree))
		require.NoError(t, err)
		assert.Equal(t, policy.Hash, reordered.Hash, "with the members of every object in another order")
	})

	t.Run("every part of an entry changes the hash", func(t *testing.T) {
		seen := map[string]string{plain.Hash: "no write-back", policy.Hash: "both sources"}
		for name, change := range map[string]func(s *triage.WritebackSource){
			"another status for undecided":  func(s *triage.WritebackSource) { s.Open = "NEEDS_REVIEW" },
			"another status for a decision": func(s *triage.WritebackSource) { s.Statuses["NONE"] = "IGNORED" },
			"a decision less":               func(s *triage.WritebackSource) { delete(s.Statuses, "MEDIUM") },
			"another source":                func(s *triage.WritebackSource) { s.Source = "blackduck-eu" },
			"no decisions at all":           func(s *triage.WritebackSource) { s.Statuses = nil },
		} {
			source := blackDuckWriteback()
			change(&source)
			changed := writebackPolicy(t, source, bdbaWriteback())
			if other, ok := seen[changed.Hash]; ok {
				t.Fatalf("%s: same hash as %s", name, other)
			}
			seen[changed.Hash] = name
		}
	})

	t.Run("the policy shares nothing with the sources it was made of", func(t *testing.T) {
		source := blackDuckWriteback()
		shared := writebackPolicy(t, source, bdbaWriteback())
		source.Statuses["NONE"] = "IGNORED"
		got, _ := shared.WritebackFor("blackduck", []triage.WritebackUsage{{EffectiveSeverity: "NONE", RescoringID: "r"}})
		assert.Equal(t, "NOT_AFFECTED", got.Status)
	})
}

func TestWritebackIsValidated(t *testing.T) {
	tests := []struct {
		name    string
		sources []triage.WritebackSource
		wantErr string
	}{
		{
			name:    "an entry without source",
			sources: []triage.WritebackSource{{Open: "NEW"}},
			wantErr: "writeback source without source",
		},
		{
			name:    "two entries for one source",
			sources: []triage.WritebackSource{blackDuckWriteback(), {Source: "blackduck", Open: "NEW"}},
			wantErr: `more than one writeback source "blackduck"`,
		},
		{
			name:    "a decision for a categorisation the policy does not have",
			sources: []triage.WritebackSource{{Source: "blackduck", Open: "NEW", Statuses: map[string]string{"WONTFIX": "IGNORED"}}},
			wantErr: `writeback source "blackduck": "WONTFIX" is no categorisation of a finding configuration of the policy`,
		},
		{
			name:    "a decision mapped to the status of a finding nobody decided about",
			sources: []triage.WritebackSource{{Source: "blackduck", Open: "NEW", Statuses: map[string]string{"NONE": "NEW"}}},
			wantErr: `writeback source "blackduck": categorisation "NONE": mapped to "NEW", the status of a finding nobody decided about (open)`,
		},
		{
			name:    "a decision mapped to no status",
			sources: []triage.WritebackSource{{Source: "bdba", Statuses: map[string]string{"NONE": ""}}},
			wantErr: `writeback source "bdba": categorisation "NONE": mapped to no status`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := triage.NewPolicy(loadLegacyConfig(t), nil, triage.WithWriteback(tt.sources...))
			require.ErrorContains(t, err, "invalid triage policy")
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("a stored policy is held to the same", func(t *testing.T) {
		_, err := triage.ParsePolicy([]byte(`{
			"findings": [{"type": "finding/custom", "categorisations": [{"id": "OK", "value": 0}]}],
			"external_assessments": [],
			"writeback": [{"source": "other", "open": "todo", "statuses": {"DONE": "done"}}]
		}`))
		require.ErrorContains(t, err, `"DONE" is no categorisation of a finding configuration of the policy`)

		policy, err := triage.ParsePolicy([]byte(`{
			"findings": [{"type": "finding/custom", "categorisations": [{"id": "OK", "value": 0}]}],
			"external_assessments": [],
			"writeback": [{"source": "other", "statuses": {"OK": "done"}}]
		}`))
		require.NoError(t, err)
		require.Len(t, policy.Writeback, 1)
		assert.Empty(t, policy.Writeback[0].Open, "an entry that does not name the status for undecided has the empty one")
	})

	t.Run("an entry without decisions is one: the source is only ever set back", func(t *testing.T) {
		policy := writebackPolicy(t, triage.WritebackSource{Source: "blackduck", Open: "NEW"})
		got, ok := policy.WritebackFor("blackduck", []triage.WritebackUsage{{EffectiveSeverity: "NONE", RescoringID: "r"}})
		require.True(t, ok)
		assert.Equal(t, triage.WritebackState{Status: "NEW"}, got)
	})
}
