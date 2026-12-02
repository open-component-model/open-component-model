package auth

import (
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"

	"ocm.software/open-component-model/bindings/go/credentials"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
)

// How the service deals with an OIDC provider.
const (
	// providerTimeout bounds one request to a provider.
	providerTimeout = 10 * time.Second
	// discoveryPath is where a provider says about itself what the service needs to
	// know, below its issuer.
	discoveryPath = "/.well-known/openid-configuration"
	// discoveryLifetime is how long what a provider says about itself is used before it
	// is read again. Until it was, and when it cannot be, the last answer stays in use.
	discoveryLifetime = time.Hour
	// discoveryRetry is how long a discovery is not tried again: requests in that time
	// are answered with what is known, or with the failure, at once, and the provider
	// is not asked once per request.
	discoveryRetry = 5 * time.Second
	// maxDiscoveryDocument bounds what a provider says about itself.
	maxDiscoveryDocument = 1 << 20
	// keysLifetime is how long the keys of a provider are used before they are read
	// again. Until they were, and when they cannot be, the last ones stay in use.
	keysLifetime = time.Hour
	// keysRefetch is how long the keys of a provider are not read again after they
	// were read: a token signed with a key that is not known makes the service read
	// them, and tokens with made-up keys must not make it do so once per request.
	keysRefetch = 10 * time.Second
	// maxKeysDocument bounds the key set of a provider.
	maxKeysDocument = 1 << 20
)

// signingAlgorithms are the algorithms a token may be signed with: asymmetric ones
// only. An unsigned token ("none") and one signed with a shared secret (HS256, with
// which a public key could be passed off as the secret) are never accepted, whatever a
// provider announces.
var signingAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
}

// errProviderUnavailable is matched by the error for a provider that cannot be asked
// what it needs to be asked: the request cannot be decided, which is not the same as
// refused.
var errProviderUnavailable = errors.New("the identity provider cannot be reached")

// errNoLogin is matched by the error for a login with a provider that logs nobody in:
// it issues tokens to machine clients and has no endpoints for a browser.
var errNoLogin = errors.New("the identity provider logs nobody in")

// identity is who a verified token is about.
type identity struct {
	// userID is the id of the stored user, empty for a token that was verified without
	// a login.
	userID string
	// issuer and subject identify the user at the provider.
	issuer  string
	subject string
	email   string
	name    string
}

// grant is a role binding of the configuration, ready to be matched.
type grant struct {
	subjects []*regexp.Regexp
	bindings []Binding
}

// provider is an OIDC provider of the configuration: users log in with it, and machine
// clients present tokens it issued.
type provider struct {
	name      string
	issuer    string
	clientID  string
	secret    string
	audiences []string
	scopes    []string
	grants    []grant
	// callback is the redirect URI the service is registered with at the provider. It
	// is the provider's own: no other provider is sent a browser back to it.
	callback string
	client   *http.Client
	now      func() time.Time

	// metadata is what the provider says about itself.
	metadata *cached[*discovery]
	// keys is the key set of the last discovery. Only a discovery reads and writes it,
	// and there is one at a time.
	keys *keySet
}

// discovery is what a provider said about itself.
type discovery struct {
	// logsIn says that the provider has the endpoints a browser logs in at. One that
	// names neither an authorisation nor a token endpoint issues tokens and nothing
	// else, as the service-account issuer of a Kubernetes cluster does: its tokens are
	// accepted from machine clients, and nobody is sent to it.
	logsIn bool
	// endpoint is where a browser logs in and where its code is redeemed. Empty for a
	// provider that logs nobody in.
	endpoint oauth2.Endpoint
	// keys are the keys the provider signs with.
	keys *keySet
	// login verifies the ID token of a login: its audience is the client id.
	login *oidc.IDTokenVerifier
	// bearer verifies a token a machine client presents: its audience is checked
	// against the configured audiences afterwards.
	bearer *oidc.IDTokenVerifier
	// namesItself says that the provider puts its issuer into the answer it sends a
	// browser back with (RFC 9207, authorization_response_iss_parameter_supported).
	namesItself bool
}

// newProvider prepares a provider of the configuration. The provider itself is not
// asked anything yet: a provider that cannot be reached does not keep the service from
// starting. The client secret is resolved from the credential graph, once; a client
// without one is a public client, which proves itself by PKCE alone.
func newProvider(ctx context.Context, cfg odgv1alpha1.OIDCProvider, creds credentials.Resolver, client *http.Client,
	callback string, now func() time.Time,
) (*provider, error) {
	p := &provider{
		name:      cfg.Name,
		issuer:    cfg.Issuer,
		clientID:  cfg.ClientID,
		audiences: slices.Clone(cfg.Audiences),
		scopes:    slices.Clone(cfg.Scopes),
		callback:  callback,
		client:    client,
		now:       now,
	}
	if len(p.audiences) == 0 {
		p.audiences = []string{cfg.ClientID}
	}
	if len(p.scopes) == 0 {
		p.scopes = odgv1alpha1.DefaultScopes()
	}
	if !slices.Contains(p.scopes, oidc.ScopeOpenID) {
		p.scopes = append([]string{oidc.ScopeOpenID}, p.scopes...)
	}
	for i, binding := range cfg.RoleBindings {
		g, err := newGrant(binding)
		if err != nil {
			return nil, fmt.Errorf("roleBindings[%d]: %w", i, err)
		}
		p.grants = append(p.grants, g)
	}
	secret, err := clientSecret(ctx, cfg, creds)
	if err != nil {
		return nil, err
	}
	p.secret = secret
	p.metadata = &cached[*discovery]{
		read: p.fetch, now: now, lifetime: discoveryLifetime, pause: discoveryRetry,
		failed: func(ctx context.Context, err error) {
			slog.WarnContext(ctx, "an OIDC provider could not be read again; what it said before stays in use", "provider", p.name, "error", err)
		},
	}
	return p, nil
}

// newGrant compiles a role binding.
func newGrant(binding odgv1alpha1.RoleBinding) (grant, error) {
	var g grant
	for i, subject := range binding.Subjects {
		if subject.Type != odgv1alpha1.SubjectOIDCSub {
			return grant{}, fmt.Errorf("subjects[%d]: unknown type %q", i, subject.Type)
		}
		pattern, err := odgv1alpha1.CompilePattern(subject.Name)
		if err != nil {
			return grant{}, fmt.Errorf("subjects[%d]: %w", i, err)
		}
		g.subjects = append(g.subjects, pattern)
	}
	for _, role := range binding.Roles {
		b, err := NewBinding(role, binding.Tenants...)
		if err != nil {
			return grant{}, err
		}
		g.bindings = append(g.bindings, b)
	}
	return g, nil
}

// clientSecret resolves the secret of the client the service is at a provider. No
// credentials for it means a public client.
func clientSecret(ctx context.Context, cfg odgv1alpha1.OIDCProvider, creds credentials.Resolver) (string, error) {
	if creds == nil {
		return "", nil
	}
	consumer, err := identityv1.OIDCClient(cfg.Issuer, cfg.ClientID)
	if err != nil {
		return "", err
	}
	resolved, err := creds.Resolve(ctx, consumer)
	if errors.Is(err, credentials.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving the client secret: %w", err)
	}
	properties, err := identityv1.CredentialProperties(resolved)
	if err != nil {
		return "", fmt.Errorf("client secret: %w", err)
	}
	secret := properties[identityv1.CredentialClientSecret]
	if secret == "" {
		return "", fmt.Errorf("the credentials of the consumer identity %s have no %s", identityv1.OIDCClientVersionedType, identityv1.CredentialClientSecret)
	}
	return secret, nil
}

// bindings returns the roles a subject of this provider holds: those of every role
// binding one of whose subject patterns matches the subject as a whole. They are
// computed from the configuration whenever they are asked for, so that what a subject
// may do is what the configuration of this process says, not what a token says.
func (p *provider) bindings(subject string) []Binding {
	var bindings []Binding
	for _, g := range p.grants {
		if slices.ContainsFunc(g.subjects, func(pattern *regexp.Regexp) bool { return pattern.MatchString(subject) }) {
			bindings = append(bindings, g.bindings...)
		}
	}
	return bindings
}

// discover returns what the provider says about itself. What is known is returned at
// once, and read again for the requests to come when it is old; only a request that
// finds nothing known waits for the provider.
func (p *provider) discover(ctx context.Context) (*discovery, error) {
	found, err := p.metadata.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: provider %q: %w", errProviderUnavailable, p.name, err)
	}
	return found, nil
}

// metadata is what the service reads of the discovery document of a provider.
type metadata struct {
	Issuer      string   `json:"issuer"`
	AuthURL     string   `json:"authorization_endpoint"`
	TokenURL    string   `json:"token_endpoint"`
	KeysURL     string   `json:"jwks_uri"`
	AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	NamesItself bool     `json:"authorization_response_iss_parameter_supported"`
}

// The media types the documents of a provider are asked for.
const (
	// acceptDiscovery asks for the discovery document.
	acceptDiscovery = "application/json"
	// acceptKeys asks for the key set, which has a media type of its own (RFC 7517,
	// section 8.5.1). A provider that takes the Accept header at its word serves its
	// keys only to a client that names that type: the kube-apiserver answers 406 to
	// one that asks for application/json alone.
	acceptKeys = "application/jwk-set+json, application/json"
)

// document reads a JSON document of a provider that is at most limit bytes long, asking
// for the media types of accept. An answer that is no 200 is an error, a redirect
// included: the client follows none.
func document(ctx context.Context, client *http.Client, address, accept string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	switch {
	case err != nil:
		return nil, err
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	case len(body) > limit:
		return nil, fmt.Errorf("the document is larger than %d bytes", limit)
	}
	return body, nil
}

// fetch reads the discovery document of the provider. The issuer it names has to be
// the configured one, character for character, and its endpoints must not be less
// protected than the issuer.
//
// The keys are what every provider has to name. The endpoints of a login come as a
// pair or not at all: a document with neither is the one of a provider that only
// issues tokens ([discovery.logsIn]), a document with one of the two is not taken for
// either kind.
func (p *provider) fetch(ctx context.Context) (*discovery, error) {
	body, err := document(ctx, p.client, strings.TrimSuffix(p.issuer, "/")+discoveryPath, acceptDiscovery, maxDiscoveryDocument)
	if err != nil {
		return nil, err
	}
	var found metadata
	if err := json.Unmarshal(body, &found); err != nil {
		return nil, fmt.Errorf("the discovery document cannot be read: %w", err)
	}
	if found.Issuer != p.issuer {
		return nil, fmt.Errorf("the discovery document names the issuer %q, not %q", found.Issuer, p.issuer)
	}
	endpoints := [][2]string{{"jwks_uri", found.KeysURL}}
	logsIn := found.AuthURL != "" || found.TokenURL != ""
	if logsIn {
		endpoints = [][2]string{
			{"authorization_endpoint", found.AuthURL}, {"token_endpoint", found.TokenURL}, {"jwks_uri", found.KeysURL},
		}
	}
	for _, endpoint := range endpoints {
		if err := p.checkEndpoint(endpoint[1]); err != nil {
			return nil, fmt.Errorf("%s %q: %w", endpoint[0], endpoint[1], err)
		}
	}
	// A client with a secret proves itself the way the provider says it accepts; the
	// default of the specification is HTTP basic authentication. Nothing is tried out:
	// an authorisation code is spent with the first request.
	endpoint := oauth2.Endpoint{AuthURL: found.AuthURL, TokenURL: found.TokenURL, AuthStyle: oauth2.AuthStyleInHeader}
	if p.secret == "" || (len(found.AuthMethods) > 0 && !slices.Contains(found.AuthMethods, "client_secret_basic") &&
		slices.Contains(found.AuthMethods, "client_secret_post")) {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	algorithms := make([]string, 0, len(signingAlgorithms))
	for _, algorithm := range signingAlgorithms {
		algorithms = append(algorithms, string(algorithm))
	}
	// The keys that were read stay known when the provider is read again and still
	// publishes them at the same place.
	if p.keys == nil || p.keys.url != found.KeysURL {
		p.keys = newKeySet(found.KeysURL, p.client, p.now)
	}
	return &discovery{
		logsIn:      logsIn,
		endpoint:    endpoint,
		keys:        p.keys,
		login:       oidc.NewVerifier(p.issuer, p.keys, &oidc.Config{ClientID: p.clientID, SupportedSigningAlgs: algorithms, Now: p.now}),
		bearer:      oidc.NewVerifier(p.issuer, p.keys, &oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: algorithms, Now: p.now}),
		namesItself: found.NamesItself,
	}, nil
}

// checkResponseIssuer checks the issuer a provider names in the answer it sent a
// browser back with (the "iss" parameter of RFC 9207). An answer that names an issuer
// has to name this provider; one that names none is accepted only from a provider that
// does not say it names itself.
//
// The parameter tells a client with several providers whose answer it holds: an
// authorisation code must only ever be sent to the token endpoint of the provider that
// issued it.
func (p *provider) checkResponseIssuer(d *discovery, issuers []string) error {
	switch {
	case len(issuers) > 1:
		return fmt.Errorf("%w: the answer names %d issuers", errInvalidToken, len(issuers))
	case len(issuers) == 1 && issuers[0] != p.issuer:
		return fmt.Errorf("%w: the answer was issued by another provider than the login was started with", errInvalidToken)
	case len(issuers) == 0 && d.namesItself:
		return fmt.Errorf("%w: the answer does not name its issuer, which this provider says it does", errInvalidToken)
	}
	return nil
}

// checkEndpoint refuses an endpoint of a provider that is no absolute http or https URL,
// and one without TLS unless the issuer itself has none (which the configuration only
// allows for a provider on this machine).
func (p *provider) checkEndpoint(address string) error {
	parsed, err := url.Parse(address)
	switch {
	case err != nil:
		return err
	case parsed.Host == "" || parsed.User != nil:
		return errors.New("must be an absolute URL without a user")
	case parsed.Scheme == "https":
		return nil
	case parsed.Scheme == "http" && strings.HasPrefix(p.issuer, "http://"):
		return nil
	default:
		return errors.New("must be an https:// URL")
	}
}

// oauth returns the OAuth 2.0 client the service is at the provider.
func (p *provider) oauth(d *discovery) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     p.clientID,
		ClientSecret: p.secret,
		Endpoint:     d.endpoint,
		RedirectURL:  p.callback,
		Scopes:       p.scopes,
	}
}

// offersLogin reports whether a browser can log in with the provider, as far as the
// service knows: it says no only for a provider that said it logs nobody in. The
// provider is not asked: one that was not read yet (no login and no token of it was
// seen since the service started) is taken for one that logs in.
func (p *provider) offersLogin() bool {
	d, known := p.metadata.peek()
	return !known || d.logsIn
}

// authorizationURL returns where a browser is sent to log in: the authorisation
// endpoint with the state, the nonce the ID token has to repeat, and the S256 challenge
// of the PKCE verifier. Its error matches errNoLogin for a provider that logs nobody in.
func (p *provider) authorizationURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	if !d.logsIn {
		return "", fmt.Errorf("%w: provider %q names no authorisation endpoint", errNoLogin, p.name)
	}
	return p.oauth(d).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), nil
}

// tokenClaims are the claims read from a token of a provider besides the ones that
// are checked.
type tokenClaims struct {
	AuthorizedParty   string `json:"azp"`
	Email             string `json:"email"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
}

// exchange redeems the authorisation code of a login and returns who logged in. The
// code is sent with the PKCE verifier (and the client secret, when the client has one);
// the ID token that comes back has to be signed by the provider, issued by it for this
// client, not expired, and has to repeat the nonce of the login. Its error matches
// errNoLogin for a provider that logs nobody in: no code is sent anywhere.
func (p *provider) exchange(ctx context.Context, code, verifier, nonce string) (identity, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return identity{}, err
	}
	if !d.logsIn {
		return identity{}, fmt.Errorf("%w: provider %q names no token endpoint", errNoLogin, p.name)
	}
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	token, err := p.oauth(d).Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(verifier))
	if err != nil {
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) {
			// What the provider answered may quote the request: only its verdict is kept.
			status := 0
			if refused.Response != nil {
				status = refused.Response.StatusCode
			}
			return identity{}, fmt.Errorf("%w: the provider refused the authorisation code (status %d, error %q)", errInvalidToken, status, refused.ErrorCode)
		}
		return identity{}, fmt.Errorf("%w: provider %q: redeeming the authorisation code: %w", errProviderUnavailable, p.name, err)
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok || raw == "" {
		return identity{}, fmt.Errorf("%w: the provider returned no ID token", errInvalidToken)
	}
	if err := d.keys.ready(ctx); err != nil {
		return identity{}, err
	}
	verified, err := d.login.Verify(ctx, raw)
	if err != nil {
		return identity{}, tokenError(err)
	}
	if subtle.ConstantTimeCompare([]byte(verified.Nonce), []byte(nonce)) != 1 {
		return identity{}, fmt.Errorf("%w: the ID token does not repeat the nonce of this login", errInvalidToken)
	}
	var claims tokenClaims
	if err := verified.Claims(&claims); err != nil {
		return identity{}, fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	if claims.AuthorizedParty != "" && claims.AuthorizedParty != p.clientID {
		return identity{}, fmt.Errorf("%w: the ID token was issued to another client", errInvalidToken)
	}
	return p.identify(verified, claims)
}

// verifyBearer checks a token a machine client presents: it is signed by the provider,
// issued by it, not expired, meant for one of the configured audiences, and not the ID
// token of a browser login ([provider.forBrowser]).
func (p *provider) verifyBearer(ctx context.Context, raw string) (identity, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return identity{}, err
	}
	if err := d.keys.ready(ctx); err != nil {
		return identity{}, err
	}
	verified, err := d.bearer.Verify(ctx, raw)
	if err != nil {
		return identity{}, tokenError(err)
	}
	if !slices.ContainsFunc(verified.Audience, func(audience string) bool { return slices.Contains(p.audiences, audience) }) {
		return identity{}, fmt.Errorf("%w: it is not meant for an audience this service accepts", errInvalidToken)
	}
	if p.forBrowser(verified) {
		return identity{}, fmt.Errorf("%w: it is the ID token of a browser login, which is no token for a client of this service", errInvalidToken)
	}
	var claims tokenClaims
	if err := verified.Claims(&claims); err != nil {
		return identity{}, fmt.Errorf("%w: %w", errInvalidToken, err)
	}
	return p.identify(verified, claims)
}

// forBrowser reports whether a verified token is one a provider issued for a login of
// a browser at the client the service is: it carries a nonce, and none of its
// audiences is a configured audience other than the client id.
//
// A nonce is what the party that starts an authorisation request puts into it, to find
// it again in the ID token: a token with one was minted for somebody's login flow, not
// for a workload. The service refuses such a token as a bearer token unless the
// configuration names an audience besides its own client id and the token is meant
// for that audience: then the provider issued it to a client that is to call the API
// (a command line tool with a login of its own, say), and said so in the token. With
// only the client id as accepted audience, which is the default, no token with a nonce
// is accepted.
//
// What this keeps out is the ID token of the login of the dashboard, whoever got hold
// of it: a provider that is party to such a login (it sees the code and, for a public
// client, could redeem it elsewhere) or anything that reads the answer of a token
// endpoint. Such a token is good for finishing the login it belongs to, once, at the
// callback, and for nothing else.
func (p *provider) forBrowser(verified *oidc.IDToken) bool {
	if verified.Nonce == "" {
		return false
	}
	return !slices.ContainsFunc(verified.Audience, func(audience string) bool {
		return audience != p.clientID && slices.Contains(p.audiences, audience)
	})
}

// identify returns who a verified token is about.
func (p *provider) identify(verified *oidc.IDToken, claims tokenClaims) (identity, error) {
	if verified.Subject == "" {
		return identity{}, fmt.Errorf("%w: it names no subject", errInvalidToken)
	}
	name := claims.Name
	if name == "" {
		name = claims.PreferredUsername
	}
	return identity{issuer: p.issuer, subject: verified.Subject, email: claims.Email, name: name}, nil
}

// tokenError says why a token of a provider was not accepted: because it is not valid,
// or because the keys to verify it with could not be read.
func tokenError(err error) error {
	var expired *oidc.TokenExpiredError
	switch {
	case errors.Is(err, errProviderUnavailable):
		return err
	case errors.As(err, &expired):
		return errExpiredToken
	default:
		return fmt.Errorf("%w: %w", errInvalidToken, err)
	}
}

// keySet holds the public keys of a provider and verifies signatures with them. It
// implements the key set of go-oidc; unlike the one that comes with it, it does not
// read the keys of the provider again for every token it cannot verify.
type keySet struct {
	url    string
	client *http.Client
	keys   *cached[[]jose.JSONWebKey]
}

var _ oidc.KeySet = (*keySet)(nil)

// newKeySet returns the key set a provider publishes at url. Nothing is read yet.
func newKeySet(url string, client *http.Client, now func() time.Time) *keySet {
	k := &keySet{url: url, client: client}
	k.keys = &cached[[]jose.JSONWebKey]{
		read: k.fetch, now: now, lifetime: keysLifetime, pause: keysRefetch,
		failed: func(ctx context.Context, err error) {
			slog.WarnContext(ctx, "the keys of an OIDC provider could not be read again; the ones read before stay in use", "url", url, "error", err)
		},
	}
	return k
}

// VerifySignature verifies the signature of a compact JWS with a key of the provider
// and returns its payload. When no known key verifies it, the keys are read again,
// once and at most every keysRefetch, and it is tried once more: a provider that
// rotated its keys is followed, and a token nobody signed costs one read at most.
//
// Only a request whose token no known key verifies waits for that read. Every other
// request is verified with the keys that are known while they are read.
func (k *keySet) VerifySignature(ctx context.Context, token string) ([]byte, error) {
	signed, err := jose.ParseSignedCompact(token, signingAlgorithms)
	if err != nil {
		return nil, err
	}
	if len(signed.Signatures) != 1 {
		return nil, fmt.Errorf("the token has %d signatures", len(signed.Signatures))
	}
	keys, err := k.load(ctx)
	if err != nil {
		return nil, err
	}
	if payload, ok := verifySignature(signed, keys); ok {
		return payload, nil
	}
	if keys, fetched := k.keys.renew(ctx); fetched {
		if payload, ok := verifySignature(signed, keys); ok {
			return payload, nil
		}
	}
	return nil, errors.New("no key of the provider verifies the signature")
}

// verifySignature tries the keys a token can be signed with: the ones with its key id,
// or all of them for a token without one.
func verifySignature(signed *jose.JSONWebSignature, keys []jose.JSONWebKey) ([]byte, bool) {
	kid := signed.Signatures[0].Header.KeyID
	for i := range keys {
		if kid != "" && keys[i].KeyID != kid {
			continue
		}
		if payload, err := signed.Verify(&keys[i]); err == nil {
			return payload, true
		}
	}
	return nil, false
}

// ready makes sure keys of the provider are known, reading them when none were read
// yet. Its error says that they cannot be read, which the verification of a token
// cannot tell from a token that is not valid.
func (k *keySet) ready(ctx context.Context) error {
	_, err := k.load(ctx)
	return err
}

// load returns the keys of the provider: the ones that are known, at once, or the ones
// of the first read when none are.
func (k *keySet) load(ctx context.Context) ([]jose.JSONWebKey, error) {
	keys, err := k.keys.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: reading its keys: %w", errProviderUnavailable, err)
	}
	return keys, nil
}

// fetch reads the key set of the provider. Only public keys for signatures are kept:
// a symmetric key or a private key in the document is never used, and a key the
// service cannot read (a type it does not know) does not make it refuse the others.
func (k *keySet) fetch(ctx context.Context) ([]jose.JSONWebKey, error) {
	body, err := document(ctx, k.client, k.url, acceptKeys, maxKeysDocument)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []jsontext.Value `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("the key set is no JSON Web Key Set: %w", err)
	}
	keys := make([]jose.JSONWebKey, 0, len(set.Keys))
	for _, raw := range set.Keys {
		var key jose.JSONWebKey
		if err := key.UnmarshalJSON(raw); err != nil {
			continue
		}
		if usable(&key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the key set holds no public key for signatures")
	}
	return keys, nil
}

// usable reports whether a key of a provider is one tokens are verified with: a
// complete public key that is not marked for something other than signatures, and not
// a small RSA key.
func usable(key *jose.JSONWebKey) bool {
	if !key.IsPublic() || !key.Valid() || (key.Use != "" && key.Use != "sig") {
		return false
	}
	if public, ok := key.Key.(*rsa.PublicKey); ok {
		return checkKeySize(public) == nil
	}
	return true
}
