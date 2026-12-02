package auth_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// TestMain stops the PostgreSQL server the Docker-gated tests of the package share.
func TestMain(m *testing.M) {
	storetest.Main(m)
}

// The names of the test.
const (
	// client is the client the service is at the provider.
	client = "odg"
	// providerName is the name of the provider in the configuration.
	providerName = "corp"
	// partnerName is the name of the second provider some tests configure, and
	// partnerClient the client the service is there.
	partnerName   = "partner"
	partnerClient = "odg-at-partner"
	// sessionKeyName is the name of the session key.
	sessionKeyName = "current"
)

// clock is a clock a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// memory is the storage of the authentication in memory, with the rules of the
// database: a login is finished once, a refresh token is exchanged once, and what
// became of a token that is presented again is remembered as the database does.
type memory struct {
	now func() time.Time

	mu       sync.Mutex
	finished map[string]time.Time
	users    []*store.User
	tokens   map[string]memoryToken
	spent    map[string]*spentToken
	events   []store.Event
	// causes are the causes of the events that ended sessions, in order.
	causes []string
}

type memoryToken struct {
	user    *store.User
	loginAt time.Time
	expires time.Time
}

// spentToken is what is remembered of a refresh token that was exchanged.
type spentToken struct {
	user *store.User
	// raceUntil is until when one more request with the token is a race, and raced
	// says that one was told so.
	raceUntil time.Time
	raced     bool
}

var _ auth.Storage = (*memory)(nil)

func newMemory(now func() time.Time) *memory {
	return &memory{now: now, finished: map[string]time.Time{}, tokens: map[string]memoryToken{}, spent: map[string]*spentToken{}}
}

func (m *memory) Login(_ context.Context, login store.UserLogin, refresh *auth.RefreshToken, finished *auth.FinishedLogin, event store.Event) (*store.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if finished != nil {
		if until, recorded := m.finished[finished.State]; recorded && now.Before(until) {
			return nil, auth.ErrLoginFinished
		}
		m.finished[finished.State] = finished.Until
	}
	var user *store.User
	for _, known := range m.users {
		if known.Issuer == login.Issuer && known.Subject == login.Subject {
			user = known
		}
	}
	if user == nil {
		user = &store.User{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.users)+1), Issuer: login.Issuer, Subject: login.Subject}
		m.users = append(m.users, user)
	}
	user.Email, user.DisplayName, user.Roles, user.LastLoginAt = login.Email, login.DisplayName, login.Roles, &now
	if refresh != nil {
		m.tokens[string(refresh.Hash)] = memoryToken{user: user, loginAt: refresh.LoginAt, expires: refresh.ExpiresAt}
	}
	event.Actor = user.ID
	m.events = append(m.events, event)
	return user, nil
}

func (m *memory) Exchange(_ context.Context, old []byte, successor auth.RefreshToken, raceUntil time.Time) (*store.User, auth.Exchange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if token, found := m.tokens[string(old)]; found && now.Before(token.expires) {
		delete(m.tokens, string(old))
		m.tokens[string(successor.Hash)] = memoryToken{user: token.user, loginAt: token.loginAt, expires: successor.ExpiresAt}
		m.spent[string(old)] = &spentToken{user: token.user, raceUntil: raceUntil}
		return token.user, auth.Exchanged, nil
	}
	record, exchanged := m.spent[string(old)]
	switch {
	case !exchanged:
		return nil, auth.Ended, nil
	case !record.raced && now.Before(record.raceUntil):
		record.raced = true
		return nil, auth.Raced, nil
	default:
		delete(m.spent, string(old))
		return nil, auth.Reused, nil
	}
}

func (m *memory) Discard(_ context.Context, hash []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tokens, string(hash))
	return nil
}

func (m *memory) Logout(_ context.Context, hash []byte) (*store.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	token, found := m.tokens[string(hash)]
	if !found {
		return nil, store.ErrNotFound
	}
	m.end(token.user.ID, auth.CauseLogout)
	return token.user, nil
}

func (m *memory) EndSessions(_ context.Context, userID, cause string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.end(userID, cause)
	return nil
}

// end removes what is stored about the sessions of a user and says so in the history.
// The caller holds the lock.
func (m *memory) end(userID, cause string) {
	for hash, token := range m.tokens {
		if token.user.ID == userID {
			delete(m.tokens, hash)
		}
	}
	for hash, record := range m.spent {
		if record.user.ID == userID {
			delete(m.spent, hash)
		}
	}
	m.events = append(m.events, store.Event{Kind: store.EventAuthLogout, Actor: userID})
	m.causes = append(m.causes, cause)
}

// counts returns how many logins are recorded as finished, how many users and refresh
// tokens are stored, and the kinds of the events of the history.
func (m *memory) counts() (finished, users, tokens int, events []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, event := range m.events {
		events = append(events, event.Kind)
	}
	return len(m.finished), len(m.users), len(m.tokens), events
}

// ended returns why sessions were ended, in the order it happened.
func (m *memory) ended() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.causes)
}

// user returns the stored user with the given subject.
func (m *memory) user(t *testing.T, subject string) store.User {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, user := range m.users {
		if user.Subject == subject {
			return *user
		}
	}
	require.FailNow(t, "no user "+subject+" is stored")
	return store.User{}
}

// router is where the service of a test mounts its routes: a serve mux that puts the
// middlewares around every handler, as the router of the service process does.
type router struct {
	routes      map[string]http.Handler
	middlewares []func(http.Handler) http.Handler
}

func (r *router) Handle(pattern string, handler http.Handler) {
	r.routes[pattern] = handler
}

func (r *router) HandleUntraced(pattern string, handler http.Handler) {
	r.routes[pattern] = handler
}

func (r *router) Use(middleware func(http.Handler) http.Handler) {
	r.middlewares = append(r.middlewares, middleware)
}

func (r *router) build() http.Handler {
	mux := http.NewServeMux()
	for pattern, handler := range r.routes {
		for _, middleware := range slices.Backward(r.middlewares) {
			handler = middleware(handler)
		}
		mux.Handle(pattern, handler)
	}
	return mux
}

// caller is what the routes of a test answer: who the service says is calling.
type caller struct {
	Authenticated bool     `json:"authenticated"`
	UserID        string   `json:"user_id"`
	Issuer        string   `json:"issuer"`
	Subject       string   `json:"subject"`
	Email         string   `json:"email"`
	DisplayName   string   `json:"display_name"`
	Bindings      []string `json:"bindings"`
}

// whoami answers with the principal of the request.
func whoami(w http.ResponseWriter, r *http.Request) {
	principal, authenticated := auth.PrincipalFrom(r.Context())
	answer := caller{
		Authenticated: authenticated, UserID: principal.UserID, Issuer: principal.Issuer, Subject: principal.Subject,
		Email: principal.Email, DisplayName: principal.DisplayName, Bindings: []string{},
	}
	for _, binding := range principal.Bindings {
		answer.Bindings = append(answer.Bindings, binding.Role()+":"+strings.Join(binding.Patterns(), ","))
	}
	body, err := json.Marshal(answer, ocmruntime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// The routes of the service of a test besides the ones of the authentication: routes
// of the API and of the legacy surface, the public documents and the dashboard.
var testRoutes = []string{
	"GET /api/v2/resources",
	"GET /api/v2/scanners",
	"GET /api/v2/triage-policies",
	"POST /api/v2/findings/query",
	"POST /api/v2/rescorings",
	"POST /api/v2/scan-reports",
	"POST /api/v2/triage-policies/{hash}/activate",
	"DELETE /api/v2/rescorings/{id}",
	"GET /api/v2/openapi.yaml",
	"GET /features",
	"GET /profiles",
	"POST /artefacts/metadata/query",
	"PUT /artefacts/metadata",
	// Routes somebody mounts later where public ones are: for another method, and
	// below a path the login routes live under.
	"PUT /profiles",
	"GET /auth/oidc/later",
	"GET /dynamic/config.js",
	"GET /",
	// Routes whose first segment is whatever the request names: an address with an
	// escaped slash in that segment decodes to a path the router did not see.
	"GET /{a}/{b}/{c}",
	"POST /{a}",
}

// harness is a service with authentication, the provider its users log in with, and
// what a test needs to look behind both.
type harness struct {
	t   *testing.T
	idp *authtest.Provider
	// partner is the second provider, of a service that has one ([withPartner]).
	partner *authtest.Provider
	now     *clock
	storage *memory
	creds   *authtest.Credentials
	logs    *syncBuffer
	// URL is the base URL of the service.
	URL    string
	config *odgv1alpha1.Config

	handler atomic.Pointer[http.Handler]
}

// syncBuffer is a buffer several goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// subject returns a subject of a role binding.
func subject(pattern string) odgv1alpha1.Subject {
	return odgv1alpha1.Subject{Type: odgv1alpha1.SubjectOIDCSub, Name: pattern}
}

// harnessOption changes the service of a test before it is built.
type harnessOption func(h *harness)

// withConfig changes the configuration of the service.
func withConfig(change func(cfg *odgv1alpha1.Config)) harnessOption {
	return func(h *harness) { change(h.config) }
}

// withClientSecret makes the service a confidential client of the provider.
func withClientSecret(secret string) harnessOption {
	return func(h *harness) {
		consumer, err := identityv1.OIDCClient(h.idp.Issuer(), client)
		require.NoError(h.t, err)
		h.creds.Add(consumer, &credentialsv1.DirectCredentials{
			Type:       ocmruntime.NewVersionedType(credentialsv1.CredentialsType, credentialsv1.Version),
			Properties: map[string]string{identityv1.CredentialClientSecret: secret},
		})
		h.idp.SetClientSecret(secret)
	}
}

// withPartner gives the service a second provider, with keys of its own, where the
// service is another client. Its subject "guest" reads the tenants p/…; nobody else of
// it may do anything, whatever the same name may do at the first provider. It accepts
// no audience but its client id.
func withPartner() harnessOption {
	return func(h *harness) {
		h.partner = authtest.New(h.t, authtest.FirstKey(5))
		h.partner.SetClock(h.now.Now)
		h.partner.Register(h.URL + auth.CallbackPath(partnerName))
		h.config.Auth.OIDC = append(h.config.Auth.OIDC, odgv1alpha1.OIDCProvider{
			Name:     partnerName,
			Issuer:   h.partner.Issuer(),
			ClientID: partnerClient,
			RoleBindings: []odgv1alpha1.RoleBinding{
				{Subjects: []odgv1alpha1.Subject{subject("guest")}, Roles: []string{odgv1alpha1.AccessReader}, Tenants: []string{"p/.*"}},
			},
		})
	}
}

// newHarness starts a provider and a service whose users log in with it. The users of
// the tests: "admin" administers everything, "alice" reads the tenants a/…, "bob"
// writes everything, subjects "scan-…" are scanners, and nobody else may do anything.
func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	h := &harness{
		t:     t,
		idp:   authtest.New(t),
		now:   &clock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)},
		creds: &authtest.Credentials{},
		logs:  &syncBuffer{},
	}
	h.idp.SetClock(h.now.Now)
	h.storage = newMemory(h.now.Now)
	h.creds.Add(auth.SessionKeyIdentity(sessionKeyName), authtest.SigningCredentials(t, authtest.Key(t, 2)))

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*h.handler.Load()).ServeHTTP(w, r)
	}))
	h.URL = "http://" + server.Listener.Addr().String()
	h.idp.Register(h.URL + auth.CallbackPath(providerName))
	h.config = &odgv1alpha1.Config{
		Server: &odgv1alpha1.Server{BaseURL: h.URL, AllowedOrigins: []string{"https://ui.example.org"}},
		Auth: &odgv1alpha1.Auth{
			SessionKeys: []string{sessionKeyName},
			OIDC: []odgv1alpha1.OIDCProvider{{
				Name:      providerName,
				Issuer:    h.idp.Issuer(),
				ClientID:  client,
				Audiences: []string{client, "odg-api"},
				Scopes:    odgv1alpha1.DefaultScopes(),
				RoleBindings: []odgv1alpha1.RoleBinding{
					{Subjects: []odgv1alpha1.Subject{subject("admin")}, Roles: []string{odgv1alpha1.AccessAdmin}, Tenants: []string{".*"}},
					{Subjects: []odgv1alpha1.Subject{subject("alice")}, Roles: []string{odgv1alpha1.AccessReader}, Tenants: []string{"a/.*"}},
					{Subjects: []odgv1alpha1.Subject{subject("bob")}, Roles: []string{odgv1alpha1.AccessWriter}, Tenants: []string{".*"}},
					{Subjects: []odgv1alpha1.Subject{subject("scan-.*")}, Roles: []string{odgv1alpha1.AccessScanner}, Tenants: []string{".*"}},
				},
			}},
		},
	}
	for _, opt := range opts {
		opt(h)
	}
	h.build()
	server.Start()
	t.Cleanup(server.Close)
	return h
}

// build builds the service from the configuration as it is now and serves it.
func (h *harness) build() {
	h.t.Helper()
	service, err := auth.NewService(h.t.Context(), auth.Options{
		Server: h.config.Server, Auth: h.config.Auth, Storage: h.storage, Credentials: h.creds,
		HTTPClient: &http.Client{Timeout: time.Minute}, Now: h.now.Now,
	})
	require.NoError(h.t, err)
	routes := &router{routes: map[string]http.Handler{}}
	service.Mount(routes)
	for _, pattern := range testRoutes {
		routes.Handle(pattern, http.HandlerFunc(whoami))
	}
	handler := routes.build()
	h.handler.Store(&handler)
}

// reconfigure changes the configuration of the service and builds it again, as a
// restart with another configuration does. What is stored stays.
func (h *harness) reconfigure(change func(cfg *odgv1alpha1.Config)) {
	h.t.Helper()
	change(h.config)
	h.build()
}

// answer is the answer to a request of a test.
type answer struct {
	Status int
	Header http.Header
	Body   string
	// Cookies are the cookies the answer sets.
	Cookies []*http.Cookie
}

// cookie returns the cookie of the given name the answer sets.
func (a answer) cookie(t *testing.T, name string) *http.Cookie {
	t.Helper()
	for _, c := range a.Cookies {
		if c.Name == name {
			return c
		}
	}
	require.FailNow(t, "the answer sets no cookie "+name)
	return nil
}

// sets reports whether the answer sets a cookie of the given name.
func (a answer) sets(name string) bool {
	return slices.ContainsFunc(a.Cookies, func(c *http.Cookie) bool { return c.Name == name })
}

// location returns where the answer redirects to.
func (a answer) location(t *testing.T) *url.URL {
	t.Helper()
	require.Equal(t, http.StatusFound, a.Status, "%s", a.Body)
	target, err := url.Parse(a.Header.Get("Location"))
	require.NoError(t, err)
	return target
}

// decode reads the body of the answer as JSON.
func decode[T any](t *testing.T, a answer) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal([]byte(a.Body), &value), "%s", a.Body)
	return value
}

// agent makes requests: a browser when it has a cookie jar, a script otherwise. It
// follows no redirect by itself.
type agent struct {
	h      *harness
	client *http.Client
}

// script returns an agent without cookies.
func (h *harness) script() *agent {
	return &agent{h: h, client: &http.Client{
		Timeout:       time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// browser returns an agent that keeps cookies as a browser does: by host and path, for
// as long as they live.
func (h *harness) browser() *agent {
	h.t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(h.t, err)
	b := h.script()
	b.client.Jar = jar
	return b
}

// do makes a request. target is a path of the service or an absolute URL; header are
// names and values.
func (a *agent) do(method, target, body string, header ...string) answer {
	a.h.t.Helper()
	if strings.HasPrefix(target, "/") {
		target = a.h.URL + target
	}
	var content io.Reader
	if body != "" {
		content = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(a.h.t.Context(), method, target, content)
	require.NoError(a.h.t, err)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	resp, err := a.client.Do(req)
	require.NoError(a.h.t, err)
	defer resp.Body.Close()
	answered, err := io.ReadAll(resp.Body)
	require.NoError(a.h.t, err)
	return answer{Status: resp.StatusCode, Header: resp.Header, Body: string(answered), Cookies: resp.Cookies()}
}

// get makes a GET request.
func (a *agent) get(target string, header ...string) answer {
	a.h.t.Helper()
	return a.do(http.MethodGet, target, "", header...)
}

// cookies returns the cookies the browser would send to a path of the service.
func (a *agent) cookies(path string) map[string]string {
	a.h.t.Helper()
	target, err := url.Parse(a.h.URL + path)
	require.NoError(a.h.t, err)
	sent := map[string]string{}
	for _, c := range a.client.Jar.Cookies(target) {
		sent[c.Name] = c.Value
	}
	return sent
}

// setCookie puts a cookie into the jar of the browser, for a path of the service.
func (a *agent) setCookie(path, name, value string) {
	a.h.t.Helper()
	target, err := url.Parse(a.h.URL + path)
	require.NoError(a.h.t, err)
	a.client.Jar.SetCookies(target, []*http.Cookie{{Name: name, Value: value, Path: path}})
}

// start starts a login with the first provider in the browser and follows it to the
// provider, which sends the browser back: it returns the address of the callback, with
// the code and the state, without calling it.
func (a *agent) start(redirect string) *url.URL {
	a.h.t.Helper()
	return a.startWith(providerName, a.h.idp, redirect)
}

// startWith is start for the provider with the given name in the configuration.
func (a *agent) startWith(name string, idp *authtest.Provider, redirect string) *url.URL {
	a.h.t.Helper()
	query := url.Values{auth.QueryProvider: {name}}
	if redirect != "" {
		query.Set(auth.QueryRedirect, redirect)
	}
	atProvider := a.get(auth.PathLogin + "?" + query.Encode()).location(a.h.t)
	require.Equal(a.h.t, idp.Issuer()+authtest.PathAuthorize, atProvider.Scheme+"://"+atProvider.Host+atProvider.Path)
	callback := a.get(atProvider.String()).location(a.h.t)
	require.Equal(a.h.t, a.h.URL+auth.CallbackPath(name), callback.Scheme+"://"+callback.Host+callback.Path)
	return callback
}

// login logs the browser in as a subject of the provider and returns the answer of the
// callback.
func (a *agent) login(subjectName, redirect string) answer {
	a.h.t.Helper()
	a.h.idp.SetUser(subjectName, map[string]any{"email": subjectName + "@example.org", "name": "The " + subjectName})
	return a.get(a.start(redirect).String())
}

// token returns a token of the provider for a subject, for the service as audience.
func (h *harness) token(subjectName string) string {
	h.t.Helper()
	return h.idp.Token(h.idp.Claims(subjectName, client))
}

// bearer returns the header of a request that presents a token.
func bearer(token string) []string {
	return []string{"Authorization", "Bearer " + token}
}
