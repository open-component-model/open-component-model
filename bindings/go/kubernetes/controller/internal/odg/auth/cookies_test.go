package auth_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// TestAuthCookiesOfAServiceBehindTLS: a service whose base URL is https sets cookies
// for TLS only, and a service that is reached below a path keeps its cookies, its
// redirect URI and what it says about itself to that path.
func TestAuthCookiesOfAServiceBehindTLS(t *testing.T) {
	const base = "https://example.org/odg"
	idp := authtest.New(t)
	idp.Register(base + "/auth/oidc/callback/corp")
	service, err := auth.NewService(t.Context(), auth.Options{
		Server: &odgv1alpha1.Server{BaseURL: base + "/"},
		Auth: &odgv1alpha1.Auth{
			SessionKeys: []string{sessionKeyName},
			OIDC: []odgv1alpha1.OIDCProvider{{
				Name: providerName, Issuer: idp.Issuer(), ClientID: client,
				RoleBindings: []odgv1alpha1.RoleBinding{{Subjects: []odgv1alpha1.Subject{subject("admin")}, Roles: []string{odgv1alpha1.AccessAdmin}}},
			}},
		},
		Storage:     newMemory(time.Now),
		Credentials: (&authtest.Credentials{}).Add(auth.SessionKeyIdentity(sessionKeyName), authtest.SigningCredentials(t, authtest.Key(t, 2))),
		HTTPClient:  &http.Client{Timeout: time.Minute},
	})
	require.NoError(t, err)
	routes := &router{routes: map[string]http.Handler{}}
	service.Mount(routes)
	routes.Handle("GET /api/v2/resources", http.HandlerFunc(whoami))
	handler := routes.build()

	// call makes a request as the proxy in front of the service passes it on: without
	// the path of the base URL.
	call := func(method, target string, cookies ...*http.Cookie) answer {
		request := httptest.NewRequestWithContext(t.Context(), method, target, nil)
		for _, c := range cookies {
			request.AddCookie(c)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		result := recorder.Result()
		defer result.Body.Close()
		return answer{Status: result.StatusCode, Header: result.Header, Body: recorder.Body.String(), Cookies: result.Cookies()}
	}

	configs := decode[[]auth.AuthConfig](t, call(http.MethodGet, auth.PathConfigs))
	assert.Equal(t, base+"/auth/oidc/login?provider=corp", configs[0].LoginURL)
	configuration := decode[auth.OpenIDConfiguration](t, call(http.MethodGet, auth.PathOpenIDConfiguration))
	assert.Equal(t, base, configuration.Issuer)
	assert.Equal(t, base+"/openid/v1/jwks", configuration.JWKSURI)

	started := call(http.MethodGet, auth.PathLogin+"?provider=corp&redirect="+url.QueryEscape(base+"/#/x"))
	atProvider := started.location(t)
	state := started.cookie(t, auth.CookieState)
	assert.True(t, state.Secure)
	assert.True(t, state.HttpOnly)
	assert.Equal(t, "/odg/auth/oidc", state.Path)
	assert.Equal(t, base+"/auth/oidc/callback/corp", atProvider.Query().Get("redirect_uri"))

	// The provider sends the browser back to the registered address.
	idp.SetUser("admin", nil)
	noFollow := &http.Client{
		Timeout:       time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, atProvider.String(), nil)
	require.NoError(t, err)
	response, err := noFollow.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusFound, response.StatusCode)
	back, err := url.Parse(response.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, base+"/auth/oidc/callback/corp", back.Scheme+"://"+back.Host+back.Path)

	finished := call(http.MethodGet, auth.CallbackPath(providerName)+"?"+back.RawQuery, &http.Cookie{Name: state.Name, Value: state.Value})
	assert.Equal(t, base+"/#/x", finished.location(t).String())
	session, refresh := finished.cookie(t, auth.CookieSession), finished.cookie(t, auth.CookieRefresh)
	for _, c := range []*http.Cookie{session, refresh} {
		assert.True(t, c.Secure, c.Name)
		assert.True(t, c.HttpOnly, c.Name)
		assert.Equal(t, http.SameSiteStrictMode, c.SameSite, c.Name)
	}
	assert.Equal(t, "/odg/", session.Path)
	assert.Equal(t, "/odg/auth", refresh.Path)
	require.Equal(t, http.StatusOK, call(http.MethodGet, "/api/v2/resources", &http.Cookie{Name: session.Name, Value: session.Value}).Status)

	out := call(http.MethodGet, auth.PathLogout, &http.Cookie{Name: refresh.Name, Value: refresh.Value})
	require.Equal(t, http.StatusOK, out.Status)
	assert.Equal(t, "/odg/", out.cookie(t, auth.CookieSession).Path)
	assert.Equal(t, "/odg/auth", out.cookie(t, auth.CookieRefresh).Path)
	assert.True(t, out.cookie(t, auth.CookieRefresh).Secure)
	assert.Negative(t, out.cookie(t, auth.CookieRefresh).MaxAge)
}
