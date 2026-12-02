package auth_test

import (
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// TestAuthTwoProviders: a service with two providers keeps them apart. Each has its
// own callback, its own client, its own keys and its own role bindings; who somebody
// is at one of them says nothing about who that is at the other.
func TestAuthTwoProviders(t *testing.T) {
	h := newHarness(t, withPartner())
	script := h.script()

	configs := decode[[]auth.AuthConfig](t, script.get(auth.PathConfigs))
	require.Equal(t, []auth.AuthConfig{
		{Name: providerName, Type: "oidc", LoginURL: h.URL + "/auth/oidc/login?provider=corp"},
		{Name: partnerName, Type: "oidc", LoginURL: h.URL + "/auth/oidc/login?provider=partner"},
	}, configs)
	assert.Equal(t, "/auth/oidc/callback/corp", auth.CallbackPath(providerName))
	assert.Equal(t, "/auth/oidc/callback/a%2Fb", auth.CallbackPath("a/b"), "a name is one segment of the path, whatever it is")

	// Each login goes to its provider, as the client the service is there, and comes
	// back to the callback of that provider.
	employee, guest := h.browser(), h.browser()
	h.idp.SetUser("alice", nil)
	atCorp := employee.startWith(providerName, h.idp, "")
	assert.Equal(t, h.URL+"/auth/oidc/callback/corp", h.idp.LastAuthorizeRequest().Get("redirect_uri"))
	assert.Equal(t, client, h.idp.LastAuthorizeRequest().Get("client_id"))
	h.partner.SetUser("guest", nil)
	atPartner := guest.startWith(partnerName, h.partner, "")
	assert.Equal(t, h.URL+"/auth/oidc/callback/partner", h.partner.LastAuthorizeRequest().Get("redirect_uri"))
	assert.Equal(t, partnerClient, h.partner.LastAuthorizeRequest().Get("client_id"))

	// What came back from one provider is not finished at the callback of the other:
	// neither by the browser that started it …
	crossed := *atCorp
	crossed.Path = auth.CallbackPath(partnerName)
	swapped := h.browser()
	h.idp.SetUser("alice", nil)
	swappedBack := swapped.startWith(providerName, h.idp, "")
	swappedBack.Path = auth.CallbackPath(partnerName)
	refused := swapped.get(swappedBack.String())
	require.Equal(t, http.StatusBadRequest, refused.Status)
	assert.Contains(t, refused.Body, "started with another identity provider")
	assert.Negative(t, refused.cookie(t, auth.CookieState).MaxAge, "and the login is over for that browser")
	assert.Zero(t, h.partner.Requests(authtest.PathToken), "the code of one provider is never sent to the other")
	assert.Zero(t, h.idp.Requests(authtest.PathToken))
	// … nor by another one.
	require.Equal(t, http.StatusBadRequest, guest.get(crossed.String()).Status)
	assert.Zero(t, h.partner.Requests(authtest.PathToken))

	// The guest's own login was over with that callback; the employee's is not touched.
	require.Equal(t, http.StatusBadRequest, guest.get(atPartner.String()).Status, "a callback is what a login gets once")
	h.partner.SetUser("guest", nil)
	require.Equal(t, http.StatusFound, guest.get(guest.startWith(partnerName, h.partner, "").String()).Status)
	require.Equal(t, http.StatusFound, employee.get(atCorp.String()).Status)
	assert.Equal(t, h.URL+"/auth/oidc/callback/corp", h.idp.LastTokenRequest().Get("redirect_uri"))
	assert.Equal(t, h.URL+"/auth/oidc/callback/partner", h.partner.LastTokenRequest().Get("redirect_uri"))

	who := decode[caller](t, employee.get("/api/v2/resources"))
	assert.Equal(t, []string{h.idp.Issuer(), "alice", "reader:a/.*"}, []string{who.Issuer, who.Subject, strings.Join(who.Bindings, " ")})
	who = decode[caller](t, guest.get("/api/v2/resources"))
	assert.Equal(t, []string{h.partner.Issuer(), "guest", "reader:p/.*"}, []string{who.Issuer, who.Subject, strings.Join(who.Bindings, " ")})
	_, users, tokens, _ := h.storage.counts()
	assert.Equal(t, []int{2, 2}, []int{users, tokens})

	// A name is bound to roles at the provider whose role bindings name it.
	corpToken := func(subject string) []string { return bearer(h.token(subject)) }
	partnerToken := func(subject string, audience ...string) []string {
		return bearer(h.partner.Token(h.partner.Claims(subject, audience...)))
	}
	for name, tt := range map[string]struct {
		header []string
		want   int
		roles  []string
	}{
		"the admin of the first provider":               {corpToken("admin"), http.StatusOK, []string{"admin:.*"}},
		"somebody of that name at the second":           {partnerToken("admin", partnerClient), http.StatusForbidden, nil},
		"the guest of the second provider":              {partnerToken("guest", partnerClient), http.StatusOK, []string{"reader:p/.*"}},
		"somebody of that name at the first":            {corpToken("guest"), http.StatusForbidden, nil},
		"alice, who reads at the first":                 {corpToken("alice"), http.StatusOK, []string{"reader:a/.*"}},
		"an alice of the second":                        {partnerToken("alice", partnerClient), http.StatusForbidden, nil},
		"the guest with a token for the other client":   {partnerToken("guest", client), http.StatusUnauthorized, nil},
		"the guest with a token for the other audience": {partnerToken("guest", "odg-api"), http.StatusUnauthorized, nil},
		"the guest with a token for nobody":             {partnerToken("guest"), http.StatusUnauthorized, nil},
		"the second provider as the first": {
			bearer(h.partner.Token(h.idp.Claims("admin", client))), http.StatusUnauthorized, nil,
		},
		"the first provider as the second": {
			bearer(h.idp.Token(h.partner.Claims("guest", partnerClient))), http.StatusUnauthorized, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			answered := script.get("/api/v2/resources", tt.header...)
			require.Equal(t, tt.want, answered.Status, "%s", answered.Body)
			if tt.want == http.StatusOK {
				assert.Equal(t, tt.roles, decode[caller](t, answered).Bindings)
			}
			assert.Equal(t, tt.want, script.do(http.MethodPost, auth.PathAuth, "", tt.header...).Status, "and the same at the login of machine clients")
		})
	}

	// A provider that is gone takes its users with it, and nobody else's.
	h.reconfigure(func(cfg *odgv1alpha1.Config) { cfg.Auth.OIDC = cfg.Auth.OIDC[:1] })
	require.Equal(t, http.StatusUnauthorized, guest.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusOK, employee.get("/api/v2/resources").Status)
	require.Equal(t, http.StatusNotFound, script.get(auth.CallbackPath(partnerName)+"?state=x&code=y").Status)
}

// forwardTo is what the authorisation endpoint of a hostile provider does with a
// browser the service sent to it: it sends the browser on to an honest provider, as the
// client the service is there, with everything of the login it was given and the
// redirect URI of its choice.
func forwardTo(honest *authtest.Provider, redirectURI string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		given := r.URL.Query()
		onward := url.Values{
			"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirectURI}, "scope": {"openid"},
			"state": {given.Get("state")}, "nonce": {given.Get("nonce")},
			"code_challenge": {given.Get("code_challenge")}, "code_challenge_method": {"S256"},
		}
		w.Header().Set("Location", honest.Issuer()+authtest.PathAuthorize+"?"+onward.Encode())
		w.WriteHeader(http.StatusFound)
	}
}

// TestAuthProviderMixUp is the attack a client with several providers has to expect
// from one of them (RFC 9207). The second provider of the service is hostile: it wants
// to act as a user of the first, honest one, where the service is a public client. It
// lures that user into a login with itself and passes the login on to the honest
// provider, which has a session of the user and issues a code. If the service redeemed
// that code where the login was started, the hostile provider would hold a code and
// the PKCE verifier that goes with it.
func TestAuthProviderMixUp(t *testing.T) {
	// lure takes the browser of the victim through the login the attacker passes on,
	// and returns where the honest provider sends the browser.
	lure := func(t *testing.T, h *harness, victim *agent) answer {
		t.Helper()
		h.idp.SetUser("alice", nil)
		atAttacker := victim.get(auth.PathLogin + "?provider=" + partnerName).location(t)
		require.True(t, strings.HasPrefix(atAttacker.String(), h.partner.Issuer()+authtest.PathAuthorize))
		atHonest := victim.get(atAttacker.String()).location(t)
		require.True(t, strings.HasPrefix(atHonest.String(), h.idp.Issuer()+authtest.PathAuthorize))
		return victim.get(atHonest.String())
	}
	// redeemed is what the token endpoint of the attacker was sent.
	type redeemed struct {
		mu    sync.Mutex
		forms []url.Values
	}
	listen := func(h *harness) *redeemed {
		got := &redeemed{}
		h.partner.Override(authtest.PathToken, func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err == nil {
				got.mu.Lock()
				got.forms = append(got.forms, r.PostForm)
				got.mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		})
		return got
	}
	count := func(got *redeemed) int {
		got.mu.Lock()
		defer got.mu.Unlock()
		return len(got.forms)
	}

	t.Run("the honest provider sends the browser to its own callback, where the login of another is not finished", func(t *testing.T) {
		h := newHarness(t, withPartner())
		h.partner.Override(authtest.PathAuthorize, forwardTo(h.idp, h.URL+auth.CallbackPath(providerName)))
		got := listen(h)
		victim := h.browser()
		back := lure(t, h, victim).location(t)
		require.Equal(t, h.URL+"/auth/oidc/callback/corp", back.Scheme+"://"+back.Host+back.Path)
		require.NotEmpty(t, back.Query().Get("code"), "the honest provider issued a code for its user")

		refused := victim.get(back.String())
		require.Equal(t, http.StatusBadRequest, refused.Status, "%s", refused.Body)
		assert.Contains(t, refused.Body, "started with another identity provider")
		assert.False(t, refused.sets(auth.CookieSession))
		assert.False(t, refused.sets(auth.CookieRefresh))
		assert.Negative(t, refused.cookie(t, auth.CookieState).MaxAge)
		assert.Zero(t, count(got), "the attacker was sent nothing")
		assert.Zero(t, h.idp.Requests(authtest.PathToken), "and the code was redeemed nowhere")
		assert.Contains(t, h.logs.String(), "it came back to the callback of another provider than it was started with")
		assert.Contains(t, h.logs.String(), "started_with=partner callback_of=corp")
		assert.NotContains(t, h.logs.String(), back.Query().Get("code"))

		// Sending the browser on to the callback where the code would go to the attacker
		// does not help: the browser has forgotten the login.
		back.Path = auth.CallbackPath(partnerName)
		again := victim.get(back.String())
		require.Equal(t, http.StatusBadRequest, again.Status)
		assert.Contains(t, again.Body, "not started in this browser")
		assert.Zero(t, count(got))
		recorded, users, tokens, events := h.storage.counts()
		assert.Equal(t, []int{0, 0, 0}, []int{recorded, users, tokens})
		assert.Empty(t, events)
	})

	t.Run("the honest provider sends nobody to the callback of another provider", func(t *testing.T) {
		h := newHarness(t, withPartner())
		h.partner.Override(authtest.PathAuthorize, forwardTo(h.idp, h.URL+auth.CallbackPath(partnerName)))
		got := listen(h)
		stopped := lure(t, h, h.browser())
		require.Equal(t, http.StatusBadRequest, stopped.Status, "the redirect URI is not one the service registered there")
		assert.Empty(t, stopped.Header.Get("Location"))
		assert.Zero(t, count(got))
	})

	// What follows is a service that is registered wrongly: the honest provider knows
	// the callback of the other one as a redirect URI of the service, which is what one
	// callback for all providers amounted to.
	t.Run("a provider that names itself is not taken for another", func(t *testing.T) {
		h := newHarness(t, withPartner())
		h.idp.Register(h.URL + auth.CallbackPath(partnerName))
		h.idp.NameIssuer(h.idp.Issuer(), true)
		h.partner.Override(authtest.PathAuthorize, forwardTo(h.idp, h.URL+auth.CallbackPath(partnerName)))
		got := listen(h)
		victim := h.browser()
		back := lure(t, h, victim).location(t)
		require.Equal(t, h.URL+"/auth/oidc/callback/partner", back.Scheme+"://"+back.Host+back.Path)
		require.Equal(t, h.idp.Issuer(), back.Query().Get("iss"))

		refused := victim.get(back.String())
		require.Equal(t, http.StatusBadRequest, refused.Status, "%s", refused.Body)
		assert.Contains(t, refused.Body, "does not come from the identity provider it was started with")
		assert.Zero(t, count(got), "the code is not sent to a provider that did not issue it")
		assert.Contains(t, h.logs.String(), "the answer was issued by another provider than the login was started with")
	})

	t.Run("what a provider gets hold of that way is no token for the service", func(t *testing.T) {
		h := newHarness(t, withPartner())
		h.idp.Register(h.URL + auth.CallbackPath(partnerName))
		h.partner.Override(authtest.PathAuthorize, forwardTo(h.idp, h.URL+auth.CallbackPath(partnerName)))
		got := listen(h)
		victim := h.browser()
		back := lure(t, h, victim).location(t)
		require.Empty(t, back.Query().Get("iss"), "nothing says whose answer this is")

		// The service takes the answer for the one of the provider the login was started
		// with, and the attacker is handed the code and its verifier.
		handed := victim.get(back.String())
		require.Equal(t, http.StatusUnauthorized, handed.Status, "the attacker logs nobody in")
		assert.False(t, handed.sets(auth.CookieSession))
		require.Equal(t, 1, count(got))
		leaked := got.forms[0]
		require.Equal(t, back.Query().Get("code"), leaked.Get("code"))
		require.NotEmpty(t, leaked.Get("code_verifier"))

		// The honest provider, where the service has no secret, redeems both for
		// whoever presents them: the attacker holds an ID token of the victim.
		form := url.Values{
			"grant_type": {"authorization_code"}, "client_id": {client}, "code": {leaked.Get("code")},
			"code_verifier": {leaked.Get("code_verifier")}, "redirect_uri": {leaked.Get("redirect_uri")},
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.idp.Issuer()+authtest.PathToken, strings.NewReader(form.Encode()))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, response.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, "%s", body)
		var issued struct {
			IDToken string `json:"id_token"`
		}
		require.NoError(t, json.Unmarshal(body, &issued))
		parts := strings.Split(issued.IDToken, ".")
		require.Len(t, parts, 3)
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var claims map[string]any
		require.NoError(t, json.Unmarshal(payload, &claims))
		require.Equal(t, []any{h.idp.Issuer(), "alice", client}, []any{claims["iss"], claims["sub"], claims["aud"]},
			"it is a token of the honest provider, about the victim, for the service")
		require.NotEmpty(t, claims["nonce"])

		// It is the ID token of a login of a browser. The service finishes that login
		// with it at its callback, once, and takes it for nothing else.
		script := h.script()
		for name, answered := range map[string]answer{
			"as a bearer token":                 script.get("/api/v2/resources", bearer(issued.IDToken)...),
			"at the login of machine clients":   script.do(http.MethodPost, auth.PathAuth, "", bearer(issued.IDToken)...),
			"on a route that changes something": script.do(http.MethodPost, "/api/v2/rescorings", "{}", bearer(issued.IDToken)...),
		} {
			require.Equal(t, http.StatusUnauthorized, answered.Status, "%s: %s", name, answered.Body)
			assert.False(t, answered.sets(auth.CookieSession), name)
		}
		assert.Contains(t, h.logs.String(), "it is the ID token of a browser login")
		assert.NotContains(t, h.logs.String(), issued.IDToken)
		_, users, tokens, _ := h.storage.counts()
		assert.Equal(t, []int{0, 0}, []int{users, tokens})

		// What tells it from a token of a machine client is that it answers a login: a
		// token of the same provider, for the same audience, without a nonce is one.
		require.Equal(t, http.StatusOK, script.get("/api/v2/resources", bearer(h.token("alice"))...).Status)
	})
}

// TestAuthLoginCookie: a login that is under way is kept by the browser, in a cookie
// no browser refuses for its size, wherever the login is to return to.
func TestAuthLoginCookie(t *testing.T) {
	h := newHarness(t)
	home := h.URL + "/"
	for name, tt := range map[string]struct {
		redirect string
		want     string
	}{
		"nowhere":            {"", home},
		"the base URL":       {home, home},
		"a page":             {h.URL + "/#/component?name=a", h.URL + "/#/component?name=a"},
		"as long as it gets": {h.URL + "/#/" + strings.Repeat("a", 2048-len(h.URL)-3), h.URL + "/#/" + strings.Repeat("a", 2048-len(h.URL)-3)},
		"too long":           {h.URL + "/#/" + strings.Repeat("a", 2048), home},
		// An address that is written out longer than it was asked for: every space
		// becomes three characters.
		"longer once it is written out": {h.URL + "/" + strings.Repeat(" ", 2000), home},
	} {
		t.Run(name, func(t *testing.T) {
			browser := h.browser()
			h.idp.SetUser("alice", nil)
			query := url.Values{auth.QueryProvider: {providerName}}
			if tt.redirect != "" {
				query.Set(auth.QueryRedirect, tt.redirect)
			}
			started := browser.get(auth.PathLogin + "?" + query.Encode())
			sealed := started.cookie(t, auth.CookieState)
			assert.Less(t, len(sealed.Name)+len(sealed.Value), 4000, "a browser keeps no cookie of more than 4096 bytes")
			callback := browser.get(started.location(t).String()).location(t)
			finished := browser.get(callback.String())
			require.Equal(t, http.StatusFound, finished.Status, "%s", finished.Body)
			assert.Equal(t, tt.want, finished.Header.Get("Location"))
		})
	}
	recorded, _, _, _ := h.storage.counts()
	assert.Equal(t, 6, recorded)

	// Starting logins costs the service no memory and no row: nothing is kept of one
	// until a provider vouches for somebody.
	other := newHarness(t)
	for range 200 {
		require.Equal(t, http.StatusFound, other.script().get(auth.PathLogin+"?provider=corp&redirect="+url.QueryEscape(other.URL+"/#/x")).Status)
	}
	recorded, users, tokens, events := other.storage.counts()
	assert.Equal(t, []int{0, 0, 0}, []int{recorded, users, tokens})
	assert.Empty(t, events)
	assert.Equal(t, 1, other.idp.Requests(authtest.PathDiscovery), "nor does it cost the provider anything")
}

// TestAuthProviderOfTokensOnly: a provider whose discovery document names keys and no
// endpoint for a login is one that issues tokens to machine clients and logs nobody
// in. The service-account issuer of a Kubernetes cluster is such a provider: its
// document is what the one here is cut down to. Its tokens are accepted as the ones
// of any provider are, nobody is offered a login with it, and nobody is sent to it.
func TestAuthProviderOfTokensOnly(t *testing.T) {
	const (
		audience = "https://kubernetes.default.svc.cluster.local"
		manager  = "system:serviceaccount:ocm-k8s-toolkit-system:ocm-k8s-toolkit-controller-manager"
	)
	h := newHarness(t, withPartner(), withConfig(func(cfg *odgv1alpha1.Config) {
		cluster := &cfg.Auth.OIDC[1]
		cluster.Audiences = []string{audience}
		cluster.RoleBindings = []odgv1alpha1.RoleBinding{
			{Subjects: []odgv1alpha1.Subject{subject(manager)}, Roles: []string{odgv1alpha1.AccessWriter}, Tenants: []string{"kind/.*"}},
		}
	}))
	h.partner.MutateDiscovery(func(document map[string]any) {
		for member := range document {
			switch member {
			case "issuer", "jwks_uri", "response_types_supported", "subject_types_supported", "id_token_signing_alg_values_supported":
			default:
				delete(document, member)
			}
		}
	})
	script := h.script()
	token := func(subject string, audiences ...string) []string {
		return bearer(h.partner.Token(h.partner.Claims(subject, audiences...)))
	}

	// Until the cluster was asked about itself nothing says that it logs nobody in, and
	// the list of logins asks nobody: it names both providers.
	require.Len(t, decode[[]auth.AuthConfig](t, script.get(auth.PathConfigs)), 2)
	require.Zero(t, h.partner.Requests(authtest.PathDiscovery))

	// A workload of the cluster presents its token and is who the role bindings say.
	answered := script.get("/api/v2/resources", token(manager, audience)...)
	require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
	who := decode[caller](t, answered)
	assert.Equal(t, []string{h.partner.Issuer(), manager, "writer:kind/.*"}, []string{who.Issuer, who.Subject, strings.Join(who.Bindings, " ")})
	// One nobody bound to a role is known and may do nothing; a token for somebody
	// else's ears is no token here.
	assert.Equal(t, http.StatusForbidden, script.get("/api/v2/resources", token("system:serviceaccount:default:default", audience)...).Status)
	assert.Equal(t, http.StatusUnauthorized, script.get("/api/v2/resources", token(manager, "vault")...).Status)
	assert.Equal(t, http.StatusUnauthorized, script.get("/api/v2/resources", token(manager)...).Status)

	// Nobody logs in with it: the dashboard is not told of it, and a browser that asks
	// anyway is not sent anywhere.
	assert.Equal(t, []auth.AuthConfig{
		{Name: providerName, Type: "oidc", LoginURL: h.URL + "/auth/oidc/login?provider=corp"},
	}, decode[[]auth.AuthConfig](t, script.get(auth.PathConfigs)))
	browser := h.browser()
	refused := browser.get(auth.PathLogin + "?provider=" + partnerName)
	require.Equal(t, http.StatusNotFound, refused.Status, "%s", refused.Body)
	assert.Contains(t, refused.Body, "logs nobody in")
	assert.False(t, refused.sets(auth.CookieState), "no login was started")
	assert.Equal(t, http.StatusBadRequest, browser.get(auth.CallbackPath(partnerName)+"?state=x&code=y").Status,
		"its callback finds no login to finish: none can be started")
	assert.Zero(t, h.partner.Requests(authtest.PathAuthorize)+h.partner.Requests(authtest.PathToken))

	// The provider users log in with is not touched by any of this.
	h.idp.SetUser("alice", nil)
	require.Equal(t, http.StatusFound, h.browser().login("alice", "").Status)
}
