package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"time"

	"golang.org/x/oauth2"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// secretBytes is the number of random bytes of a state, a nonce and the secret of a
// refresh token.
const secretBytes = 32

// maxState bounds the state a callback is accepted with; the service only issues
// states of 43 characters.
const maxState = 128

// maxFlowCookie bounds the value of the cookie a login is kept in: a browser keeps no
// cookie of more than 4096 bytes, its name and attributes included.
const maxFlowCookie = 3800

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
	// Expiry is when the session token expires, in seconds since the epoch. A browser
	// renews it before, with its refresh token ([PathRefresh]).
	Expiry int64 `json:"exp"`
	// SessionExpiry is when the session ends and cannot be renewed any more, in
	// seconds since the epoch: the user logs in again then. For a session that cannot
	// be renewed at all (the one of a machine client) it is Expiry. A service without
	// authentication says nothing here: its session never ends.
	SessionExpiry int64 `json:"session_exp,omitzero"`
}

// random returns secretBytes random bytes as text for a URL or a cookie.
func random() (string, error) {
	secret := make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(secret), nil
}

// flow is a login that was sent to a provider and has not come back yet. It is kept
// by the browser that started it, sealed into the state cookie: nobody but the service
// can read or change it, and nothing is stored for a login before a provider vouched
// for somebody.
type flow struct {
	// State is the state parameter of the authorisation request.
	State string `json:"s"`
	// Provider is the name of the provider the login was started with.
	Provider string `json:"p"`
	// Nonce is what the ID token has to repeat.
	Nonce string `json:"n"`
	// Verifier is the PKCE code verifier.
	Verifier string `json:"v"`
	// Redirect is where the browser goes after the login; empty for the base URL.
	Redirect string `json:"r,omitempty"`
	// Expiry is when the login is too old to be finished, in seconds since the epoch.
	Expiry int64 `json:"e"`
}

// sealFlow returns the value of the state cookie for a login.
func (s *Service) sealFlow(pending flow) (string, error) {
	value, err := plugins.MarshalJSON(pending)
	if err != nil {
		return "", err
	}
	sealed := s.flows.seal(value)
	if len(sealed) > maxFlowCookie && pending.Redirect != "" {
		// Where to go afterwards is the one part of unbounded size. A login that does
		// not remember it ends at the base URL.
		pending.Redirect = ""
		return s.sealFlow(pending)
	}
	return sealed, nil
}

// openFlow returns the login the browser of a request holds for the given state.
func (s *Service) openFlow(r *http.Request, state string) (flow, bool) {
	for _, cookie := range r.CookiesNamed(CookieState) {
		value, ok := s.flows.open(cookie.Value)
		if !ok {
			continue
		}
		var pending flow
		if err := json.Unmarshal(value, &pending); err != nil {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(pending.State), []byte(state)) == 1 {
			return pending, true
		}
	}
	return flow{}, false
}

// refreshClaims is what a refresh token says. The token is the sealed claims: only the
// service can read them, and only the service can have made them.
//
// That a token names its user is what lets the service act on one it does not find in
// its storage: a token that was exchanged before is known to be one of that user, and
// ends the sessions of that user.
type refreshClaims struct {
	// Secret is what the storage knows the token by: it keeps the SHA-256 hash.
	Secret []byte `json:"k"`
	// User is the id of the stored user.
	User string `json:"u"`
	// Login is when the user logged in with the provider, in seconds since the epoch.
	// Every token the token is exchanged for repeats it.
	Login int64 `json:"l"`
}

// presented is a refresh token of this service a request presented.
type presented struct {
	hash    []byte
	user    string
	loginAt time.Time
}

// newRefreshSecret makes the secret of a refresh token and the hash it is stored by.
func newRefreshSecret() (secret, hash []byte, err error) {
	secret = make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(secret)
	return secret, sum[:], nil
}

// sealRefreshToken returns the refresh token with the given secret, of a user and of
// the session that began with the login at loginAt.
func (s *Service) sealRefreshToken(secret []byte, userID string, loginAt time.Time) (string, error) {
	value, err := plugins.MarshalJSON(refreshClaims{Secret: secret, User: userID, Login: loginAt.Unix()})
	if err != nil {
		return "", err
	}
	return s.refreshes.seal(value), nil
}

// presentedRefreshToken returns the refresh token a request presents: the first cookie
// that holds a token this service issued. Whether the token is still worth anything is
// for the storage to say.
func (s *Service) presentedRefreshToken(r *http.Request) (presented, bool) {
	for _, cookie := range r.CookiesNamed(CookieRefresh) {
		value, ok := s.refreshes.open(cookie.Value)
		if !ok {
			continue
		}
		var claims refreshClaims
		if err := json.Unmarshal(value, &claims); err != nil || len(claims.Secret) != secretBytes || claims.User == "" || claims.Login <= 0 {
			continue
		}
		hash := sha256.Sum256(claims.Secret)
		return presented{hash: hash[:], user: claims.User, loginAt: time.Unix(claims.Login, 0).UTC()}, true
	}
	return presented{}, false
}

// sessionEnd returns when the session ends that began with a login at loginAt: after
// auth.sessionMaxAge, however often it is renewed.
func (s *Service) sessionEnd(loginAt time.Time) time.Time {
	return loginAt.Add(s.maxAge)
}

// cookie returns a cookie of the authentication that lives for the given time, in
// whole seconds and at least one. A negative age removes it.
//
// Every cookie is HttpOnly and has a SameSite policy. Every cookie is Secure, too,
// unless the base URL of the service is http: a browser would not keep it then.
func (s *Service) cookie(name, value string, age time.Duration) *http.Cookie {
	c := &http.Cookie{
		Name:  name,
		Value: value,
		Path:  s.site.path + "/",
		// What a cookie holds expires at a whole second; the cookie is not gone before.
		MaxAge:   max(int(math.Ceil(age.Seconds())), 1),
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

// startSession issues a session token for a user and sets its cookie. end is when the
// session of a browser ends; the zero time is for a session that is not renewed, and
// ends with its token.
func (s *Service) startSession(w http.ResponseWriter, who identity, bindings []Binding, end time.Time) (SessionInfo, error) {
	token, expires, err := s.sessions.issue(who, roleNames(bindings), end)
	if err != nil {
		return SessionInfo{}, err
	}
	http.SetCookie(w, s.cookie(CookieSession, token, expires.Sub(s.now())))
	info := SessionInfo{Version: sessionVersion, Expiry: expires.Unix(), SessionExpiry: expires.Unix()}
	if !end.IsZero() {
		info.SessionExpiry = end.Unix()
	}
	return info, nil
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

// noLogin is what a login with a provider that logs nobody in is answered.
const noLogin = "this identity provider issues tokens to machine clients and logs nobody in; " + PathConfigs + " lists the ones users log in with"

// configs lists the providers a user can log in with. A service without authentication
// has none: nobody needs to log in. A provider that said it logs nobody in (the
// service-account issuer of a cluster, whose tokens machine clients present) is left
// out. No provider is asked for this list: one that was not read yet is listed, since
// nothing says it is one of those, and a login with it is answered as it deserves.
func (s *Service) configs(w http.ResponseWriter, _ *http.Request) {
	configs := make([]AuthConfig, 0, len(s.providers))
	for _, p := range s.providers {
		if !p.offersLogin() {
			continue
		}
		configs = append(configs, AuthConfig{Name: p.name, Type: loginOIDC, LoginURL: s.loginURL(p.name)})
	}
	writeJSON(w, http.StatusOK, configs)
}

// login starts a login: it makes up a state, a nonce and a PKCE verifier, hands them to
// the browser as a sealed cookie that lives ten minutes, and sends the browser to the
// provider. Where the browser goes after the login is decided here: an address of an
// origin that is not allowed becomes the base URL.
//
// Nothing is stored. The route needs no authentication, and whoever calls it, however
// often, costs the service a few signatures' worth of work and no row.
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
	if errors.Is(err, errNoLogin) {
		refuse(w, r, http.StatusNotFound, noLogin)
		return
	}
	if err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	pending := flow{
		State: state, Provider: p.name, Nonce: nonce, Verifier: verifier, Expiry: s.now().Add(FlowLifetime).Unix(),
	}
	if wanted := s.site.redirect(query.Get(QueryRedirect)); wanted != s.site.home() {
		pending.Redirect = wanted
	}
	sealed, err := s.sealFlow(pending)
	if err != nil {
		s.failed(w, r, "starting a login", err)
		return
	}
	http.SetCookie(w, s.cookie(CookieState, sealed, FlowLifetime))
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

// callback finishes a login. Every provider has a callback of its own, which is the
// only address the service registers at it. In this order:
//
//  1. The browser forgets the login, whatever becomes of it: a callback is what a
//     login gets once.
//  2. The login is the one the state cookie of this browser holds for the state of the
//     request, not older than ten minutes: a login somebody else started cannot be
//     finished here.
//  3. The login was started with the provider whose callback this is, and the answer,
//     when it names its issuer (RFC 9207), names that provider; it has to name it when
//     the provider says it does. A code is only ever sent to the provider that the
//     browser was sent to and that sent it back.
//  4. The authorisation code is redeemed at that provider, with the PKCE verifier (and
//     the client secret), and the ID token is verified.
//  5. The roles of the subject are computed from the role bindings; without one the
//     answer is 403 and nothing is stored.
//  6. The user, a refresh token and the login are stored, together with the fact that
//     the login with this state was finished: a second callback for it, by whoever
//     holds a copy of the cookie and from a provider that redeems a code twice, finds
//     that and is refused. The session and the refresh token are set as cookies, and
//     the browser is sent where the login was started for.
func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		refuse(w, r, http.StatusNotFound, "authentication is turned off: there is nothing to log in to")
		return
	}
	http.SetCookie(w, s.cookie(CookieState, "", -1))
	p, known := s.provider(r.PathValue(pathProvider))
	if !known {
		refuse(w, r, http.StatusNotFound, "there is no such identity provider; "+PathConfigs+" lists the ones there are")
		return
	}
	query := r.URL.Query()
	pending, ok := s.pendingFlow(w, r, query.Get("state"))
	if !ok {
		return
	}
	if pending.Provider != p.name {
		slog.WarnContext(r.Context(), "a login was refused: it came back to the callback of another provider than it was started with",
			"started_with", pending.Provider, "callback_of", p.name)
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: it was started with another identity provider; start again")
		return
	}
	d, err := p.discover(r.Context())
	if err != nil {
		s.failed(w, r, "finishing a login", err)
		return
	}
	if !d.logsIn {
		refuse(w, r, http.StatusNotFound, noLogin)
		return
	}
	if err := p.checkResponseIssuer(d, query["iss"]); err != nil {
		slog.WarnContext(r.Context(), "a login was refused: its answer does not come from the provider it was started with", "provider", p.name, "error", err)
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: the answer does not come from the identity provider it was started with; start again")
		return
	}
	if code := query.Get("error"); code != "" {
		if !providerError.MatchString(code) {
			code = "an error"
		}
		slog.InfoContext(r.Context(), "a login was refused by the provider", "provider", p.name, "provider_error", code)
		refuse(w, r, http.StatusForbidden, "the identity provider did not log you in ("+code+")")
		return
	}
	code := query.Get("code")
	if code == "" {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: the request carries no authorisation code")
		return
	}
	who, err := p.exchange(r.Context(), code, pending.Verifier, pending.Nonce)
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
	err = s.completeLogin(r.Context(), w, p, who, bindings, pending)
	switch {
	case errors.Is(err, ErrLoginFinished):
		slog.WarnContext(r.Context(), "a login was refused: it was finished before, and the provider redeemed its code again", "provider", p.name)
		refuse(w, r, http.StatusBadRequest, "the login has expired or was finished already; start again")
		return
	case err != nil:
		s.failed(w, r, "finishing a login", err)
		return
	}
	redirect(w, r, s.site.redirect(pending.Redirect))
}

// pendingFlow returns the login a callback belongs to. It answers the request itself
// when there is none.
func (s *Service) pendingFlow(w http.ResponseWriter, r *http.Request, state string) (flow, bool) {
	if state == "" || len(state) > maxState {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: the request carries no state")
		return flow{}, false
	}
	pending, bound := s.openFlow(r, state)
	if !bound {
		refuse(w, r, http.StatusBadRequest, "the login cannot be finished: it was not started in this browser; start again")
		return flow{}, false
	}
	if !s.now().Before(time.Unix(pending.Expiry, 0)) {
		refuse(w, r, http.StatusBadRequest, "the login has expired or was finished already; start again")
		return flow{}, false
	}
	return pending, true
}

// completeLogin stores a login of a browser and sets its cookies. The session that
// begins here ends auth.sessionMaxAge from now.
func (s *Service) completeLogin(ctx context.Context, w http.ResponseWriter, p *provider, who identity, bindings []Binding, pending flow) error {
	secret, hash, err := newRefreshSecret()
	if err != nil {
		return err
	}
	event, err := loginEvent(who, p.name, loginOIDC)
	if err != nil {
		return err
	}
	// A session is as old as its login says in whole seconds, which is what a refresh
	// token carries.
	loginAt := s.now().Truncate(time.Second)
	end := s.sessionEnd(loginAt)
	finished := FinishedLogin{
		State: pending.State, Provider: p.name,
		// The callback of the login is refused by its age from Expiry on. The record is
		// kept as long again: the clock that removes it is the one of the database.
		Until: time.Unix(pending.Expiry, 0).Add(FlowLifetime),
	}
	user, err := s.storage.Login(ctx, userLogin(who, bindings), &RefreshToken{Hash: hash, LoginAt: loginAt, ExpiresAt: s.refreshExpiry(end)}, &finished, event)
	if err != nil {
		return err
	}
	who.userID = user.ID
	token, err := s.sealRefreshToken(secret, user.ID, loginAt)
	if err != nil {
		return err
	}
	if _, err := s.startSession(w, who, bindings, end); err != nil {
		return err
	}
	http.SetCookie(w, s.cookie(CookieRefresh, token, s.refreshExpiry(end).Sub(s.now())))
	slog.InfoContext(ctx, "a user logged in", "provider", p.name, "user", user.ID, "roles", roleNames(bindings), "session_ends", end)
	return nil
}

// refreshExpiry returns when a refresh token of a session that ends at end stops being
// worth anything: with the session, and RefreshLifetime from now at the latest.
func (s *Service) refreshExpiry(end time.Time) time.Time {
	if latest := s.now().Add(RefreshLifetime); latest.Before(end) {
		return latest
	}
	return end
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
// renew itself for ever. Neither is the ID token of a browser login, nor a login in the
// request body, which is how the Python service took the tokens of GitHub.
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
	user, err := s.storage.Login(r.Context(), userLogin(who, bindings), nil, nil, event)
	if err != nil {
		s.failed(w, r, "logging a client in", err)
		return
	}
	who.userID = user.ID
	session, err := s.startSession(w, who, bindings, time.Time{})
	if err != nil {
		s.failed(w, r, "logging a client in", err)
		return
	}
	slog.InfoContext(r.Context(), "a client logged in with a token", "provider", p.name, "user", user.ID, "roles", roleNames(bindings))
	writeJSON(w, http.StatusOK, session)
}

// refresh exchanges the refresh token of a browser for a new session token and a new
// refresh token.
//
// A session lasts auth.sessionMaxAge from the login with the provider, however often
// it is renewed: a refresh token says when its session began, the token it is
// exchanged for says the same, and from the end of the session on the answer is 401.
// The user logs in again, which asks the provider again whether there still is such a
// user.
//
// A refresh token is exchanged once, by one statement of the database. What becomes of
// a request that presents one again:
//
//   - It came at the same time as the request that exchanged the token (two tabs of a
//     browser): 409, and nothing else. It sets no cookie and removes none, so the
//     browser keeps the ones the other request was answered with, whichever answer
//     arrives last, and goes on with them. This is said to one request per exchange,
//     for RefreshRaceGrace.
//   - It comes later, or is the second to come at once: the token is held by somebody
//     who does not hold its successor. One of the two is not the user. Every session
//     of the user is ended, the history says so, and the answer is 401.
//
// A token of a session that was ended (by a logout, or as above) gets 401 and nothing
// more; so does a cookie that holds no token of this service, for which the database
// is not asked at all.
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
	held, ok := s.presentedRefreshToken(r)
	if !ok {
		slog.DebugContext(r.Context(), "a session was not renewed: the request holds no refresh token of this service")
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "there is no session to renew: log in")
		return
	}
	end := s.sessionEnd(held.loginAt)
	if !s.now().Before(end) {
		slog.DebugContext(r.Context(), "a session was not renewed: it has reached the age at which a session ends", "user", held.user, "ended", end)
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "the session has ended: log in again")
		return
	}
	secret, hash, err := newRefreshSecret()
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	successor := RefreshToken{Hash: hash, LoginAt: held.loginAt, ExpiresAt: s.refreshExpiry(end)}
	user, outcome, err := s.storage.Exchange(r.Context(), held.hash, successor, s.now().Add(RefreshRaceGrace))
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	switch outcome {
	case Exchanged:
	case Raced:
		slog.DebugContext(r.Context(), "a session was not renewed twice: another request renewed it at the same time", "user", held.user)
		refuse(w, r, http.StatusConflict, "the session was renewed by another request a moment ago: go on with it")
		return
	case Reused:
		s.reused(w, r, held)
		return
	default:
		slog.DebugContext(r.Context(), "a session was not renewed: it was ended before", "user", held.user)
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "the session has ended: log in again")
		return
	}
	if user.ID != held.user {
		// A token names the user it was stored for; anything else is a defect.
		slog.ErrorContext(r.Context(), "a refresh token names another user than it is stored for; the session is ended", "token", held.user, "stored", user.ID)
		if err := s.storage.Discard(r.Context(), successor.Hash); err != nil {
			s.failed(w, r, "renewing a session", err)
			return
		}
		s.clearSession(w)
		refuse(w, r, http.StatusUnauthorized, "the session has ended: log in again")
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
	token, err := s.sealRefreshToken(secret, user.ID, held.loginAt)
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	session, err := s.startSession(w, who, bindings, end)
	if err != nil {
		s.failed(w, r, "renewing a session", err)
		return
	}
	http.SetCookie(w, s.cookie(CookieRefresh, token, successor.ExpiresAt.Sub(s.now())))
	writeJSON(w, http.StatusOK, session)
}

// reused answers a request that presented a refresh token which was exchanged before:
// every session of the user of the token is ended.
func (s *Service) reused(w http.ResponseWriter, r *http.Request, held presented) {
	if err := s.storage.EndSessions(r.Context(), held.user, CauseTokenReuse); err != nil {
		s.failed(w, r, "ending the sessions of a user", err)
		return
	}
	slog.WarnContext(r.Context(), "a refresh token was presented that had been exchanged before: somebody else than its user holds, or held, "+
		"a session of that user. Every session of the user was ended", "user", held.user)
	s.clearSession(w)
	refuse(w, r, http.StatusUnauthorized, "the session has ended: log in again")
}

// logout ends every session of the user of a browser: the refresh tokens of all its
// sessions are removed from the storage, in whichever browser they are, and this
// browser is told to forget its cookies. The session tokens that are still held expire
// within five minutes by themselves.
//
// Who the user is says the refresh token of the browser, or else its session: a
// browser whose refresh token is gone already logs its user out all the same.
//
// The route is a GET, as the dashboard and the odg-client call it, and needs no
// authentication: a browser that holds nothing valid is logged out all the same, and
// ends nobody's sessions. Both cookies are SameSite=Strict, so a page of another site
// that sends a browser here ends no session either; it only makes this browser forget
// its cookies.
func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	s.clearSession(w)
	http.SetCookie(w, s.cookie(CookieState, "", -1))
	userID, err := s.endSessions(r)
	if err != nil {
		s.failed(w, r, "logging out", err)
		return
	}
	if userID != "" {
		slog.InfoContext(r.Context(), "a user logged out: every session of the user was ended", "user", userID)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// endSessions ends the sessions of the user a request to log out is from, and returns
// the id of that user; empty for a request that holds nothing which says who it is.
func (s *Service) endSessions(r *http.Request) (string, error) {
	if held, ok := s.presentedRefreshToken(r); ok {
		user, err := s.storage.Logout(r.Context(), held.hash)
		switch {
		case err == nil:
			return user.ID, nil
		case !errors.Is(err, store.ErrNotFound):
			return "", err
		}
	}
	for _, cookie := range r.CookiesNamed(CookieSession) {
		claims, err := s.sessions.verify(cookie.Value)
		if err != nil {
			continue
		}
		if err := s.storage.EndSessions(r.Context(), claims.Subject, CauseLogout); err != nil {
			return "", err
		}
		return claims.Subject, nil
	}
	return "", nil
}
