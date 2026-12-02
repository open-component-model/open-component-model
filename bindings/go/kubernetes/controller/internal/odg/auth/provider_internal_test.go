package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
)

// testClient is the client ID of the service at the provider of the tests.
const testClient = "odg"

// settleTimeout bounds the wait for something that happens beside a test. It is long:
// it only runs out when the test fails.
const settleTimeout = time.Minute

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
	p, err := newProvider(t.Context(), providerConfig(idp.Issuer()), nil, providerClient(&http.Client{Timeout: time.Minute}),
		testIssuer+CallbackPath("corp"), now.Now)
	require.NoError(t, err)
	return p
}

// settle waits until nothing is being read for a cache any more.
func settle[T any](t *testing.T, c *cached[T]) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.reading == nil
	}, settleTimeout, time.Millisecond)
}

// keysOf returns the cache of the keys of a provider that was discovered.
func keysOf(t *testing.T, p *provider) *cached[[]jose.JSONWebKey] {
	t.Helper()
	d, err := p.discover(t.Context())
	require.NoError(t, err)
	return d.keys.keys
}

// TestAuthProviderDiscovery: a provider is asked about itself when it is needed first,
// not before; an answer is kept, a failure is not repeated for every request, and what
// a provider said stays in use while it is read again, and when that fails.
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
	assert.False(t, first.namesItself)

	now.Advance(discoveryLifetime - time.Second)
	again, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, again)
	require.Equal(t, 2, asked(), "what a provider said is kept")

	// Old, and the provider is gone: what it said before is what a request gets, at
	// once, while the provider is asked beside it.
	now.Advance(time.Second)
	idp.SetDown(true)
	stale, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, stale)
	settle(t, p.metadata)
	require.Equal(t, 3, asked())
	assert.Contains(t, logs.String(), "what it said before stays in use")
	_, err = p.discover(t.Context())
	require.NoError(t, err)
	settle(t, p.metadata)
	require.Equal(t, 3, asked(), "a provider that is down is not asked for every request")

	// The provider is back and says something new: the request that finds the old
	// answer old gets it once more, the ones after it get the new one.
	idp.SetDown(false)
	idp.NameIssuer(idp.Issuer(), true)
	now.Advance(discoveryRetry)
	old, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, old)
	settle(t, p.metadata)
	require.Equal(t, 4, asked())
	fresh, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.NotSame(t, first, fresh)
	assert.True(t, fresh.namesItself)
	assert.Same(t, first.keys, fresh.keys, "the keys that were read stay known when the provider still publishes them at the same place")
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
			require.ErrorContains(t, err, "the discovery document names the issuer")
			_, err = p.verifyBearer(t.Context(), idp.Token(idp.Claims("admin", testClient)))
			require.ErrorIs(t, err, errProviderUnavailable, "no token of a provider that is somebody else is accepted")
		})
	}
}

// TestAuthProviderDiscoveryDocument: what a provider answers when it is asked about
// itself is read with care: it is a document of bounded size, served by the provider
// itself, that names endpoints no less protected than the issuer.
func TestAuthProviderDiscoveryDocument(t *testing.T) {
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		change  func(document map[string]any)
		wantErr string
	}{
		"a redirect": {
			answer: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/elsewhere"+discoveryPath, http.StatusFound)
			},
			wantErr: "status 302",
		},
		"a document without end": {
			answer: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"issuer":"`)
				_, _ = io.WriteString(w, strings.Repeat("a", maxDiscoveryDocument))
				_, _ = io.WriteString(w, `"}`)
			},
			wantErr: "the document is larger than 1048576 bytes",
		},
		"no document": {
			answer:  func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>log in</html>") },
			wantErr: "the discovery document cannot be read",
		},
		"an error": {
			answer:  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusInternalServerError) },
			wantErr: "status 500",
		},
		"a member of another type": {
			change:  func(document map[string]any) { document["authorization_response_iss_parameter_supported"] = "yes" },
			wantErr: "the discovery document cannot be read",
		},
		"no token endpoint": {
			change:  func(document map[string]any) { delete(document, "token_endpoint") },
			wantErr: `token_endpoint "": must be an absolute URL`,
		},
		"keys of another scheme": {
			change:  func(document map[string]any) { document["jwks_uri"] = "ftp://idp.example.org/keys" },
			wantErr: `jwks_uri "ftp://idp.example.org/keys": must be an https:// URL`,
		},
		"an authorisation endpoint with a user": {
			change: func(document map[string]any) {
				document["authorization_endpoint"] = "https://user@idp.example.org/authorize"
			},
			wantErr: "authorization_endpoint",
		},
	} {
		t.Run(name, func(t *testing.T) {
			idp := authtest.New(t)
			if tt.answer != nil {
				idp.Override(authtest.PathDiscovery, tt.answer)
			}
			idp.MutateDiscovery(tt.change)
			p := testProvider(t, idp, newClock())
			_, err := p.discover(t.Context())
			require.ErrorIs(t, err, errProviderUnavailable)
			require.ErrorContains(t, err, tt.wantErr)
			assert.Zero(t, idp.Requests("/elsewhere"+discoveryPath), "a redirect is not followed")
			_, err = p.verifyBearer(t.Context(), idp.Token(idp.Claims("admin", testClient)))
			require.ErrorIs(t, err, errProviderUnavailable)
			_, err = p.authorizationURL(t.Context(), "state", "nonce", "verifier")
			require.ErrorIs(t, err, errProviderUnavailable, "nobody is sent to a provider that cannot be read")
		})
	}

	// A provider that is reached with TLS says where its endpoints are; one of them
	// without TLS would hand what the others protect to whoever listens.
	t.Run("an https issuer with keys over http", func(t *testing.T) {
		honest := authtest.New(t)
		var issuer string
		var served atomic.Int32
		secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			if r.URL.Path != discoveryPath {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"issuer":"`+issuer+`","authorization_endpoint":"`+issuer+`/authorize","token_endpoint":"`+issuer+
				`/token","jwks_uri":"`+honest.Issuer()+authtest.PathKeys+`"}`)
		}))
		t.Cleanup(secure.Close)
		issuer = secure.URL
		require.True(t, strings.HasPrefix(issuer, "https://"))

		now := newClock()
		p, err := newProvider(t.Context(), providerConfig(issuer), nil, providerClient(secure.Client()), testIssuer+CallbackPath("corp"), now.Now)
		require.NoError(t, err)
		_, err = p.discover(t.Context())
		require.ErrorIs(t, err, errProviderUnavailable)
		require.ErrorContains(t, err, "jwks_uri")
		require.ErrorContains(t, err, "must be an https:// URL")
		require.Equal(t, int32(1), served.Load())

		// A token signed with a key from there is worth nothing: the keys are never read.
		claims := honest.Claims("admin", testClient)
		claims["iss"] = issuer
		_, err = p.verifyBearer(t.Context(), honest.Token(claims))
		require.ErrorIs(t, err, errProviderUnavailable)
		assert.Zero(t, honest.Requests(authtest.PathKeys))
	})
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

// TestAuthResponseIssuer is the table of the issuer a provider names, or does not
// name, in the answer it sends a browser back with.
func TestAuthResponseIssuer(t *testing.T) {
	p := &provider{issuer: "https://idp.example.org/realms/corp"}
	for name, tt := range map[string]struct {
		namesItself bool
		issuers     []string
		want        bool
	}{
		"none, from a provider that names none":   {false, nil, true},
		"none, from a provider that names itself": {true, nil, false},
		"itself":                   {true, []string{"https://idp.example.org/realms/corp"}, true},
		"itself, unannounced":      {false, []string{"https://idp.example.org/realms/corp"}, true},
		"another one":              {true, []string{"https://idp.example.net"}, false},
		"another one, unannounced": {false, []string{"https://idp.example.net"}, false},
		"another realm":            {true, []string{"https://idp.example.org/realms/other"}, false},
		"itself with a slash":      {true, []string{"https://idp.example.org/realms/corp/"}, false},
		"itself in another case":   {true, []string{"https://IDP.example.org/realms/corp"}, false},
		"empty":                    {false, []string{""}, false},
		"itself twice":             {true, []string{"https://idp.example.org/realms/corp", "https://idp.example.org/realms/corp"}, false},
		"itself and another one":   {true, []string{"https://idp.example.org/realms/corp", "https://idp.example.net"}, false},
		"another one and itself, from a quiet provider": {false, []string{"https://idp.example.net", "https://idp.example.org/realms/corp"}, false},
	} {
		err := p.checkResponseIssuer(&discovery{namesItself: tt.namesItself}, tt.issuers)
		assert.Equalf(t, tt.want, err == nil, "%s: %v", name, err)
		if err != nil {
			assert.ErrorIs(t, err, errInvalidToken, name)
		}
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

		// A token with a nonce was made for the login of a browser. It is a token for a
		// client of the service only when the provider says so with an audience the
		// configuration names besides the client id.
		"a login for the API": {token: idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = "odg-api" }))},
		"a login for the client and the API": {
			token: idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = []string{testClient, "odg-api"} })),
		},
		"a login for the API, by the client": {
			token: idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = "odg-api"; c["azp"] = testClient })),
		},
		"the ID token of a login": {
			idp.Token(claims(func(c map[string]any) { c["nonce"] = "n" })), errInvalidToken, "the ID token of a browser login",
		},
		"the ID token of a login, client named twice": {
			idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = []string{testClient, testClient} })),
			errInvalidToken, "the ID token of a browser login",
		},
		"the ID token of a login, for others as well": {
			idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = []string{testClient, "other"} })),
			errInvalidToken, "the ID token of a browser login",
		},
		"an empty nonce is none": {token: idp.Token(claims(func(c map[string]any) { c["nonce"] = "" }))},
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

	// A provider whose only accepted audience is the client id, which is what a
	// configuration without audiences means, accepts no token with a nonce at all.
	bare := providerConfig(idp.Issuer())
	bare.Audiences = nil
	plain, err := newProvider(t.Context(), bare, nil, providerClient(nil), testIssuer+CallbackPath("corp"), now.Now)
	require.NoError(t, err)
	_, err = plain.verifyBearer(t.Context(), idp.Token(claims(nil)))
	require.NoError(t, err, "a token without one, for the client id, is what a machine client of this provider presents")
	for _, audience := range []any{testClient, "odg-api", []string{testClient, "odg-api"}} {
		_, err = plain.verifyBearer(t.Context(), idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = audience })))
		require.ErrorIs(t, err, errInvalidToken, "%v", audience)
	}
}

// TestAuthProviderKeys: a token signed with a key that is not known makes the service
// read the keys of the provider again, once; a provider that rotates its keys is
// followed, and tokens nobody signed do not make the service ask once per request.
func TestAuthProviderKeys(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	logs := captureLogs(t)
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
	keys := keysOf(t, p)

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

	// Old keys are read again beside the request that finds them old, and stay in use
	// when that fails.
	now.Advance(keysLifetime)
	idp.SetDown(true)
	require.NoError(t, verify(valid()))
	settle(t, keys)
	require.Equal(t, 4, read())
	assert.Contains(t, logs.String(), "the ones read before stay in use")
	require.NoError(t, verify(valid()))
	settle(t, keys)
	require.Equal(t, 4, read())
	idp.SetDown(false)
	now.Advance(keysRefetch)
	require.NoError(t, verify(valid()))
	settle(t, keys)
	require.Equal(t, 5, read())
	require.NoError(t, verify(valid()))
	settle(t, keys)
	require.Equal(t, 5, read())
}

// jwk returns a public RSA key as an entry of a key set.
func jwk(id string, key *rsa.PublicKey, more map[string]any) map[string]any {
	encode := base64.RawURLEncoding.EncodeToString
	entry := map[string]any{"kty": "RSA", "kid": id, "n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes())}
	for name, value := range more {
		entry[name] = value
	}
	return entry
}

// TestAuthProviderKeySet: of what a provider publishes as its keys, the service takes
// the public keys that are for signatures and strong enough, and nothing else; a key
// set it can take nothing from does not replace the one it has.
func TestAuthProviderKeySet(t *testing.T) {
	idp := authtest.New(t)
	now := newClock()
	p := testProvider(t, idp, now)
	verify := func(token string) error {
		_, err := p.verifyBearer(t.Context(), token)
		return err
	}
	claims := func() map[string]any { return idp.Claims("admin", testClient) }
	encode := base64.RawURLEncoding.EncodeToString

	private := authtest.Key(t, 6)
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	curve, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	point, err := curve.PublicKey.Bytes()
	require.NoError(t, err)
	_, signing := idp.SigningKey()
	idp.PublishKeys(
		// A key that came with its private half: whoever reads the key set could sign.
		jwk("with-private-half", &private.PublicKey, map[string]any{"d": encode(private.D.Bytes())}),
		jwk("for-encryption", &authtest.Key(t, 7).PublicKey, map[string]any{"use": "enc"}),
		jwk("small", &small.PublicKey, map[string]any{"use": "sig"}),
		jwk("probabilistic", &signing.PublicKey, map[string]any{"use": "sig", "alg": "PS256"}),
		map[string]any{"kty": "EC", "crv": "P-256", "kid": "curve", "use": "sig", "x": encode(point[1:33]), "y": encode(point[33:])},
		map[string]any{"kty": "RSA", "kid": "half a key", "n": encode(private.N.Bytes())},
		map[string]any{"kid": "no type"},
	)

	for name, tt := range map[string]struct {
		token string
		want  bool
	}{
		"the key of the provider":               {idp.Token(claims()), true},
		"a key published with its private half": {authtest.Sign(t, jose.RS256, private, "with-private-half", claims()), false},
		"a key for encryption":                  {authtest.Sign(t, jose.RS256, authtest.Key(t, 7), "for-encryption", claims()), false},
		"a key of 1024 bits":                    {authtest.Sign(t, jose.RS256, small, "small", claims()), false},
		"RSASSA-PSS":                            {authtest.Sign(t, jose.PS256, signing, "probabilistic", claims()), true},
		"ECDSA":                                 {authtest.Sign(t, jose.ES256, curve, "curve", claims()), true},
		"ECDSA under the id of another key":     {authtest.Sign(t, jose.ES256, curve, "probabilistic", claims()), false},
		"a token that names no key":             {authtest.Sign(t, jose.RS256, signing, "", claims()), true},
		"a token that names no key, unknown":    {authtest.Sign(t, jose.RS256, authtest.Key(t, 7), "", claims()), false},
		"a token that names no key, too small":  {authtest.Sign(t, jose.RS256, small, "", claims()), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := verify(tt.token)
			if tt.want {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errInvalidToken)
			now.Advance(keysRefetch)
			require.ErrorIs(t, verify(tt.token), errInvalidToken, "reading the keys again does not make it one")
		})
	}
	keys := keysOf(t, p)
	keys.mu.Lock()
	var ids []string
	for _, key := range keys.value {
		ids = append(ids, key.KeyID)
	}
	keys.mu.Unlock()
	currentID, _ := idp.SigningKey()
	assert.ElementsMatch(t, []string{currentID, "probabilistic", "curve"}, ids, "what is kept of the key set")

	// A key set the service can take nothing from, or cannot read, does not replace
	// the keys it has: tokens keep verifying, and a made-up key does not start to.
	good := idp.Token(claims())
	read := idp.Requests(authtest.PathKeys)
	for name, answer := range map[string]http.HandlerFunc{
		"no usable key": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"keys":[{"kty":"oct","kid":"shared","k":"c2VjcmV0"},{"kty":"FUTURE"}]}`)
		},
		"no keys":     func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"keys":[]}`) },
		"no key set":  func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `[]`) },
		"no document": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `<html>`) },
		"a redirect":  func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) },
		"a key set without end": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"keys":[{"kty":"oct","k":"`)
			_, _ = io.WriteString(w, strings.Repeat("A", maxKeysDocument))
			_, _ = io.WriteString(w, `"}]}`)
		},
	} {
		t.Run("a key set that is none: "+name, func(t *testing.T) {
			idp.Override(authtest.PathKeys, answer)
			t.Cleanup(func() { idp.Override(authtest.PathKeys, nil) })
			now.Advance(keysRefetch)
			require.ErrorIs(t, verify(idp.ForeignToken(claims())), errInvalidToken)
			read++
			require.Equal(t, read, idp.Requests(authtest.PathKeys), "the keys were read again")
			require.NoError(t, verify(good), "the keys that were known stay known")
			assert.Zero(t, idp.Requests("/elsewhere"))
		})
	}

	// A provider that publishes nothing usable from the start has no tokens.
	empty := authtest.New(t)
	empty.Override(authtest.PathKeys, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"keys":[]}`) })
	none := testProvider(t, empty, now)
	_, err = none.verifyBearer(t.Context(), empty.Token(empty.Claims("admin", testClient)))
	require.ErrorIs(t, err, errProviderUnavailable)
	require.ErrorContains(t, err, "holds no public key for signatures")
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

// TestAuthProviderDoesNotHoldUpRequests: a provider that does not answer holds up
// nobody who can be served with what is known: not the tokens its known keys verify
// while a flood of tokens with made-up keys has it asked for new ones, not the logins
// while what it says about itself is read again, and never another provider.
func TestAuthProviderDoesNotHoldUpRequests(t *testing.T) {
	idp, other := authtest.New(t), authtest.New(t, authtest.FirstKey(5))
	now := newClock()
	p, q := testProvider(t, idp, now), testProvider(t, other, now)
	verify := func(p *provider, token string) error {
		_, err := p.verifyBearer(t.Context(), token)
		return err
	}
	valid := idp.Token(idp.Claims("admin", testClient))
	require.NoError(t, verify(p, valid))
	require.NoError(t, verify(q, other.Token(other.Claims("admin", testClient))))
	keys := keysOf(t, p)
	read := idp.Requests(authtest.PathKeys)

	// From now on the provider takes every request and answers none, until the test
	// lets it. The cleanup that lets it runs before the one that closes its server.
	release := make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	hang := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "too late", http.StatusServiceUnavailable)
	}
	idp.Override(authtest.PathKeys, hang)
	idp.Override(authtest.PathDiscovery, hang)

	// A flood of tokens signed with keys nobody published. The first one has the keys
	// read again, and waits for that; the others wait with it.
	now.Advance(keysRefetch)
	const flood = 20
	refused := make(chan error, flood)
	for range flood {
		go func() { refused <- verify(p, idp.ForeignToken(idp.Claims("admin", testClient))) }()
	}
	require.Eventually(t, func() bool { return idp.Requests(authtest.PathKeys) == read+1 }, settleTimeout, time.Millisecond)

	// Meanwhile every token a known key verifies is verified, at once …
	for range 50 {
		require.NoError(t, verify(p, valid))
	}
	// … the other provider is not touched, for known and for unknown keys …
	require.NoError(t, verify(q, other.Token(other.Claims("admin", testClient))))
	now.Advance(keysRefetch)
	require.ErrorIs(t, verify(q, other.ForeignToken(other.Claims("admin", testClient))), errInvalidToken)
	// … and what the provider said about itself is in use although it is old and the
	// provider does not say it again.
	now.Advance(discoveryLifetime)
	valid = idp.Token(idp.Claims("admin", testClient))
	for range 10 {
		target, err := p.authorizationURL(t.Context(), "state", "nonce", "verifier")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(target, idp.Issuer()+authtest.PathAuthorize))
		require.NoError(t, verify(p, valid))
	}
	require.Eventually(t, func() bool { return idp.Requests(authtest.PathDiscovery) == 2 }, settleTimeout, time.Millisecond,
		"it is asked about itself beside the requests")
	assert.Equal(t, read+1, idp.Requests(authtest.PathKeys), "and once for its keys, however many tokens came")

	// A request that waits for the keys and is given up does not wait any longer.
	gaveUp, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.verifyBearer(gaveUp, idp.ForeignToken(idp.Claims("admin", testClient)))
	require.ErrorIs(t, err, errInvalidToken)

	// The provider answers at last, with a failure: the flood is refused, each token
	// once, and the keys that were known are still the keys.
	letGo()
	for range flood {
		select {
		case err := <-refused:
			require.ErrorIs(t, err, errInvalidToken)
		case <-time.After(settleTimeout):
			require.FailNow(t, "a request that waited for the keys of the provider was not answered")
		}
	}
	settle(t, keys)
	settle(t, p.metadata)
	require.NoError(t, verify(p, valid))
	assert.Equal(t, read+1, idp.Requests(authtest.PathKeys))
	assert.Equal(t, 2, idp.Requests(authtest.PathDiscovery), "while it did not answer it was asked once about itself")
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
		return newProvider(t.Context(), providerConfig(issuer), creds, http.DefaultClient, testIssuer+CallbackPath("corp"), time.Now)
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
		nil, http.DefaultClient, testIssuer+CallbackPath("bare"), time.Now)
	require.NoError(t, err)
	assert.Equal(t, []string{testClient}, bare.audiences)
	assert.Equal(t, []string{"openid", "email"}, bare.scopes, "a login always asks for an ID token")
	assert.Equal(t, testIssuer+"/auth/oidc/callback/bare", bare.callback)

	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{{Type: "github-user", Name: "x"}}, Roles: []string{"reader"}})
	require.ErrorContains(t, err, `unknown type "github-user"`)
	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("(")}, Roles: []string{"reader"}})
	require.Error(t, err)
	_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("x")}, Roles: []string{"owner"}})
	require.ErrorContains(t, err, `unknown role "owner"`)

	// A pattern that reads as one expression and matches as two would lose its
	// anchors: "a)|(b" is no pattern for subjects, and none for tenants.
	for _, pattern := range []string{"a)|(b", "admin)|(.*", `\Qa`} {
		_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject(pattern)}, Roles: []string{"reader"}})
		require.Errorf(t, err, "subject %q", pattern)
		_, err = newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("x")}, Roles: []string{"reader"}, Tenants: []string{pattern}})
		require.Errorf(t, err, "tenant %q", pattern)
		_, err = NewBinding("reader", pattern)
		require.Errorf(t, err, "binding for %q", pattern)
	}
	anchored, err := newGrant(odgv1alpha1.RoleBinding{Subjects: []odgv1alpha1.Subject{oidcSubject("a|b")}, Roles: []string{"reader"}, Tenants: []string{"t|u"}})
	require.NoError(t, err)
	for subject, want := range map[string]bool{"a": true, "b": true, "ab": false, "ax": false, "xb": false, "": false} {
		assert.Equalf(t, want, anchored.subjects[0].MatchString(subject), "%q", subject)
	}
	for tenant, want := range map[string]bool{"t": true, "u": true, "tu": false, "tx": false, "xu": false, "": false} {
		assert.Equalf(t, want, anchored.bindings[0].Matches(tenant), "%q", tenant)
	}
}

// TestAuthProviderWithoutLogin: the endpoints of a login come as a pair or not at all.
// A provider that names neither issues tokens and logs nobody in: it is read, its
// tokens are verified, and no browser and no authorisation code is sent to it. A
// provider that names one of the two is taken for neither kind.
func TestAuthProviderWithoutLogin(t *testing.T) {
	t.Run("neither endpoint", func(t *testing.T) {
		idp := authtest.New(t)
		idp.MutateDiscovery(func(document map[string]any) {
			delete(document, "authorization_endpoint")
			delete(document, "token_endpoint")
		})
		p := testProvider(t, idp, newClock())
		assert.True(t, p.offersLogin(), "a provider that was not read yet is not known to log nobody in")
		assert.Zero(t, idp.Requests(authtest.PathDiscovery), "and it is not asked to find out")
		d, err := p.discover(t.Context())
		require.NoError(t, err)
		assert.False(t, d.logsIn)
		assert.False(t, p.offersLogin())

		who, err := p.verifyBearer(t.Context(), idp.Token(idp.Claims("admin", "odg-api")))
		require.NoError(t, err)
		assert.Equal(t, "admin", who.subject)
		_, err = p.authorizationURL(t.Context(), "state", "nonce", "verifier")
		require.ErrorIs(t, err, errNoLogin)
		_, err = p.exchange(t.Context(), "code", "verifier", "nonce")
		require.ErrorIs(t, err, errNoLogin)
		assert.Zero(t, idp.Requests(authtest.PathToken), "no code is sent to a provider that names no token endpoint")
	})
	t.Run("both endpoints", func(t *testing.T) {
		p := testProvider(t, authtest.New(t), newClock())
		d, err := p.discover(t.Context())
		require.NoError(t, err)
		assert.True(t, d.logsIn)
		assert.True(t, p.offersLogin())
	})
	for missing, wantErr := range map[string]string{
		"authorization_endpoint": `authorization_endpoint "": must be an absolute URL`,
		"token_endpoint":         `token_endpoint "": must be an absolute URL`,
	} {
		t.Run("only without "+missing, func(t *testing.T) {
			idp := authtest.New(t)
			idp.MutateDiscovery(func(document map[string]any) { delete(document, missing) })
			p := testProvider(t, idp, newClock())
			_, err := p.discover(t.Context())
			require.ErrorIs(t, err, errProviderUnavailable)
			require.ErrorContains(t, err, wantErr)
		})
	}
}

// TestAuthProviderDocumentsAreAskedForByTheirMediaType: a provider that takes the
// Accept header at its word serves its key set as application/jwk-set+json and nothing
// else, as the kube-apiserver does for the keys of service-account tokens. The provider
// of the tests is one of those, so every test that verifies a token says that the
// service asks for the keys the right way; this one says what happens otherwise.
func TestAuthProviderDocumentsAreAskedForByTheirMediaType(t *testing.T) {
	idp := authtest.New(t)
	client := providerClient(&http.Client{Timeout: time.Minute})
	keys, discovered := idp.Issuer()+authtest.PathKeys, idp.Issuer()+authtest.PathDiscovery

	_, err := document(t.Context(), client, keys, "application/json", maxKeysDocument)
	require.ErrorContains(t, err, "status 406", "what the service asked for before, and what a cluster refuses")
	body, err := document(t.Context(), client, keys, acceptKeys, maxKeysDocument)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"keys"`)

	_, err = document(t.Context(), client, discovered, authtest.MediaTypeKeys, maxDiscoveryDocument)
	require.ErrorContains(t, err, "status 406")
	body, err = document(t.Context(), client, discovered, acceptDiscovery, maxDiscoveryDocument)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"jwks_uri"`)

	// And through the provider: its keys are read, and a token is verified with them.
	p := testProvider(t, idp, newClock())
	who, err := p.verifyBearer(t.Context(), idp.Token(idp.Claims("admin", testClient)))
	require.NoError(t, err)
	assert.Equal(t, "admin", who.subject)
}
