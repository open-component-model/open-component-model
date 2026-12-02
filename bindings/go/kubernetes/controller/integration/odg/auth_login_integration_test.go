package odg_test

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
)

// authVerified verifies a session token the way another service would: with the keys
// the service publishes about itself.
func authVerified(t *testing.T, e *authEnv, token string) map[string]any {
	t.Helper()
	script := e.agent(false)
	configuration := authDecoded[auth.OpenIDConfiguration](t, script.get(auth.PathOpenIDConfiguration))
	assert.Equal(t, authBase, configuration.Issuer)
	assert.Equal(t, authBase+"/openid/v1/jwks", configuration.JWKSURI)
	var published jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal([]byte(script.get(configuration.JWKSURI).Body), &published))
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	require.Len(t, parsed.Headers, 1)
	keys := published.Key(parsed.Headers[0].KeyID)
	require.Len(t, keys, 1, "the key that signed the token is published")
	require.True(t, keys[0].IsPublic())
	var claims map[string]any
	require.NoError(t, parsed.Claims(keys[0].Key, &claims))
	return claims
}

// Test_Integration_AuthBrowserLogin drives a session through the service as the odg
// binary runs it: the login with the provider, requests of the API with the session,
// its renewal and the logout, with what each of them leaves in the database, in the
// history and in the log.
func Test_Integration_AuthBrowserLogin(t *testing.T) {
	secret := authtest.Secret(t)
	e := authStart(t, authWithClientSecret(secret))
	browser, script := e.agent(true), e.agent(false)
	var sensitive []string

	// Nothing but the public routes is served without credentials.
	for _, path := range []string{"/", "/dynamic/config.js", "/api/v2/openapi.yaml", auth.PathConfigs, auth.PathJWKS, auth.PathOpenIDConfiguration} {
		assert.Equalf(t, http.StatusOK, script.get(path).Status, "%s is public", path)
	}
	for _, path := range []string{"/ready", "/healthz"} {
		probed := script.get(path)
		assert.Equalf(t, http.StatusOK, probed.Status, "%s is public", path)
		assert.Equal(t, "ok\n", probed.Body, "and says nothing but that")
	}
	gone := script.get(auth.PathCallback + "?state=x&code=y")
	assert.Equal(t, http.StatusNotFound, gone.Status, "there is no callback for all providers any more: %s", gone.Body)
	closed := script.get("/api/v2/scan-policies")
	require.Equal(t, http.StatusUnauthorized, closed.Status)
	assert.Equal(t, odgv2.ErrorCodeUnauthenticated, authDecoded[odgv2.Error](t, closed).Error.Code)
	require.Equal(t, http.StatusUnauthorized, script.get(auth.PathUser).Status)
	require.Zero(t, e.idp.Requests(authtest.PathDiscovery), "the service started without asking the provider anything")

	// The dashboard asks how to log in and sends the browser there.
	configs := authDecoded[[]auth.AuthConfig](t, script.get(auth.PathConfigs))
	require.Equal(t, []auth.AuthConfig{{Name: authProvider, Type: "oidc", LoginURL: authBase + "/auth/oidc/login?provider=corp"}}, configs)
	e.idp.SetUser("admin", map[string]any{"email": "admin@example.org", "name": "The Admin"})
	home := authBase + "/#/component?name=example.org/app"
	started := browser.get(configs[0].LoginURL + "&redirect=" + url.QueryEscape(home))
	atProvider := started.location(t)
	state := started.cookie(t, auth.CookieState)
	assert.True(t, state.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, state.SameSite)
	assert.Equal(t, authBase+"/auth/oidc/callback/corp", atProvider.Query().Get("redirect_uri"))
	assert.Zero(t, e.count(`SELECT count(*) FROM oidc_flows`), "nothing is stored for a login that is under way: the browser keeps it, sealed")
	assert.NotContains(t, state.Value, atProvider.Query().Get("state"))
	sensitive = append(sensitive, state.Value, atProvider.Query().Get("state"), atProvider.Query().Get("nonce"))

	// The provider sends it back, and the service redeems the code.
	callback := browser.get(atProvider.String()).location(t)
	finished := browser.get(callback.String())
	assert.Equal(t, home, finished.location(t).String())
	redeemed := e.idp.LastTokenRequest()
	assert.Equal(t, atProvider.Query().Get("code_challenge"), oauth2.S256ChallengeFromVerifier(redeemed.Get("code_verifier")))
	assert.Equal(t, authBase+"/auth/oidc/callback/corp", redeemed.Get("redirect_uri"))
	assert.Equal(t, 1, e.idp.Requests(authtest.PathToken))
	session := finished.cookie(t, auth.CookieSession)
	refresh := finished.cookie(t, auth.CookieRefresh)
	assert.InDelta(t, (24 * time.Hour).Seconds(), refresh.MaxAge, 60, "the browser keeps the refresh token as long as the session lasts")
	for _, c := range []*http.Cookie{session, refresh} {
		assert.True(t, c.HttpOnly, c.Name)
		assert.Equal(t, http.SameSiteStrictMode, c.SameSite, c.Name)
		assert.False(t, c.Secure, "%s: the base URL of the test is http", c.Name)
	}
	assert.Equal(t, "/", session.Path)
	assert.Equal(t, "/auth", refresh.Path)
	sensitive = append(sensitive, callback.Query().Get("code"), redeemed.Get("code_verifier"), e.idp.LastIDToken(), secret, session.Value, refresh.Value)

	admin := e.user("admin")
	assert.Equal(t, e.idp.Issuer(), admin.Issuer)
	assert.Equal(t, "admin@example.org", admin.Email)
	assert.Equal(t, "The Admin", admin.DisplayName)
	require.Len(t, admin.Roles, 1)
	assert.Equal(t, "admin", admin.Roles[0].Role)
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM oidc_flows WHERE state = $1 AND provider = 'corp' AND nonce = '' AND verifier = '' AND redirect = ''`,
		atProvider.Query().Get("state")), "the login is finished, and that is all that is kept of it")
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid`, admin.ID))
	assert.Equal(t, int64(1), e.count(
		`SELECT count(*) FROM refresh_tokens WHERE expires_at = login_at + interval '24 hours' AND login_at BETWEEN now() - interval '5 minutes' AND now() + interval '5 minutes'`),
		"the token is worth something until the session ends, a day after the login")
	assert.Zero(t, e.count(`SELECT count(*) FROM refresh_tokens WHERE encode(token_hash, 'escape') = $1`, refresh.Value), "only the hash of the token is stored")
	assert.Equal(t, int64(1), e.count(
		`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1 AND data->>'provider' = 'corp' AND data->>'method' = 'oidc' AND data->>'subject' = 'admin'`,
		admin.ID))

	// The session token is one of the session key from the credentials: it verifies
	// against what the service publishes.
	claims := authVerified(t, e, session.Value)
	assert.Equal(t, authBase, claims["iss"])
	assert.Equal(t, admin.ID, claims["sub"])
	assert.Equal(t, authSessionKey, claims["key_id"])
	assert.Equal(t, []any{"admin"}, claims["roles"])
	issued, _ := claims["iat"].(float64)
	expires, _ := claims["exp"].(float64)
	assert.InDelta(t, (5 * time.Minute).Seconds(), expires-issued, 0)

	// Requests of the API are now those of the administrator.
	put := browser.do(http.MethodPut, "/api/v2/scan-policies/a.x.app",
		`{"tenant":"a/x","origin":{},"spec":{"repository":`+apiRepository+`,"component":"example.org/a"}}`, authSameOrigin()...)
	require.Equal(t, http.StatusOK, put.Status, "%s", put.Body)
	listed := authDecoded[odgv2.ScanPolicyList](t, browser.get("/api/v2/scan-policies"))
	require.Len(t, listed.Policies, 1)
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'scan_policy.put' AND actor = $1`, admin.ID),
		"what the user changes is in the history under the id of the user")
	info := authDecoded[auth.UserInfo](t, browser.get(auth.PathUser))
	assert.Equal(t, admin.ID, info.ID)
	assert.Equal(t, "The Admin", info.Identifiers[0].Identifier.Username)

	// A page of another site cannot make the browser change anything.
	forged := browser.do(http.MethodDelete, "/api/v2/scan-policies/a.x.app", "", "Origin", "https://evil.example.net", "Sec-Fetch-Site", "cross-site")
	require.Equal(t, http.StatusForbidden, forged.Status)
	assert.Equal(t, odgv2.ErrorCodePermissionDenied, authDecoded[odgv2.Error](t, forged).Error.Code)
	require.Len(t, authDecoded[odgv2.ScanPolicyList](t, browser.get("/api/v2/scan-policies")).Policies, 1)

	// The dashboard renews the session: the refresh token is replaced, the session
	// still ends a day after the login.
	renewed := browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...)
	require.Equal(t, http.StatusOK, renewed.Status, "%s", renewed.Body)
	meta := authDecoded[auth.SessionInfo](t, renewed)
	assert.Equal(t, "v2", meta.Version)
	assert.InDelta(t, time.Now().Add(auth.SessionLifetime).Unix(), meta.Expiry, 60)
	assert.InDelta(t, time.Now().Add(24*time.Hour).Unix(), meta.SessionExpiry, 60)
	second := renewed.cookie(t, auth.CookieRefresh)
	require.NotEqual(t, refresh.Value, second.Value)
	assert.Equal(t, int64(1), e.count(`SELECT count(DISTINCT login_at) FROM refresh_tokens WHERE user_id = $1::uuid`, admin.ID),
		"the token it was exchanged for continues the session of the login")
	assert.Equal(t, int64(3), e.count(`SELECT count(*) FROM refresh_tokens`), "the new token, and the two records that the old one was exchanged")
	sensitive = append(sensitive, second.Value, renewed.cookie(t, auth.CookieSession).Value)
	require.Equal(t, http.StatusOK, browser.get("/api/v2/scan-policies").Status)

	// A second request with the first refresh token, right after the one that
	// exchanged it, is what two tabs of a browser do: it gets nothing, and nothing ends.
	thief := e.agent(false)
	raced := thief.do(http.MethodPost, auth.PathRefresh, "", "Cookie", auth.CookieRefresh+"="+refresh.Value)
	require.Equal(t, http.StatusConflict, raced.Status, "%s", raced.Body)
	assert.Empty(t, raced.Cookies)
	require.Equal(t, http.StatusOK, browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...).Status, "the session of the user goes on")

	// Whoever presents it once more holds a token that was exchanged, and somebody
	// else its successor: every session of the user ends.
	reused := thief.do(http.MethodPost, auth.PathRefresh, "", "Cookie", auth.CookieRefresh+"="+refresh.Value)
	require.Equal(t, http.StatusUnauthorized, reused.Status, "%s", reused.Body)
	assert.Zero(t, e.count(`SELECT count(*) FROM refresh_tokens`))
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1 AND data->>'cause' = 'refresh_token_reuse'`, admin.ID))
	ended := browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...)
	require.Equal(t, http.StatusUnauthorized, ended.Status)
	assert.Negative(t, ended.cookie(t, auth.CookieRefresh).MaxAge)
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`), "a session that was ended is not ended again")

	// The user logs in again, in two browsers, and logs out in one of them.
	other := e.agent(true)
	require.Equal(t, http.StatusFound, browser.login("admin").Status)
	require.Equal(t, http.StatusFound, other.login("admin").Status)
	sensitive = append(sensitive, browser.held(auth.PathRefresh, auth.CookieRefresh), other.held(auth.PathRefresh, auth.CookieRefresh))
	assert.Equal(t, int64(2), e.count(`SELECT count(*) FROM refresh_tokens`))
	require.Equal(t, http.StatusOK, browser.get(auth.PathLogout).Status)
	assert.Zero(t, e.count(`SELECT count(*) FROM refresh_tokens`), "a logout ends every session of the user")
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1 AND data->>'cause' = 'logout'`, admin.ID))
	require.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/scan-policies").Status)
	require.Equal(t, http.StatusUnauthorized, browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...).Status)
	require.Equal(t, http.StatusUnauthorized, other.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...).Status)

	// Nothing that proves who somebody is was written to the log.
	logs := e.logs.String()
	require.Contains(t, logs, "a user logged in")
	require.Contains(t, logs, "a user logged out")
	require.Contains(t, logs, "had been exchanged before")
	require.Contains(t, logs, "path=/auth/oidc/login", "the login is logged")
	assert.NotContains(t, logs, "path="+auth.PathCallback, "the callback, whose address carries the code, is not")
	for _, value := range sensitive {
		require.NotEmpty(t, value)
		assert.NotContains(t, logs, value)
	}
	assert.NotContains(t, logs, "BEGIN PRIVATE KEY")
}

// Test_Integration_AuthCallbackOnce: against the database, a login is finished once,
// whoever comes with its callback how often and at which moment, and a login nobody
// finished leaves nothing behind.
func Test_Integration_AuthCallbackOnce(t *testing.T) {
	e := authStart(t)

	t.Run("a second time", func(t *testing.T) {
		browser := e.agent(true)
		e.idp.SetUser("admin", nil)
		callback := browser.start("")
		sealed := browser.held("/auth/oidc/callback/corp", auth.CookieState)
		require.Equal(t, http.StatusFound, browser.get(callback.String()).Status)
		require.Equal(t, http.StatusBadRequest, browser.get(callback.String()).Status, "the browser has forgotten the login")

		// With a copy of the cookie: the provider redeems a code once.
		replayed := browser.get(callback.String(), "Cookie", auth.CookieState+"="+sealed)
		require.Equal(t, http.StatusUnauthorized, replayed.Status, "%s", replayed.Body)
		assert.Equal(t, 2, e.idp.Requests(authtest.PathToken))
		assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM refresh_tokens`))
		assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
	})

	t.Run("with a provider that redeems a code as often as it is asked", func(t *testing.T) {
		e.idp.KeepCodes(true)
		t.Cleanup(func() { e.idp.KeepCodes(false) })
		tokens, logins := e.count(`SELECT count(*) FROM refresh_tokens`), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`)
		browser := e.agent(true)
		e.idp.SetUser("admin", nil)
		callback := browser.start("")
		sealed := browser.held("/auth/oidc/callback/corp", auth.CookieState)

		// The callback comes many times at the same moment, each time with the cookie:
		// one of them is the login.
		const callers = 6
		statuses := make(chan int, callers)
		for range callers {
			caller := e.agent(false)
			go func() {
				statuses <- caller.get(callback.String(), "Cookie", auth.CookieState+"="+sealed).Status
			}()
		}
		answered := map[int]int{}
		for range callers {
			answered[<-statuses]++
		}
		assert.Equal(t, map[int]int{http.StatusFound: 1, http.StatusBadRequest: callers - 1}, answered)
		assert.Equal(t, tokens+1, e.count(`SELECT count(*) FROM refresh_tokens`))
		assert.Equal(t, logins+1, e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))

		// And once more, later.
		late := e.agent(false).get(callback.String(), "Cookie", auth.CookieState+"="+sealed)
		require.Equal(t, http.StatusBadRequest, late.Status)
		assert.Contains(t, late.Body, "has expired or was finished already")
		assert.Equal(t, logins+1, e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
	})

	t.Run("logins nobody finishes", func(t *testing.T) {
		flows := e.count(`SELECT count(*) FROM oidc_flows`)
		for range 50 {
			require.Equal(t, http.StatusFound, e.agent(false).get(auth.PathLogin+"?provider=corp&redirect="+url.QueryEscape(authBase+"/#/x")).Status)
		}
		assert.Equal(t, flows, e.count(`SELECT count(*) FROM oidc_flows`), "starting a login writes nothing to the database")
	})

	t.Run("in another browser", func(t *testing.T) {
		attacker := e.agent(true)
		e.idp.SetUser("admin", nil)
		callback := attacker.start("")
		victim := e.agent(true)
		forged := victim.get(callback.String())
		require.Equal(t, http.StatusBadRequest, forged.Status)
		assert.Contains(t, forged.Body, "not started in this browser")
		require.Equal(t, http.StatusUnauthorized, victim.get("/api/v2/scan-policies").Status)
		require.Equal(t, http.StatusFound, attacker.get(callback.String()).Status, "the login of the attacker is not used up by the victim")
	})

	t.Run("by somebody without a role", func(t *testing.T) {
		before := e.count(`SELECT count(*) FROM events`)
		browser := e.agent(true)
		refused := browser.login("mallory")
		require.Equal(t, http.StatusForbidden, refused.Status)
		assert.Contains(t, refused.Body, "no role binding names you")
		assert.Zero(t, e.count(`SELECT count(*) FROM users WHERE subject = 'mallory'`))
		assert.Equal(t, before, e.count(`SELECT count(*) FROM events`))
		require.Equal(t, http.StatusUnauthorized, browser.get("/api/v2/scan-policies").Status)
	})
}

// Test_Integration_AuthSessionAge: auth.sessionMaxAge of the configuration is how long
// a session of a browser lasts, in the cookie, in what the dashboard is told, and in
// the database, whose clock ends the session whatever a token says.
func Test_Integration_AuthSessionAge(t *testing.T) {
	e := authStart(t, authWithSessionMaxAge("6h"))
	browser := e.agent(true)
	finished := browser.login("reader-a")
	require.Equal(t, http.StatusFound, finished.Status, "%s", finished.Body)
	assert.InDelta(t, (6 * time.Hour).Seconds(), finished.cookie(t, auth.CookieRefresh).MaxAge, 60)
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM refresh_tokens WHERE expires_at = login_at + interval '6 hours'`))

	renewed := browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...)
	require.Equal(t, http.StatusOK, renewed.Status, "%s", renewed.Body)
	meta := authDecoded[auth.SessionInfo](t, renewed)
	assert.InDelta(t, time.Now().Add(6*time.Hour).Unix(), meta.SessionExpiry, 60)
	assert.InDelta(t, (6 * time.Hour).Seconds(), renewed.cookie(t, auth.CookieRefresh).MaxAge, 60)
	assert.Equal(t, int64(1), e.count(`SELECT count(DISTINCT login_at) FROM refresh_tokens`), "renewing a session does not make it younger")
	assert.Zero(t, e.count(`SELECT count(*) FROM refresh_tokens WHERE expires_at > login_at + interval '6 hours'`))

	// The session reaches its age in the database.
	e.db.Exec(t, `UPDATE refresh_tokens SET expires_at = now() - interval '5 minutes'`)
	over := browser.do(http.MethodPost, auth.PathRefresh, "", authSameOrigin()...)
	require.Equal(t, http.StatusUnauthorized, over.Status, "%s", over.Body)
	assert.Contains(t, over.Body, "the session has ended")
	assert.Negative(t, over.cookie(t, auth.CookieRefresh).MaxAge)
	assert.Zero(t, e.count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`), "a session that reached its age is not one somebody ended")
}

// Test_Integration_AuthMachineClient: a client presents a token of the provider with
// every request, or logs in with it once and goes on with the session, as the
// odg-client does.
func Test_Integration_AuthMachineClient(t *testing.T) {
	e := authStart(t)
	script := e.agent(false)

	listed, err := e.api("admin").ListScanPoliciesWithResponse(t.Context(), &odgv2.ListScanPoliciesParams{})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
	assert.Zero(t, e.count(`SELECT count(*) FROM users`), "a token that is only verified stores no user")
	assert.Zero(t, e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))

	// What a client changes with a token is in the history under the issuer and the
	// subject of the token: no user is stored for it, and a subject alone is no name.
	e.policy("b.y.app", "b/y", "example.org/b")
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'scan_policy.put' AND actor = $1`, e.idp.Issuer()+"#admin"))
	nonce := e.idp.Claims("admin", authClient)
	nonce["nonce"] = "of-a-login"

	for name, header := range map[string][]string{
		"no token":                             nil,
		"not a token":                          authBearer("not-a-token"),
		"unsigned":                             authBearer(authtest.UnsignedToken(t, e.idp.Claims("admin", authClient))),
		"a shared secret":                      authBearer(e.idp.SharedSecretToken(e.idp.Claims("admin", authClient))),
		"a foreign key":                        authBearer(e.idp.ForeignToken(e.idp.Claims("admin", authClient))),
		"another audience":                     authBearer(e.idp.Token(e.idp.Claims("admin", "somebody-else"))),
		"the ID token of a login of a browser": authBearer(e.idp.Token(nonce)),
	} {
		refused := script.get("/api/v2/scan-policies", header...)
		require.Equalf(t, http.StatusUnauthorized, refused.Status, "%s: %s", name, refused.Body)
		assert.Equal(t, odgv2.ErrorCodeUnauthenticated, authDecoded[odgv2.Error](t, refused).Error.Code, name)
	}
	stranger := script.get("/api/v2/scan-policies", authBearer(e.token("mallory"))...)
	require.Equal(t, http.StatusForbidden, stranger.Status)

	// The login of the odg-client.
	logged := script.do(http.MethodPost, auth.PathAuth, "", authBearer(e.token("writer-b"))...)
	require.Equal(t, http.StatusOK, logged.Status, "%s", logged.Body)
	meta := authDecoded[auth.SessionInfo](t, logged)
	assert.Equal(t, "v2", meta.Version)
	session := logged.cookie(t, auth.CookieSession).Value
	writer := e.user("writer-b")
	assert.Zero(t, e.count(`SELECT count(*) FROM refresh_tokens`), "a machine client gets nothing that lives long")
	assert.Equal(t, int64(1), e.count(`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1 AND data->>'method' = 'bearer'`, writer.ID))
	assert.Equal(t, writer.ID, authVerified(t, e, session)["sub"])

	policies := authDecoded[odgv2.ScanPolicyList](t, script.get("/api/v2/scan-policies", authBearer(session)...))
	require.Len(t, policies.Policies, 1, "the writer of b/… sees the policy of b/y")
	info := authDecoded[auth.UserInfo](t, script.get(auth.PathUser, authBearer(session)...))
	assert.Equal(t, writer.ID, info.ID)
	require.Len(t, info.Roles, 1)
	assert.Equal(t, "writer", info.Roles[0].Name)
	assert.Equal(t, "writer", info.Bindings[0].Role)
	assert.Equal(t, []string{"b/.*"}, info.Bindings[0].Tenants)

	legacy := script.do(http.MethodPost, auth.PathAuth, `{"access_token":"x","api_url":"https://api.github.com"}`)
	require.Equal(t, http.StatusBadRequest, legacy.Status)
	assert.Contains(t, legacy.Body, "unsupported login method")
}

// Test_Integration_AuthStartup: what the authentication needs to work is checked when
// the service starts; what it can do without is not.
func Test_Integration_AuthStartup(t *testing.T) {
	t.Run("a session key without credentials stops the start", func(t *testing.T) {
		e := authPrepare(t)
		failed := startService(t, nil, authConfig(t, e, authWithMissingSessionKey()))
		err := failed.ended()
		require.ErrorContains(t, err, `component "auth" of role "api"`)
		require.ErrorContains(t, err, `no credentials for session key "odg-session"`)
		require.ErrorContains(t, err, "{type: RSA/v1, algorithm: RSASSA-PKCS1-V1_5, signature: odg-session}")
	})

	t.Run("without a session key the service makes one up and says so", func(t *testing.T) {
		e := authStart(t, authWithoutSessionKey())
		assert.Contains(t, e.logs.String(), "session tokens are signed with a key this process made up")
		browser := e.agent(true)
		session := browser.login("admin").cookie(t, auth.CookieSession).Value
		assert.Regexp(t, `^ephemeral-[0-9a-f]{8}$`, authVerified(t, e, session)["key_id"])
		require.Equal(t, http.StatusOK, browser.get("/api/v2/scan-policies").Status)
	})

	t.Run("a provider that cannot be reached does not stop the start", func(t *testing.T) {
		// Nothing listens on port 1 of this machine.
		e := authStart(t, authWithIssuer("http://127.0.0.1:1"))
		script := e.agent(false)
		require.Len(t, authDecoded[[]auth.AuthConfig](t, script.get(auth.PathConfigs)), 1)
		down := script.get(auth.PathLogin + "?provider=corp")
		require.Equal(t, http.StatusServiceUnavailable, down.Status, "%s", down.Body)
		assert.Contains(t, down.Body, "identity provider cannot be reached")
		assert.Zero(t, e.count(`SELECT count(*) FROM oidc_flows`))
		require.Equal(t, http.StatusOK, script.get("/api/v2/openapi.yaml").Status)
	})
}
