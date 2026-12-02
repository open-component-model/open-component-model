package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// The routes of the authentication.
const (
	// PathAuth takes the token of a machine client and answers with a session (POST).
	PathAuth = "/auth"
	// PathConfigs lists the providers a user can log in with (GET).
	PathConfigs = "/auth/configs"
	// PathLogin sends a browser to a provider (GET, query provider and redirect).
	PathLogin = "/auth/oidc/login"
	// PathCallback starts the paths providers send the browser back to (GET). Every
	// provider has a path of its own below it, which [CallbackPath] returns: it is the
	// one redirect URI the service is registered with at that provider.
	PathCallback = "/auth/oidc/callback"
	// PathRefresh exchanges the refresh token for a new session (POST).
	PathRefresh = "/auth/refresh"
	// PathLogout ends the sessions of the user of a browser (GET).
	PathLogout = "/auth/logout"
	// PathUser describes the caller (GET).
	PathUser = "/auth/user"
	// PathRBAC lists the roles and permissions there are (GET).
	PathRBAC = "/auth/rbac"
	// PathOpenIDConfiguration describes the service as the issuer of its session tokens
	// (GET).
	PathOpenIDConfiguration = "/.well-known/openid-configuration"
	// PathJWKS serves the public halves of the session keys (GET).
	PathJWKS = "/openid/v1/jwks"
)

// The query parameters of the login routes.
const (
	// QueryProvider names the provider to log in with.
	QueryProvider = "provider"
	// QueryRedirect is where the browser goes after the login.
	QueryRedirect = "redirect"
)

// The cookies of the authentication. All are HttpOnly, and Secure unless the base URL
// of the service is http.
const (
	// CookieSession holds the session token. SameSite=Strict, for every path. It
	// lives as long as the token: five minutes, or what is left of the session.
	CookieSession = "bearer_token"
	// CookieRefresh holds the refresh token, sealed: it says nothing to anybody but
	// the service. SameSite=Strict, only sent to the routes below /auth. It lives
	// until the session ends.
	CookieRefresh = "refresh_token"
	// CookieState holds a login that is under way, sealed: the state, the nonce and the
	// PKCE verifier of the login, the provider it was started with and where it
	// returns to. SameSite=Lax (the provider sends the browser back from another
	// site), only sent to the routes below /auth/oidc. It lives ten minutes.
	CookieState = "oidc_state"
)

// pathProvider is the wildcard of the callback route that names the provider.
const pathProvider = "provider"

// The patterns the routes of the authentication are mounted with.
const (
	patternAuth                = http.MethodPost + " " + PathAuth
	patternConfigs             = http.MethodGet + " " + PathConfigs
	patternLogin               = http.MethodGet + " " + PathLogin
	patternCallback            = http.MethodGet + " " + PathCallback + "/{" + pathProvider + "}"
	patternRefresh             = http.MethodPost + " " + PathRefresh
	patternLogout              = http.MethodGet + " " + PathLogout
	patternUser                = http.MethodGet + " " + PathUser
	patternRBAC                = http.MethodGet + " " + PathRBAC
	patternOpenIDConfiguration = http.MethodGet + " " + PathOpenIDConfiguration
	patternJWKS                = http.MethodGet + " " + PathJWKS
)

// CallbackPath returns the path a provider sends the browser back to after a login.
// The redirect URI to register at the provider with the given name (auth.oidc[].name
// of odg.config.ocm.software) is the base URL of the service followed by it.
func CallbackPath(provider string) string {
	return PathCallback + "/" + url.PathEscape(provider)
}

// How long what a login leaves behind is valid.
const (
	// FlowLifetime is how long a login may take between the redirect to the provider
	// and the return from it.
	FlowLifetime = 10 * time.Minute
	// RefreshLifetime is the longest a refresh token is valid. A refresh token ends
	// with its session, auth.sessionMaxAge after the login, which the configuration
	// does not let be longer than this.
	RefreshLifetime = 183 * 24 * time.Hour
	// RefreshRaceGrace is for how long after a refresh token was exchanged one more
	// request with it is taken for what two tabs of a browser do at the same time,
	// and not for a token in the wrong hands.
	RefreshRaceGrace = 30 * time.Second
)

// Options is what the authentication of a service is built from.
type Options struct {
	// Server is the server section of odg.config.ocm.software: the base URL of the
	// service (the issuer of its session tokens, the target of login redirects) and
	// the origins browsers may use it from.
	Server *odgv1alpha1.Server
	// Auth is the auth section of odg.config.ocm.software.
	Auth *odgv1alpha1.Auth
	// Storage keeps logins, users and refresh tokens. Not needed when authentication
	// is turned off.
	Storage Storage
	// Credentials resolves the session keys and the client secrets of the providers,
	// once, when the service is built.
	Credentials credentials.Resolver
	// HTTPClient is the client the providers are asked with. Default: one with a
	// timeout and without anything configured.
	HTTPClient *http.Client
	// Now is the clock. Default: time.Now.
	Now func() time.Time
}

// Service authenticates the requests of the Open Delivery Gear service and serves the
// routes users and machine clients log in with.
type Service struct {
	disabled bool
	site     *site
	storage  Storage
	now      func() time.Time
	// maxAge is how long a session of a browser lasts from its login.
	maxAge   time.Duration
	keys     *keyring
	sessions *sessions
	// flows seals the logins that are under way, refreshes the refresh tokens.
	flows     *sealer
	refreshes *sealer
	providers []*provider
}

// NewService builds the authentication of a service. It resolves the session keys and
// the client secrets; it does not ask the providers anything, so that a provider that
// cannot be reached does not keep the service from starting.
func NewService(ctx context.Context, o Options) (*Service, error) {
	if o.Auth == nil {
		return nil, errors.New("auth: the auth section of odg.config.ocm.software is missing")
	}
	where, err := newSite(o.Server)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	s := &Service{disabled: o.Auth.IsDisabled(), site: where, storage: o.Storage, now: o.Now}
	if s.now == nil {
		s.now = time.Now
	}
	if s.disabled {
		return s, nil
	}
	if s.storage == nil {
		return nil, errors.New("auth: the storage is required")
	}
	if len(o.Auth.OIDC) == 0 {
		return nil, errors.New("auth: auth.oidc of odg.config.ocm.software names no provider: nobody could log in")
	}
	s.maxAge = odgv1alpha1.DefaultSessionMaxAge
	if o.Auth.SessionMaxAge != nil {
		s.maxAge = time.Duration(*o.Auth.SessionMaxAge)
	}
	if s.maxAge <= 0 {
		return nil, fmt.Errorf("auth: auth.sessionMaxAge is %s: a session has to last some time", s.maxAge)
	}
	if s.keys, err = loadKeyring(ctx, o.Auth.SessionKeys, o.Credentials); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if s.sessions, err = newSessions(s.keys, where.base, s.now); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if s.flows, err = newSealer(s.keys, sealFlow); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if s.refreshes, err = newSealer(s.keys, sealRefresh); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	client := providerClient(o.HTTPClient)
	for i, cfg := range o.Auth.OIDC {
		if cfg.Issuer == where.base {
			return nil, fmt.Errorf("auth: auth.oidc[%d]: provider %q has the base URL of the service as its issuer: "+
				"the service does not accept its own session tokens as tokens of a provider", i, cfg.Name)
		}
		for _, other := range s.providers {
			if other.issuer == cfg.Issuer {
				return nil, fmt.Errorf("auth: auth.oidc[%d]: providers %q and %q have the same issuer: a token says who issued it, "+
					"not which entry it is for", i, other.name, cfg.Name)
			}
			if other.name == cfg.Name {
				return nil, fmt.Errorf("auth: auth.oidc[%d]: two providers are named %q: the name is what the callback of a provider "+
					"is told from the one of another by", i, cfg.Name)
			}
		}
		// Every provider is registered with a redirect URI of its own: a browser that
		// comes back from one provider never arrives where another one is expected.
		p, err := newProvider(ctx, cfg, o.Credentials, client, where.base+CallbackPath(cfg.Name), s.now)
		if err != nil {
			return nil, fmt.Errorf("auth: auth.oidc[%d]: provider %q: %w", i, cfg.Name, err)
		}
		s.providers = append(s.providers, p)
	}
	return s, nil
}

// providerClient returns the client the providers are asked with: the given one, with
// a bound on every request, and without following redirects. No answer of a provider
// that is read here is a redirect, and a provider that can be made to redirect must
// not be able to send the service anywhere.
func providerClient(base *http.Client) *http.Client {
	client := &http.Client{Timeout: providerTimeout}
	if base != nil {
		copied := *base
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

// provider returns the provider with the given name.
func (s *Service) provider(name string) (*provider, bool) {
	for _, p := range s.providers {
		if p.name == name {
			return p, true
		}
	}
	return nil, false
}

// issuedBy returns the provider with the given issuer. The issuer has to be the
// configured one, character for character.
func (s *Service) issuedBy(issuer string) (*provider, bool) {
	for _, p := range s.providers {
		if p.issuer == issuer {
			return p, true
		}
	}
	return nil, false
}

// loginURL returns where a browser starts a login with a provider. The dashboard
// appends "&redirect=…" to it.
func (s *Service) loginURL(provider string) string {
	return s.site.base + PathLogin + "?" + url.Values{QueryProvider: {provider}}.Encode()
}

// Router is where the authentication mounts its routes and adds its middleware. A
// [server.Router] is one.
type Router interface {
	Handle(pattern string, handler http.Handler)
	HandleUntraced(pattern string, handler http.Handler)
	Use(middleware func(http.Handler) http.Handler)
}

// Mount adds the middleware that authenticates every request of the router, whoever
// mounted its route, and the routes of the authentication.
//
// The callbacks of the providers are not traced and not logged: their address carries
// the authorisation code. Neither are the two documents other services read to verify
// session tokens.
func (s *Service) Mount(router Router) {
	router.Use(s.Middleware)

	router.Handle(patternConfigs, http.HandlerFunc(s.configs))
	router.Handle(patternLogin, http.HandlerFunc(s.login))
	router.HandleUntraced(patternCallback, http.HandlerFunc(s.callback))
	router.Handle(patternAuth, http.HandlerFunc(s.machineLogin))
	router.Handle(patternRefresh, http.HandlerFunc(s.refresh))
	router.Handle(patternLogout, http.HandlerFunc(s.logout))
	router.Handle(patternUser, http.HandlerFunc(s.user))
	router.Handle(patternRBAC, http.HandlerFunc(s.rbac))
	router.HandleUntraced(patternOpenIDConfiguration, http.HandlerFunc(s.openIDConfiguration))
	router.HandleUntraced(patternJWKS, http.HandlerFunc(s.jwks))
}

// New returns the part of the service that authenticates its requests. It belongs to
// the api role, and guards every route of every part of that role.
func New(ctx context.Context, rt *server.Runtime) (server.Component, error) {
	if rt == nil || rt.Environment == nil || rt.ODG == nil {
		return server.Component{}, errors.New("auth: the runtime of the service is incomplete")
	}
	options := Options{Server: rt.ODG.Server, Auth: rt.ODG.Auth, Credentials: rt.Credentials, HTTPClient: rt.HTTPClient}
	if rt.ODG.Auth != nil && !rt.ODG.Auth.IsDisabled() {
		storage, err := NewStorage(rt.Store)
		if err != nil {
			return server.Component{}, err
		}
		options.Storage = storage
	}
	service, err := NewService(ctx, options)
	if err != nil {
		return server.Component{}, err
	}
	return server.Component{
		Mount: func(router server.Router) error {
			service.Mount(router)
			return nil
		},
	}, nil
}
