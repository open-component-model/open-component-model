package triage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"

	"ocm.software/open-component-model/bindings/go/scan"
)

// FilterSemantics says what a matching ResourceFilter means.
type FilterSemantics string

const (
	// FilterInclude restricts a finding type to the resources that match.
	FilterInclude FilterSemantics = "include"
	// FilterExclude keeps a finding type away from the resources that match.
	FilterExclude FilterSemantics = "exclude"
)

// artefactKindAny is the fourth artefact kind of odg-core, "artefact". It is accepted in
// a filter; no scan.Resource is of that kind.
const artefactKindAny = "artefact"

// StringList is a list of strings. In a configuration it may be written as a single
// string or as a list; it is written back as a list.
type StringList []string

// UnmarshalJSONFrom reads a single string, a list of strings or null.
func (l *StringList) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	list, err := unmarshalOneOrMany[string](dec)
	*l = list
	return err
}

// ExtraIdentityList is a list of extra identities. In a configuration it may be written
// as a single object or as a list; it is written back as a list.
type ExtraIdentityList []map[string]string

// UnmarshalJSONFrom reads a single extra identity, a list of them or null.
func (l *ExtraIdentityList) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == '{' {
		var one map[string]string
		if err := json.UnmarshalDecode(dec, &one); err != nil {
			return err
		}
		*l = ExtraIdentityList{one}
		return nil
	}
	var many []map[string]string
	if err := json.UnmarshalDecode(dec, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

// ResourceFilter selects resources by their coordinates. Its JSON form is the one of a
// filter in odg-core's findings configuration.
//
// Every string member is a list of regular expressions; a value matches when one of them
// matches it as a whole, ignoring letter case. A member that is not set matches
// everything. A resource whose value is empty matches a set member of an include filter,
// and does not match one of an exclude filter. All set members have to match.
type ResourceFilter struct {
	// Semantics is FilterInclude or FilterExclude.
	Semantics FilterSemantics `json:"semantics"`
	// Name describes the filter. It has no effect.
	Name string `json:"name,omitempty"`
	// ComponentName matches the component name.
	ComponentName StringList `json:"component_name"`
	// ComponentVersion matches the component version.
	ComponentVersion StringList `json:"component_version"`
	// ArtefactKind lists the artefact kinds the filter is for: "resource", "source" or
	// "runtime" (scan.Resource.EffectiveKind). These are literals, not regular
	// expressions.
	ArtefactKind StringList `json:"artefact_kind"`
	// ArtefactName matches the resource name.
	ArtefactName StringList `json:"artefact_name"`
	// ArtefactVersion matches the resource version.
	ArtefactVersion StringList `json:"artefact_version"`
	// ArtefactType matches the resource type.
	ArtefactType StringList `json:"artefact_type"`
	// ArtefactExtraID lists extra identities. A resource matches when its extra identity
	// equals one of them.
	ArtefactExtraID ExtraIdentityList `json:"artefact_extra_id"`

	// compiled is the filter prepared for matching, set by FindingConfig.Validate.
	compiled *compiledFilter
}

type compiledFilter struct {
	componentName    []*regexp.Regexp
	componentVersion []*regexp.Regexp
	artefactName     []*regexp.Regexp
	artefactVersion  []*regexp.Regexp
	artefactType     []*regexp.Regexp
	// extraIDs are the extra identities, normalised with their version.
	extraIDs []string
}

// compile validates the filter and prepares it for matching.
func (f *ResourceFilter) compile() error {
	compiled, err := f.buildCompiledFilter()
	if err != nil {
		return err
	}
	f.compiled = compiled
	return nil
}

func (f *ResourceFilter) buildCompiledFilter() (*compiledFilter, error) {
	if f.Semantics != FilterInclude && f.Semantics != FilterExclude {
		return nil, fmt.Errorf("unknown semantics %q, must be %q or %q", f.Semantics, FilterInclude, FilterExclude)
	}
	for _, kind := range f.ArtefactKind {
		// "artefact" is a kind odg-core knows and nothing here is of.
		if kind != artefactKindAny && (kind == "" || !scan.ValidKind(kind)) {
			return nil, fmt.Errorf("artefact_kind: unknown kind %q, must be one of %q, %q, %q, %q",
				kind, artefactKindAny, scan.KindResource, scan.KindRuntime, scan.KindSource)
		}
	}
	compiled := &compiledFilter{}
	for _, member := range []struct {
		name     string
		patterns []string
		into     *[]*regexp.Regexp
	}{
		{"component_name", f.ComponentName, &compiled.componentName},
		{"component_version", f.ComponentVersion, &compiled.componentVersion},
		{"artefact_name", f.ArtefactName, &compiled.artefactName},
		{"artefact_version", f.ArtefactVersion, &compiled.artefactVersion},
		{"artefact_type", f.ArtefactType, &compiled.artefactType},
	} {
		patterns, err := compilePatterns(member.patterns)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", member.name, err)
		}
		*member.into = patterns
	}
	for _, id := range f.ArtefactExtraID {
		compiled.extraIDs = append(compiled.extraIDs, scan.NormaliseExtraIdentity(id, false))
	}
	return compiled, nil
}

// lazyExtraID is the normalised extra identity of a resource, built when first asked for.
type lazyExtraID struct {
	value string
	built bool
}

func (l *lazyExtraID) normalisedFor(res *scan.Resource) string {
	if !l.built {
		l.value = scan.NormaliseExtraIdentity(res.ExtraIdentity, false)
		l.built = true
	}
	return l.value
}

// matches reports whether the filter matches the resource, whatever its semantics.
func (f *ResourceFilter) matches(res *scan.Resource, extraID *lazyExtraID) bool {
	compiled := f.compiled
	if compiled == nil {
		// Not validated: a filter that is invalid matches nothing.
		var err error
		if compiled, err = f.buildCompiledFilter(); err != nil {
			return false
		}
	}
	// A resource without a value is not excluded because of a pattern that would match
	// the empty string, and it is not kept out by an include filter either.
	emptyMatches := f.Semantics == FilterInclude
	if !matchesAny(compiled.componentName, res.ComponentName, emptyMatches) ||
		!matchesAny(compiled.componentVersion, res.ComponentVersion, emptyMatches) {
		return false
	}
	if len(f.ArtefactKind) > 0 && !slices.Contains(f.ArtefactKind, res.EffectiveKind()) {
		return false
	}
	if !matchesAny(compiled.artefactName, res.Name, emptyMatches) ||
		!matchesAny(compiled.artefactVersion, res.Version, emptyMatches) ||
		!matchesAny(compiled.artefactType, res.Type, emptyMatches) {
		return false
	}
	if len(compiled.extraIDs) > 0 && !slices.Contains(compiled.extraIDs, extraID.normalisedFor(res)) {
		return false
	}
	return true
}

func matchesAny(patterns []*regexp.Regexp, value string, emptyMatches bool) bool {
	if len(patterns) == 0 {
		return true
	}
	if value == "" {
		return emptyMatches
	}
	for _, pattern := range patterns {
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}
