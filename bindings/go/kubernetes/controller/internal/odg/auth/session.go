package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// SessionLifetime is how long a session token is valid. A browser renews it with its
// refresh token ([PathRefresh]).
const SessionLifetime = 5 * time.Minute

// sessionVersion is the version of the session token and of what a login answers.
const sessionVersion = "v2"

// sessionType is the "typ" header of a session token.
const sessionType = "jwt"

// issuedAhead is how far in the future a session token may claim to be issued: the
// clocks of two replicas differ.
const issuedAhead = time.Minute

// Why a token is not accepted. What a caller is told is only which of them it is.
var (
	// errInvalidToken is matched by the error for a token that is malformed, not signed
	// by a key that is trusted, or does not say what it has to.
	errInvalidToken = errors.New("the token is not valid")
	// errExpiredToken is matched by the error for a token that was valid once.
	errExpiredToken = errors.New("the token has expired")
)

// sessionClaims are the claims of a session token. The first seven are the ones the
// token of the Python service had; the others carry who the user is at the provider,
// so that a request needs no look at the database to know its principal.
type sessionClaims struct {
	Version  string `json:"version"`
	Issuer   string `json:"iss"`
	IssuedAt int64  `json:"iat"`
	Expiry   int64  `json:"exp"`
	// KeyID is the name of the key that signed the token (also its "kid" header).
	KeyID string `json:"key_id"`
	// Subject is the id of the stored user.
	Subject string `json:"sub"`
	// Roles are the names of the roles the user held when the token was issued. What a
	// request may do is decided by the role bindings of the configuration, not by them.
	Roles []string `json:"roles"`

	// ProviderIssuer and ProviderSubject identify the user at the OIDC provider.
	ProviderIssuer  string `json:"idp_iss"`
	ProviderSubject string `json:"idp_sub"`
	Email           string `json:"email,omitempty"`
	Name            string `json:"name,omitempty"`
}

// sessions issues and verifies session tokens: RS256 JWTs signed by the first key of
// the keyring, with the base URL of the service as issuer.
type sessions struct {
	keys   *keyring
	issuer string
	signer jose.Signer
	now    func() time.Time
}

// newSessions returns the issuer of session tokens for a keyring.
func newSessions(keys *keyring, issuer string, now func() time.Time) (*sessions, error) {
	key := keys.signing()
	if key.private == nil {
		return nil, fmt.Errorf("session key %q has no private key: it cannot sign", key.name)
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key.private, KeyID: key.name, Algorithm: sessionAlgorithm, Use: "sig"}},
		(&jose.SignerOptions{}).WithType(sessionType))
	if err != nil {
		return nil, fmt.Errorf("session key %q: %w", key.name, err)
	}
	return &sessions{keys: keys, issuer: issuer, signer: signer, now: now}, nil
}

// issue signs a session token for a user and returns it with the time it expires:
// SessionLifetime from now, or notAfter when that is earlier (the zero time is no
// bound). A token of a browser session does not outlive the session.
func (s *sessions) issue(who identity, roles []string, notAfter time.Time) (string, time.Time, error) {
	now := s.now()
	expires := now.Add(SessionLifetime)
	if !notAfter.IsZero() && notAfter.Before(expires) {
		expires = notAfter
	}
	token, err := jwt.Signed(s.signer).Claims(sessionClaims{
		Version:         sessionVersion,
		Issuer:          s.issuer,
		IssuedAt:        now.Unix(),
		Expiry:          expires.Unix(),
		KeyID:           s.keys.signing().name,
		Subject:         who.userID,
		Roles:           roles,
		ProviderIssuer:  who.issuer,
		ProviderSubject: who.subject,
		Email:           who.email,
		Name:            who.name,
	}).Serialize()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("signing a session token: %w", err)
	}
	// The token is valid for whole seconds: what is said about its expiry is too.
	return token, time.Unix(expires.Unix(), 0).UTC(), nil
}

// verify checks a session token: it is an RS256 JWT signed by a key of the keyring (the
// one its "kid" header names), issued by this service, of the current version, for a
// user, and not expired.
func (s *sessions) verify(raw string) (*sessionClaims, error) {
	token, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	if len(token.Headers) != 1 {
		return nil, fmt.Errorf("%w: it has %d signatures", errInvalidToken, len(token.Headers))
	}
	kid := token.Headers[0].KeyID
	key, known := s.keys.verifying(kid)
	if !known {
		return nil, fmt.Errorf("%w: it is signed with a key that is no session key of this service", errInvalidToken)
	}
	var claims sessionClaims
	if err := token.Claims(key, &claims); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	now := s.now()
	switch {
	case claims.Issuer != s.issuer:
		return nil, fmt.Errorf("%w: it was not issued by this service", errInvalidToken)
	case claims.Version != sessionVersion:
		return nil, fmt.Errorf("%w: its version is not %s", errInvalidToken, sessionVersion)
	case claims.Subject == "" || claims.ProviderIssuer == "" || claims.ProviderSubject == "":
		return nil, fmt.Errorf("%w: it names no user", errInvalidToken)
	case claims.Expiry == 0 || claims.IssuedAt == 0:
		return nil, fmt.Errorf("%w: it does not say when it was issued and when it expires", errInvalidToken)
	case time.Unix(claims.IssuedAt, 0).After(now.Add(issuedAhead)):
		return nil, fmt.Errorf("%w: it was issued in the future", errInvalidToken)
	case !now.Before(time.Unix(claims.Expiry, 0)):
		return nil, errExpiredToken
	}
	return &claims, nil
}

// unverifiedIssuer returns the issuer a token claims, without verifying anything: it
// only says which keys the token has to be verified with. A token that is no compact
// JWS signed with one of the accepted algorithms (an unsigned one, or one with a
// symmetric algorithm) is refused here already.
func unverifiedIssuer(raw string) (string, error) {
	token, err := jwt.ParseSigned(raw, signingAlgorithms)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := token.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return "", fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	if claims.Issuer == "" {
		return "", fmt.Errorf("%w: it names no issuer", errInvalidToken)
	}
	return claims.Issuer, nil
}
