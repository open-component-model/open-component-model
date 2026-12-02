package auth_test

import (
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// sameOrigin is the header a browser sends with a request of a page of the service.
func (h *harness) sameOrigin() []string {
	return []string{"Origin", h.URL}
}

// assertCookie checks the attributes every cookie of the authentication has.
func assertCookie(t *testing.T, c *http.Cookie, path string, sameSite http.SameSite, age time.Duration) {
	t.Helper()
	assert.True(t, c.HttpOnly, "%s: a page must not be able to read it", c.Name)
	assert.False(t, c.Secure, "%s: the base URL of the test is http", c.Name)
	assert.Equal(t, sameSite, c.SameSite, c.Name)
	assert.Equal(t, path, c.Path, c.Name)
	assert.Equal(t, int(age.Seconds()), c.MaxAge, c.Name)
	assert.Empty(t, c.Domain, "%s: it is for this host only", c.Name)
	assert.NotEmpty(t, c.Value, c.Name)
}

// TestAuthBrowserLogin drives the whole life of a session: the login with the provider,
// requests with the session, its renewal, and the logout.
func TestAuthBrowserLogin(t *testing.T) {
	secret := authtest.Secret(t)
	h := newHarness(t, withClientSecret(secret))
	browser := h.browser()
	var sensitive []string

	// The dashboard asks how to log in.
	configs := decode[[]auth.AuthConfig](t, h.script().get(auth.PathConfigs))
	require.Equal(t, []auth.AuthConfig{{Name: providerName, Type: "oidc", LoginURL: h.URL + "/auth/oidc/login?provider=corp"}}, configs)
	require.Zero(t, h.idp.Requests(authtest.PathDiscovery), "nothing asked the provider yet")

	// It sends the browser there, with where to come back to.
	home := h.URL + "/#/component?name=example.org/app"
	h.idp.SetUser("alice", map[string]any{"email": "alice@example.org", "name": "Alice A."})
	started := browser.get(configs[0].LoginURL + "&redirect=" + url.QueryEscape(home))
	atProvider := started.location(t)
	assert.Equal(t, "no-store", started.Header.Get("Cache-Control"))
	state := started.cookie(t, auth.CookieState)
	assertCookie(t, state, "/auth/oidc", http.SameSiteLaxMode, 10*time.Minute)
	assert.Equal(t, 10*time.Minute, auth.FlowLifetime)

	query := atProvider.Query()
	assert.Equal(t, "code", query.Get("response_type"))
	assert.Equal(t, client, query.Get("client_id"))
	assert.Equal(t, h.URL+"/auth/oidc/callback/corp", query.Get("redirect_uri"), "the callback is the one of this provider")
	assert.Equal(t, "openid email profile", query.Get("scope"))
	assert.Equal(t, "S256", query.Get("code_challenge_method"))
	assert.Len(t, query.Get("code_challenge"), 43)
	assert.Len(t, query.Get("state"), 43, "32 random bytes")
	assert.Len(t, query.Get("nonce"), 43, "32 random bytes")
	assert.NotEqual(t, query.Get("state"), query.Get("nonce"))
	assert.NotContains(t, state.Value, query.Get("state"), "the cookie holds the login sealed, not the state in the clear")
	assert.Less(t, len(state.Value), 1024)
	recorded, users, tokens, events := h.storage.counts()
	assert.Equal(t, []int{0, 0, 0}, []int{recorded, users, tokens}, "nothing is stored for a login that is under way")
	assert.Empty(t, events)
	sensitive = append(sensitive, query.Get("state"), query.Get("nonce"), state.Value)

	// The provider sends the browser back; the service redeems the code.
	callback := browser.get(atProvider.String()).location(t)
	assert.Equal(t, "/auth/oidc/callback/corp", callback.Path)
	sensitive = append(sensitive, callback.Query().Get("code"))
	loggedInAt := h.now.Now()
	finished := browser.get(callback.String())
	assert.Equal(t, home, finished.location(t).String())
	assert.Equal(t, "no-store", finished.Header.Get("Cache-Control"))
	assert.Equal(t, "no-referrer", finished.Header.Get("Referrer-Policy"))

	redeemed := h.idp.LastTokenRequest()
	assert.Equal(t, "authorization_code", redeemed.Get("grant_type"))
	assert.Equal(t, callback.Query().Get("code"), redeemed.Get("code"))
	assert.Equal(t, h.URL+"/auth/oidc/callback/corp", redeemed.Get("redirect_uri"))
	assert.Equal(t, query.Get("code_challenge"), oauth2.S256ChallengeFromVerifier(redeemed.Get("code_verifier")),
		"the verifier of the challenge is sent with the code")
	assert.Empty(t, redeemed.Get("client_secret"), "the secret is in the Authorization header, where the provider expects it")
	assert.Equal(t, 1, h.idp.Requests(authtest.PathToken), "the code is redeemed with one request")
	sensitive = append(sensitive, redeemed.Get("code_verifier"), h.idp.LastIDToken(), secret)

	session := finished.cookie(t, auth.CookieSession)
	assertCookie(t, session, "/", http.SameSiteStrictMode, 5*time.Minute)
	refresh := finished.cookie(t, auth.CookieRefresh)
	assertCookie(t, refresh, "/auth", http.SameSiteStrictMode, 24*time.Hour)
	assert.Negative(t, finished.cookie(t, auth.CookieState).MaxAge, "the state of the login is forgotten")
	sensitive = append(sensitive, session.Value, refresh.Value)

	recorded, users, tokens, events = h.storage.counts()
	assert.Equal(t, []int{1, 1, 1}, []int{recorded, users, tokens}, "the login is stored, and that it was finished")
	assert.Equal(t, []string{store.EventAuthLogin}, events)
	alice := h.storage.user(t, "alice")
	assert.Equal(t, h.idp.Issuer(), alice.Issuer)
	assert.Equal(t, "alice@example.org", alice.Email)
	assert.Equal(t, "Alice A.", alice.DisplayName)
	assert.Equal(t, []store.RoleGrant{{Role: "reader", Tenants: []string{"a/.*"}}}, alice.Roles)

	// The refresh token is only sent where it is needed, the session everywhere.
	assert.Equal(t, map[string]string{auth.CookieSession: session.Value}, browser.cookies("/api/v2/resources"))
	assert.Equal(t, map[string]string{auth.CookieSession: session.Value, auth.CookieRefresh: refresh.Value}, browser.cookies("/auth/refresh"))
	assert.Equal(t, map[string]string{auth.CookieSession: session.Value}, browser.cookies("/authority"))

	// Requests are now those of alice, with the roles of the configuration.
	who := decode[caller](t, browser.get("/api/v2/resources"))
	assert.Equal(t, caller{
		Authenticated: true, UserID: alice.ID, Issuer: h.idp.Issuer(), Subject: "alice",
		Email: "alice@example.org", DisplayName: "Alice A.", Bindings: []string{"reader:a/.*"},
	}, who)

	info := decode[auth.UserInfo](t, browser.get(auth.PathUser))
	assert.Equal(t, alice.ID, info.ID)
	require.Len(t, info.Identifiers, 1)
	assert.Equal(t, "oidc", info.Identifiers[0].Type)
	assert.Equal(t, auth.UserIdentity{
		Username: "Alice A.", EmailAddress: "alice@example.org", Hostname: "127.0.0.1", Sub: "alice", Issuer: h.idp.Issuer(),
	}, info.Identifiers[0].Identifier)
	assert.Equal(t, []auth.Role{{Name: "reader", Permissions: []string{"read-all", "read-routes-with-post"}}}, info.Roles)
	require.Len(t, info.Permissions, 2)
	assert.Equal(t, "read-all", info.Permissions[0].Name)
	assert.Equal(t, []store.RoleGrant{{Role: "reader", Tenants: []string{"a/.*"}}}, info.Bindings)

	// The dashboard renews the session; the refresh token is replaced. The answer says
	// when the session token expires and when the session itself ends.
	h.now.Advance(4 * time.Minute)
	renewed := browser.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	require.Equal(t, http.StatusOK, renewed.Status, "%s", renewed.Body)
	assert.Equal(t, auth.SessionInfo{
		Version: "v2", Expiry: h.now.Now().Add(5 * time.Minute).Unix(), SessionExpiry: loggedInAt.Add(24 * time.Hour).Unix(),
	}, decode[auth.SessionInfo](t, renewed))
	assert.JSONEq(t, `{"version":"v2","exp":`+strconv.FormatInt(h.now.Now().Add(5*time.Minute).Unix(), 10)+
		`,"session_exp":`+strconv.FormatInt(loggedInAt.Add(24*time.Hour).Unix(), 10)+`}`, renewed.Body)
	assert.NotEqual(t, session.Value, renewed.cookie(t, auth.CookieSession).Value)
	assert.NotEqual(t, refresh.Value, renewed.cookie(t, auth.CookieRefresh).Value)
	assertCookie(t, renewed.cookie(t, auth.CookieSession), "/", http.SameSiteStrictMode, 5*time.Minute)
	assertCookie(t, renewed.cookie(t, auth.CookieRefresh), "/auth", http.SameSiteStrictMode, 24*time.Hour-4*time.Minute)
	sensitive = append(sensitive, renewed.cookie(t, auth.CookieSession).Value, renewed.cookie(t, auth.CookieRefresh).Value)
	h.now.Advance(4 * time.Minute)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status, "the new session outlives the first one")

	// The user logs out.
	out := browser.get(auth.PathLogout)
	require.Equal(t, http.StatusOK, out.Status)
	assert.Negative(t, out.cookie(t, auth.CookieSession).MaxAge)
	assert.Negative(t, out.cookie(t, auth.CookieRefresh).MaxAge)
	assert.Equal(t, "/auth", out.cookie(t, auth.CookieRefresh).Path, "a cookie is removed under the path it was set with")
	assert.Empty(t, browser.cookies("/auth/refresh"))
	recorded, users, tokens, events = h.storage.counts()
	assert.Equal(t, []int{1, 1, 0}, []int{recorded, users, tokens})
	assert.Equal(t, []string{store.EventAuthLogin, store.EventAuthLogout}, events)
	require.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusUnauthorized, browser.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...).Status)

	// Nothing of what proves who somebody is was written to the log.
	logs := h.logs.String()
	require.Contains(t, logs, "a user logged in")
	require.Contains(t, logs, "a user logged out")
	for _, value := range sensitive {
		require.NotEmpty(t, value)
		assert.NotContains(t, logs, value)
	}
	for _, part := range strings.Split(session.Value, ".") {
		assert.NotContains(t, logs, part, "no part of a session token is logged")
	}
}

// TestAuthPublicClient: without a client secret the service proves itself to the
// provider with the PKCE verifier alone.
func TestAuthPublicClient(t *testing.T) {
	h := newHarness(t)
	finished := h.browser().login("admin", "")
	assert.Equal(t, h.URL+"/", finished.location(t).String(), "without a wish the login returns to the base URL")
	redeemed := h.idp.LastTokenRequest()
	assert.Equal(t, client, redeemed.Get("client_id"))
	assert.Empty(t, redeemed.Get("client_secret"))
	assert.NotEmpty(t, redeemed.Get("code_verifier"))
	assert.Equal(t, 1, h.idp.Requests(authtest.PathToken))
}

// TestAuthLoginCallbackRefusals: a login is finished only by the browser that started
// it, at the callback of the provider it was started with, in time, with a code the
// provider accepts and an ID token that is what it has to be. Nothing else leaves a
// session behind, and nothing is stored for any of it.
func TestAuthLoginCallbackRefusals(t *testing.T) {
	claims := func(change func(c map[string]any)) func(c map[string]any) { return change }
	for name, tt := range map[string]struct {
		// prepare runs before the login is started.
		prepare func(h *harness)
		// tamper changes the callback and the browser before the callback is called.
		tamper     func(h *harness, b *agent, callback *url.URL)
		wantStatus int
		wantBody   string
	}{
		"another state": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Set("state", strings.Repeat("A", 43))
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "not started in this browser",
		},
		"no state": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Del("state")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "carries no state",
		},
		"a state as long as it gets": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Set("state", strings.Repeat("A", 4096))
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "carries no state",
		},
		"another browser": {
			tamper: func(h *harness, b *agent, _ *url.URL) {
				// The victim of a forged login has no cookie with the state of the attacker.
				*b = *h.browser()
			},
			wantStatus: http.StatusBadRequest, wantBody: "not started in this browser",
		},
		"a browser with the cookie of another login": {
			tamper: func(_ *harness, b *agent, _ *url.URL) {
				b.setCookie("/auth/oidc", auth.CookieState, strings.Repeat("B", 43))
			},
			wantStatus: http.StatusBadRequest, wantBody: "not started in this browser",
		},
		"a cookie somebody changed": {
			tamper: func(_ *harness, b *agent, _ *url.URL) {
				sealed := []byte(b.cookies("/auth/oidc/callback/corp")[auth.CookieState])
				// Another character in the middle is another byte of what was sealed.
				sealed[len(sealed)/2] ^= 1
				b.setCookie("/auth/oidc", auth.CookieState, string(sealed))
			},
			wantStatus: http.StatusBadRequest, wantBody: "not started in this browser",
		},
		"the cookie of a service with other keys": {
			tamper: func(h *harness, b *agent, callback *url.URL) {
				// Whoever can make a browser hold a cookie cannot make one this service
				// takes for its own: the login of a stranger with the same state.
				stranger := sessionKeyHarness(h.t, 3)
				other := stranger.browser()
				other.start("")
				b.setCookie("/auth/oidc", auth.CookieState, other.cookies("/auth/oidc/callback/corp")[auth.CookieState])
			},
			wantStatus: http.StatusBadRequest, wantBody: "not started in this browser",
		},
		"too late": {
			tamper:     func(h *harness, _ *agent, _ *url.URL) { h.now.Advance(auth.FlowLifetime) },
			wantStatus: http.StatusBadRequest, wantBody: "has expired or was finished already",
		},
		"the callback of no provider": {
			tamper:     func(_ *harness, _ *agent, callback *url.URL) { callback.Path = "/auth/oidc/callback/other" },
			wantStatus: http.StatusNotFound, wantBody: "no such identity provider",
		},
		"an answer that names another issuer": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Set("iss", "https://idp.example.org")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "does not come from the identity provider it was started with",
		},
		"an answer that names two issuers": {
			tamper: func(h *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query["iss"] = []string{h.idp.Issuer(), "https://idp.example.org"}
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "does not come from the identity provider it was started with",
		},
		"an answer without issuer from a provider that says it names itself": {
			prepare:    func(h *harness) { h.idp.NameIssuer("", true) },
			wantStatus: http.StatusBadRequest, wantBody: "does not come from the identity provider it was started with",
		},
		"an error that names another issuer": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Del("code")
				query.Set("error", "access_denied")
				query.Set("iss", "https://idp.example.org")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "does not come from the identity provider it was started with",
		},
		"the provider refused": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Del("code")
				query.Set("error", "access_denied")
				query.Set("error_description", "<script>alert(1)</script>")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusForbidden, wantBody: "did not log you in (access_denied)",
		},
		"the provider refused with something odd": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Set("error", "<script>alert(1)</script>")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusForbidden, wantBody: "did not log you in (an error)",
		},
		"no code": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Del("code")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusBadRequest, wantBody: "carries no authorisation code",
		},
		"a code of nobody": {
			tamper: func(_ *harness, _ *agent, callback *url.URL) {
				query := callback.Query()
				query.Set("code", "made-up")
				callback.RawQuery = query.Encode()
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"another nonce": {
			prepare: func(h *harness) {
				h.idp.MutateIDToken(claims(func(c map[string]any) { c["nonce"] = strings.Repeat("C", 43) }))
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"no nonce": {
			prepare:    func(h *harness) { h.idp.MutateIDToken(claims(func(c map[string]any) { delete(c, "nonce") })) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"another audience": {
			prepare:    func(h *harness) { h.idp.MutateIDToken(claims(func(c map[string]any) { c["aud"] = "odg-api" })) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"issued to another client": {
			prepare: func(h *harness) {
				h.idp.MutateIDToken(claims(func(c map[string]any) { c["aud"] = []string{client, "other"}; c["azp"] = "other" }))
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"another issuer": {
			prepare: func(h *harness) {
				h.idp.MutateIDToken(claims(func(c map[string]any) { c["iss"] = "https://idp.example.org" }))
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"expired": {
			prepare: func(h *harness) {
				h.idp.MutateIDToken(claims(func(c map[string]any) { c["exp"] = h.now.Now().Add(-time.Second).Unix() }))
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"no subject": {
			prepare:    func(h *harness) { h.idp.MutateIDToken(claims(func(c map[string]any) { delete(c, "sub") })) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"unsigned": {
			prepare: func(h *harness) {
				h.idp.SignIDTokenWith(func(c map[string]any) string { return authtest.UnsignedToken(h.t, c) })
			},
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"signed with a shared secret": {
			prepare:    func(h *harness) { h.idp.SignIDTokenWith(h.idp.SharedSecretToken) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"signed with a key the provider does not have": {
			prepare:    func(h *harness) { h.idp.SignIDTokenWith(h.idp.ForeignToken) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"no ID token": {
			prepare:    func(h *harness) { h.idp.SignIDTokenWith(func(map[string]any) string { return "" }) },
			wantStatus: http.StatusUnauthorized, wantBody: "did not confirm who you are",
		},
		"a subject no role binding names": {
			prepare:    func(h *harness) { h.idp.SetUser("mallory", nil) },
			wantStatus: http.StatusForbidden, wantBody: "no role binding names you",
		},
		"a subject a role binding names in part": {
			prepare:    func(h *harness) { h.idp.SetUser("alice2", nil) },
			wantStatus: http.StatusForbidden, wantBody: "no role binding names you",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.idp.SetUser("alice", nil)
			if tt.prepare != nil {
				tt.prepare(h)
			}
			browser := h.browser()
			callback := browser.start("")
			if tt.tamper != nil {
				tt.tamper(h, browser, callback)
			}
			refused := browser.get(callback.String())
			require.Equal(t, tt.wantStatus, refused.Status, "%s", refused.Body)
			assert.Contains(t, refused.Body, tt.wantBody)
			assert.NotContains(t, refused.Body, "<script>", "nothing of the request is repeated as it came")
			assert.Equal(t, "text/plain; charset=utf-8", refused.Header.Get("Content-Type"))
			assert.Equal(t, "nosniff", refused.Header.Get("X-Content-Type-Options"))
			assert.Equal(t, "no-store", refused.Header.Get("Cache-Control"))
			assert.False(t, refused.sets(auth.CookieSession))
			assert.False(t, refused.sets(auth.CookieRefresh))
			assert.Negative(t, refused.cookie(t, auth.CookieState).MaxAge, "a callback is what a login gets once: the browser forgets it")
			assert.NotContains(t, browser.cookies("/auth/oidc/callback/corp"), auth.CookieState)

			recorded, users, tokens, events := h.storage.counts()
			assert.Zero(t, recorded, "nothing is stored for a login nobody finished")
			assert.Zero(t, users, "nobody is stored who did not log in")
			assert.Zero(t, tokens)
			assert.Empty(t, events)
			assert.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/resources").Status)
		})
	}
}

// TestAuthLoginIsFinishedOnce: the callback of a login works once.
func TestAuthLoginIsFinishedOnce(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	h.idp.SetUser("alice", nil)
	callback := browser.start("")
	state := browser.cookies("/auth/oidc/callback/corp")[auth.CookieState]
	require.NotEmpty(t, state)

	require.Equal(t, http.StatusFound, browser.get(callback.String()).Status)
	assert.NotContains(t, browser.cookies("/auth/oidc/callback/corp"), auth.CookieState, "the browser forgot the login")
	assert.Equal(t, http.StatusBadRequest, browser.get(callback.String()).Status, "the same address again, by the same browser, finds nothing to finish")
	assert.Equal(t, 1, h.idp.Requests(authtest.PathToken))

	// Somebody who saw the address and has a copy of the cookie replays it. The
	// provider redeems a code once.
	browser.setCookie("/auth/oidc", auth.CookieState, state)
	replayed := browser.get(callback.String())
	require.Equal(t, http.StatusUnauthorized, replayed.Status)
	assert.Contains(t, replayed.Body, "did not confirm who you are")
	assert.False(t, replayed.sets(auth.CookieSession))

	// A provider that redeems a code a second time is not what keeps a login from
	// being finished twice: the service remembers that it was.
	h.idp.KeepCodes(true)
	thief := h.browser()
	again := thief.start("")
	copied := thief.cookies("/auth/oidc/callback/corp")[auth.CookieState]
	require.Equal(t, http.StatusFound, thief.get(again.String()).Status)
	_, users, tokens, events := h.storage.counts()
	require.Equal(t, []int{1, 2}, []int{users, tokens})
	require.Len(t, events, 2)

	thief.setCookie("/auth/oidc", auth.CookieState, copied)
	twice := thief.get(again.String())
	require.Equal(t, http.StatusBadRequest, twice.Status, "%s", twice.Body)
	assert.Contains(t, twice.Body, "has expired or was finished already")
	assert.False(t, twice.sets(auth.CookieSession))
	assert.False(t, twice.sets(auth.CookieRefresh))
	assert.Contains(t, h.logs.String(), "it was finished before, and the provider redeemed its code again")
	recorded, users, tokens, events := h.storage.counts()
	assert.Equal(t, []int{2, 1, 2}, []int{recorded, users, tokens}, "the second callback stored nothing")
	assert.Len(t, events, 2)

	// Once the callback is too old to be accepted, that it was finished need not be
	// remembered any more.
	h.now.Advance(auth.FlowLifetime)
	thief.setCookie("/auth/oidc", auth.CookieState, copied)
	late := thief.get(again.String())
	require.Equal(t, http.StatusBadRequest, late.Status)
	assert.Contains(t, late.Body, "has expired or was finished already")
}

// TestAuthLoginNamesItsIssuer: a provider that says it names itself in its answers
// (RFC 9207) is logged in with when it does.
func TestAuthLoginNamesItsIssuer(t *testing.T) {
	h := newHarness(t)
	h.idp.NameIssuer(h.idp.Issuer(), true)
	browser := h.browser()
	h.idp.SetUser("alice", nil)
	callback := browser.start("")
	require.Equal(t, h.idp.Issuer(), callback.Query().Get("iss"))
	require.Equal(t, http.StatusFound, browser.get(callback.String()).Status)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)

	// A provider that names itself without having announced it is held to the name.
	quiet := newHarness(t)
	quiet.idp.NameIssuer(quiet.idp.Issuer(), false)
	require.Equal(t, http.StatusFound, quiet.browser().login("alice", "").Status)
	quiet.idp.NameIssuer("https://idp.example.org", false)
	require.Equal(t, http.StatusBadRequest, quiet.browser().login("alice", "").Status)
}

// TestAuthLoginRedirect: after a login the browser goes where the login was started
// for, when that is the service or an allowed origin, and to the service otherwise.
func TestAuthLoginRedirect(t *testing.T) {
	h := newHarness(t)
	home := h.URL + "/"
	for name, tt := range map[string]struct {
		redirect string
		want     string
	}{
		"a page of the dashboard": {h.URL + "/#/component?name=a&version=1.0.0", h.URL + "/#/component?name=a&version=1.0.0"},
		"an allowed origin":       {"https://ui.example.org/#/login", "https://ui.example.org/#/login"},
		"a foreign origin":        {"https://evil.example.net/", home},
		"the service, other port": {"http://127.0.0.1:1/", home},
		"scheme-relative":         {"//evil.example.net/", home},
		"backslashes":             {`\\evil.example.net/`, home},
		"slash and backslash":     {`/\evil.example.net`, home},
		"host as user":            {h.URL + "@evil.example.net/", home},
		"path only":               {"/#/component", home},
		"javascript":              {"javascript:alert(1)", home},
		"nothing":                 {"", home},
	} {
		t.Run(name, func(t *testing.T) {
			finished := h.browser().login("alice", tt.redirect)
			assert.Equal(t, tt.want, finished.Header.Get("Location"))
		})
	}
}

func TestAuthLoginNeedsAProvider(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{auth.PathLogin, auth.PathLogin + "?provider=other", auth.PathLogin + "?provider=CORP"} {
		unknown := h.script().get(path)
		require.Equal(t, http.StatusNotFound, unknown.Status, path)
		assert.Contains(t, unknown.Body, "no such identity provider")
	}
	flows, _, _, _ := h.storage.counts()
	assert.Zero(t, flows)

	// A provider that is down does not take the service with it: the login says so.
	h.idp.SetDown(true)
	down := h.script().get(auth.PathLogin + "?provider=corp")
	require.Equal(t, http.StatusServiceUnavailable, down.Status)
	assert.Equal(t, "5", down.Header.Get("Retry-After"))
	assert.Contains(t, down.Body, "identity provider cannot be reached")
	assert.Equal(t, http.StatusOK, h.script().get(auth.PathConfigs).Status)
	assert.Equal(t, http.StatusOK, h.script().get("/profiles").Status)
}

// TestAuthMachineClient: a client presents a token of the provider with every request,
// or exchanges it for a session once.
func TestAuthMachineClient(t *testing.T) {
	h := newHarness(t)
	script := h.script()

	t.Run("a token with every request", func(t *testing.T) {
		who := decode[caller](t, script.get("/api/v2/resources", bearer(h.token("admin"))...))
		assert.Equal(t, caller{Authenticated: true, Issuer: h.idp.Issuer(), Subject: "admin", Bindings: []string{"admin:.*"}}, who,
			"no user is stored for a token that is only verified")
		assert.Equal(t, http.StatusOK, script.do(http.MethodPost, "/api/v2/triage-policies/h/activate", "{}", bearer(h.token("admin"))...).Status)
		assert.Equal(t, http.StatusOK, script.do(http.MethodPost, "/api/v2/scan-reports", "{}", bearer(h.token("scan-trivy"))...).Status)
		assert.Equal(t, http.StatusOK, script.get("/api/v2/resources", "authorization", "bearer "+h.token("admin")).Status,
			"the scheme is not case-sensitive")
		_, users, _, events := h.storage.counts()
		assert.Zero(t, users)
		assert.Empty(t, events, "a request is no login")
	})

	t.Run("a session for a token", func(t *testing.T) {
		browserless := h.browser() // the odg-client keeps cookies, and is no browser
		logged := browserless.do(http.MethodPost, auth.PathAuth, "", bearer(h.token("bob"))...)
		require.Equal(t, http.StatusOK, logged.Status, "%s", logged.Body)
		expires := h.now.Now().Add(5 * time.Minute).Unix()
		assert.Equal(t, auth.SessionInfo{Version: "v2", Expiry: expires, SessionExpiry: expires}, decode[auth.SessionInfo](t, logged),
			"the session of a client ends with its token: nothing renews it")
		session := logged.cookie(t, auth.CookieSession)
		assertCookie(t, session, "/", http.SameSiteStrictMode, 5*time.Minute)
		assert.False(t, logged.sets(auth.CookieRefresh), "a machine client presents its token again; it gets nothing that lives long")

		bob := h.storage.user(t, "bob")
		_, _, tokens, events := h.storage.counts()
		assert.Zero(t, tokens)
		assert.Equal(t, []string{store.EventAuthLogin}, events)

		// The odg-client goes on with the session token in the Authorization header …
		who := decode[caller](t, script.get("/api/v2/resources", bearer(session.Value)...))
		assert.Equal(t, caller{Authenticated: true, UserID: bob.ID, Issuer: h.idp.Issuer(), Subject: "bob", Bindings: []string{"writer:.*"}}, who)
		assert.Equal(t, http.StatusOK, script.do(http.MethodPut, "/artefacts/metadata", "{}", bearer(session.Value)...).Status)
		// … or with the cookie it was given, without the headers of a browser.
		assert.Equal(t, http.StatusOK, browserless.do(http.MethodPut, "/artefacts/metadata", "{}").Status)

		// A session does not renew itself.
		again := script.do(http.MethodPost, auth.PathAuth, "", bearer(session.Value)...)
		require.Equal(t, http.StatusUnauthorized, again.Status)
		assert.False(t, again.sets(auth.CookieSession))
	})

	t.Run("no other way to log in", func(t *testing.T) {
		for name, body := range map[string]string{
			"a GitHub token": `{"access_token":"x","api_url":"https://api.github.com"}`,
			"a GitHub code":  `{"code":"x","client_id":"y"}`,
			"anything":       `x`,
		} {
			legacy := script.do(http.MethodPost, auth.PathAuth, body, "Content-Type", "application/json")
			require.Equal(t, http.StatusBadRequest, legacy.Status, name)
			assert.Contains(t, legacy.Body, "unsupported login method")
		}
		nothing := script.do(http.MethodPost, auth.PathAuth, "")
		require.Equal(t, http.StatusUnauthorized, nothing.Status)
		assert.Equal(t, `Bearer realm="odg"`, nothing.Header.Get("WWW-Authenticate"))
		large := script.do(http.MethodPost, auth.PathAuth, strings.Repeat("x", 64<<10+1), bearer(h.token("bob"))...)
		require.Equal(t, http.StatusBadRequest, large.Status, "a body is bounded")
		assert.False(t, large.sets(auth.CookieSession))
	})
}

// TestAuthBearerRefusals is the table of what is presented as a bearer token and is not
// accepted, on a route of the API and at the login of machine clients alike.
func TestAuthBearerRefusals(t *testing.T) {
	h := newHarness(t)
	script := h.script()
	// Another provider, with keys of its own, that the service knows nothing about.
	other := authtest.New(t, authtest.FirstKey(5))
	other.SetClock(h.now.Now)

	claims := func(change func(c map[string]any)) map[string]any {
		c := h.idp.Claims("admin", client)
		change(c)
		return c
	}
	for name, tt := range map[string]struct {
		header     []string
		wantStatus int
		wantBody   string
	}{
		"the ID token of a login": {bearer(h.idp.Token(claims(func(c map[string]any) { c["nonce"] = strings.Repeat("N", 43) }))), 401, "not valid"},
		"the ID token of a login, as one for other clients as well": {
			bearer(h.idp.Token(claims(func(c map[string]any) { c["nonce"] = "n"; c["aud"] = []string{client, "somebody-else"} }))), 401, "not valid",
		},
		"another audience":          {bearer(h.idp.Token(claims(func(c map[string]any) { c["aud"] = "somebody-else" }))), 401, "not valid"},
		"no audience":               {bearer(h.idp.Token(claims(func(c map[string]any) { delete(c, "aud") }))), 401, "not valid"},
		"expired":                   {bearer(h.idp.Token(claims(func(c map[string]any) { c["exp"] = h.now.Now().Add(-time.Second).Unix() }))), 401, "has expired"},
		"an unknown issuer":         {bearer(other.Token(other.Claims("admin", client))), 401, "not valid"},
		"the issuer of somebody":    {bearer(other.Token(claims(func(map[string]any) {}))), 401, "not valid"},
		"no issuer":                 {bearer(h.idp.Token(claims(func(c map[string]any) { delete(c, "iss") }))), 401, "not valid"},
		"unsigned":                  {bearer(authtest.UnsignedToken(t, claims(func(map[string]any) {}))), 401, "not valid"},
		"a shared secret":           {bearer(h.idp.SharedSecretToken(claims(func(map[string]any) {}))), 401, "not valid"},
		"a key nobody published":    {bearer(h.idp.ForeignToken(claims(func(map[string]any) {}))), 401, "not valid"},
		"a forged session":          {bearer(authtest.Sign(t, jose.RS256, authtest.Key(t, 0), sessionKeyName, claims(func(c map[string]any) { c["iss"] = h.URL }))), 401, "not valid"},
		"not a token":               {bearer("not-a-token"), 401, "not valid"},
		"basic authentication":      {[]string{"Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte("a:b"))}, 401, "not valid"},
		"an empty header":           {[]string{"Authorization", ""}, 401, "not valid"},
		"only the scheme":           {[]string{"Authorization", "Bearer "}, 401, "not valid"},
		"two tokens":                {[]string{"Authorization", "Bearer a b"}, 401, "not valid"},
		"two headers":               {append(bearer(h.token("admin")), bearer(h.token("admin"))...), 401, "not valid"},
		"a subject without a role":  {bearer(h.token("mallory")), 403, "no role binding names you"},
		"a subject that is a part":  {bearer(h.token("xadmin")), 403, "no role binding names you"},
		"a subject that has a part": {bearer(h.token("admin ")), 403, "no role binding names you"},
	} {
		t.Run(name, func(t *testing.T) {
			onAPI := script.get("/api/v2/resources", tt.header...)
			require.Equal(t, tt.wantStatus, onAPI.Status, "%s", onAPI.Body)
			failure := decode[odgv2.Error](t, onAPI)
			assert.Contains(t, failure.Error.Message, tt.wantBody)
			if tt.wantStatus == http.StatusUnauthorized {
				assert.Equal(t, odgv2.ErrorCodeUnauthenticated, failure.Error.Code)
				assert.Equal(t, `Bearer realm="odg"`, onAPI.Header.Get("WWW-Authenticate"))
			} else {
				assert.Equal(t, odgv2.ErrorCodePermissionDenied, failure.Error.Code)
			}

			atLogin := script.do(http.MethodPost, auth.PathAuth, "", tt.header...)
			require.Equal(t, tt.wantStatus, atLogin.Status, "%s", atLogin.Body)
			assert.Contains(t, atLogin.Body, tt.wantBody)
			assert.Equal(t, "text/plain; charset=utf-8", atLogin.Header.Get("Content-Type"))
			assert.False(t, atLogin.sets(auth.CookieSession))
		})
	}
	_, users, _, events := h.storage.counts()
	assert.Zero(t, users)
	assert.Empty(t, events)

	// A valid session cookie does not help a request that presents something invalid:
	// a request with an Authorization header is judged by that header.
	browser := h.browser()
	require.Equal(t, http.StatusFound, browser.login("admin", "").Status)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/resources", bearer("not-a-token")...).Status)
}

// TestAuthProviderOutage: while the provider cannot be asked for its keys, a token is
// neither accepted nor called invalid; sessions, which the service verifies itself,
// keep working.
func TestAuthProviderOutage(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	require.Equal(t, http.StatusFound, browser.login("admin", "").Status)

	fresh := newHarness(t)
	token := fresh.token("admin")
	fresh.idp.SetDown(true)
	undecided := fresh.script().get("/api/v2/resources", bearer(token)...)
	require.Equal(t, http.StatusServiceUnavailable, undecided.Status)
	assert.Equal(t, "5", undecided.Header.Get("Retry-After"))
	assert.Equal(t, odgv2.ErrorCodeInternal, decode[odgv2.Error](t, undecided).Error.Code)
	assert.Empty(t, undecided.Header.Get("WWW-Authenticate"), "the client is not told to log in again")
	fresh.idp.SetDown(false)
	fresh.now.Advance(time.Minute)
	require.Equal(t, http.StatusOK, fresh.script().get("/api/v2/resources", bearer(fresh.token("admin"))...).Status)

	h.idp.SetDown(true)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusOK, browser.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...).Status)
}

// TestAuthSessionExpiresAfterFiveMinutes: a session token is valid for five minutes
// and not a second longer; the refresh token is what continues the session.
func TestAuthSessionExpiresAfterFiveMinutes(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	finished := browser.login("alice", "")
	session := finished.cookie(t, auth.CookieSession).Value

	h.now.Advance(auth.SessionLifetime - time.Second)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusOK, h.script().get("/api/v2/resources", bearer(session)...).Status)

	h.now.Advance(time.Second)
	expired := browser.get("/api/v2/resources")
	require.Equal(t, http.StatusUnauthorized, expired.Status)
	failure := decode[odgv2.Error](t, expired)
	assert.Equal(t, odgv2.ErrorCodeUnauthenticated, failure.Error.Code)
	assert.Contains(t, failure.Error.Message, "has expired")
	require.Equal(t, http.StatusUnauthorized, h.script().get("/api/v2/resources", bearer(session)...).Status)
	legacy := browser.get("/features")
	require.Equal(t, http.StatusUnauthorized, legacy.Status)
	assert.Equal(t, "the session or token has expired\n", legacy.Body, "a route of the legacy surface answers with a line of text")

	require.Equal(t, http.StatusOK, browser.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...).Status)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
}

// TestAuthRefresh: a refresh token is exchanged once, and says nothing to anybody but
// the service.
func TestAuthRefresh(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	finished := browser.login("alice", "")
	first := finished.cookie(t, auth.CookieRefresh).Value
	refresh := func(a *agent, header ...string) answer {
		return a.do(http.MethodPost, auth.PathRefresh, "", header...)
	}
	holding := func(value string) *agent {
		holder := h.browser()
		holder.setCookie("/auth", auth.CookieRefresh, value)
		return holder
	}

	renewed := refresh(browser, h.sameOrigin()...)
	require.Equal(t, http.StatusOK, renewed.Status)
	second := renewed.cookie(t, auth.CookieRefresh).Value
	require.NotEqual(t, first, second)
	_, _, tokens, _ := h.storage.counts()
	assert.Equal(t, 1, tokens, "the old token is gone, not kept beside the new one")

	// What is no refresh token of this service gets no session, and is logged where
	// nobody is flooded by it.
	for name, value := range map[string]string{
		"made up":             strings.Repeat("A", 43),
		"made up, longer":     strings.Repeat("A", len(first)),
		"too short":           "AAAA",
		"no base64":           strings.Repeat("!", 43),
		"a session":           finished.cookie(t, auth.CookieSession).Value,
		"padded base64":       first + "=",
		"a token cut short":   first[:len(first)-4],
		"a token with a tail": first + "AAAA",
		"the cookie of a login": func() string {
			other := h.browser()
			other.start("")
			return other.cookies("/auth/oidc/callback/corp")[auth.CookieState]
		}(),
		"as long as it gets": strings.Repeat("A", 8192),
	} {
		t.Run(name, func(t *testing.T) {
			refused := refresh(holding(value), h.sameOrigin()...)
			require.Equal(t, http.StatusUnauthorized, refused.Status)
			assert.Contains(t, refused.Body, "there is no session to renew")
			assert.False(t, refused.sets(auth.CookieSession) && refused.cookie(t, auth.CookieSession).MaxAge > 0)
		})
	}
	nothing := refresh(h.script())
	require.Equal(t, http.StatusUnauthorized, nothing.Status)
	assert.Contains(t, nothing.Body, "there is no session to renew")
	assert.Contains(t, h.logs.String(), `level=DEBUG msg="a session was not renewed: the request holds no refresh token of this service"`)
	assert.NotContains(t, h.logs.String(), "level=WARN", "what anybody can send does not fill the log")
	assert.Empty(t, h.storage.ended(), "and ends nobody's session")

	// The session of the user was not touched by any of it.
	require.Equal(t, http.StatusOK, refresh(browser, h.sameOrigin()...).Status)
	assert.NotContains(t, h.logs.String(), first)
	assert.NotContains(t, h.logs.String(), second)
}

// TestAuthRefreshRace: two requests of one browser that renew the session at the same
// time (two tabs) leave the browser with a session, whichever answer arrives last.
func TestAuthRefreshRace(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	first := browser.login("alice", "").cookie(t, auth.CookieRefresh).Value
	refresh := func(a *agent) answer {
		return a.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	}

	// Both tabs send the token the browser holds. One request exchanges it …
	won := refresh(browser)
	require.Equal(t, http.StatusOK, won.Status)
	successor := won.cookie(t, auth.CookieRefresh).Value

	// … the other one comes a moment later with the same token. It is told that the
	// session was renewed, and its answer touches no cookie: the browser keeps what
	// the first answer set, also when this answer is the one that arrives last.
	h.now.Advance(auth.RefreshRaceGrace - time.Second)
	other := h.browser()
	other.setCookie("/auth", auth.CookieRefresh, first)
	lost := refresh(other)
	require.Equal(t, http.StatusConflict, lost.Status, "%s", lost.Body)
	assert.Contains(t, lost.Body, "renewed by another request")
	assert.Empty(t, lost.Cookies, "the answer of the request that lost sets no cookie and removes none")
	assert.Equal(t, successor, browser.cookies("/auth/refresh")[auth.CookieRefresh])
	assert.Empty(t, h.storage.ended(), "nobody's session is ended")
	assert.Contains(t, h.logs.String(), `level=DEBUG msg="a session was not renewed twice`)
	assert.NotContains(t, h.logs.String(), "level=WARN")

	// The browser goes on with the session of the request that won.
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusOK, refresh(browser).Status)
}

// TestAuthRefreshTokenReuse: a refresh token that was exchanged and is presented
// again is in the hands of somebody who does not hold its successor. Whoever of the
// two is the thief, every session of the user ends.
func TestAuthRefreshTokenReuse(t *testing.T) {
	refresh := func(h *harness, a *agent) answer {
		a.h.t.Helper()
		return a.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	}
	holding := func(h *harness, value string) *agent {
		holder := h.browser()
		holder.setCookie("/auth", auth.CookieRefresh, value)
		return holder
	}

	t.Run("the thief comes after the user", func(t *testing.T) {
		h := newHarness(t)
		laptop, phone, bob := h.browser(), h.browser(), h.browser()
		stolen := laptop.login("alice", "").cookie(t, auth.CookieRefresh).Value
		require.Equal(t, http.StatusFound, phone.login("alice", "").Status)
		require.Equal(t, http.StatusFound, bob.login("bob", "").Status)
		require.Equal(t, http.StatusOK, refresh(h, laptop).Status)

		h.now.Advance(auth.RefreshRaceGrace)
		reused := refresh(h, holding(h, stolen))
		require.Equal(t, http.StatusUnauthorized, reused.Status, "%s", reused.Body)
		assert.Contains(t, reused.Body, "the session has ended")
		assert.Negative(t, reused.cookie(t, auth.CookieSession).MaxAge)
		assert.Negative(t, reused.cookie(t, auth.CookieRefresh).MaxAge)

		// Every session of alice is over, in whichever browser, and the history says why.
		alice := h.storage.user(t, "alice")
		assert.Equal(t, []string{auth.CauseTokenReuse}, h.storage.ended())
		h.storage.mu.Lock()
		last := h.storage.events[len(h.storage.events)-1]
		h.storage.mu.Unlock()
		assert.Equal(t, store.EventAuthLogout, last.Kind)
		assert.Equal(t, alice.ID, last.Actor)
		assert.Contains(t, h.logs.String(), "level=WARN")
		assert.Contains(t, h.logs.String(), "had been exchanged before")
		assert.Contains(t, h.logs.String(), "user="+alice.ID)
		assert.NotContains(t, h.logs.String(), stolen)
		for _, device := range []*agent{laptop, phone} {
			ended := refresh(h, device)
			require.Equal(t, http.StatusUnauthorized, ended.Status)
			assert.Contains(t, ended.Body, "the session has ended")
		}
		assert.Equal(t, []string{auth.CauseTokenReuse}, h.storage.ended(), "a token of a session that was ended is not a reused one: nothing is ended twice")

		// Nobody else is touched, and alice logs in again.
		require.Equal(t, http.StatusOK, refresh(h, bob).Status)
		require.Equal(t, http.StatusFound, laptop.login("alice", "").Status)
		require.Equal(t, http.StatusOK, refresh(h, laptop).Status)
		require.Equal(t, http.StatusUnauthorized, refresh(h, holding(h, stolen)).Status)
		require.Equal(t, http.StatusOK, refresh(h, laptop).Status, "what was stolen from a session that is over ends no session that began later")
	})

	t.Run("the thief comes before the user", func(t *testing.T) {
		h := newHarness(t)
		laptop := h.browser()
		stolen := laptop.login("alice", "").cookie(t, auth.CookieRefresh).Value
		thief := holding(h, stolen)
		require.Equal(t, http.StatusOK, refresh(h, thief).Status, "the thief has a session of alice")

		// The browser of alice still holds the token the thief exchanged.
		h.now.Advance(5 * time.Minute)
		require.Equal(t, http.StatusUnauthorized, refresh(h, laptop).Status)
		assert.Equal(t, []string{auth.CauseTokenReuse}, h.storage.ended())
		require.Equal(t, http.StatusUnauthorized, refresh(h, thief).Status, "the session the thief got is over as well")
		_, _, tokens, _ := h.storage.counts()
		assert.Zero(t, tokens)
	})

	t.Run("more than one request at once is no race", func(t *testing.T) {
		h := newHarness(t)
		laptop := h.browser()
		first := laptop.login("alice", "").cookie(t, auth.CookieRefresh).Value
		require.Equal(t, http.StatusOK, refresh(h, laptop).Status)
		require.Equal(t, http.StatusConflict, refresh(h, holding(h, first)).Status)
		require.Equal(t, http.StatusUnauthorized, refresh(h, holding(h, first)).Status)
		assert.Equal(t, []string{auth.CauseTokenReuse}, h.storage.ended())
		require.Equal(t, http.StatusUnauthorized, refresh(h, laptop).Status)
	})
}

// TestAuthSessionEnds: a session of a browser ends auth.sessionMaxAge after its login
// with the provider, however often it was renewed in between.
func TestAuthSessionEnds(t *testing.T) {
	const maxAge = 2 * time.Hour
	h := newHarness(t, withConfig(func(cfg *odgv1alpha1.Config) {
		cfg.Auth.SessionMaxAge = typesv1.NewDuration(maxAge)
	}))
	refresh := func(a *agent) answer {
		return a.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	}
	browser := h.browser()
	loggedInAt := h.now.Now()
	finished := browser.login("alice", "")
	assertCookie(t, finished.cookie(t, auth.CookieRefresh), "/auth", http.SameSiteStrictMode, maxAge)
	end := loggedInAt.Add(maxAge).Unix()

	// Renewing it every few minutes does not move its end.
	for h.now.Now().Before(loggedInAt.Add(maxAge - 10*time.Minute)) {
		h.now.Advance(4 * time.Minute)
		renewed := refresh(browser)
		require.Equal(t, http.StatusOK, renewed.Status, "%s after %s", renewed.Body, h.now.Now().Sub(loggedInAt))
		info := decode[auth.SessionInfo](t, renewed)
		require.Equal(t, end, info.SessionExpiry)
		require.Equal(t, h.now.Now().Add(5*time.Minute).Unix(), info.Expiry)
		require.Equal(t, int(loggedInAt.Add(maxAge).Sub(h.now.Now()).Seconds()), renewed.cookie(t, auth.CookieRefresh).MaxAge,
			"the browser keeps the refresh token as long as the session has left")
	}

	// Near the end the session token is cut to what is left of the session …
	h.now.Advance(loggedInAt.Add(maxAge - 2*time.Minute).Sub(h.now.Now()))
	last := refresh(browser)
	require.Equal(t, http.StatusOK, last.Status)
	assert.Equal(t, auth.SessionInfo{Version: "v2", Expiry: end, SessionExpiry: end}, decode[auth.SessionInfo](t, last))
	assert.Equal(t, 120, last.cookie(t, auth.CookieSession).MaxAge)
	assert.Equal(t, 120, last.cookie(t, auth.CookieRefresh).MaxAge)
	h.now.Advance(2*time.Minute - time.Second)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)

	// … and then it is over: no request is served, and nothing renews it.
	h.now.Advance(time.Second)
	kept := h.browser()
	kept.setCookie("/", auth.CookieSession, last.cookie(t, auth.CookieSession).Value)
	kept.setCookie("/auth", auth.CookieRefresh, last.cookie(t, auth.CookieRefresh).Value)
	require.Equal(t, http.StatusUnauthorized, kept.get("/api/v2/resources").Status)
	over := refresh(kept)
	require.Equal(t, http.StatusUnauthorized, over.Status)
	assert.Contains(t, over.Body, "the session has ended: log in again")
	assert.Negative(t, over.cookie(t, auth.CookieSession).MaxAge)
	assert.Negative(t, over.cookie(t, auth.CookieRefresh).MaxAge)
	assert.Empty(t, h.storage.ended(), "a session that reached its age is not one somebody ended")
	assert.NotContains(t, h.logs.String(), "level=WARN")

	// The user logs in again, which asks the provider again, and has a session of the
	// full age.
	again := browser.login("alice", "")
	require.Equal(t, http.StatusFound, again.Status)
	assert.Equal(t, int(maxAge.Seconds()), again.cookie(t, auth.CookieRefresh).MaxAge)
	require.Equal(t, http.StatusOK, refresh(browser).Status)
	assert.Equal(t, 24*time.Hour, odgv1alpha1.DefaultSessionMaxAge)
	assert.LessOrEqual(t, odgv1alpha1.MaxSessionMaxAge, auth.RefreshLifetime)
}

// TestAuthLoginsAreApart: a new login of a user leaves the other sessions of the user
// alone.
func TestAuthLoginsAreApart(t *testing.T) {
	h := newHarness(t)
	refresh := func(a *agent) answer {
		return a.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	}
	laptop, phone := h.browser(), h.browser()
	require.Equal(t, http.StatusFound, laptop.login("alice", "").Status)
	h.now.Advance(time.Hour)
	require.Equal(t, http.StatusFound, phone.login("alice", "").Status)
	_, users, tokens, _ := h.storage.counts()
	assert.Equal(t, []int{1, 2}, []int{users, tokens})

	first := decode[auth.SessionInfo](t, refresh(laptop))
	second := decode[auth.SessionInfo](t, refresh(phone))
	assert.Equal(t, time.Hour, time.Unix(second.SessionExpiry, 0).Sub(time.Unix(first.SessionExpiry, 0)), "each session ends by its own login")
	assert.Empty(t, h.storage.ended())
}

// TestAuthRolesFollowTheConfiguration: what a user may do is what the role bindings of
// the running configuration say, not what a token or the database says. A user whose
// binding was removed has no session any more, and gets none from a refresh token.
func TestAuthRolesFollowTheConfiguration(t *testing.T) {
	h := newHarness(t)
	alice, bob := h.browser(), h.browser()
	require.Equal(t, http.StatusFound, alice.login("alice", "").Status)
	require.Equal(t, http.StatusFound, bob.login("bob", "").Status)
	aliceToken := h.token("alice")

	h.reconfigure(func(cfg *odgv1alpha1.Config) {
		bindings := cfg.Auth.OIDC[0].RoleBindings
		// alice is no reader any more; bob only writes for one tenant now.
		bindings[1].Subjects = []odgv1alpha1.Subject{subject("carol")}
		bindings[2].Tenants = []string{"b/only"}
	})

	who := decode[caller](t, bob.get("/api/v2/resources"))
	assert.Equal(t, []string{"writer:b/only"}, who.Bindings, "the session of bob has the roles of the configuration as it is now")

	gone := alice.get("/api/v2/resources")
	require.Equal(t, http.StatusUnauthorized, gone.Status, "a session of somebody without a role is none")
	require.Equal(t, http.StatusForbidden, h.script().get("/api/v2/resources", bearer(aliceToken)...).Status)

	_, _, tokens, _ := h.storage.counts()
	require.Equal(t, 2, tokens)
	refused := alice.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	require.Equal(t, http.StatusUnauthorized, refused.Status)
	assert.Contains(t, refused.Body, "not authorised to use this service any more")
	assert.Negative(t, refused.cookie(t, auth.CookieRefresh).MaxAge)
	_, _, tokens, _ = h.storage.counts()
	assert.Equal(t, 1, tokens, "her refresh token is gone: neither the one she presented nor a successor is left")

	// A provider that is not configured any more has no users.
	h.reconfigure(func(cfg *odgv1alpha1.Config) {
		cfg.Auth.OIDC[0].Issuer = authtest.New(t).Issuer()
	})
	require.Equal(t, http.StatusUnauthorized, bob.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusUnauthorized, bob.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...).Status)
}

// TestAuthLogout: a logout ends every session of the user, in whichever browser, and
// nobody else's.
func TestAuthLogout(t *testing.T) {
	h := newHarness(t)
	refresh := func(a *agent) answer {
		return a.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	}
	laptop, phone, bob := h.browser(), h.browser(), h.browser()
	finished := laptop.login("alice", "")
	session := finished.cookie(t, auth.CookieSession).Value
	token := finished.cookie(t, auth.CookieRefresh).Value
	require.Equal(t, http.StatusFound, phone.login("alice", "").Status)
	require.Equal(t, http.StatusFound, bob.login("bob", "").Status)
	require.Equal(t, http.StatusOK, refresh(phone).Status)

	// The session token has expired and the browser dropped it: the refresh token
	// still says who logs out.
	h.now.Advance(time.Hour)
	onlyRefresh := h.browser()
	onlyRefresh.setCookie("/auth", auth.CookieRefresh, token)
	out := onlyRefresh.get(auth.PathLogout)
	require.Equal(t, http.StatusOK, out.Status)
	assert.Empty(t, out.Body)
	assert.Negative(t, out.cookie(t, auth.CookieSession).MaxAge)
	assert.Negative(t, out.cookie(t, auth.CookieRefresh).MaxAge)
	_, _, tokens, events := h.storage.counts()
	assert.Equal(t, 1, tokens, "what is left is the session of bob")
	assert.Equal(t, []string{store.EventAuthLogin, store.EventAuthLogin, store.EventAuthLogin, store.EventAuthLogout}, events)
	assert.Equal(t, []string{auth.CauseLogout}, h.storage.ended())
	alice := h.storage.user(t, "alice")
	h.storage.mu.Lock()
	assert.Equal(t, alice.ID, h.storage.events[3].Actor, "the history says who logged out")
	h.storage.mu.Unlock()
	assert.Contains(t, h.logs.String(), "a user logged out: every session of the user was ended")
	assert.NotContains(t, h.logs.String(), token)
	assert.NotContains(t, h.logs.String(), session)

	// Every session of alice is over: the one she logged out of, for everybody who
	// kept a copy of its token, and the one on her phone. Neither is taken for a token
	// in the wrong hands.
	for _, device := range []*agent{laptop, phone} {
		ended := refresh(device)
		require.Equal(t, http.StatusUnauthorized, ended.Status)
		assert.Contains(t, ended.Body, "the session has ended")
	}
	assert.Equal(t, []string{auth.CauseLogout}, h.storage.ended())
	require.Equal(t, http.StatusOK, refresh(bob).Status, "nobody else is logged out")

	// Logging out without anything, or with something that is nothing, works, ends
	// nobody's session and records nothing.
	garbage := h.browser()
	garbage.setCookie("/auth", auth.CookieRefresh, "garbage")
	for _, a := range []*agent{h.script(), onlyRefresh, garbage} {
		again := a.get(auth.PathLogout)
		require.Equal(t, http.StatusOK, again.Status)
		assert.Negative(t, again.cookie(t, auth.CookieSession).MaxAge)
	}
	_, _, tokens, events = h.storage.counts()
	assert.Equal(t, 1, tokens)
	assert.Len(t, events, 4)

	// A browser whose refresh token is gone logs its user out by its session.
	require.Equal(t, http.StatusFound, laptop.login("alice", "").Status)
	require.Equal(t, http.StatusFound, phone.login("alice", "").Status)
	onlySession := h.browser()
	onlySession.setCookie("/", auth.CookieSession, laptop.cookies("/")[auth.CookieSession])
	require.Equal(t, http.StatusOK, onlySession.get(auth.PathLogout).Status)
	assert.Equal(t, []string{auth.CauseLogout, auth.CauseLogout}, h.storage.ended())
	require.Equal(t, http.StatusUnauthorized, refresh(phone).Status)
	require.Equal(t, http.StatusOK, refresh(bob).Status)

	// A session token that has expired says nothing any more.
	require.Equal(t, http.StatusFound, phone.login("alice", "").Status)
	expired := h.browser()
	expired.setCookie("/", auth.CookieSession, phone.cookies("/")[auth.CookieSession])
	h.now.Advance(auth.SessionLifetime)
	require.Equal(t, http.StatusOK, expired.get(auth.PathLogout).Status)
	assert.Len(t, h.storage.ended(), 2)
	require.Equal(t, http.StatusOK, refresh(phone).Status)
}

// sessionKeyHarness returns a service whose session keys are the given keys of the
// test process, named "key-<n>", the first one signing.
func sessionKeyHarness(t *testing.T, numbers ...int) *harness {
	t.Helper()
	return newHarness(t, func(h *harness) {
		h.config.Auth.SessionKeys = nil
		for i, n := range numbers {
			name := "key-" + string(rune('0'+n))
			key := authtest.Key(t, n)
			if i == 0 {
				h.creds.Add(auth.SessionKeyIdentity(name), authtest.SigningCredentials(t, key))
			} else {
				h.creds.Add(auth.SessionKeyIdentity(name), authtest.VerifyingCredentials(t, &key.PublicKey))
			}
			h.config.Auth.SessionKeys = append(h.config.Auth.SessionKeys, name)
		}
	})
}

// verifyWithPublishedKeys verifies a session token the way another service would: with
// what the service publishes about itself.
func verifyWithPublishedKeys(t *testing.T, h *harness, token string) (map[string]any, error) {
	t.Helper()
	configuration := decode[auth.OpenIDConfiguration](t, h.script().get(auth.PathOpenIDConfiguration))
	require.Equal(t, auth.OpenIDConfiguration{
		Issuer: h.URL, JWKSURI: h.URL + "/openid/v1/jwks",
		ResponseTypesSupported: []string{"id_token"}, SubjectTypesSupported: []string{"public"},
		IDTokenSigningAlgValuesSupported: []string{"RS256"},
	}, configuration)
	published := h.script().get(configuration.JWKSURI)
	require.Equal(t, http.StatusOK, published.Status)
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal([]byte(published.Body), &set))
	for _, key := range set.Keys {
		require.True(t, key.IsPublic(), "only public keys are published")
		require.Equal(t, "RS256", key.Algorithm)
		require.Equal(t, "sig", key.Use)
	}
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	require.Len(t, parsed.Headers, 1)
	keys := set.Key(parsed.Headers[0].KeyID)
	if len(keys) != 1 {
		return nil, assert.AnError
	}
	var claims map[string]any
	return claims, parsed.Claims(keys[0].Key, &claims)
}

// TestAuthSessionKeys: a session key supplied as credentials signs tokens that verify
// against what the service publishes; a key is rotated by putting a new one in front.
func TestAuthSessionKeys(t *testing.T) {
	before := sessionKeyHarness(t, 0)
	browser := before.browser()
	old := browser.login("alice", "").cookie(t, auth.CookieSession).Value

	claims, err := verifyWithPublishedKeys(t, before, old)
	require.NoError(t, err)
	assert.Equal(t, before.URL, claims["iss"])
	assert.Equal(t, "v2", claims["version"])
	assert.Equal(t, "key-0", claims["key_id"])
	assert.Equal(t, before.storage.user(t, "alice").ID, claims["sub"])
	assert.Equal(t, []any{"reader"}, claims["roles"])
	assert.Equal(t, 2, before.creds.Resolved(), "the session key and the client secret are resolved once, when the service is built")
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	assert.Equal(t, 2, before.creds.Resolved(), "a request resolves nothing")

	// The same service after its key was rotated: it shares the storage, the clock and
	// the base URL with the one before.
	before.creds.Add(auth.SessionKeyIdentity("key-1"), authtest.SigningCredentials(t, authtest.Key(t, 1)))
	before.reconfigure(func(cfg *odgv1alpha1.Config) { cfg.Auth.SessionKeys = []string{"key-1", "key-0"} })
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status, "the old key still verifies")
	renewed := browser.do(http.MethodPost, auth.PathRefresh, "", before.sameOrigin()...)
	require.Equal(t, http.StatusOK, renewed.Status)
	fresh := renewed.cookie(t, auth.CookieSession).Value
	claims, err = verifyWithPublishedKeys(t, before, fresh)
	require.NoError(t, err)
	assert.Equal(t, "key-1", claims["key_id"], "the first key signs")
	_, err = verifyWithPublishedKeys(t, before, old)
	require.NoError(t, err, "both keys are published")

	// Once the old key is taken out, its tokens are worth nothing.
	before.reconfigure(func(cfg *odgv1alpha1.Config) { cfg.Auth.SessionKeys = []string{"key-1"} })
	require.Equal(t, http.StatusUnauthorized, before.script().get("/api/v2/resources", bearer(old)...).Status)
	require.Equal(t, http.StatusOK, before.script().get("/api/v2/resources", bearer(fresh)...).Status)
	_, err = verifyWithPublishedKeys(t, before, old)
	require.Error(t, err)

	// A token of a service with other keys is no session here, whatever it says.
	stranger := sessionKeyHarness(t, 3)
	foreign := stranger.browser().login("admin", "").cookie(t, auth.CookieSession).Value
	require.Equal(t, http.StatusUnauthorized, before.script().get("/api/v2/resources", bearer(foreign)...).Status)
}

// TestAuthEphemeralSessionKey: a service without a configured session key makes one up
// and warns that this is for a single replica.
func TestAuthEphemeralSessionKey(t *testing.T) {
	h := newHarness(t, withConfig(func(cfg *odgv1alpha1.Config) { cfg.Auth.SessionKeys = nil }))
	assert.Contains(t, h.logs.String(), "level=WARN")
	assert.Contains(t, h.logs.String(), "session tokens are signed with a key this process made up")

	browser := h.browser()
	session := browser.login("alice", "").cookie(t, auth.CookieSession).Value
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
	claims, err := verifyWithPublishedKeys(t, h, session)
	require.NoError(t, err)
	assert.Regexp(t, `^ephemeral-[0-9a-f]{8}$`, claims["key_id"])

	// After a restart the key is another one, and the session is over: the session
	// token is signed, and the refresh token sealed, with a key nobody has any more.
	h.build()
	require.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/resources").Status)
	gone := browser.do(http.MethodPost, auth.PathRefresh, "", h.sameOrigin()...)
	require.Equal(t, http.StatusUnauthorized, gone.Status)
	assert.Contains(t, gone.Body, "there is no session to renew")
	require.Equal(t, http.StatusFound, browser.login("alice", "").Status)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/resources").Status)
}

// TestAuthCrossSiteRequests: a request that changes state and is authenticated by the
// session cookie has to come from a page of the service or of an allowed origin. A
// request that presents a token itself needs no such proof.
func TestAuthCrossSiteRequests(t *testing.T) {
	h := newHarness(t)
	browser := h.browser()
	session := browser.login("bob", "").cookie(t, auth.CookieSession).Value

	for name, tt := range map[string]struct {
		header []string
		want   int
	}{
		"a page of the service":         {[]string{"Origin", h.URL, "Sec-Fetch-Site", "same-origin"}, http.StatusOK},
		"a page of the service, older":  {[]string{"Origin", h.URL}, http.StatusOK},
		"a page of an allowed origin":   {[]string{"Origin", "https://ui.example.org", "Sec-Fetch-Site", "cross-site"}, http.StatusOK},
		"no browser":                    {nil, http.StatusOK},
		"a foreign page":                {[]string{"Origin", "https://evil.example.net", "Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		"a foreign page, older browser": {[]string{"Origin", "https://evil.example.net"}, http.StatusForbidden},
		"a page that hides its origin":  {[]string{"Origin", "null"}, http.StatusForbidden},
		"cross-site without an origin":  {[]string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		"the service on another port":   {[]string{"Origin", "http://127.0.0.1:1"}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			for _, request := range [][2]string{
				{http.MethodPost, "/api/v2/rescorings"},
				{http.MethodDelete, "/api/v2/rescorings/1"},
				{http.MethodPut, "/artefacts/metadata"},
				{http.MethodPost, "/api/v2/findings/query"},
			} {
				answered := browser.do(request[0], request[1], "{}", tt.header...)
				require.Equal(t, tt.want, answered.Status, "%s %s: %s", request[0], request[1], answered.Body)
				if tt.want == http.StatusForbidden {
					assert.Contains(t, answered.Body, "does not come from a page of this service")
				}

				// With the token in a header the request cannot be one a page of
				// another site made a browser send.
				withToken := h.script().do(request[0], request[1], "{}", append(bearer(session), tt.header...)...)
				assert.Equal(t, http.StatusOK, withToken.Status, "%s %s with a token", request[0], request[1])
			}
			// Reading changes nothing, and is not held to the rule.
			assert.Equal(t, http.StatusOK, browser.get("/api/v2/resources", tt.header...).Status)

			renewal := h.browser()
			require.Equal(t, http.StatusFound, renewal.login("bob", "").Status)
			assert.Equal(t, tt.want, renewal.do(http.MethodPost, auth.PathRefresh, "", tt.header...).Status, "the renewal of a session")
		})
	}
	assert.Contains(t, h.logs.String(), "a request was refused: it does not come from a page of the service")
}

// TestAuthRoutesNeedAuthentication: besides the public routes nothing is served
// without credentials, and nothing a role does not permit.
func TestAuthRoutesNeedAuthentication(t *testing.T) {
	h := newHarness(t)
	script := h.script()

	for _, path := range []string{
		auth.PathConfigs, auth.PathOpenIDConfiguration, auth.PathJWKS, auth.PathLogout,
		"/profiles", "/api/v2/openapi.yaml", "/dynamic/config.js", "/", "/assets/index.js", "/some/page",
	} {
		public := script.get(path)
		assert.Equalf(t, http.StatusOK, public.Status, "%s is public: %s", path, public.Body)
	}
	who := decode[caller](t, script.get("/profiles", bearer(h.token("admin"))...))
	assert.False(t, who.Authenticated, "a public route is served as it is, whatever the request presents")
	assert.Equal(t, http.StatusOK, script.get("/profiles", bearer("not-a-token")...).Status)

	for _, request := range [][2]string{
		{http.MethodGet, "/api/v2/resources"},
		{http.MethodGet, "/api/v2/scanners"},
		{http.MethodPost, "/api/v2/findings/query"},
		{http.MethodPost, "/api/v2/scan-reports"},
		{http.MethodGet, "/features"},
		{http.MethodPost, "/artefacts/metadata/query"},
		{http.MethodPut, "/artefacts/metadata"},
		{http.MethodGet, auth.PathUser},
		{http.MethodGet, auth.PathRBAC},
		{http.MethodHead, "/api/v2/resources"},
	} {
		refused := script.do(request[0], request[1], "")
		require.Equalf(t, http.StatusUnauthorized, refused.Status, "%s %s", request[0], request[1])
		assert.Equal(t, `Bearer realm="odg"`, refused.Header.Get("WWW-Authenticate"))
		assert.Equal(t, "no-store", refused.Header.Get("Cache-Control"))
		assert.Equal(t, "nosniff", refused.Header.Get("X-Content-Type-Options"))
		switch {
		case request[0] == http.MethodHead:
		case strings.HasPrefix(request[1], "/api/v2/"):
			assert.Equal(t, "application/json", refused.Header.Get("Content-Type"))
			failure := decode[odgv2.Error](t, refused)
			assert.Equal(t, odgv2.ErrorCodeUnauthenticated, failure.Error.Code)
			assert.NotEmpty(t, failure.Error.Message)
		default:
			assert.Equal(t, "text/plain; charset=utf-8", refused.Header.Get("Content-Type"))
			assert.Equal(t, "authentication is required: log in, or present a bearer token\n", refused.Body)
		}
	}

	// With credentials, a route the roles do not permit is forbidden.
	for _, tt := range []struct {
		subject string
		method  string
		path    string
		want    int
	}{
		{"alice", http.MethodGet, "/api/v2/resources", http.StatusOK},
		{"alice", http.MethodHead, "/api/v2/resources", http.StatusOK},
		{"alice", http.MethodPost, "/api/v2/findings/query", http.StatusOK},
		{"alice", http.MethodPost, "/artefacts/metadata/query", http.StatusOK},
		{"alice", http.MethodGet, auth.PathRBAC, http.StatusOK},
		{"alice", http.MethodPost, "/api/v2/rescorings", http.StatusForbidden},
		{"alice", http.MethodPut, "/artefacts/metadata", http.StatusForbidden},
		{"alice", http.MethodDelete, "/api/v2/rescorings/1", http.StatusForbidden},
		{"bob", http.MethodPost, "/api/v2/rescorings", http.StatusOK},
		{"bob", http.MethodGet, "/api/v2/triage-policies", http.StatusOK},
		{"bob", http.MethodPost, "/api/v2/triage-policies/h/activate", http.StatusForbidden},
		{"bob", http.MethodPost, "/api/v2/triage-policies/a%2Fb/activate", http.StatusForbidden},
		{"admin", http.MethodPost, "/api/v2/triage-policies/h/activate", http.StatusOK},
		{"scan-trivy", http.MethodPost, "/api/v2/scan-reports", http.StatusOK},
		{"scan-trivy", http.MethodGet, "/api/v2/scanners", http.StatusOK},
		{"scan-trivy", http.MethodGet, "/api/v2/resources", http.StatusForbidden},
		{"scan-trivy", http.MethodGet, auth.PathUser, http.StatusForbidden},
		{"scan-trivy", http.MethodGet, "/features", http.StatusForbidden},
	} {
		answered := script.do(tt.method, tt.path, "", bearer(h.token(tt.subject))...)
		require.Equalf(t, tt.want, answered.Status, "%s: %s %s: %s", tt.subject, tt.method, tt.path, answered.Body)
		if tt.want == http.StatusForbidden && strings.HasPrefix(tt.path, "/api/v2/") {
			failure := decode[odgv2.Error](t, answered)
			assert.Equal(t, odgv2.ErrorCodePermissionDenied, failure.Error.Code)
			assert.Contains(t, failure.Error.Message, "none of your roles permits")
		}
	}

	rbac := decode[auth.RBAC](t, script.get(auth.PathRBAC, bearer(h.token("alice"))...))
	assert.Equal(t, auth.Roles(), rbac.Roles)
	assert.Equal(t, auth.Permissions(), rbac.Permissions)

	machine := decode[auth.UserInfo](t, script.get(auth.PathUser, bearer(h.token("admin"))...))
	assert.Equal(t, h.idp.Issuer()+"#admin", machine.ID, "a client that is no stored user is known by its issuer and its subject")
	assert.Equal(t, "admin", machine.Identifiers[0].Identifier.Username)
	assert.Equal(t, []auth.Role{{Name: "admin", Permissions: []string{"admin"}}}, machine.Roles)
}

// TestAuthPublicRoutesAreTheListedOnes: a route is public because its pattern, method
// and path, is in the list, and for no other reason: not because its path looks like a
// public one, not for another method, another spelling or a path below it.
func TestAuthPublicRoutesAreTheListedOnes(t *testing.T) {
	h := newHarness(t)
	script := h.script()

	// Routes somebody mounted later, on paths where public ones are.
	for _, request := range [][2]string{
		{http.MethodPut, "/profiles"},
		{http.MethodPost, "/profiles"},
		{http.MethodPost, "/dynamic"},
		{http.MethodPost, "/ready"},
		{http.MethodPost, "/healthz"},
		{http.MethodPost, "/metrics"},
		{http.MethodGet, "/auth/oidc/later"},
		{http.MethodGet, "/auth/oidc/x"},
		{http.MethodGet, "/auth/oidc/callback"},
		{http.MethodGet, "/auth/configs/more"},
		{http.MethodGet, "/openid/v1/JWKS"},
	} {
		refused := script.do(request[0], request[1], "")
		require.Equalf(t, http.StatusUnauthorized, refused.Status, "%s %s: %s", request[0], request[1], refused.Body)
		served := script.do(request[0], request[1], "", bearer(h.token("admin"))...)
		require.Equalf(t, http.StatusOK, served.Status, "%s %s", request[0], request[1])
		assert.Truef(t, decode[caller](t, served).Authenticated, "%s %s is served to somebody", request[0], request[1])
	}

	// A public route answers the method it is listed with; no route answers another.
	for _, request := range [][2]string{
		{http.MethodPost, auth.PathConfigs},
		{http.MethodPost, auth.PathLogout},
		{http.MethodDelete, auth.PathRefresh},
		{http.MethodPost, auth.PathLogin},
		{http.MethodPost, auth.CallbackPath(providerName)},
		{http.MethodPut, auth.PathJWKS},
		{http.MethodDelete, "/api/v2/openapi.yaml"},
		{http.MethodPatch, "/dynamic/config.js"},
	} {
		other := script.do(request[0], request[1], "", bearer(h.token("admin"))...)
		assert.Equalf(t, http.StatusMethodNotAllowed, other.Status, "%s %s", request[0], request[1])
	}

	// Another spelling of a route is another address. What answers it, if anything, is
	// the dashboard, which knows nobody: neither who calls, nor what the route knows.
	for _, path := range []string{"/auth/user/", "/AUTH/user", "/auth/User", "/auth//user", "/Auth/rbac", "/auth/rbac/"} {
		elsewhere := script.get(path, bearer(h.token("admin"))...)
		if elsewhere.Status/100 == 3 {
			// The router cleans a path with an empty segment and says where it is.
			assert.Equal(t, "/auth/user", elsewhere.Header.Get("Location"), path)
			continue
		}
		require.Equalf(t, http.StatusOK, elsewhere.Status, "%s: %s", path, elsewhere.Body)
		assert.JSONEq(t, `{"authenticated":false,"user_id":"","issuer":"","subject":"","email":"","display_name":"","bindings":[]}`, elsewhere.Body, path)
	}
	assert.Equal(t, http.StatusUnauthorized, script.get(auth.PathUser).Status)

	// The list itself: every entry is a method and a path, and the middleware knows a
	// route by exactly that.
	for _, pattern := range auth.PublicRoutes() {
		method, path, found := strings.Cut(pattern, " ")
		require.Truef(t, found, "%q names a method", pattern)
		assert.Containsf(t, []string{http.MethodGet, http.MethodPost}, method, "%q", pattern)
		assert.Truef(t, strings.HasPrefix(path, "/"), "%q names a path", pattern)
		assert.NotContainsf(t, path, "*", "%q is one route", pattern)
		assert.Truef(t, auth.IsPublic(pattern), "%q", pattern)
		assert.Falsef(t, auth.IsPublic(path), "%q without its method routes every method, and is not public", pattern)
	}
	for _, pattern := range []string{
		"", "/", "GET", "POST /", "PUT /profiles", "GET /profiles/", "GET /PROFILES", "get /profiles", "GET example.org/profiles",
		"GET /auth/oidc/", "GET /auth/oidc/{rest...}", "GET /auth/oidc/callback", "GET /auth/oidc/callback/{provider}/x", "GET /{anything...}",
		"GET /auth/user", "GET /auth/rbac", "POST /auth/logout", "GET /auth/refresh", "GET /auth",
	} {
		assert.Falsef(t, auth.IsPublic(pattern), "%q", pattern)
	}
	assert.True(t, auth.IsPublic("GET  /profiles"), "the router takes more than one space between method and path")
}

// TestAuthRequestsAreJudgedByTheirRoute: an address can be written so that it decodes
// to a path the router did not see, because an escaped slash separates nothing for the
// router. Whether a request is public, and whether a role permits it, is decided for
// the route that serves it as well as for the path it decodes to.
func TestAuthRequestsAreJudgedByTheirRoute(t *testing.T) {
	h := newHarness(t)
	script := h.script()

	// The address decodes to a path below /auth/oidc/, which is public; the router
	// took it for a route that is not.
	const disguised = "/auth%2Foidc%2Fx/y/z"
	hidden := script.get(disguised)
	require.Equal(t, http.StatusUnauthorized, hidden.Status, "%s", hidden.Body)
	served := decode[caller](t, script.get(disguised, bearer(h.token("admin"))...))
	assert.True(t, served.Authenticated, "the route behind the address is one that needs authentication")

	// The address decodes to the one route a scanner may POST to; the router took it
	// for another.
	smuggled := script.do(http.MethodPost, "/api%2Fv2%2Fscan-reports", "{}", bearer(h.token("scan-trivy"))...)
	require.Equal(t, http.StatusForbidden, smuggled.Status, "%s", smuggled.Body)
	require.Equal(t, http.StatusOK, script.do(http.MethodPost, "/api/v2/scan-reports", "{}", bearer(h.token("scan-trivy"))...).Status)

	// The other way round: the route is one a writer may call, the path it decodes to
	// lies below what a writer may not touch.
	below := script.get("/api/v2/triage-policies%2Fx", bearer(h.token("bob"))...)
	require.Equal(t, http.StatusForbidden, below.Status, "%s", below.Body)
	require.Equal(t, http.StatusOK, script.get("/api/v2/triage-policies%2Fx", bearer(h.token("admin"))...).Status)
}

// TestAuthDisabled: with authentication turned off everybody is the anonymous
// administrator, and the dashboard finds a session without anybody logging in. A page
// of another site still cannot make the browser of somebody who reaches the service
// change anything.
func TestAuthDisabled(t *testing.T) {
	h := newHarness(t, func(h *harness) {
		disabled := true
		h.config.Auth = &odgv1alpha1.Auth{Disabled: &disabled}
		h.storage = nil
	})
	script := h.script()
	anonymous := caller{Authenticated: true, Subject: "anonymous", DisplayName: "anonymous", Bindings: []string{"admin:.*"}}

	for _, request := range [][2]string{
		{http.MethodGet, "/api/v2/resources"},
		{http.MethodPost, "/api/v2/triage-policies/h/activate"},
		{http.MethodPut, "/artefacts/metadata"},
		{http.MethodGet, "/features"},
	} {
		// Whatever a request presents, nobody looks at it.
		who := decode[caller](t, script.do(request[0], request[1], "{}", "Authorization", "Bearer nothing"))
		assert.Equal(t, anonymous, who)
	}

	// The same-origin rule for requests that change state holds all the same.
	for name, tt := range map[string]struct {
		header []string
		want   int
	}{
		"a page of the service":        {[]string{"Origin", h.URL, "Sec-Fetch-Site", "same-origin"}, http.StatusOK},
		"a page of an allowed origin":  {[]string{"Origin", "https://ui.example.org", "Sec-Fetch-Site", "cross-site"}, http.StatusOK},
		"no browser":                   {nil, http.StatusOK},
		"a foreign page":               {[]string{"Origin", "https://evil.example.net", "Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		"a foreign page with a token":  {[]string{"Origin", "https://evil.example.net", "Authorization", "Bearer nothing"}, http.StatusForbidden},
		"a page that hides its origin": {[]string{"Origin", "null"}, http.StatusForbidden},
		"cross-site without an origin": {[]string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		"the service on another port":  {[]string{"Origin", "http://127.0.0.1:1"}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			for _, request := range [][2]string{
				{http.MethodPost, "/api/v2/triage-policies/h/activate"},
				{http.MethodPut, "/artefacts/metadata"},
				{http.MethodDelete, "/api/v2/rescorings/1"},
				{http.MethodPost, auth.PathRefresh},
				{http.MethodPost, auth.PathAuth},
			} {
				answered := script.do(request[0], request[1], "{}", tt.header...)
				require.Equalf(t, tt.want, answered.Status, "%s %s: %s", request[0], request[1], answered.Body)
				if tt.want == http.StatusForbidden {
					assert.Contains(t, answered.Body, "does not come from a page of this service")
				}
			}
			// Reading changes nothing, and is not held to the rule.
			assert.Equal(t, anonymous, decode[caller](t, script.get("/api/v2/resources", tt.header...)))
		})
	}

	assert.Equal(t, "[]", script.get(auth.PathConfigs).Body, "there is nothing to log in with, and no need to")
	for _, path := range []string{auth.PathRefresh, auth.PathAuth} {
		session := script.do(http.MethodPost, path, "")
		require.Equal(t, http.StatusOK, session.Status, path)
		assert.Equal(t, auth.SessionInfo{Version: "v2", Expiry: h.now.Now().Add(5 * time.Minute).Unix()}, decode[auth.SessionInfo](t, session))
		assert.Empty(t, session.Cookies)
	}
	info := decode[auth.UserInfo](t, script.get(auth.PathUser))
	assert.Equal(t, "anonymous", info.ID)
	assert.Equal(t, "anonymous", info.Identifiers[0].Identifier.Username)
	assert.Equal(t, []auth.Role{{Name: "admin", Permissions: []string{"admin"}}}, info.Roles)
	assert.Equal(t, http.StatusOK, script.get(auth.PathLogout).Status)
	assert.Equal(t, http.StatusNotFound, script.get(auth.PathLogin+"?provider=corp").Status)
	assert.Equal(t, http.StatusNotFound, script.get(auth.CallbackPath(providerName)+"?state=x&code=y").Status)
	assert.JSONEq(t, `{"keys":[]}`, script.get(auth.PathJWKS).Body)
	assert.Zero(t, h.idp.Requests(authtest.PathDiscovery))
}

// TestAuthServiceOptions: a service that could not authenticate anybody, or could be
// talked into accepting the wrong tokens, is not built.
func TestAuthServiceOptions(t *testing.T) {
	enabled := func() *odgv1alpha1.Auth {
		return &odgv1alpha1.Auth{OIDC: []odgv1alpha1.OIDCProvider{{Name: "corp", Issuer: "https://idp.example.org", ClientID: client}}}
	}
	server := &odgv1alpha1.Server{BaseURL: "https://odg.example.org"}
	storage := newMemory(time.Now)
	for name, tt := range map[string]struct {
		options auth.Options
		wantErr string
	}{
		"no auth section": {auth.Options{Server: server, Storage: storage}, "the auth section of odg.config.ocm.software is missing"},
		"no base URL":     {auth.Options{Auth: enabled(), Storage: storage}, "server.baseURL of odg.config.ocm.software is required"},
		"no storage":      {auth.Options{Server: server, Auth: enabled()}, "the storage is required"},
		"no provider":     {auth.Options{Server: server, Auth: &odgv1alpha1.Auth{}, Storage: storage}, "names no provider"},
		"the service as its own provider": {
			auth.Options{Server: &odgv1alpha1.Server{BaseURL: "https://idp.example.org/"}, Auth: enabled(), Storage: storage},
			"has the base URL of the service as its issuer",
		},
		"two providers with one issuer": {
			auth.Options{Server: server, Storage: storage, Auth: &odgv1alpha1.Auth{OIDC: []odgv1alpha1.OIDCProvider{
				{Name: "one", Issuer: "https://idp.example.org", ClientID: client}, {Name: "two", Issuer: "https://idp.example.org", ClientID: "other"},
			}}},
			`providers "one" and "two" have the same issuer`,
		},
		"two providers with one name": {
			auth.Options{Server: server, Storage: storage, Auth: &odgv1alpha1.Auth{OIDC: []odgv1alpha1.OIDCProvider{
				{Name: "corp", Issuer: "https://idp.example.org", ClientID: client}, {Name: "corp", Issuer: "https://idp.example.net", ClientID: client},
			}}},
			`two providers are named "corp"`,
		},
		"a session that lasts no time": {
			auth.Options{Server: server, Storage: storage, Auth: &odgv1alpha1.Auth{OIDC: enabled().OIDC, SessionMaxAge: typesv1.NewDuration(0)}},
			"auth.sessionMaxAge is 0s",
		},
		"a session key that is not there": {
			auth.Options{Server: server, Storage: storage, Credentials: &authtest.Credentials{}, Auth: &odgv1alpha1.Auth{
				SessionKeys: []string{"missing"}, OIDC: enabled().OIDC,
			}},
			`no credentials for session key "missing"`,
		},
		"a role binding that cannot be read": {
			auth.Options{Server: server, Storage: storage, Auth: &odgv1alpha1.Auth{OIDC: []odgv1alpha1.OIDCProvider{{
				Name: "corp", Issuer: "https://idp.example.org", ClientID: client,
				RoleBindings: []odgv1alpha1.RoleBinding{{Subjects: []odgv1alpha1.Subject{subject("(")}, Roles: []string{"reader"}}},
			}}}},
			`provider "corp": roleBindings[0]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := auth.NewService(t.Context(), tt.options)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err := auth.NewStorage(nil)
	require.Error(t, err)
	_, err = auth.New(t.Context(), nil)
	require.Error(t, err)
}
