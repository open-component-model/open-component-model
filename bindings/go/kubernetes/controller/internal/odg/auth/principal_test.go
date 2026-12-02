package auth_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// principal returns a principal with bindings given as role and tenant patterns.
func principal(t *testing.T, bindings ...[]string) auth.Principal {
	t.Helper()
	var p auth.Principal
	for _, spec := range bindings {
		binding, err := auth.NewBinding(spec[0], spec[1:]...)
		require.NoError(t, err)
		p.Bindings = append(p.Bindings, binding)
	}
	return p
}

func TestNewBinding(t *testing.T) {
	for name, tt := range map[string]struct {
		role     string
		patterns []string
		wantErr  string
		matches  map[string]bool
	}{
		"a pattern matches a tenant as a whole": {
			role: "reader", patterns: []string{"a/.*"},
			matches: map[string]bool{"a/x": true, "a/": true, "b/a/x": false, "a": false, "": false},
		},
		"several patterns are alternatives": {
			role: "writer", patterns: []string{"a/x", "b/.+"},
			matches: map[string]bool{"a/x": true, "a/xy": false, "b/y": true, "b/": false},
		},
		"without a pattern the binding is for every tenant": {
			role:    "admin",
			matches: map[string]bool{"": true, "a/x": true, "line\nbreak": true},
		},
		"a pattern that may be empty matches what belongs to no tenant": {
			role: "reader", patterns: []string{"(a/.*)?"},
			matches: map[string]bool{"": true, "a/x": true, "b/y": false},
		},
		"an unknown role": {role: "owner", patterns: []string{".*"}, wantErr: `unknown role "owner"`},
		"a pattern that is no regular expression": {
			role: "reader", patterns: []string{"a/("}, wantErr: `tenant pattern "a/("`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			binding, err := auth.NewBinding(tt.role, tt.patterns...)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.role, binding.Role())
			for tenant, want := range tt.matches {
				assert.Equal(t, want, binding.Matches(tenant), "tenant %q", tenant)
			}
		})
	}
}

func TestScopeCountsOnlyTheBindingsOfTheRolesThatPermit(t *testing.T) {
	p := principal(t, []string{"reader", "a/.*"}, []string{"writer", "b/.*"}, []string{"scanner", "c/.*"})

	read := p.Scope("reader", "writer", "admin")
	assert.False(t, read.Empty())
	assert.False(t, read.All())
	assert.True(t, read.Matches("a/x"))
	assert.True(t, read.Matches("b/y"), "a writer reads as well")
	assert.False(t, read.Matches("c/z"), "the binding of a role that does not permit the operation does not count")
	assert.False(t, read.Matches(""))

	write := p.Scope("writer", "admin")
	assert.False(t, write.Matches("a/x"), "what is seen as a reader is not written")
	assert.True(t, write.Matches("b/y"))

	assert.True(t, p.Scope("admin").Empty())
	assert.False(t, p.Scope("admin").Matches("a/x"))
	assert.True(t, p.HasRole("scanner"))
	assert.False(t, p.HasRole("admin"))
	assert.True(t, auth.Principal{}.Scope("reader").Empty(), "a principal without bindings may do nothing")
}

func TestScopeAsTheStoreRestrictsReads(t *testing.T) {
	known := []string{"a/x", "a/y", "b/y"}
	for name, tt := range map[string]struct {
		bindings [][]string
		want     store.Tenants
	}{
		"the tenants the patterns match": {
			bindings: [][]string{{"reader", "a/.*"}},
			want:     store.OnlyTenants("a/x", "a/y"),
		},
		"the empty tenant when a pattern matches it": {
			bindings: [][]string{{"reader", "(b/.*)?"}},
			want:     store.OnlyTenants("", "b/y"),
		},
		"every tenant needs no list": {
			bindings: [][]string{{"reader", "a/.*"}, {"reader", ".*"}},
			want:     store.AllTenants(),
		},
		"nothing for patterns that match no tenant": {
			bindings: [][]string{{"reader", "z/.*"}},
			want:     store.OnlyTenants(),
		},
		"nothing without a binding of the role": {
			bindings: [][]string{{"scanner", ".*"}},
			want:     store.OnlyTenants(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, principal(t, tt.bindings...).Scope("reader").Tenants(known))
		})
	}
}

func TestAnonymousIsAnAdministratorForEveryTenant(t *testing.T) {
	anonymous := auth.Anonymous()
	assert.Equal(t, auth.AnonymousName, anonymous.Actor())
	assert.Empty(t, anonymous.UserID, "it is no stored user")
	for _, role := range []string{"reader", "writer", "admin"} {
		scope := anonymous.Scope(role, "admin")
		assert.True(t, scope.All(), role)
		assert.True(t, scope.Matches(""), role)
	}
	assert.True(t, anonymous.Scope("scanner").Empty(), "an administrator holds the admin role, which permits what it permits")
}

// TestActor: the history names a principal so that nobody can be taken for somebody
// else: a stored user by its id, and whoever a provider vouches for without being
// stored by the issuer and the subject together.
func TestActor(t *testing.T) {
	const id = "0b8f8a52-6f0c-4b0e-9d9c-1f6f3a2e4d5c"
	const issuer = "https://idp.example.org/realms/corp"
	assert.Equal(t, id, auth.Principal{UserID: id, Issuer: issuer, Subject: "sub"}.Actor(), "a stored user is named by its id")
	assert.Equal(t, issuer+"#sub", auth.Principal{Issuer: issuer, Subject: "sub"}.Actor())
	assert.Equal(t, auth.AnonymousName, auth.Anonymous().Actor())
	assert.Equal(t, auth.AnonymousName, auth.Principal{}.Actor())
	assert.Equal(t, "sub", auth.Principal{Subject: "sub"}.Actor(), "a principal the module itself made, which no provider vouches for")

	// Two providers that know a subject of the same name know two principals.
	assert.NotEqual(t, auth.Principal{Issuer: issuer, Subject: "ci"}.Actor(), auth.Principal{Issuer: "https://idp.example.net", Subject: "ci"}.Actor())

	// A subject is what a provider, or whoever registers a client there, chooses. None
	// of the names the history gives to somebody else comes out of it.
	taken := []string{auth.AnonymousName, store.ActorSystem, "scanner/trivy", id}
	for _, spelled := range append(taken, "", "#", issuer+"#admin") {
		actor := auth.Principal{Issuer: issuer, Subject: spelled}.Actor()
		assert.NotContains(t, taken, actor, "%q", spelled)
		assert.Truef(t, strings.HasPrefix(actor, issuer+"#"), "%q: the actor says who vouches for it", spelled)
		assert.Equal(t, spelled, strings.TrimPrefix(actor, issuer+"#"), "and what the subject is, to the letter")
	}
}

func TestGrantsRoundTrip(t *testing.T) {
	p := principal(t, []string{"reader", "a/.*", "b/.*"}, []string{"admin"})
	grants := p.Grants()
	assert.Equal(t, []store.RoleGrant{{Role: "reader", Tenants: []string{"a/.*", "b/.*"}}, {Role: "admin", Tenants: []string{".*"}}}, grants)

	bindings, err := auth.FromGrants(grants)
	require.NoError(t, err)
	restored := auth.Principal{Bindings: bindings}
	assert.Equal(t, grants, restored.Grants())
	assert.True(t, restored.Scope("reader").Matches("b/y"))
	assert.True(t, restored.Scope("admin").All())

	bindings, err = auth.FromGrants([]store.RoleGrant{{Role: "reader", Tenants: []string{"a/("}}, {Role: "writer", Tenants: []string{"a/x"}}})
	require.ErrorContains(t, err, `tenant pattern "a/("`)
	require.Len(t, bindings, 1, "the grants that can be read are kept")
	assert.Equal(t, "writer", bindings[0].Role())
}

func TestPrincipalInContext(t *testing.T) {
	_, ok := auth.PrincipalFrom(context.Background())
	assert.False(t, ok, "a request nobody authenticated has no principal")

	p := principal(t, []string{"reader", "a/.*"})
	p.Subject = "someone"
	got, ok := auth.PrincipalFrom(auth.WithPrincipal(context.Background(), p))
	require.True(t, ok)
	assert.Equal(t, "someone", got.Subject)
	assert.True(t, got.Scope("reader").Matches("a/x"))
}
