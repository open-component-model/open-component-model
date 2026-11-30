package triage_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// configWithFilter returns a finding configuration with the given filter, written in
// the legacy format.
func configWithFilter(t *testing.T, filter string) triage.FindingConfig {
	t.Helper()
	cfgs, err := triage.Load(strings.NewReader(
		"- type: finding/sast\n  categorisations:\n    - {id: NONE, display_name: None, value: 0}\n  filter:\n" + filter))
	require.NoError(t, err)
	return cfgs[0]
}

// kind returns the resource as an artefact of the given kind.
func kind(res scan.Resource, artefactKind string) scan.Resource {
	res.Kind = artefactKind
	return res
}

func TestFilterMatching(t *testing.T) {
	image := scan.Resource{
		ComponentName:    "github.com/org/comp",
		ComponentVersion: "1.0.0",
		Name:             "my-image",
		Version:          "1.2.3",
		Type:             "ociImage",
		ExtraIdentity:    map[string]string{"architecture": "amd64", "os": "linux"},
	}
	tests := []struct {
		name   string
		filter string
		res    scan.Resource
		want   bool
	}{
		{name: "no filter allows everything", filter: "    []\n", res: image, want: true},
		{name: "include matches", filter: "    - {semantics: include, artefact_name: my-image}\n", res: image, want: true},
		{name: "include does not match", filter: "    - {semantics: include, artefact_name: other-image}\n", res: image, want: false},
		{name: "exclude matches", filter: "    - {semantics: exclude, artefact_name: my-image}\n", res: image, want: false},
		{name: "exclude does not match", filter: "    - {semantics: exclude, artefact_name: skip-me}\n", res: image, want: true},
		{
			name:   "included and not excluded",
			filter: "    - {semantics: include, component_name: 'github.com/org/.*'}\n    - {semantics: exclude, artefact_name: skip-me}\n",
			res:    image, want: true,
		},
		{
			name:   "included but excluded",
			filter: "    - {semantics: include, component_name: 'github.com/org/.*'}\n    - {semantics: exclude, artefact_name: my-image}\n",
			res:    image, want: false,
		},
		{
			name:   "outside every include filter",
			filter: "    - {semantics: include, component_name: 'github.com/other/.*'}\n    - {semantics: exclude, artefact_name: skip-me}\n",
			res:    image, want: false,
		},
		{name: "one of several include filters is enough", filter: "    - {semantics: include, artefact_name: a}\n    - {semantics: include, artefact_name: my-image}\n", res: image, want: true},
		{name: "a pattern has to match the whole value", filter: "    - {semantics: include, artefact_name: my}\n", res: image, want: false},
		{name: "letter case is ignored", filter: "    - {semantics: include, artefact_name: MY-IMAGE, artefact_type: ociimage}\n", res: image, want: true},
		{name: "a list of patterns: one is enough", filter: "    - {semantics: include, artefact_name: [a, 'my-.*']}\n", res: image, want: true},
		{name: "all members have to match", filter: "    - {semantics: include, artefact_name: my-image, artefact_type: blob}\n", res: image, want: false},
		{name: "the component version is matched", filter: "    - {semantics: include, component_version: '1\\..*'}\n", res: image, want: true},
		{name: "the component version does not match", filter: "    - {semantics: include, component_version: '2\\..*'}\n", res: image, want: false},
		{name: "the resource version is matched", filter: "    - {semantics: exclude, artefact_version: '1\\.2\\.3'}\n", res: image, want: false},
		{name: "every resource is of the kind resource", filter: "    - {semantics: include, artefact_kind: resource}\n", res: image, want: true},
		{name: "a filter for sources matches no resource", filter: "    - {semantics: include, artefact_kind: source}\n", res: image, want: false},
		{name: "a filter for sources matches a source", filter: "    - {semantics: include, artefact_kind: source}\n", res: kind(image, scan.KindSource), want: true},
		{name: "a resource whose kind is spelled out", filter: "    - {semantics: include, artefact_kind: resource}\n", res: kind(image, scan.KindResource), want: true},
		{name: "a list of kinds", filter: "    - {semantics: include, artefact_kind: [source, runtime]}\n", res: kind(image, scan.KindRuntime), want: true},
		{name: "an exclude filter for sources excludes no resource", filter: "    - {semantics: exclude, artefact_kind: [source, runtime]}\n", res: image, want: true},
		{name: "an exclude filter for sources excludes a source", filter: "    - {semantics: exclude, artefact_kind: [source, runtime]}\n", res: kind(image, scan.KindSource), want: false},
		{name: "the kind odg-core calls artefact is accepted and nothing is of it", filter: "    - {semantics: include, artefact_kind: artefact}\n", res: image, want: false},
		{name: "the extra identity is compared as a whole", filter: "    - {semantics: include, artefact_extra_id: {os: linux, architecture: amd64}}\n", res: image, want: true},
		{name: "another extra identity", filter: "    - {semantics: include, artefact_extra_id: {os: linux, architecture: arm64}}\n", res: image, want: false},
		{name: "a list of extra identities", filter: "    - {semantics: include, artefact_extra_id: [{os: windows}, {architecture: amd64, os: linux}]}\n", res: image, want: true},
		{
			name:   "an empty value matches an include filter",
			filter: "    - {semantics: include, artefact_version: '1\\..*'}\n",
			res:    scan.Resource{ComponentName: "c", Name: "n", Type: "ociImage"}, want: true,
		},
		{
			name:   "an empty value does not match an exclude filter, even when the pattern would",
			filter: "    - {semantics: exclude, artefact_version: '.*'}\n",
			res:    scan.Resource{ComponentName: "c", Name: "n", Type: "ociImage"}, want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configWithFilter(t, tt.filter)
			assert.Equal(t, tt.want, cfg.Matches(tt.res))
		})
	}
}

func TestFilterWithoutFilterMatchesEverything(t *testing.T) {
	cfg := triage.DefaultConfig()[0]
	assert.True(t, cfg.Matches(scan.Resource{}))
}
