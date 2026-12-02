package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// testSite is a service at https://odg.example.org with a dashboard that may also be
// served from https://ui.example.org and from a development server.
func testSite(t *testing.T) *site {
	t.Helper()
	s, err := newSite(&odgv1alpha1.Server{
		BaseURL:        "https://odg.example.org/",
		AllowedOrigins: []string{"https://ui.example.org", "http://localhost:3000/"},
	})
	require.NoError(t, err)
	return s
}

func TestAuthSite(t *testing.T) {
	s := testSite(t)
	assert.Equal(t, "https://odg.example.org", s.base)
	assert.Empty(t, s.path)
	assert.True(t, s.secure)

	below, err := newSite(&odgv1alpha1.Server{BaseURL: "http://localhost:8082/odg/"})
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:8082/odg", below.base)
	assert.Equal(t, "/odg", below.path)
	assert.False(t, below.secure)

	for name, server := range map[string]*odgv1alpha1.Server{
		"no server":    nil,
		"no base URL":  {},
		"no scheme":    {BaseURL: "odg.example.org"},
		"other scheme": {BaseURL: "ftp://odg.example.org"},
		"bad origin":   {BaseURL: "https://odg.example.org", AllowedOrigins: []string{"ui.example.org"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newSite(server)
			require.Error(t, err)
		})
	}
}

// TestAuthRedirectTargets is the table of where a login may send a browser afterwards:
// to an address of the origin of the base URL or of an allowed origin, and to the base
// URL for everything else, including what a browser reads as another host than a
// parser does.
func TestAuthRedirectTargets(t *testing.T) {
	s := testSite(t)
	const home = "https://odg.example.org/"
	for name, tt := range map[string]struct {
		requested string
		want      string
	}{
		"nothing asked":            {"", home},
		"the base URL":             {"https://odg.example.org", "https://odg.example.org"},
		"a page of the dashboard":  {"https://odg.example.org/#/component?name=a/b&version=1", "https://odg.example.org/#/component?name=a/b&version=1"},
		"a path and a query":       {"https://odg.example.org/x/y?z=1", "https://odg.example.org/x/y?z=1"},
		"the default port":         {"https://odg.example.org:443/x", "https://odg.example.org:443/x"},
		"upper case host":          {"HTTPS://ODG.Example.ORG/x", "https://ODG.Example.ORG/x"},
		"an allowed origin":        {"https://ui.example.org/#/login", "https://ui.example.org/#/login"},
		"an allowed http origin":   {"http://localhost:3000/", "http://localhost:3000/"},
		"a foreign origin":         {"https://evil.example.net/", home},
		"another port":             {"https://odg.example.org:8443/", home},
		"another scheme":           {"http://odg.example.org/", home},
		"another port, allowed":    {"http://localhost:3001/", home},
		"a subdomain":              {"https://x.odg.example.org/", home},
		"a suffix":                 {"https://odg.example.org.evil.example.net/", home},
		"a prefix":                 {"https://evilodg.example.org/", home},
		"scheme-relative":          {"//evil.example.net/", home},
		"scheme-relative, allowed": {"//odg.example.org/x", home},
		"backslashes":              {`\\evil.example.net/`, home},
		"slash and backslash":      {`/\evil.example.net/`, home},
		"backslash in authority":   {`https://odg.example.org\@evil.example.net/`, home},
		"host as user":             {"https://odg.example.org@evil.example.net/", home},
		"host and port as user":    {"https://odg.example.org:443@evil.example.net/", home},
		"escaped slash as user":    {"https://odg.example.org%2f@evil.example.net/", home},
		"path only":                {"/#/component", home},
		"relative path":            {"component", home},
		"triple slash":             {"https:///evil.example.net/", home},
		"no slashes":               {"https:evil.example.net", home},
		"one slash and backslash":  {`https:/\evil.example.net`, home},
		"javascript":               {"javascript:alert(1)", home},
		"data":                     {"data:text/html,<script>alert(1)</script>", home},
		"leading space":            {" https://evil.example.net/", home},
		"line break":               {"https://odg.example.org/\nSet-Cookie: x=y", home},
		"tab in host":              {"https://odg.exa\tmple.org/", home},
		"trailing dot":             {"https://odg.example.org./", home},
		"too long":                 {"https://odg.example.org/" + strings.Repeat("x", maxRedirect), home},
		"backslash in path":        {`https://odg.example.org/\evil.example.net`, "https://odg.example.org/%5Cevil.example.net"},
		"double slash in path":     {"https://odg.example.org//evil.example.net", "https://odg.example.org//evil.example.net"},
		"host in fragment":         {"https://odg.example.org/#@evil.example.net", "https://odg.example.org/#@evil.example.net"},
	} {
		t.Run(name, func(t *testing.T) {
			got := s.redirect(tt.requested)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, s.redirect(got), "what is stored with a login is accepted again when the login returns")
		})
	}
}

func TestAuthAllowedOrigins(t *testing.T) {
	s := testSite(t)
	for origin, want := range map[string]bool{
		"https://odg.example.org":           true,
		"https://odg.example.org:443":       true,
		"HTTPS://ODG.EXAMPLE.ORG":           true,
		"https://ui.example.org":            true,
		"http://localhost:3000":             true,
		"https://odg.example.org/":          true,
		"http://odg.example.org":            false,
		"https://odg.example.org:8443":      false,
		"https://evil.example.net":          false,
		"https://odg.example.org.evil.net":  false,
		"https://odg.example.org/path":      false,
		"https://odg.example.org?x=1":       false,
		"https://user@odg.example.org":      false,
		"null":                              false,
		"":                                  false,
		"odg.example.org":                   false,
		"https://odg.example.org, https://": false,
	} {
		assert.Equalf(t, want, s.allows(origin), "%q", origin)
	}
}

// TestAuthSameOriginRule is the table of the rule a request has to meet that changes
// state and is authenticated by a cookie.
func TestAuthSameOriginRule(t *testing.T) {
	s := testSite(t)
	for name, tt := range map[string]struct {
		origin    string
		fetchSite string
		want      bool
	}{
		"a page of the service":                        {"https://odg.example.org", "same-origin", true},
		"a page of the service, older browser":         {"https://odg.example.org", "", true},
		"a page of an allowed origin":                  {"https://ui.example.org", "cross-site", true},
		"a page of an allowed origin on the same site": {"https://ui.example.org", "same-site", true},
		"same origin, reached under another name":      {"https://odg.internal", "same-origin", true},
		"same origin without an Origin header":         {"", "same-origin", true},
		"no browser":                                   {"", "", true},
		"a foreign page":                               {"https://evil.example.net", "cross-site", false},
		"a foreign page, older browser":                {"https://evil.example.net", "", false},
		"a page of a sibling host":                     {"https://evil.example.org", "same-site", false},
		"a page that hides its origin":                 {"null", "cross-site", false},
		"a page that hides its origin, older browser":  {"null", "", false},
		"cross-site without an Origin header":          {"", "cross-site", false},
		"same-site without an Origin header":           {"", "same-site", false},
		"typed into the address bar":                   {"", "none", false},
		"the service over plain http":                  {"http://odg.example.org", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v2/rescorings", nil)
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if tt.fetchSite != "" {
				r.Header.Set("Sec-Fetch-Site", tt.fetchSite)
			}
			assert.Equal(t, tt.want, s.sameOrigin(r))
		})
	}

	assert.True(t, safeMethod(http.MethodGet))
	assert.True(t, safeMethod(http.MethodHead))
	assert.True(t, safeMethod(http.MethodOptions))
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, "get", ""} {
		assert.Falsef(t, safeMethod(method), "%q", method)
	}
}
