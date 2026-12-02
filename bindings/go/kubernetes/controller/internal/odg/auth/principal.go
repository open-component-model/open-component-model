// Package auth says who calls the Open Delivery Gear service and what the caller may
// see and change.
//
// A [Principal] is the caller of a request: a user that logged in, a machine client with
// a token, or the anonymous administrator of a service that runs without authentication.
// It carries role bindings, each a role for the tenants whose name matches one of its
// patterns. Whatever authenticates a request puts the principal into the context of the
// request ([WithPrincipal]); the services read it from there ([PrincipalFrom]) and decide
// per object what the principal sees and may change ([Principal.Scope]).
package auth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// AnonymousName names the principal of a service that runs with authentication turned
// off. It is the actor of what that principal does.
const AnonymousName = "anonymous"

// Binding is a role a principal holds for the tenants whose name matches, as a whole,
// one of its patterns. Make one with [NewBinding].
type Binding struct {
	role     string
	patterns []string
	tenants  []*regexp.Regexp
	all      bool
}

// NewBinding returns the binding of a role (reader, writer, admin or scanner) to the
// tenants the patterns name. A pattern is a regular expression that has to match a tenant
// name as a whole, as in the role bindings of odg.config.ocm.software; the pattern ".*"
// stands for every tenant. Without a pattern the binding is for every tenant.
func NewBinding(role string, tenantPatterns ...string) (Binding, error) {
	if !slices.Contains(odgv1alpha1.AccessRoles(), role) {
		return Binding{}, fmt.Errorf("unknown role %q", role)
	}
	if len(tenantPatterns) == 0 {
		tenantPatterns = []string{odgv1alpha1.DefaultTenants}
	}
	binding := Binding{role: role, patterns: slices.Clone(tenantPatterns)}
	for _, pattern := range tenantPatterns {
		if pattern == odgv1alpha1.DefaultTenants {
			binding.all = true
		}
		compiled, err := odgv1alpha1.CompilePattern(pattern)
		if err != nil {
			return Binding{}, fmt.Errorf("role %q: tenant pattern %q: %w", role, pattern, err)
		}
		binding.tenants = append(binding.tenants, compiled)
	}
	return binding, nil
}

// Role returns the role of the binding.
func (b Binding) Role() string {
	return b.role
}

// Patterns returns the tenant patterns the binding was made with.
func (b Binding) Patterns() []string {
	return slices.Clone(b.patterns)
}

// Matches reports whether the binding is for the tenant. The empty name is the tenant of
// what belongs to no tenant: uploads, imports and what concerns the service as a whole.
func (b Binding) Matches(tenant string) bool {
	if b.all {
		return true
	}
	for _, pattern := range b.tenants {
		if pattern.MatchString(tenant) {
			return true
		}
	}
	return false
}

// Principal is the caller of a request.
type Principal struct {
	// UserID is the id of the stored user (a UUID), empty for a principal that is no
	// stored user: the anonymous administrator, or a machine client whose token was
	// verified without a login.
	UserID string
	// Issuer and Subject identify the principal at its OpenID Connect provider.
	Issuer  string
	Subject string
	// Email and DisplayName describe a person.
	Email       string
	DisplayName string
	// Bindings are the roles the principal holds, each for its tenants.
	Bindings []Binding
}

// Anonymous returns the principal every request has when the service runs with
// authentication turned off: an administrator for all tenants.
func Anonymous() Principal {
	binding, err := NewBinding(odgv1alpha1.AccessAdmin)
	if err != nil {
		// The role and the pattern are constants of this module.
		panic(err)
	}
	return Principal{Subject: AnonymousName, DisplayName: AnonymousName, Bindings: []Binding{binding}}
}

// actorSeparator stands between the issuer and the subject in the actor of a principal
// that is no stored user. An issuer is a URL without a fragment, so the first one in an
// actor is this one.
const actorSeparator = "#"

// Actor names the principal in the history:
//
//   - a stored user by its id, a UUID the store assigned;
//   - a principal a provider vouches for that is no stored user (a machine client whose
//     token was verified without a login) by "<issuer>#<subject>";
//   - a principal without an issuer, which only this module makes, by its subject: the
//     anonymous administrator of a service without authentication is [AnonymousName].
//
// What a provider says cannot be mistaken for anything else. The subjects of two
// providers differ by their issuer; and an actor that begins with the URL of an issuer
// is no user id, not [AnonymousName], not "system" and not "scanner/<name>", whatever
// the subject spells.
func (p Principal) Actor() string {
	switch {
	case p.UserID != "":
		return p.UserID
	case p.Issuer != "":
		return p.Issuer + actorSeparator + p.Subject
	case p.Subject != "":
		return p.Subject
	default:
		return AnonymousName
	}
}

// HasRole reports whether the principal holds one of the roles, for whichever tenant.
func (p Principal) HasRole(roles ...string) bool {
	return !p.Scope(roles...).Empty()
}

// Grants returns the bindings in the form they are stored with a user.
func (p Principal) Grants() []store.RoleGrant {
	grants := make([]store.RoleGrant, 0, len(p.Bindings))
	for _, binding := range p.Bindings {
		grants = append(grants, store.RoleGrant{Role: binding.role, Tenants: binding.Patterns()})
	}
	return grants
}

// FromGrants returns the bindings of stored role grants.
func FromGrants(grants []store.RoleGrant) ([]Binding, error) {
	bindings := make([]Binding, 0, len(grants))
	var errs []error
	for _, grant := range grants {
		binding, err := NewBinding(grant.Role, grant.Tenants...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		bindings = append(bindings, binding)
	}
	return bindings, errors.Join(errs...)
}

// Scope returns what the principal may act on with the given roles: the tenant patterns
// of its bindings of one of these roles. An operation asks for the scope of the roles
// that permit it; bindings of other roles do not count for it.
func (p Principal) Scope(roles ...string) Scope {
	var scope Scope
	for _, binding := range p.Bindings {
		if slices.Contains(roles, binding.role) {
			scope.bindings = append(scope.bindings, binding)
		}
	}
	return scope
}

// Scope is the set of tenants a request is about: the tenants matched by a pattern of
// the bindings that permit it. The zero value matches nothing.
type Scope struct {
	bindings []Binding
}

// Empty reports whether the scope has no binding at all: no role of the principal
// permits the request.
func (s Scope) Empty() bool {
	return len(s.bindings) == 0
}

// All reports whether the scope covers every tenant.
func (s Scope) All() bool {
	for _, binding := range s.bindings {
		if binding.all {
			return true
		}
	}
	return false
}

// Matches reports whether the scope covers the tenant; the empty name is the tenant of
// what belongs to no tenant.
func (s Scope) Matches(tenant string) bool {
	for _, binding := range s.bindings {
		if binding.Matches(tenant) {
			return true
		}
	}
	return false
}

// Tenants returns the scope as the store restricts reads by it. known are the tenants
// that exist ([store.Queries.ListTenants]); the result names those the scope covers, and
// the empty tenant when the scope covers it. A scope that covers every tenant needs no
// list and gives [store.AllTenants].
func (s Scope) Tenants(known []string) store.Tenants {
	if s.All() {
		return store.AllTenants()
	}
	var names []string
	if s.Matches("") {
		names = append(names, "")
	}
	for _, tenant := range known {
		if tenant != "" && s.Matches(tenant) {
			names = append(names, tenant)
		}
	}
	return store.OnlyTenants(names...)
}

// principalKey is the key of the principal in a context.
type principalKey struct{}

// WithPrincipal returns ctx with the principal of the request. It is called by what
// authenticates requests, once per request.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, principal)
}

// PrincipalFrom returns the principal of the request ctx belongs to; ok is false for a
// request nobody authenticated.
func PrincipalFrom(ctx context.Context) (principal Principal, ok bool) {
	principal, ok = ctx.Value(principalKey{}).(Principal)
	return principal, ok
}
