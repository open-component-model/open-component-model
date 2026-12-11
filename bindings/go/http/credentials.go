package http

import (
	"context"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
)

// Credential sets the authorization a request carries. It is handed a per-hop
// clone of the request, so an implementation may set headers but must not
// retain or modify anything else.
type Credential func(*nethttp.Request)

// BearerToken returns a Credential that sends token as a bearer authorization.
func BearerToken(token string) Credential {
	return func(req *nethttp.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// CredentialSource reports which credential a request addressed to target must
// carry. target is the request URL; only its scheme and host decide anything.
// A nil Credential sends the request unauthenticated. The context is the
// request's own.
type CredentialSource func(ctx context.Context, target *url.URL) (Credential, error)

// perHostHeaders are the request headers this layer owns. They are the ones
// net/http itself treats as bound to a single host and drops when it follows a
// cross-domain redirect; a transport that injects them on each hop instead of
// setting them on the original request bypasses that, so they are dropped here
// and reapplied only for the host they belong to.
var perHostHeaders = []string{"Authorization", "Cookie", "Cookie2"}

// WithCredentialSource returns a copy of client that asks src, for every
// request, which credential it must carry.
//
// The question is asked per hop rather than per call, because net/http
// re-enters the transport chain for every redirect it follows: a redirect to
// another host arrives here as a request to that host and is served whatever
// src holds for it, which for an unknown host is nothing. A
// credential-injecting transport layered above this one — go-github's auth
// transport, for instance — re-adds its header on the redirected request and
// would otherwise defeat net/http's own stripping; this layer owning the
// per-host headers is what catches it.
//
// The returned client shares client's transport and therefore its connection
// pool, so a source can be installed per download without costing a new pool.
// A nil client is treated as one built by New.
func WithCredentialSource(client *nethttp.Client, src CredentialSource) *nethttp.Client {
	if client == nil {
		client = New()
	}
	base := client.Transport
	if base == nil {
		base = nethttp.DefaultTransport
	}
	c := *client
	c.Transport = &credentialSourceTransport{base: base, src: src}
	return &c
}

// BoundToHost reports whether a request to target is served by a credential
// resolved for bound: the same scheme and port, the scheme's default port
// implied, on the same host or one of its subdomains. Subdomains are allowed
// because a GitHub token is configured for github.com while the API lives on
// api.github.com. Scheme and port are compared as go-github compares origins,
// so a credential resolved for https never reaches a cleartext endpoint or
// another service on the same host. It is no TLS check: a credential resolved
// for an http:// URL matches http:// targets on that host and goes out in
// cleartext, as its configuration asked for.
func BoundToHost(bound, target *url.URL) bool {
	if bound == nil || target == nil {
		return false
	}
	return strings.EqualFold(bound.Scheme, target.Scheme) &&
		effectivePort(bound) == effectivePort(target) &&
		servedBy(strings.ToLower(target.Hostname()), strings.ToLower(bound.Hostname()))
}

// credentialSourceTransport asks src which credential each request carries,
// and owns the per-host headers while doing so. See WithCredentialSource.
type credentialSourceTransport struct {
	base nethttp.RoundTripper
	src  CredentialSource
}

func (t *credentialSourceTransport) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	req = req.Clone(req.Context())
	cred, err := t.src(req.Context(), req.URL)
	if err != nil {
		err = fmt.Errorf("error resolving credentials for %q: %w", req.URL.Host, err)
		// A RoundTripper owns the body even when it fails.
		if req.Body != nil {
			err = errors.Join(err, req.Body.Close())
		}
		return nil, err
	}
	// Drop first: the header may have been injected above this layer for the
	// host the call started on rather than the one this hop addresses. Header.Del
	// only matches the canonical key, so a key set directly in the map would survive it.
	for key := range req.Header {
		for _, header := range perHostHeaders {
			if strings.EqualFold(key, header) {
				delete(req.Header, key)
			}
		}
	}
	if cred != nil {
		cred(req)
	}
	return t.base.RoundTrip(req)
}

// servedBy reports whether host is bound or one of its subdomains. Both must
// already be lowercased.
func servedBy(host, bound string) bool {
	if host == "" || bound == "" {
		return false
	}
	return host == bound || strings.HasSuffix(host, "."+bound)
}

// effectivePort returns the explicit port of u, or the default port of its
// scheme, so that "https://host" and "https://host:443" compare equal.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}
