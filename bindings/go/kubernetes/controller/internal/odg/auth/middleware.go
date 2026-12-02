package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// bearerScheme starts the value of the Authorization header of a request that presents
// a token.
const bearerScheme = "Bearer "

// How a request proved who makes it.
const (
	// byCookie: with the session cookie, which a browser attaches by itself.
	byCookie = iota + 1
	// byBearer: with a token in the Authorization header, which a client sets itself.
	byBearer
)

// Why a request is not served, besides a token that is not valid ([errInvalidToken],
// [errExpiredToken]) and a provider that cannot be asked ([errProviderUnavailable]).
var (
	// errNoCredentials is matched by the error for a request that presents nothing.
	errNoCredentials = errors.New("authentication is required")
	// errNoRole is matched by the error for a caller who is who it says but holds no
	// role: no role binding of its provider names it.
	errNoRole = errors.New("no role binding of the provider names the subject")
)

// Middleware authenticates a request before its handler runs:
//
//  1. A request for a public route is served as it is. A route is public when the
//     pattern that routed the request is one of [PublicRoutes], and for no other
//     reason.
//  2. The request has to prove who makes it: with an Authorization header carrying a
//     session token or a token of a configured provider, else with the session cookie.
//     A request with an Authorization header is judged by that header alone. Without
//     valid credentials the answer is 401.
//  3. A request that changes state and is authenticated by the cookie has to come from
//     a page of the service or of an allowed origin (see the same-origin rule of this
//     package); otherwise the answer is 403. A request with an Authorization header
//     needs no such proof: a page of another origin cannot set that header.
//  4. One of the roles of the caller has to permit the route ([Permitted]); otherwise
//     the answer is 403. That is decided for the route the request was matched to and
//     for the path of the request, and has to hold for both ([RoutePath]).
//
// The handler then finds the [Principal] in the context of the request
// ([PrincipalFrom]).
//
// With authentication turned off every request is served as the anonymous
// administrator, but for one kind: a request that changes state is held to the
// same-origin rule all the same, whatever it presents. Nothing else stands between a
// service without authentication and a page of another site in the browser of whoever
// can reach the service: such a page needs no cookie to act as the administrator.
func (s *Service) Middleware(next http.Handler) http.Handler {
	if s.disabled {
		anonymous := Anonymous()
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !safeMethod(r.Method) && !s.site.sameOrigin(r) {
				s.foreignPage(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), anonymous)))
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsPublic(r.Pattern) {
			next.ServeHTTP(w, r)
			return
		}
		route := RoutePath(r)
		principal, how, err := s.authenticate(r)
		if err != nil {
			s.unauthenticated(w, r, err)
			return
		}
		if how == byCookie && !safeMethod(r.Method) && !s.site.sameOrigin(r) {
			s.foreignPage(w, r)
			return
		}
		roles := roleNames(principal.Bindings)
		if !Permitted(roles, r.Method, route) || !Permitted(roles, r.Method, r.URL.Path) {
			refuse(w, r, http.StatusForbidden, fmt.Sprintf("none of your roles permits %s %s", r.Method, r.URL.Path))
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
	})
}

// foreignPage refuses a request that changes state and does not come from a page of
// the service or of an allowed origin.
func (s *Service) foreignPage(w http.ResponseWriter, r *http.Request) {
	slog.InfoContext(r.Context(), "a request was refused: it does not come from a page of the service",
		"method", r.Method, "path", r.URL.Path, "origin", r.Header.Get(headerOrigin), "fetch_site", r.Header.Get(headerFetchSite))
	refuse(w, r, http.StatusForbidden, "the request does not come from a page of this service")
}

// authenticate returns who makes a request and how the request proved it.
func (s *Service) authenticate(r *http.Request) (Principal, int, error) {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		token, err := bearerToken(values)
		if err != nil {
			return Principal{}, 0, err
		}
		principal, err := s.verifyBearer(r.Context(), token)
		return principal, byBearer, err
	}
	// A browser may hold several cookies of the name, set for other paths or by other
	// hosts of the domain: the session is the one that verifies.
	failure := errNoCredentials
	for _, cookie := range r.CookiesNamed(CookieSession) {
		claims, err := s.sessions.verify(cookie.Value)
		if err != nil {
			failure = err
			continue
		}
		principal, err := s.sessionPrincipal(claims)
		if err != nil {
			failure = err
			continue
		}
		return principal, byCookie, nil
	}
	return Principal{}, 0, failure
}

// bearerToken returns the token of an Authorization header.
func bearerToken(values []string) (string, error) {
	if len(values) != 1 {
		return "", fmt.Errorf("%w: the request has %d Authorization headers", errInvalidToken, len(values))
	}
	value := values[0]
	// The scheme is case-insensitive.
	if len(value) <= len(bearerScheme) || !strings.EqualFold(value[:len(bearerScheme)], bearerScheme) {
		return "", fmt.Errorf("%w: the Authorization header does not carry a bearer token", errInvalidToken)
	}
	token := strings.TrimSpace(value[len(bearerScheme):])
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", fmt.Errorf("%w: the Authorization header does not carry a bearer token", errInvalidToken)
	}
	return token, nil
}

// verifyBearer returns the principal of a token from an Authorization header. The
// token is a session token of this service (which is how the odg-client goes on after
// it logged in), or a token of a configured provider: the issuer it claims says which,
// and with whose keys it is verified.
func (s *Service) verifyBearer(ctx context.Context, token string) (Principal, error) {
	issuer, err := unverifiedIssuer(token)
	if err != nil {
		return Principal{}, err
	}
	if issuer == s.sessions.issuer {
		claims, err := s.sessions.verify(token)
		if err != nil {
			return Principal{}, err
		}
		return s.sessionPrincipal(claims)
	}
	who, bindings, err := s.verifyProviderToken(ctx, issuer, token)
	if err != nil {
		return Principal{}, err
	}
	return who.principal(bindings), nil
}

// verifyProviderToken verifies a token of a configured provider and returns who it is
// about and the roles that subject holds.
func (s *Service) verifyProviderToken(ctx context.Context, issuer, token string) (identity, []Binding, error) {
	p, known := s.issuedBy(issuer)
	if !known {
		return identity{}, nil, fmt.Errorf("%w: its issuer is no provider of this service", errInvalidToken)
	}
	who, err := p.verifyBearer(ctx, token)
	if err != nil {
		return identity{}, nil, err
	}
	bindings := p.bindings(who.subject)
	if len(bindings) == 0 {
		return identity{}, nil, errNoRole
	}
	return who, bindings, nil
}

// sessionPrincipal returns the principal of a verified session token. Its roles are
// the ones the configuration of this process gives the user, not the ones the token
// names: a user whose role bindings were taken away has no session any more.
func (s *Service) sessionPrincipal(claims *sessionClaims) (Principal, error) {
	p, known := s.issuedBy(claims.ProviderIssuer)
	if !known {
		return Principal{}, fmt.Errorf("%w: the provider of its user is not configured any more", errInvalidToken)
	}
	bindings := p.bindings(claims.ProviderSubject)
	if len(bindings) == 0 {
		return Principal{}, fmt.Errorf("%w: its user holds no role any more", errInvalidToken)
	}
	who := identity{
		userID: claims.Subject, issuer: claims.ProviderIssuer, subject: claims.ProviderSubject, email: claims.Email, name: claims.Name,
	}
	return who.principal(bindings), nil
}

// principal returns the principal an identity is with the given roles.
func (i identity) principal(bindings []Binding) Principal {
	return Principal{
		UserID: i.userID, Issuer: i.issuer, Subject: i.subject, Email: i.email, DisplayName: i.name, Bindings: bindings,
	}
}

// unauthenticated answers a request that did not prove who makes it. The caller learns
// which kind of failure it is; the details are for the log, and never include what was
// presented.
func (s *Service) unauthenticated(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNoCredentials):
		refuse(w, r, http.StatusUnauthorized, "authentication is required: log in, or present a bearer token")
	case errors.Is(err, errExpiredToken):
		refuse(w, r, http.StatusUnauthorized, "the session or token has expired")
	case errors.Is(err, errInvalidToken):
		slog.InfoContext(r.Context(), "a request presented credentials that are not valid", "method", r.Method, "path", r.URL.Path, "error", err)
		refuse(w, r, http.StatusUnauthorized, "the presented credentials are not valid")
	case errors.Is(err, errNoRole):
		slog.InfoContext(r.Context(), "a request was refused: its subject holds no role", "method", r.Method, "path", r.URL.Path)
		refuse(w, r, http.StatusForbidden, "you are not authorised to use this service: no role binding names you")
	case errors.Is(err, errProviderUnavailable):
		slog.WarnContext(r.Context(), "a request could not be authenticated", "method", r.Method, "path", r.URL.Path, "error", err)
		refuse(w, r, http.StatusServiceUnavailable, "the identity provider cannot be reached to verify the token; try again")
	default:
		slog.ErrorContext(r.Context(), "authenticating a request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		refuse(w, r, http.StatusInternalServerError, "internal error")
	}
}
