package triage

import (
	"ocm.software/open-component-model/bindings/go/scan"
)

// Scope says how widely a rescoring applies. The names are the ones odg-core uses.
type Scope string

const (
	// ScopeGlobal applies to every resource.
	ScopeGlobal Scope = "global"
	// ScopeComponent applies to every resource of every version of a component.
	ScopeComponent Scope = "component"
	// ScopeArtefact applies to every version of one resource of a component.
	ScopeArtefact Scope = "artefact"
	// ScopeSingle applies to one version of one resource in one component version.
	ScopeSingle Scope = "single"
)

// Valid reports whether s is one of the defined scopes.
func (s Scope) Valid() bool {
	return Rank(s) >= 0
}

// Rank orders scopes by how specific they are: 0 for ScopeGlobal up to 3 for
// ScopeSingle. It is -1 for anything else.
func Rank(s Scope) int {
	switch s {
	case ScopeGlobal:
		return 0
	case ScopeComponent:
		return 1
	case ScopeArtefact:
		return 2
	case ScopeSingle:
		return 3
	default:
		return -1
	}
}

// RescoringScope is the scope of a rescoring together with the coordinates it is bound
// to. Coordinates a scope does not bind are empty.
type RescoringScope struct {
	// Scope is how widely the rescoring applies.
	Scope Scope
	// ComponentName is set for every scope but ScopeGlobal.
	ComponentName string
	// ResourceName is set for ScopeArtefact and ScopeSingle.
	ResourceName string
	// ExtraIdentityKey is the extra identity of the resource without its version,
	// normalised (scan.NormaliseExtraIdentity). It is set for ScopeArtefact and
	// ScopeSingle; empty stands for any extra identity.
	ExtraIdentityKey string
	// ResourceVersion is set for ScopeSingle.
	ResourceVersion string
	// ComponentVersion is set for ScopeSingle.
	ComponentVersion string
	// Kind is the kind of artefact (scan.KindResource, scan.KindSource or
	// scan.KindRuntime). It is set for ScopeArtefact and ScopeSingle; empty stands for
	// any kind.
	Kind string
}

// ScopeFor returns the scope s bound to the coordinates of r.
func ScopeFor(r scan.Resource, s Scope) RescoringScope {
	scope := RescoringScope{Scope: s}
	rank := Rank(s)
	if rank >= Rank(ScopeComponent) {
		scope.ComponentName = r.ComponentName
	}
	if rank >= Rank(ScopeArtefact) {
		scope.ResourceName = r.Name
		scope.Kind = r.EffectiveKind()
		scope.ExtraIdentityKey = scan.NormaliseExtraIdentity(r.ExtraIdentity, true)
	}
	if rank >= Rank(ScopeSingle) {
		scope.ResourceVersion = r.Version
		scope.ComponentVersion = r.ComponentVersion
	}
	return scope
}

// Applies reports whether a rescoring of this scope applies to the resource r:
//
//   - ScopeGlobal: always.
//   - ScopeComponent: r is of the component.
//   - ScopeArtefact: r is, in addition, the artefact of that name, of that kind when the
//     scope names one, and of that extra identity (its version left aside) when the
//     scope names one.
//   - ScopeSingle: r is, in addition, of that resource version and, when both the scope
//     and r name a component version, of that component version.
//
// These are the rules of odg-core, with one addition: odg-core keeps the kind with a
// rescoring of these scopes and does not compare it. A resource type is never compared.
func (s RescoringScope) Applies(r scan.Resource) bool {
	var extraID lazyVersionlessExtraID
	return scopeApplies(&s, &r, &extraID)
}

// lazyVersionlessExtraID is the normalised extra identity of a resource without its
// version, built when first asked for.
type lazyVersionlessExtraID struct {
	value string
	built bool
}

func (l *lazyVersionlessExtraID) normalisedFor(r *scan.Resource) string {
	if !l.built {
		l.value = scan.NormaliseExtraIdentity(r.ExtraIdentity, true)
		l.built = true
	}
	return l.value
}

// scopeApplies is RescoringScope.Applies for a caller that looks at many scopes for one
// resource.
func scopeApplies(s *RescoringScope, r *scan.Resource, extraID *lazyVersionlessExtraID) bool {
	rank := Rank(s.Scope)
	if rank < 0 {
		return false
	}
	if rank >= 1 && s.ComponentName != r.ComponentName {
		return false
	}
	if rank >= 2 {
		if s.ResourceName != r.Name {
			return false
		}
		if s.Kind != "" && s.Kind != r.EffectiveKind() {
			return false
		}
		if s.ExtraIdentityKey != "" && s.ExtraIdentityKey != extraID.normalisedFor(r) {
			return false
		}
	}
	if rank >= 3 {
		if s.ResourceVersion != r.Version {
			return false
		}
		if s.ComponentVersion != "" && r.ComponentVersion != "" && s.ComponentVersion != r.ComponentVersion {
			return false
		}
	}
	return true
}
