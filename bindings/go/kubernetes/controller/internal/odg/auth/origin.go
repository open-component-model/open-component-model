package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// maxRedirect bounds the address a login may be asked to return to.
const maxRedirect = 2048

// The headers a browser says with where a request comes from, and the value of
// Sec-Fetch-Site for a request of a page of the origin the request goes to.
const (
	headerOrigin        = "Origin"
	headerFetchSite     = "Sec-Fetch-Site"
	fetchSiteSameOrigin = "same-origin"
)

// site is where the service is reached, and from where browsers may use it.
type site struct {
	// base is the base URL without trailing slashes.
	base string
	// path is the path of the base URL without trailing slashes: empty for a service
	// at the root of its host.
	path string
	// secure says that the base URL is https: cookies are then only sent over TLS.
	secure bool
	// origins are the origin of the base URL and the allowed origins.
	origins map[string]struct{}
}

// newSite reads where the service is reached from its configuration.
func newSite(server *odgv1alpha1.Server) (*site, error) {
	if server == nil || server.BaseURL == "" {
		return nil, errors.New("server.baseURL of odg.config.ocm.software is required")
	}
	base, err := url.Parse(server.URL())
	if err != nil {
		return nil, fmt.Errorf("server.baseURL %q: %w", server.BaseURL, err)
	}
	origin := originOf(base)
	if origin == "" {
		return nil, fmt.Errorf("server.baseURL %q is no http or https URL with a host", server.BaseURL)
	}
	s := &site{
		base:    server.URL(),
		path:    strings.TrimRight(base.EscapedPath(), "/"),
		secure:  base.Scheme == "https",
		origins: map[string]struct{}{origin: {}},
	}
	for i, raw := range server.AllowedOrigins {
		allowed, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("server.allowedOrigins[%d] %q: %w", i, raw, err)
		}
		origin := originOf(allowed)
		if origin == "" {
			return nil, fmt.Errorf("server.allowedOrigins[%d] %q is no http or https URL with a host", i, raw)
		}
		s.origins[origin] = struct{}{}
	}
	return s, nil
}

// originOf returns the origin of a URL as scheme://host[:port], in lower case and
// without the default port of the scheme. It is empty for anything that is no absolute
// http or https URL, and for a URL with a user.
func originOf(u *url.URL) string {
	if u == nil || u.User != nil || u.Opaque != "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// allows reports whether a value of the Origin header names the origin of the base URL
// or an allowed origin. The value "null", which a browser sends for a page whose origin
// it hides, names none.
func (s *site) allows(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	_, allowed := s.origins[originOf(parsed)]
	return allowed
}

// home is where a login returns to when it was not told where, or was told an address
// it must not send anybody to.
func (s *site) home() string {
	return s.base + "/"
}

// redirect returns the address a login returns to: the requested one when it is an
// absolute http or https URL of the origin of the base URL or of an allowed origin, and
// the base URL otherwise.
//
// The address is only ever the parsed URL written out again, never the text that was
// asked for: what a browser would read differently than this service (a backslash for a
// slash, a host behind a user name, a scheme-relative "//host") does not parse to an
// allowed origin, or is escaped on the way out.
func (s *site) redirect(requested string) string {
	if requested == "" || len(requested) > maxRedirect {
		return s.home()
	}
	target, err := url.Parse(requested)
	if err != nil {
		return s.home()
	}
	if _, allowed := s.origins[originOf(target)]; !allowed {
		return s.home()
	}
	return target.String()
}

// sameOrigin reports whether a request that changes state and is authenticated by a
// cookie comes from a page that may make it. A browser attaches cookies to requests of
// any page, so the cookie alone does not say that the user meant the request.
//
// The rule, in this order:
//
//  1. Sec-Fetch-Site: same-origin: the page was served by the origin the request goes
//     to. Browsers set the header themselves; a page cannot.
//  2. An Origin header is there: it has to name the origin of the base URL or an allowed
//     origin. Browsers send it with every request that is not a GET or HEAD.
//  3. Sec-Fetch-Site says anything else (cross-site, same-site, none): refused.
//  4. Neither header is there: the client is no browser (a script that keeps the session
//     cookie, as the odg-client does), and nobody can make it send a request it did not
//     mean to.
func (s *site) sameOrigin(r *http.Request) bool {
	fetchSite := r.Header.Get(headerFetchSite)
	if fetchSite == fetchSiteSameOrigin {
		return true
	}
	if origin := r.Header.Get(headerOrigin); origin != "" {
		return s.allows(origin)
	}
	return fetchSite == ""
}

// safeMethod reports whether a method changes nothing by its definition. Requests with
// such a method need no proof of where they come from.
func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}
