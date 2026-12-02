package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"golang.org/x/oauth2"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// secretBytes is the number of random bytes of a state, a nonce and a refresh token.
const secretBytes = 32

// maxState bounds the state a callback is accepted with; the service only issues
// states of 43 characters.
const maxState = 128

// The ways a user or client can log in, as the history names them.
const (
	loginOIDC   = "oidc"
	loginBearer = "bearer"
)

// providerError is the shape of an error code a provider returns to the callback
// (RFC 6749, section 4.1.2.1). Anything else is not repeated to anybody.
var providerError = regexp.MustCompile(`^[a-z_]{1,64}$`)

// AuthConfig is one entry of what [PathConfigs] answers: a provider a user can log in
// with.
type AuthConfig struct {
	Name string `json:"name"`
	// Type is "oidc".
	Type string `json:"type"`
	// LoginURL is where a browser starts the login. A client appends
	// "&redirect=<where to go afterwards>".
	LoginURL string `json:"login_url"`
}

// SessionInfo is what a login and a refresh answer: all a page needs to know about the
// session, which itself is in a cookie the page cannot read.
type SessionInfo struct {
	// Version is "v2".
	Version string `json:"version"`
	// Expiry is when the session token expires, in seconds since the epoch.
	Expiry int64 `json:"exp"`
}

// random returns secretBytes random bytes as text for a URL or a cookie.
func random() (string, error) {
	secret := make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(secret), nil
}

// refreshHash returns the hash a refresh token is stored by. A value that does not
// have the form of a refresh token has none.
func refreshHash(token string) ([]byte, bool) {
	secret, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(secret) != secretBytes {
		return nil, false
	}
	hash := sha256.Sum256(secret)
	return hash[:], true
}

// newRefreshToken makes a refresh token: the value for the cookie, and what is stored.
func (s *Service) newRefreshToken() (string, RefreshToken, error) {
	token, err := random()
	if err != nil {
		return "", RefreshToken{}, err
	}
	hash, _ := refreshHash(token)
	return token, RefreshToken{Hash: hash, ExpiresAt: s.now().Add(RefreshLifetime)}, nil
}

// cookie returns a cookie of the authentication. A negative age removes it.
//
// Every cookie is HttpOnly and has a SameSite policy. Every cookie is Secure, too,
// unless the base URL of the service is http: a browser would not keep it then.
func (s *Service) cookie(name, value string, age time.Duration) *http.Cookie {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     s.site.path + "/",
		MaxAge:   int(age.Seconds()),
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	// Secure follows the scheme of the base URL: over http a browser keeps no cookie
	// that says it is for TLS only.
	c.Secure = s.site.secure
	switch name {
	case CookieRefresh:
		c.Path = s.site.path + PathAuth
	case CookieState:
		c.Path = s.site.path + "/auth/oidc"
		c.SameSite = http.SameSiteLaxMode
	}
	if age < 0 {
		c.Value, c.MaxAge = "", -1
	}
	return c
}

// clearSession removes the session and the refresh token from a browser.
func (s *Service) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, s.cookie(CookieSession, "", -1))
	http.SetCookie(w, s.cookie(CookieRefresh, "", -1))
}

// startSession issues a session token for a user and sets its cookie.
func (s *Service) startSession(w http.ResponseWriter, who identity, bindings []Binding) (SessionInfo, error) {
	token, expires, err := s.sessions.issue(who, roleNames(bindings))
	if err != nil {
		return SessionInfo{}, err
	}
	http.SetCookie(w, s.cookie(CookieSession, token, SessionLifetime))
	return SessionInfo{Version: sessionVersion, Expiry: expires.Unix()}, nil
}

// anonymousSession is the session a service without authentication says everybody has.
func (s *Service) anonymousSession() SessionInfo {
	return SessionInfo{Version: sessionVersion, Expiry: s.now().Add(SessionLifetime).Unix()}
}

// loginEvent is the entry of the history for a login. Its actor is the user, which the
// storage fills in.
func loginEvent(who identity, provider, method string) (store.Event, error) {
	data, err := plugins.MarshalJSON(map[string]string{
		"provider": provider, "issuer": who.issuer, "subject": who.subject, "method": method,
	})
	if err != nil {
		return store.Event{}, err
	}
	return store.Event{Kind: store.EventAuthLogin, Data: data}, nil
}

// configs lists the providers a user can log in with. A service without authentication
// has none: nobody needs to log in.
func (s *Service) configs(w http.ResponseWriter, _ *http.Request) {
	configs := make([]AuthConfig, 0, len(s.providers))
	for _, p := range s.providers {
		configs = append(configs, AuthConfig{Name: p.name, Type: loginOIDC, LoginURL: s.loginURL(p.name)})
	}
	writeJSON(w, http.StatusOK, configs)
}

// login starts a login: it remembers a state, a nonce and a PKCE verifier for ten
// minutes, binds the state to the browser with a cookie, and sends the browser to the
// provider. Where the browser goes after the login is decided here, before anything is
// remembered: an address of an origin that is not allowed becomes the base URL.
func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		refuse(w, r, http.StatusNotFound, "authentication is turned off: there is nothing to log in to")
		return
	}
	query := r.URL.Query()
	p, known := s.provider(query.Get(QueryProvider))
	if !known {
		refuse(w, r, http.StatusNotFound, "there is no such identity provider; "+PathConfigs+" lists the ones there are")
		return
	}
	state, err := random()
	if err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	nonce, err := random()
	if err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	verifier := oauth2.GenerateVerifier()
	target, err := p.authorizationURL(r.Context(), state, nonce, verifier)
	if err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	flow := store.OIDCFlow{
		State: state, Provider: p.name, Nonce: nonce, Verifier: verifier,
		Redirect: s.site.redirect(query.Get(QueryRedirect)), ExpiresAt: s.now().Add(FlowLifetime),
	}
	if err := s.storage.CreateFlow(r.Context(), flow); err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	http.SetCookie(w, s.cookie(CookieState, state, FlowLifetime))
	redirect(w, r, target)
}

// redirect sends a browser on. Neither the answer nor the address it leaves is kept or
// passed on by the browser.
func redirect(w http.ResponseWriter, r *http.Request, target string) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, http.StatusFound)
}

// failed answers a request the service could not serve through no fault of the caller.
func (s *Service) failed(w http.ResponseWriter, r *http.Request, what string, err error) {
	if errors.Is(err, errProviderUnavailable) {
		slog.WarnContext(r.Context(), what+" failed", "error", err)
		refuse(w, r, http.StatusServiceUnavailable, "the identity provider cannot be reached; try again")
		return
	}
	if r.Context().Err() != nil {
		slog.InfoContext(r.Context(), what+" was given up", "error", err)
	} else {
		slog.ErrorContext(r.Context(), what+" failed", "error", err)
	}
	refuse(w, r, http.StatusInternalServerError, "internal error")
}

// callback finishes a login. In this order:
//
//  1. The state of the request has to be the one the cookie of this browser holds: a
//     login somebody else started cannot be finished here.
//  2. The login with that state is taken from the storage, which gives it out once,
//     and only within ten minutes.
//  3. The authorisation code is redeemed at the provider the login was started with,
//     with the PKCE verifier (and the client secret), and the ID token is verified.
//  4. The roles of the subject are computed from the role bindings; without one the
//     answer is 403 and nothing is stored.
//  5. The user, a refresh token and the login are stored, the session and the refresh
//     token are set as cookies, and the browser is sent where the login was started for.
func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		refuse(w, r, http.StatusNotFound, "authentication is turned off: there is nothing to log in to")
		return
	}
	// Whatever becomes of the login, the browser forgets its state.
	http.SetCookie(w, s.cookie(CookieState, "", -1))
	query := r.URL.Query()
	flow, ok := s.takeFlow(w, r, query.Get("state"))
	if !ok {
		return
	}
	if code := query.Get("error"); code != "" {
		if !providerError.MatchString(code) {
			code = "an error"
		}
		slog.InfoContext(r.Context(), "a login was refused by the provider", "provider", flow.Provider, "provider_error", code)
		refuse(w, r, http.StatusForbidden, "the identity provider did not log you in ("+code+")")
		return
	}
	code := query.Get("code")
	p, known := s.provider(flow.Provider)
	if code == "" || !known {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: the request carries no authorisation code")
		return
	}
	who, err := p.exchange(r.Context(), code, flow.Verifier, flow.Nonce)
	switch {
	case errors.Is(err, errInvalidToken), errors.Is(err, errExpiredToken):
		slog.WarnContext(r.Context(), "a login was refused: what the provider returned is not valid", "provider", p.name, "error", err)
		refuse(w, r, http.StatusUnauthorized, "the login failed: the identity provider did not confirm who you are")
		return
	case err != nil:
		s.failed(w, r, "finishing a login", err)
		return
	}
	bindings := p.bindings(who.subject)
	if len(bindings) == 0 {
		slog.InfoContext(r.Context(), "a login was refused: no role binding names the subject", "provider", p.name, "subject", who.subject)
		refuse(w, r, http.StatusForbidden, "you are not authorised to use this service: no role binding names you")
		return
	}
	if err := s.completeLogin(r.Context(), w, p, who, bindings); err != nil {
		s.failed(w, r, "finishing a login", err)
		return
	}
	redirect(w, r, s.site.redirect(flow.Redirect))
}

// takeFlow returns the login a callback belongs to. It answers the request itself when
// there is none.
func (s *Service) takeFlow(w http.ResponseWriter, r *http.Request, state string) (*store.OIDCFlow, bool) {
	if state == "" || len(state) > maxState {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: the request carries no state")
		return nil, false
	}
	bound := false
	for _, cookie := range r.CookiesNamed(CookieState) {
		if subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) == 1 {
			bound = true
		}
	}
	if !bound {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: it was not started in this browser; start again")
		return nil, false
	}
	flow, err := s.storage.TakeFlow(r.Context(), state)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && !s.now().Before(flow.ExpiresAt)):
		refuse(w, r, http.StatusBadRequest, "the login has expired or was finished already; start again")
		return nil, false
	case err != nil:
		s.failed(w, r, "finishing a login", err)
		return nil, false
	}
	return flow, true
}

// completeLogin stores a login of a browser and sets its cookies.
func (s *Service) completeLogin(ctx context.Context, w http.ResponseWriter, p *provider, who identity, bindings []Binding) error {
	token, refresh, err := s.newRefreshToken()
	if err != nil {
		return err
	}
	event, err := loginEvent(who, p.name, loginOIDC)
	if err != nil {
		return err
	}
	user, err := s.storage.Login(ctx, userLogin(who, bindings), &refresh, event)
	if err != nil {
		return err
	}
	who.userID = user.ID
	if _, err := s.startSession(w, who, bindings); err != nil {
		return err
	}
	http.SetCookie(w, s.cookie(CookieRefresh, token, RefreshLifetime))
	slog.InfoContext(ctx, "a user logged in", "provider", p.name, "user", user.ID, "roles", roleNames(bindings))
	return nil
}

// userLogin is what a login says about a user.
func userLogin(who identity, bindings []Binding) store.UserLogin {
	return store.UserLogin{
		Issuer: who.issuer, Subject: who.subject, Email: who.email, DisplayName: who.name,
		Roles: Principal{Bindings: bindings}.Grants(),
	}
}

// machineLogin gives a client that presents a token of a provider a session: the
// session cookie, and what a page would need to know about it. It is how the odg-client
// logs in. The session cannot be renewed: a machine client presents its token again.
//
// A session token of this service is not accepted here: a session would otherwise
// renew itself for ever. Neither is a login in the request body, which is how the
// Python service took the tokens of GitHub.
func (s *Service) machineLogin(w http.ResponseWriter, r *http.Request) {
	body, ok := drain(w, r)
	if !ok {
		return
	}
	if s.disabled {
		writeJSON(w, http.StatusOK, s.anonymousSession())
		return
	}
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		if len(body) > 0 {
			refuse(w, r, http.StatusBadRequest, "unsupported login method: present a token of a configured OIDC provider "+
				"in the Authorization header, or log in with a browser ("+PathConfigs+")")
			return
		}
		s.unauthenticated(w, r, errNoCredentials)
		return
	}
	token, err := bearerToken(values)
	if err != nil {
		s.unauthenticated(w, r, err)
		return
	}
	issuer, err := unverifiedIssuer(token)
	if err != nil {
		s.unauthenticated(w, r, err)
		return
	}
	who, bindings, err := s.verifyProviderToken(r.Context(), issuer, token)
	if err != nil {
		s.unauthenticated(w, r, err)
		return
	}
	p, _ := s.issuedBy(issuer)
	event, err := loginEvent(who, p.name, loginBearer)
	if err != nil {
		s.failed(w, r, "logging a client in", err)
		return
	}
	user, err := s.storage.Login(r.Context(), userLogin(who, bindings), nil, event)
	if err != nil {
		s.failed(w, r, "logging a client in", err)
		return
	}
	who.userID = user.ID
	session, err := s.startSession(w, who, bindings)
	if err != nil {
		s.failed(w, r, "logging a client in", err)
		return
	}
	slog.InfoContext(r.Context(), "a client logged in with a token", "provider", p.name, "user", user.ID, "roles", roleNames(bindings))
	writeJSON(w, http.StatusOK, session)
}

// refresh exchanges the refresh token of a browser for a new session and a new refresh
// token.
//
// A refresh token is used once. The exchange is one statement of the database: of two
// requests with the same token one gets the successor, and the other one, like anybody
// who presents the token later, is answered 401 and told to forget its cookies. A token
// that is presented a second time is therefore worth nothing, whoever holds it; the
// successor the first request got stays valid. The service keeps no record of spent
// tokens and so cannot tell a replay from a token it never issued: it does not end the
// other sessions of the user when it sees one.
//
// The roles of the new session are computed from the role bindings as they are now: a
// user no binding names any more is logged out here, at the latest five minutes after
// the binding was removed.
func (s *Service) refresh(w http.ResponseWriter, r *http.Request) {
	if _, ok := drain(w, r); !ok {
		return
	}
	if s.disabled {
		writeJSON(w, http.StatusOK, s.anonymousSession())
		return
	}
	if !s.site.sameOrigin(r) {
		refuse(w, r, http.StatusForbidden, "the request does not come from a page of this service")
		return
	}
	var presented []byte
	for _, cookie := range r.CookiesNamed(CookieRefresh) {
		if hash, ok := refreshHash(cookie.Value); ok {
			presented = hash
			break
		}
	}
	if presented == nil {
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "there is no session to renew: log in")
		return
	}
	token, successor, err := s.newRefreshToken()
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	user, err := s.storage.Rotate(r.Context(), presented, successor)
	if errors.Is(err, store.ErrNotFound) {
		slog.WarnContext(r.Context(), "a refresh token was presented that is unknown, expired or was used already")
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "the session has ended: log in again")
		return
	}
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	who := identity{userID: user.ID, issuer: user.Issuer, subject: user.Subject, email: user.Email, name: user.DisplayName}
	var bindings []Binding
	if p, known := s.issuedBy(user.Issuer); known {
		bindings = p.bindings(user.Subject)
	}
	if len(bindings) == 0 {
		slog.InfoContext(r.Context(), "a session was not renewed: no role binding names its user any more", "user", user.ID)
		if err := s.storage.Discard(r.Context(), successor.Hash); err != nil {
			s.failed(w, r, "renewing a session", err)
			return
		}
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "the session has ended: you are not authorised to use this service any more")
		return
	}
	session, err := s.startSession(w, who, bindings)
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	http.SetCookie(w, s.cookie(CookieRefresh, token, RefreshLifetime))
	writeJSON(w, http.StatusOK, session)
}

// logout ends the session of a browser: its refresh token is removed from the storage,
// and the browser is told to forget its cookies. The session token it may still hold
// expires within five minutes by itself.
//
// The route is a GET, as the dashboard and the odg-client call it, and needs no
// authentication: a browser that holds nothing valid is logged out all the same.
func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	s.clearSession(w)
	http.SetCookie(w, s.cookie(CookieState, "", -1))
	for _, cookie := range r.CookiesNamed(CookieRefresh) {
		hash, ok := refreshHash(cookie.Value)
		if !ok {
			continue
		}
		if err := s.revoke(r.Context(), hash); err != nil {
			s.failed(w, r, "logging out", err)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// revoke removes a refresh token and records the logout of its user. A token that is
// not there is nothing to remove.
func (s *Service) revoke(ctx context.Context, hash []byte) error {
	_, spare, err := s.newRefreshToken()
	if err != nil {
		return err
	}
	user, err := s.storage.Logout(ctx, hash, spare.Hash, store.Event{Kind: store.EventAuthLogout})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("removing a refresh token: %w", err)
	}
	slog.InfoContext(ctx, "a user logged out", "user", user.ID)
	return nil
}
