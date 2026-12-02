package odg_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// The harness of the tests of the authentication. The service runs in the test as the
// odg binary runs it, with the api role and authentication turned on; its users log in
// with an OpenID Connect provider of the test. Requests are made by a browser of the
// test (a client with a cookie jar that follows no redirect by itself) or with a token
// of the provider.

// The names of the tests of the authentication.
const (
	// authBase is the base URL the service is configured with (see odgEntry). The
	// service listens on a port of its own choosing: the clients of the tests connect
	// to that port whenever they are sent to the base URL, as a proxy in front of the
	// service would.
	authBase = "http://localhost:8082"
	// authClient is the client the service is at the provider.
	authClient = "odg"
	// authProvider is the name of the provider in the configuration.
	authProvider = "corp"
	// authSessionKey is the name of the session key.
	authSessionKey = "odg-session"
	// authKey is the number of the key of the test process that is the session key.
	authKey = 2
)

// authEnv is a running service with authentication, its database and its provider.
type authEnv struct {
	t       *testing.T
	db      *storetest.DB
	idp     *authtest.Provider
	service *service
	logs    *syncBuffer
}

// authSetup is what the service of a test is started with.
type authSetup struct {
	// issuer is the issuer of the provider in the configuration; default: the provider
	// of the test.
	issuer string
	// sessionKeys are the names of the session keys in the configuration.
	sessionKeys []string
	// consumers are the entries of the credentials configuration besides the login of
	// the database.
	consumers []entry
	// sessionMaxAge is auth.sessionMaxAge of the configuration; empty for its default.
	sessionMaxAge string
}

// authOption changes how the service of a test is started.
type authOption func(e *authEnv, s *authSetup)

// authWithoutSessionKey leaves the service without a configured session key.
func authWithoutSessionKey() authOption {
	return func(_ *authEnv, s *authSetup) { s.sessionKeys, s.consumers = nil, nil }
}

// authWithMissingSessionKey names a session key nothing resolves.
func authWithMissingSessionKey() authOption {
	return func(_ *authEnv, s *authSetup) { s.consumers = nil }
}

// authWithIssuer configures another issuer than the provider of the test.
func authWithIssuer(issuer string) authOption {
	return func(_ *authEnv, s *authSetup) { s.issuer = issuer }
}

// authWithSessionMaxAge configures how long a session of a browser lasts.
func authWithSessionMaxAge(age string) authOption {
	return func(_ *authEnv, s *authSetup) { s.sessionMaxAge = age }
}

// authWithClientSecret makes the service a confidential client of the provider.
func authWithClientSecret(secret string) authOption {
	return func(e *authEnv, s *authSetup) {
		consumer, err := identityv1.OIDCClient(e.idp.Issuer(), authClient)
		require.NoError(e.t, err)
		identity := entry{}
		for name, value := range consumer {
			identity[name] = value
		}
		identity["type"] = identityv1.OIDCClientVersionedType.String()
		s.consumers = append(s.consumers, entry{
			"identity":    identity,
			"credentials": []entry{{"type": "Credentials/v1", "properties": entry{identityv1.CredentialClientSecret: secret}}},
		})
		e.idp.SetClientSecret(secret)
	}
}

// authSubject is a subject of a role binding in the configuration.
func authSubject(pattern string) []entry {
	return []entry{{"type": "oidc-sub", "name": pattern}}
}

// authConfig writes the configuration of a service with authentication: the users of
// the tests are "admin" (administers everything), "reader-a" (reads the tenants a/…),
// "writer-b" (writes the tenants b/…) and "scanner" (hands in reports).
func authConfig(t *testing.T, e *authEnv, opts ...authOption) string {
	t.Helper()
	setup := authSetup{
		issuer:      e.idp.Issuer(),
		sessionKeys: []string{authSessionKey},
		consumers: []entry{{
			// The RSA identity type has no registered scheme: it is spelled exactly so.
			"identity":    entry{"type": "RSA/v1", "algorithm": "RSASSA-PKCS1-V1_5", "signature": authSessionKey},
			"credentials": []entry{{"type": "RSACredentials/v1", "privateKeyPEM": authtest.PrivateKeyPEM(t, authtest.Key(t, authKey))}},
		}},
	}
	for _, opt := range opts {
		opt(e, &setup)
	}
	credentials := credentialsEntry(e.db.Config)
	consumers, _ := credentials["consumers"].([]entry)
	credentials["consumers"] = append(consumers, setup.consumers...)

	authentication := entry{
		"disabled": false,
		"oidc": []entry{{
			"name":      authProvider,
			"issuer":    setup.issuer,
			"clientID":  authClient,
			"audiences": []string{authClient, "odg-api"},
			"roleBindings": []entry{
				{"subjects": authSubject("admin"), "roles": []string{"admin"}},
				{"subjects": authSubject("reader-a"), "roles": []string{"reader"}, "tenants": []string{"a/.*"}},
				{"subjects": authSubject("writer-b"), "roles": []string{"writer"}, "tenants": []string{"b/.*"}},
				{"subjects": authSubject("scanner"), "roles": []string{"scanner"}},
			},
		}},
	}
	if len(setup.sessionKeys) > 0 {
		authentication["sessionKeys"] = setup.sessionKeys
	}
	if setup.sessionMaxAge != "" {
		authentication["sessionMaxAge"] = setup.sessionMaxAge
	}
	return configFile(t,
		odgEntry(e.db.Config, "api"),
		credentials,
		filesystemEntry(t),
		// A later entry wins: authentication is turned on, and a dashboard on another
		// origin is allowed.
		entry{
			"type":   "odg.config.ocm.software/v1alpha1",
			"server": entry{"allowedOrigins": []string{"https://ui.example.org"}},
			"auth":   authentication,
		})
}

// authPrepare prepares a database and a provider for a service with authentication.
func authPrepare(t *testing.T) *authEnv {
	t.Helper()
	// The logs are captured before anything of the service runs.
	logs := captureLogs(t)
	e := &authEnv{t: t, db: storetest.New(t), idp: authtest.New(t), logs: logs}
	// The redirect URI of the service at a provider is the callback of that provider.
	e.idp.Register(authBase + auth.CallbackPath(authProvider))
	return e
}

// authStart runs a service with authentication on a database of its own, as the odg
// binary runs it, and waits until it is ready.
func authStart(t *testing.T, opts ...authOption) *authEnv {
	t.Helper()
	e := authPrepare(t)
	e.service = startService(t, nil, authConfig(t, e, opts...))
	e.service.waitReady()
	return e
}

// authAnswer is the answer to a request of a test.
type authAnswer struct {
	Status  int
	Header  http.Header
	Body    string
	Cookies []*http.Cookie
}

// cookie returns the cookie of the given name the answer sets.
func (a authAnswer) cookie(t *testing.T, name string) *http.Cookie {
	t.Helper()
	for _, c := range a.Cookies {
		if c.Name == name {
			return c
		}
	}
	require.FailNow(t, "the answer sets no cookie "+name, "%d %s", a.Status, a.Body)
	return nil
}

// location returns where the answer redirects to.
func (a authAnswer) location(t *testing.T) *url.URL {
	t.Helper()
	require.Equal(t, http.StatusFound, a.Status, "%s", a.Body)
	target, err := url.Parse(a.Header.Get("Location"))
	require.NoError(t, err)
	return target
}

// authDecoded reads the body of an answer as JSON.
func authDecoded[T any](t *testing.T, a authAnswer) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal([]byte(a.Body), &value), "%d %s", a.Status, a.Body)
	return value
}

// authAgent makes requests to the service: a browser when it keeps cookies, a script
// otherwise. It follows no redirect by itself, and reaches the service under its base
// URL.
type authAgent struct {
	e      *authEnv
	client *http.Client
}

// agent returns an agent; a browser keeps cookies as a browser does.
func (e *authEnv) agent(browser bool) *authAgent {
	e.t.Helper()
	listener := strings.TrimPrefix(e.service.URL, "http://")
	base, err := url.Parse(authBase)
	require.NoError(e.t, err)
	dialer := &net.Dialer{Timeout: wait}
	client := &http.Client{
		Timeout: wait,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address == base.Host {
					address = listener
				}
				return dialer.DialContext(ctx, network, address)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if browser {
		jar, err := cookiejar.New(nil)
		require.NoError(e.t, err)
		client.Jar = jar
	}
	return &authAgent{e: e, client: client}
}

// do makes a request. target is a path of the service or an absolute URL; header are
// names and values.
func (a *authAgent) do(method, target, body string, header ...string) authAnswer {
	a.e.t.Helper()
	if strings.HasPrefix(target, "/") {
		target = authBase + target
	}
	var content io.Reader
	if body != "" {
		content = strings.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.e.t.Context()), wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, content)
	require.NoError(a.e.t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	resp, err := a.client.Do(req)
	require.NoError(a.e.t, err)
	defer resp.Body.Close()
	answered, err := io.ReadAll(resp.Body)
	require.NoError(a.e.t, err)
	return authAnswer{Status: resp.StatusCode, Header: resp.Header, Body: string(answered), Cookies: resp.Cookies()}
}

// get makes a GET request.
func (a *authAgent) get(target string, header ...string) authAnswer {
	a.e.t.Helper()
	return a.do(http.MethodGet, target, "", header...)
}

// start starts a login in the browser and follows it to the provider, which sends the
// browser back: it returns the address of the callback, with the code and the state,
// without calling it.
func (a *authAgent) start(redirect string) *url.URL {
	a.e.t.Helper()
	query := url.Values{auth.QueryProvider: {authProvider}}
	if redirect != "" {
		query.Set(auth.QueryRedirect, redirect)
	}
	atProvider := a.get(auth.PathLogin + "?" + query.Encode()).location(a.e.t)
	require.True(a.e.t, strings.HasPrefix(atProvider.String(), a.e.idp.Issuer()+authtest.PathAuthorize+"?"), "%s", atProvider)
	callback := a.get(atProvider.String()).location(a.e.t)
	require.True(a.e.t, strings.HasPrefix(callback.String(), authBase+auth.CallbackPath(authProvider)+"?"), "%s", callback)
	return callback
}

// held returns the value of the cookie of the given name the browser would send to a
// path of the service.
func (a *authAgent) held(path, name string) string {
	a.e.t.Helper()
	target, err := url.Parse(authBase + path)
	require.NoError(a.e.t, err)
	for _, c := range a.client.Jar.Cookies(target) {
		if c.Name == name {
			return c.Value
		}
	}
	require.FailNow(a.e.t, "the browser holds no cookie "+name+" for "+path)
	return ""
}

// login logs the browser in as a subject of the provider and returns the answer of the
// callback.
func (a *authAgent) login(subject string) authAnswer {
	a.e.t.Helper()
	a.e.idp.SetUser(subject, map[string]any{"email": subject + "@example.org", "name": "The " + subject})
	return a.get(a.start("").String())
}

// token returns a token of the provider for a subject, for the service as audience.
func (e *authEnv) token(subject string) string {
	e.t.Helper()
	return e.idp.Token(e.idp.Claims(subject, authClient))
}

// authBearer returns the header of a request that presents a token.
func authBearer(token string) []string {
	return []string{"Authorization", "Bearer " + token}
}

// sameOrigin is the header a browser sends with a request of a page of the service.
func authSameOrigin() []string {
	return []string{"Origin", authBase}
}

// api returns a client of /api/v2 that presents a token of the provider for a subject
// with every request.
func (e *authEnv) api(subject string) *odgv2.ClientWithResponses {
	e.t.Helper()
	client, err := odgv2.NewClientWithResponses(e.service.URL,
		odgv2.WithHTTPClient(&http.Client{Timeout: wait}),
		odgv2.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer "+e.token(subject))
			return nil
		}))
	require.NoError(e.t, err)
	return client
}

// count returns what a query of the database of the service counts.
func (e *authEnv) count(query string, args ...any) int64 {
	e.t.Helper()
	return storetest.Value[int64](e.t, e.db, query, args...)
}

// world returns the helpers of the API tests on the service of this test: they write
// what a scheduler and a dispatcher would, through the store.
func (e *authEnv) world() *apiEnv {
	return &apiEnv{t: e.t, db: e.db, store: e.db.Store, service: e.service}
}

// authPolicy puts a scan policy of a tenant for a component through the API, as the
// administrator.
func (e *authEnv) policy(id, tenant, component string) {
	e.t.Helper()
	body := `{"tenant":` + strconv.Quote(tenant) + `,"origin":{},"spec":{"repository":` + apiRepository + `,"component":` + strconv.Quote(component) + `}}`
	put := e.agent(false).do(http.MethodPut, "/api/v2/scan-policies/"+id, body, authBearer(e.token("admin"))...)
	require.Equal(e.t, http.StatusOK, put.Status, "%s", put.Body)
}

// authUser returns the stored user with the given subject.
func (e *authEnv) user(subject string) *store.User {
	e.t.Helper()
	id := storetest.Value[string](e.t, e.db, `SELECT id::text FROM users WHERE subject = $1`, subject)
	user, err := e.db.Store.GetUser(e.t.Context(), id)
	require.NoError(e.t, err)
	return user
}
