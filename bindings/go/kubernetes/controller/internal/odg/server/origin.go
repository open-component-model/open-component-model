package server

import (
	"net/url"
	"strings"
)

// OriginOf returns the origin of a URL as scheme://host[:port], in lower case and
// without the default port of the scheme: https://ui.example.org:443 and
// HTTPS://UI.example.org name the same origin, as they do for a browser. It is empty
// for anything that is no absolute http or https URL, and for a URL with a user.
//
// Everything that compares origins compares what this function returns: the CORS
// answers of the router, and the same-origin rule and the login redirects of the
// authentication.
func OriginOf(u *url.URL) string {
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

// RequestOrigin returns the origin a value of the Origin header names, in the form of
// [OriginOf]. It is empty for a value that names none: "null", which a browser sends
// for a page whose origin it hides, and anything that is more or less than an origin.
func RequestOrigin(header string) string {
	parsed, err := url.Parse(header)
	if err != nil || strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	return OriginOf(parsed)
}
