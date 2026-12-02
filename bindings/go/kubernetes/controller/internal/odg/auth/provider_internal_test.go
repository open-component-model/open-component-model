package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
)

// testClient is the client ID of the service at the provider of the tests.
const testClient = "odg"

// oidcSubject returns a subject of a role binding.
func oidcSubject(pattern string) odgv1alpha1.Subject {
	return odgv1alpha1.Subject{Type: odgv1alpha1.SubjectOIDCSub, Name: pattern}
}

// providerConfig is the configuration of the provider of the tests: an administrator,
// readers of the tenants a/…, and subjects ending in -a that write and scan for a/x.
func providerConfig(issuer string) odgv1alpha1.OIDCProvider {
	return odgv1alpha1.OIDCProvider{
		Name:      "corp",
		Issuer:    issuer,
		ClientID:  testClient,
		Audiences: []string{testClient, "odg-api"},
		RoleBindings: []odgv1alpha1.RoleBinding{
			{Subjects: []odgv1alpha1.Subject{oidcSubject("admin")}, Roles: []string{odgv1alpha1.AccessAdmin}},
			{Subjects: []odgv1alpha1.Subject{oidcSubject("reader-.*"), oidcSubject("auditor")}, Roles: []string{odgv1alpha1.AccessReader}, Tenants: []string{"a/.*"}},
			{Subjects: []odgv1alpha1.Subject{oidcSubject(".*-a")}, Roles: []string{odgv1alpha1.AccessWriter, odgv1alpha1.AccessScanner}, Tenants: []string{"a/x"}},
		},
	}
}

// testProvider returns the provider of the service for an identity provider of a test.
func testProvider(t *testing.T, idp *authtest.Provider, now *clock) *provider {
	t.Helper()
	idp.SetClock(now.Now)
	p, err := newProvider(t.Context(), providerConfig(idp.Issuer()), nil, &http.Client{Timeout: time.Minute},
		testIssuer+PathCallback, now.Now)
	require.NoError(t, err)
	return p
}

// TestAuthProviderDiscovery: a provider is asked about itself when it is needed first,
// not before; an answer is kept, a failure is not repeated for every request, and a
// provider that is gone later does not take away what it said before.
func TestAuthProviderDiscovery(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	logs := captureLogs(t)
	p := testProvider(t, idp, now)
	asked := func() int { return idp.Requests(authtest.PathDiscovery) }
	require.Zero(t, asked(), "building the provider asks nothing: an unreachable provider does not stop the service")

	idp.SetDown(true)
	_, err := p.discover(t.Context())
	require.ErrorIs(t, err, errProviderUnavailable)
	require.ErrorContains(t, err, `provider "corp"`)
	require.Equal(t, 1, asked())

	_, err = p.discover(t.Context())
	require.ErrorIs(t, err, errProviderUnavailable)
	require.Equal(t, 1, asked(), "a failure is not tried again at once")

	idp.SetDown(false)
	now.Advance(discoveryRetry - time.Second)
	_, err = p.discover(t.Context())
	require.ErrorIs(t, err, errProviderUnavailable, "the provider is back, but not asked yet")
	now.Advance(time.Second)
	first, err := p.discover(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, asked())
	assert.Equal(t, idp.Issuer()+authtest.PathAuthorize, first.endpoint.AuthURL)
	assert.Equal(t, idp.Issuer()+authtest.PathToken, first.endpoint.TokenURL)

	now.Advance(discoveryLifetime - time.Second)
	again, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, again)
	require.Equal(t, 2, asked(), "what a provider said is kept")

	// Old, and the provider is gone: what it said before stays in use.
	now.Advance(time.Second)
	idp.SetDown(true)
	stale, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, stale)
	require.Equal(t, 3, asked())
	assert.Contains(t, logs.String(), "what it said before stays in use")
	_, err = p.discover(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, asked())

	idp.SetDown(false)
	now.Advance(discoveryRetry)
	fresh, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.NotSame(t, first, fresh)
	require.Equal(t, 4, asked())
}

// TestAuthProviderIssuerMustMatch: the provider has to say that it is the configured
// issuer, character for character.
func TestAuthProviderIssuerMustMatch(t *testing.T) {
	for name, discovered := range map[string]func(issuer string) string{
		"another issuer":   func(string) string { return "https://idp.example.org" },
		"a trailing slash": func(issuer string) string { return issuer + "/" },
		"another case":     func(issuer string) string { return "HTTP" + issuer[4:] },
	} {
		t.Run(name, func(t *testing.T) {
			idp := authtest.New(t)
			idp.SetDiscoveredIssuer(discovered(idp.Issuer()))
			p := testProvider(t, idp, newClock())
			_, err := p.discover(t.Context())
			require.ErrorIs(t, err, errProviderUnavailable)
			require.ErrorContains(t, err, "did not match the issuer URL returned by provider")
			_, err = p.verifyBearer(t.Context(), idp.Token(idp.Claims("admin", testClient)))
			require.ErrorIs(t, err, errProviderUnavailable, "no token of a provider that is somebody else is accepted")
		})
	}
}

func TestAuthProviderEndpoints(t *testing.T) {
	secure := &provider{issuer: "https://idp.example.org"}
	local := &provider{issuer: "http://127.0.0.1:5556"}
	for address, want := range map[string][2]bool{
		"https://idp.example.org/token":      {true, true},
		"https://other.example.org/keys":     {true, true},
		"http://idp.example.org/token":       {false, true},
		"http://127.0.0.1:5556/token":        {false, true},
		"https://user@idp.example.org/token": {false, false},
		"/token":                             {false, false},
		"//idp.example.org/token":            {false, false},
		"ftp://idp.example.org/token":        {false, false},
		"":                                   {false, false},
		"https://idp.example.org/\ntoken":    {false, false},
	} {
		assert.Equalf(t, want[0], secure.checkEndpoint(address) == nil, "%q with an https issuer", address)
		assert.Equalf(t, want[1], local.checkEndpoint(address) == nil, "%q with an http issuer", address)
	}
}

// TestAuthBearerTokens is the table of the tokens a machine client may present.
func TestAuthBearerTokens(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	p := testProvider(t, idp, now)

	claims := func(change func(map[string]any)) map[string]any {
		c := idp.Claims("admin", testClient)
		c["email"] = "admin@example.org"
		c["preferred_username"] = "the admin"
		if change != nil {
			change(c)
		}
		return c
	}
	for name, tt := range map[string]struct {
		token   string
		wantErr error
		message string
	}{
		"valid":                      {token: idp.Token(claims(nil))},
		"one of several audiences":   {token: idp.Token(claims(func(c map[string]any) { c["aud"] = []string{"other", "odg-api"} }))},
		"another audience":           {idp.Token(claims(func(c map[string]any) { c["aud"] = "other" })), errInvalidToken, "not meant for an audience"},
		"no audience":                {idp.Token(claims(func(c map[string]any) { delete(c, "aud") })), errInvalidToken, "not meant for an audience"},
		"audience as a prefix":       {idp.Token(claims(func(c map[string]any) { c["aud"] = "odg-apix" })), errInvalidToken, "not meant for an audience"},
		"expired":                    {idp.Token(claims(func(c map[string]any) { c["exp"] = now.Now().Add(-time.Second).Unix() })), errExpiredToken, ""},
		"no expiry":                  {idp.Token(claims(func(c map[string]any) { delete(c, "exp") })), errExpiredToken, ""},
		"not valid yet":              {idp.Token(claims(func(c map[string]any) { c["nbf"] = now.Now().Add(time.Hour).Unix() })), errInvalidToken, "before the nbf"},
		"another issuer":             {idp.Token(claims(func(c map[string]any) { c["iss"] = "https://idp.example.org" })), errInvalidToken, "issued by a different provider"},
		"the issuer, trailing slash": {idp.Token(claims(func(c map[string]any) { c["iss"] = idp.Issuer() + "/" })), errInvalidToken, "issued by a different provider"},
		"no subject":                 {idp.Token(claims(func(c map[string]any) { delete(c, "sub") })), errInvalidToken, "names no subject"},
		"unsigned":                   {authtest.UnsignedToken(t, claims(nil)), errInvalidToken, ""},
		"signed with a secret":       {idp.SharedSecretToken(claims(nil)), errInvalidToken, ""},
		"signed by somebody else":    {idp.ForeignToken(claims(nil)), errInvalidToken, "failed to verify signature"},
		"not a token":                {"a.b.c", errInvalidToken, ""},
	} {
		t.Run(name, func(t *testing.T) {
			who, err := p.verifyBearer(t.Context(), tt.token)
			if tt.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, identity{issuer: idp.Issuer(), subject: "admin", email: "admin@example.org", name: "the admin"}, who)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
			if tt.message != "" {
				require.ErrorContains(t, err, tt.message)
			}
			assert.NotContains(t, err.Error(), tt.token, "an error never quotes the token")
		})
	}
}

// TestAuthProviderKeys: a token signed with a key that is not known makes the service
// read the keys of the provider again, once; a provider that rotates its keys is
// followed, and tokens nobody signed do not make the service ask once per request.
func TestAuthProviderKeys(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	p := testProvider(t, idp, now)
	read := func() int { return idp.Requests(authtest.PathKeys) }
	verify := func(token string) error {
		_, err := p.verifyBearer(t.Context(), token)
		return err
	}
	valid := func() string { return idp.Token(idp.Claims("admin", testClient)) }
	foreign := func() string { return idp.ForeignToken(idp.Claims("admin", testClient)) }

	require.Zero(t, read(), "the keys are read when the first token has to be verified")
	require.NoError(t, verify(valid()))
	require.Equal(t, 1, read())
	require.NoError(t, verify(valid()))
	require.Equal(t, 1, read(), "the keys are kept")

	// The keys were read a moment ago: an unknown key cannot be a new one.
	require.ErrorIs(t, verify(foreign()), errInvalidToken)
	require.Equal(t, 1, read())

	now.Advance(keysRefetch)
	require.ErrorIs(t, verify(foreign()), errInvalidToken)
	require.Equal(t, 2, read(), "an unknown key makes the service read the keys again, once")
	for range 5 {
		require.ErrorIs(t, verify(foreign()), errInvalidToken)
	}
	require.Equal(t, 2, read(), "and not once per token")
	require.NoError(t, verify(valid()), "meanwhile the known keys keep working")

	// The provider replaces its key.
	before := valid()
	idp.Rotate(false)
	after := valid()
	require.ErrorIs(t, verify(after), errInvalidToken, "within the pause the new key is not read yet")
	require.NoError(t, verify(before))
	now.Advance(keysRefetch)
	require.NoError(t, verify(after))
	require.Equal(t, 3, read())
	require.ErrorIs(t, verify(before), errInvalidToken, "a key the provider withdrew verifies nothing any more")
	require.Equal(t, 3, read())

	// Old keys are read again, and stay in use when that fails.
	now.Advance(keysLifetime)
	idp.SetDown(true)
	require.NoError(t, verify(valid()))
	require.Equal(t, 4, read())
	require.NoError(t, verify(valid()))
	require.Equal(t, 4, read())
	idp.SetDown(false)
	now.Advance(keysRefetch)
	require.NoError(t, verify(valid()))
	require.Equal(t, 5, read())
}

// TestAuthProviderKeysUnavailable: when the keys of a provider cannot be read at all,
// a token is neither accepted nor called invalid.
func TestAuthProviderKeysUnavailable(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	p := testProvider(t, idp, now)
	_, err := p.discover(t.Context())
	require.NoError(t, err)
	token := idp.Token(idp.Claims("admin", testClient))

	idp.SetDown(true)
	_, err = p.verifyBearer(t.Context(), token)
	require.ErrorIs(t, err, errProviderUnavailable)
	require.Equal(t, 1, idp.Requests(authtest.PathKeys))
	_, err = p.verifyBearer(t.Context(), token)
	require.ErrorIs(t, err, errProviderUnavailable)
	require.Equal(t, 1, idp.Requests(authtest.PathKeys), "a provider that is down is not asked for every token")

	idp.SetDown(false)
	now.Advance(keysRefetch)
	_, err = p.verifyBearer(t.Context(), token)
	require.NoError(t, err)
}

// TestAuthRoleBindings: a subject holds the roles of every role binding one of whose
// patterns matches it as a whole.
func TestAuthRoleBindings(t *testing.T) {
	p := testProvider(t, authtest.New(t), newClock())
	for subject, want := range map[string][]string{
		"admin":       {"admin:.*"},
		"admin2":      nil,
		"xadmin":      nil,
		"Admin":       nil,
		"reader-1":    {"reader:a/.*"},
		"reader-":     {"reader:a/.*"},
		"reader":      nil,
		"auditor":     {"reader:a/.*"},
		"ci-a":        {"writer:a/x", "scanner:a/x"},
		"reader-ci-a": {"reader:a/.*", "writer:a/x", "scanner:a/x"},
		"admin\n":     nil,
		"":            nil,
	} {
		var got []string
		for _, binding := range p.bindings(subject) {
			got = append(got, binding.Role()+":"+binding.Patterns()[0])
		}
		assert.Equalf(t, want, got, "%q", subject)
	}
}

func TestAuthClientSecret(t *testing.T) {
	const issuer = "https://idp.example.org/realms/corp"
	consumer, err := identityv1.OIDCClient(issuer, testClient)
	require.NoError(t, err)
	properties := func(p map[string]string) *credentialsv1.DirectCredentials {
		return &credentialsv1.DirectCredentials{Type: plainCredentials, Properties: p}
	}
	build := func(creds *authtest.Credentials) (*provider, error) {
		return newProvider(t.Context(), providerConfig(issuer), creds, http.DefaultClient, testIssuer+PathCallback, time.Now)
	}

	made := authtest.Secret(t)
	confidential, err := build((&authtest.Credentials{}).Add(consumer, properties(map[string]string{identityv1.CredentialClientSecret: made})))
	require.NoError(t, err)
	assert.Equal(t, made, confidential.secret)

	public, err := build(&authtest.Credentials{})
	require.NoError(t, err)
	assert.Empty(t, public.secret, "a client without credentials is a public client")

	_, err = build((&authtest.Credentials{}).Add(consumer, properties(map[string]string{"token": "x"})))
	require.ErrorContains(t, err, "have no clientSecret")

	// Defaults of a provider that is not read through LookupConfig.
	bare, err := newProvider(t.Context(), odgv1alpha1.OIDCProvider{Name: "bare", Issuer: issuer, ClientID: testClient, Scopes: []string{"email"}},
		nil, http.DefaultClient, testIssuer+PathCallback, time.Now)
	require.NoError(t, err)
	assert.Equal(t, []string{testClient}, bare.audiences)
	assert.Equal(t, []string{"openid", "email"}, bare.scopes, "a login always asks for an ID token")

	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{{Type: "github-user", Name: "x"}}, Roles: []string{"reader"}})
	require.ErrorContains(t, err, `unknown type "github-user"`)
	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("(")}, Roles: []string{"reader"}})
	require.Error(t, err)
	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("x")}, Roles: []string{"owner"}})
	require.ErrorContains(t, err, `unknown role "owner"`)
}
