package v1alpha1_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgspec "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

func TestParseLocation(t *testing.T) {
	valid := []struct {
		in               string
		host, port, path string
		text             string
	}{
		{in: "ghcr.io", host: "ghcr.io", text: "ghcr.io"},
		{in: "ghcr.io/", host: "ghcr.io", text: "ghcr.io"},
		{in: "ghcr.io/acme/app", host: "ghcr.io", path: "acme/app", text: "ghcr.io/acme/app"},
		{in: "ghcr.io/acme/app/", host: "ghcr.io", path: "acme/app", text: "ghcr.io/acme/app"},
		{in: "GHCR.IO/Acme/App", host: "ghcr.io", path: "Acme/App", text: "ghcr.io/Acme/App"},
		{in: "ghcr.io./acme", host: "ghcr.io", path: "acme", text: "ghcr.io/acme"},
		{in: "ghcr.io:443/acme", host: "ghcr.io", path: "acme", text: "ghcr.io/acme"},
		{in: "ghcr.io:80/acme", host: "ghcr.io", port: "80", path: "acme", text: "ghcr.io:80/acme"},
		{in: "registry.example.org:5000", host: "registry.example.org", port: "5000", text: "registry.example.org:5000"},
		{in: "localhost:5000/ocm", host: "localhost", port: "5000", path: "ocm", text: "localhost:5000/ocm"},
		{in: "my_registry.internal-1/x", host: "my_registry.internal-1", path: "x", text: "my_registry.internal-1/x"},
		{in: "xn--bcher-kva.example/x", host: "xn--bcher-kva.example", path: "x", text: "xn--bcher-kva.example/x"},
		{in: "127.0.0.1:5000/x", host: "127.0.0.1", port: "5000", path: "x", text: "127.0.0.1:5000/x"},
		{in: "10.0.0.5.", host: "10.0.0.5", text: "10.0.0.5"},
		{in: "[::1]:5000/x", host: "::1", port: "5000", path: "x", text: "[::1]:5000/x"},
		{in: "[2001:DB8:0:0::1]", host: "2001:db8::1", text: "[2001:db8::1]"},
		{in: "[::ffff:10.0.0.1]:443/x", host: "::ffff:10.0.0.1", path: "x", text: "[::ffff:10.0.0.1]/x"},
		// Nothing of a path is decoded: these segments stand for themselves.
		{in: "example.org/100%/a%20b/c@d:e", host: "example.org", path: "100%/a%20b/c@d:e", text: "example.org/100%/a%20b/c@d:e"},
		{in: "example.org/...", host: "example.org", path: "...", text: "example.org/..."},
		{in: "example.org/a b", host: "example.org", path: "a b", text: "example.org/a b"},
		{in: "example.org/a;b/;/c", host: "example.org", path: "a;b/;/c", text: "example.org/a;b/;/c"},
	}
	for _, tc := range valid {
		t.Run(tc.in, func(t *testing.T) {
			location, err := odgspec.ParseLocation(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.host, location.Host())
			assert.Equal(t, tc.port, location.Port())
			assert.Equal(t, tc.path, location.Path())
			assert.Equal(t, tc.text, location.String())
			assert.False(t, location.IsZero())

			again, err := odgspec.ParseLocation(location.String())
			require.NoError(t, err)
			assert.Equal(t, location, again, "a location is read back from its text")
		})
	}

	invalid := map[string]string{
		"":                               "the host is missing",
		"/acme":                          "the host is missing",
		".":                              "the host is missing",
		"https://ghcr.io/acme":           "a location is written without a scheme",
		"someone@ghcr.io/acme":           "invalid host",
		"ghcr.io:5000:6000/acme":         "an IPv6 address is written in brackets",
		"*":                              "invalid host",
		"*.ghcr.io":                      "invalid host",
		"ghcr.io:/acme":                  "invalid port",
		"ghcr.io:0":                      "invalid port",
		"ghcr.io:0443":                   "invalid port",
		"ghcr.io:65536":                  "invalid port",
		"ghcr.io:+80":                    "invalid port",
		"ghcr.io:https":                  "invalid port",
		"ghcr..io":                       "invalid host",
		"ghcr.io..":                      "invalid host",
		".ghcr.io":                       "invalid host",
		"gh cr.io":                       "invalid host",
		"ghcr.io\t/acme":                 "invalid host",
		"ghcr.io?x=1":                    "invalid host",
		"ghcr.io#x":                      "invalid host",
		"ghcr.io\\acme":                  "invalid host",
		"bücher.example":                 "invalid host",
		"ghcr.io\xff":                    "valid UTF-8",
		strings.Repeat("a", 64) + ".io":  "invalid host",
		strings.Repeat("a.", 127) + "io": "longer than 253",
		"::1":                            "an IPv6 address is written in brackets",
		"[::1":                           `the "]" after the IPv6 address is missing`,
		"[::1]x":                         "after the IPv6 address",
		"[::1]:":                         "invalid port",
		"[127.0.0.1]":                    "invalid IPv6 address",
		"[fe80::1%eth0]":                 "invalid IPv6 address",
		"[]":                             "invalid IPv6 address",
		// What only some resolvers read as an address is none.
		"127.1":                        "is an IPv4 address in dotted decimals",
		"2130706433":                   "is an IPv4 address in dotted decimals",
		"0x7f000001":                   "is an IPv4 address in dotted decimals",
		"0x7f.0.0.1":                   "is an IPv4 address in dotted decimals",
		"010.0.0.1":                    "is an IPv4 address in dotted decimals",
		"1.2.3.4.5":                    "is an IPv4 address in dotted decimals",
		"example.123":                  "is an IPv4 address in dotted decimals",
		"ghcr.io//acme":                "empty segment",
		"ghcr.io/acme//":               "empty segment",
		"ghcr.io/acme//app":            "empty segment",
		"ghcr.io/acme/../secret":       `the segment ".."`,
		"ghcr.io/..":                   `the segment ".."`,
		"ghcr.io/./acme":               `the segment "."`,
		"ghcr.io/acme/..;x/secret":     `the segment "..;x"`,
		"ghcr.io/acme/.;/secret":       `the segment ".;"`,
		"ghcr.io/acme/%2e%2e;x/secret": "percent-decoded",
		"ghcr.io/acme/%2e%2e/secret":   "percent-decoded",
		"ghcr.io/acme/%2E./secret":     "percent-decoded",
		"ghcr.io/acme/%2e":             "percent-decoded",
		"ghcr.io/acme%2Fapp":           "percent-decoded",
		"ghcr.io/acme%5Capp":           "percent-decoded",
		"ghcr.io/acme%00":              "percent-decoded",
		"ghcr.io/acme\\app":            "a backslash",
		"ghcr.io/acme\x00":             "a control character",
		"ghcr.io/acme\napp":            "a control character",
		"ghcr.io/acme\x7f":             "a control character",
	}
	for in, wantErr := range invalid {
		t.Run("refuses "+in, func(t *testing.T) {
			location, err := odgspec.ParseLocation(in)
			require.ErrorContains(t, err, wantErr)
			require.ErrorContains(t, err, "invalid location")
			require.True(t, location.IsZero())
		})
	}
}

func TestLocationOfURL(t *testing.T) {
	valid := map[string]string{
		"https://ghcr.io/acme/app":                 "ghcr.io/acme/app",
		"https://GHCR.io:443/acme/":                "ghcr.io/acme",
		"HTTPS://ghcr.io.:443":                     "ghcr.io",
		"https://ghcr.io":                          "ghcr.io",
		"http://registry.example.org:80/x":         "registry.example.org/x",
		"http://registry.example.org:443/x":        "registry.example.org:443/x",
		"https://registry.example.org:80/x":        "registry.example.org:80/x",
		"http://registry.example.org:5000/x":       "registry.example.org:5000/x",
		"//ghcr.io:443/acme":                       "ghcr.io/acme",
		"oci://ghcr.io:443/acme":                   "ghcr.io:443/acme",
		"s3://bucket/key/file.tgz":                 "bucket/key/file.tgz",
		"https://example.org/a%20b/c%25?x=1#frag":  "example.org/a b/c%",
		"https://example.org/files/a.tgz?x=../../": "example.org/files/a.tgz",
		"https://[::1]:8443/x":                     "[::1]:8443/x",
		"https://[2001:DB8::1]/x":                  "[2001:db8::1]/x",
		"https://10.0.0.5:443/x":                   "10.0.0.5/x",
		"https://example.org/a%2Db":                "example.org/a-b",
	}
	for in, want := range valid {
		t.Run(in, func(t *testing.T) {
			parsed, err := url.Parse(in)
			require.NoError(t, err)
			location, err := odgspec.LocationOfURL(parsed)
			require.NoError(t, err)
			require.Equal(t, want, location.String())
		})
	}

	invalid := map[string]string{
		"https://someone@ghcr.io/acme":         "the URL has a user",
		"mailto:someone@example.org":           "the URL is opaque",
		"file:///etc/hosts":                    "the host is missing",
		"/acme/app":                            "the host is missing",
		"ghcr.io/acme/app":                     "the host is missing",
		"https://bücher.example/x":             "invalid host",
		"https://127.1/x":                      "is an IPv4 address in dotted decimals",
		"https://[fe80::1%25eth0]/x":           "invalid IPv6 address",
		"https://ghcr.io:0443/x":               "invalid port",
		"https://example.org/a/../b":           `the segment ".."`,
		"https://example.org/a/./b":            `the segment "."`,
		"https://example.org/a/..;/b":          `the segment "..;"`,
		"https://example.org/a/%2e%2e;x=1/b":   `the segment "..;x=1"`,
		"https://example.org/a//b":             "empty segment",
		"https://example.org//a":               "empty segment",
		"https://example.org/a/%2e%2e/b":       `the segment ".."`,
		"https://example.org/a/%2E%2e":         `the segment ".."`,
		"https://example.org/a/%252e%252e/b":   "percent-decoded",
		"https://example.org/a%2Fb":            "a slash",
		"https://example.org/a%252Fb":          "percent-decoded",
		"https://example.org/a%5Cb":            "a backslash",
		"https://example.org/a%00b":            "a control character",
		"https://example.org/a%0Ab":            "a control character",
		"https://example.org/%ff":              "not valid UTF-8",
		"https://example.org/a%2f..%2f..%2fb/": "a slash",
	}
	for in, wantErr := range invalid {
		t.Run("refuses "+in, func(t *testing.T) {
			parsed, err := url.Parse(in)
			require.NoError(t, err)
			location, err := odgspec.LocationOfURL(parsed)
			require.ErrorContains(t, err, wantErr)
			require.ErrorContains(t, err, "invalid location")
			require.True(t, location.IsZero())
		})
	}

	t.Run("refuses a URL with a login, and does not repeat what is secret in it", func(t *testing.T) {
		login := &url.URL{Scheme: "https", User: url.UserPassword("someone", "hidden-word"), Host: "ghcr.io", Path: "/acme"}
		_, err := odgspec.LocationOfURL(login)
		require.ErrorContains(t, err, "the URL has a user")
		require.NotContains(t, err.Error(), "hidden-word")
	})

	t.Run("refuses no URL", func(t *testing.T) {
		_, err := odgspec.LocationOfURL(nil)
		require.Error(t, err)
	})

	t.Run("a path without a slash in front", func(t *testing.T) {
		location, err := odgspec.LocationOfURL(&url.URL{Scheme: "https", Host: "ghcr.io", Path: "acme/app"})
		require.NoError(t, err)
		require.Equal(t, "ghcr.io/acme/app", location.String())
	})
}

// location reads a location of a test: a URL when it has a scheme.
func location(t *testing.T, text string) odgspec.Location {
	t.Helper()
	if strings.Contains(text, "://") {
		parsed, err := url.Parse(text)
		require.NoError(t, err)
		found, err := odgspec.LocationOfURL(parsed)
		require.NoError(t, err)
		return found
	}
	found, err := odgspec.ParseLocation(text)
	require.NoError(t, err)
	return found
}

func TestAccessMatchesRepositories(t *testing.T) {
	tests := []struct {
		pattern  string
		location string
		want     bool
	}{
		// The host.
		{"ghcr.io", "ghcr.io", true},
		{"ghcr.io", "ghcr.io/acme/app", true},
		{"ghcr.io", "GHCR.IO/acme", true},
		{"GHCR.io", "ghcr.io/acme", true},
		{"ghcr.io", "ghcr.io./acme", true},
		{"ghcr.io.", "ghcr.io/acme", true},
		{"ghcr.io", "ghcr.io.evil.com/acme", false},
		{"ghcr.io", "evilghcr.io/acme", false},
		{"ghcr.io", "evil.ghcr.io/acme", false},
		{"ghcr.io", "ghcr.i/o", false},
		{"ghcr.io", "io/ghcr.io", false},
		{"ghcr.io", "evil.com/ghcr.io", false},
		// The wildcard label.
		{"*.example.org", "a.example.org", true},
		{"*.example.org", "A.Example.Org/x", true},
		{"*.EXAMPLE.org.", "a.example.org/x", true},
		{"*.example.org", "example.org", false},
		{"*.example.org", "a.b.example.org", false},
		{"*.example.org", "aexample.org", false},
		{"*.example.org", "a.example.org.evil.com", false},
		{"*.example.org", "a.example.com", false},
		{"*.example.org", "[::1]", false},
		{"*.io", "ghcr.io", true},
		// The port.
		{"ghcr.io", "ghcr.io:443/acme", true},
		{"ghcr.io:443", "ghcr.io/acme", true},
		{"ghcr.io", "ghcr.io:5000/acme", false},
		{"ghcr.io", "ghcr.io:80/acme", false},
		{"ghcr.io:5000", "ghcr.io:5000/acme", true},
		{"ghcr.io:5000", "ghcr.io/acme", false},
		{"ghcr.io:5000", "ghcr.io:50000/acme", false},
		{"*.example.org:5000/team", "a.example.org:5000/team/x", true},
		{"*.example.org:5000/team", "a.example.org/team/x", false},
		// The path, by whole segments.
		{"ghcr.io/acme", "ghcr.io/acme", true},
		{"ghcr.io/acme", "ghcr.io/acme/", true},
		{"ghcr.io/acme", "ghcr.io/acme/app", true},
		{"ghcr.io/acme", "ghcr.io/acme/team/app", true},
		{"ghcr.io/acme/", "ghcr.io/acme/app", true},
		{"ghcr.io/acme", "ghcr.io/acme-evil/app", false},
		{"ghcr.io/acme", "ghcr.io/acmeevil", false},
		{"ghcr.io/acme", "ghcr.io/acm", false},
		{"ghcr.io/acme", "ghcr.io/acm/e", false},
		{"ghcr.io/acme", "ghcr.io", false},
		{"ghcr.io/acme", "ghcr.io/Acme/app", false},
		{"ghcr.io/acme", "ghcr.io/evil/acme", false},
		{"ghcr.io/acme/app", "ghcr.io/acme", false},
		{"ghcr.io/acme/app", "ghcr.io/acme/app2", false},
		{"ghcr.io/acme/app", "ghcr.io/acme/app/sub", true},
		// Addresses.
		{"127.0.0.1:5000", "127.0.0.1:5000/x", true},
		{"127.0.0.1", "127.0.0.1:5000/x", false},
		{"127.0.0.1", "localhost", false},
		{"[::1]:5000", "[0:0:0:0:0:0:0:1]:5000/x", true},
		{"[2001:db8::1]", "[2001:DB8:0::1]/x", true},
		{"[::1]", "[::2]", false},
		{"[::1]", "localhost", false},
		// What a URL points to.
		{"example.org/files", "https://example.org/files/a.tgz", true},
		{"example.org/files", "https://EXAMPLE.org:443/files/a.tgz?x=1", true},
		{"example.org/files", "http://example.org/files/a.tgz", true},
		{"example.org/files", "http://example.org:80/files/a.tgz", true},
		{"example.org/files", "http://example.org:8080/files/a.tgz", false},
		{"example.org:8080/files", "http://example.org:8080/files/a.tgz", true},
		{"example.org/files", "https://example.org/files-secret/a.tgz", false},
		{"example.org/files", "https://example.org/other/files/a.tgz", false},
		{"example.org/files", "https://example.org.evil.com/files/a.tgz", false},
		{"example.org/my files", "https://example.org/my%20files/a.tgz", true},
		{"s3.example.org/bucket", "s3://s3.example.org/bucket/key", true},
	}
	for _, tc := range tests {
		t.Run(tc.pattern+" for "+tc.location, func(t *testing.T) {
			access, err := odgspec.CompileAccess([]odgspec.Tenant{{Pattern: "team", Repositories: []string{tc.pattern}}})
			require.NoError(t, err)
			require.True(t, access.Restricted("team"))
			require.Equal(t, tc.want, access.Allows("team", location(t, tc.location)))
		})
	}
}

func TestAccessOfTenants(t *testing.T) {
	ghcr, quay, other := location(t, "ghcr.io/a/app"), location(t, "quay.io/b/app"), location(t, "registry.example.org/x")

	t.Run("without tenants nobody is restricted", func(t *testing.T) {
		var none *odgspec.Access
		empty, err := odgspec.CompileAccess(nil)
		require.NoError(t, err)
		for _, access := range []*odgspec.Access{none, empty} {
			require.False(t, access.Restricted("team"))
			require.False(t, access.Restricted(""))
			require.True(t, access.Allows("team", ghcr))
			require.True(t, access.Allows("", odgspec.Location{}))
		}
	})

	access, err := odgspec.CompileAccess([]odgspec.Tenant{
		{Pattern: "a/.*", Repositories: []string{"ghcr.io/a"}},
		{Pattern: ".*/team", Repositories: []string{"quay.io"}},
		{Pattern: "locked", Repositories: []string{}},
		{Pattern: "prod", Repositories: []string{"ghcr.io"}},
		{Pattern: "", Repositories: []string{"ghcr.io"}},
		{Pattern: "a/admin|root", Repositories: []string{"*", "ghcr.io"}},
	})
	require.NoError(t, err)

	tests := []struct {
		name               string
		tenant             string
		restricted         bool
		ghcr, quay, others bool
	}{
		{name: "one entry", tenant: "a/x", restricted: true, ghcr: true},
		{name: "another entry", tenant: "b/team", restricted: true, quay: true},
		{name: "the entries that match are taken together", tenant: "a/team", restricted: true, ghcr: true, quay: true},
		{name: "a tenant no entry matches is not restricted", tenant: "b/x", ghcr: true, quay: true, others: true},
		{name: "an empty list allows nothing", tenant: "locked", restricted: true},
		{name: "a pattern matches as a whole", tenant: "prod-eu", ghcr: true, quay: true, others: true},
		{name: "a pattern matches as a whole, at its start too", tenant: "my-prod", ghcr: true, quay: true, others: true},
		{name: "the pattern itself", tenant: "prod", restricted: true, ghcr: true},
		{name: "what belongs to no tenant is matched as the empty name", tenant: "", restricted: true, ghcr: true},
		{name: "everything, beside an entry that restricts", tenant: "a/admin", ghcr: true, quay: true, others: true},
		{name: "everything", tenant: "root", ghcr: true, quay: true, others: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.restricted, access.Restricted(tc.tenant), "restricted")
			assert.Equal(t, tc.ghcr, access.Allows(tc.tenant, ghcr), "ghcr.io/a/app")
			assert.Equal(t, tc.quay, access.Allows(tc.tenant, quay), "quay.io/b/app")
			assert.Equal(t, tc.others, access.Allows(tc.tenant, other), "registry.example.org/x")
			assert.Equal(t, !tc.restricted, access.Allows(tc.tenant, odgspec.Location{}), "what has no location is for unrestricted tenants")
		})
	}

	t.Run("the default of the role bindings matches every tenant", func(t *testing.T) {
		all, err := odgspec.CompileAccess([]odgspec.Tenant{{Pattern: odgspec.DefaultTenants, Repositories: []string{"ghcr.io"}}})
		require.NoError(t, err)
		for _, tenant := range []string{"", "a", "prod-eu-1/team-a"} {
			require.True(t, all.Restricted(tenant))
			require.True(t, all.Allows(tenant, ghcr))
			require.False(t, all.Allows(tenant, quay))
		}
	})
}

func TestCompileAccessRejects(t *testing.T) {
	patterns := map[string]string{
		"":                         "the host is missing",
		"**":                       "invalid host",
		"*:5000":                   "invalid host",
		"*.":                       "the host is missing",
		"*.*.example.org":          "invalid host",
		"gh*r.io":                  "invalid host",
		"ghcr.*":                   "invalid host",
		"ghcr.io:*":                "invalid port",
		"ghcr.io:5000-6000":        "invalid port",
		"ghcr.io/acme/*":           "a path is a prefix",
		"ghcr.io/acme*":            "a path is a prefix",
		"ghcr.io/*/app":            "a path is a prefix",
		"ghcr.io/acme/app?tag=1":   "a path is a prefix",
		"ghcr.io/acme/[a-z]+":      "a path is a prefix",
		"ghcr.io/acme/{a,b}":       "a path is a prefix",
		"ghcr.io/acme$":            "a path is a prefix",
		"*.127.0.0.1":              "not for a part of an IP address",
		"*.0.0.1":                  "not for a part of an IP address",
		"127.1":                    "is an IPv4 address in dotted decimals",
		"*.[::1]":                  "an IPv6 address is written in brackets",
		"::1":                      "an IPv6 address is written in brackets",
		"https://ghcr.io/acme":     "a location is written without a scheme",
		"oci://ghcr.io":            "a location is written without a scheme",
		"someone@ghcr.io":          "invalid host",
		"ghcr.io/acme/../other":    `the segment ".."`,
		"ghcr.io//acme":            "empty segment",
		"ghcr.io/%2e%2e":           "percent-decoded",
		`^ghcr\.io/acme/.*$`:       "invalid host",
		"ghcr.io/(acme|other)":     "a path is a prefix",
		"ghcr.io/a.c-m_e/c++/v1.0": "",
		"ghcr.io, quay.io":         "invalid host",
		"ghcr.io quay.io":          "invalid host",
		" ghcr.io":                 "invalid host",
		"ghcr.io/acme\\app":        "a backslash",
		"registry.example.org:443": "",
	}
	for pattern, wantErr := range patterns {
		t.Run(pattern, func(t *testing.T) {
			access, err := odgspec.CompileAccess([]odgspec.Tenant{
				{Pattern: ".*", Repositories: []string{"ghcr.io"}},
				{Pattern: "team", Repositories: []string{"quay.io", pattern}},
			})
			if wantErr == "" {
				// No wildcard and no expression: every character of a path stands for itself.
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, wantErr)
			require.ErrorContains(t, err, "tenants[1]: repositories[1]: invalid location pattern")
			require.Nil(t, access)
		})
	}

	t.Run("every invalid entry is named", func(t *testing.T) {
		_, err := odgspec.CompileAccess([]odgspec.Tenant{
			{Pattern: "[", Repositories: []string{"ghcr.io", "ghcr.io/*"}},
			{Pattern: "fine", Repositories: []string{"ghcr.io"}},
			{Pattern: "a)|(b"},
		})
		require.ErrorContains(t, err, `tenants[0]: invalid pattern "["`)
		require.ErrorContains(t, err, `repositories[1]: invalid location pattern "ghcr.io/*"`)
		require.ErrorContains(t, err, `tenants[2]: invalid pattern "a)|(b"`)
		require.ErrorContains(t, err, "repositories is required")
		require.NotContains(t, err.Error(), "tenants[1]")
	})
}

func TestValidateChecksTenants(t *testing.T) {
	cfg := &odgspec.Config{
		Roles:    []odgspec.Role{odgspec.RoleScheduler},
		Database: &odgspec.Database{Host: "db", Name: "odg"},
		Tenants:  []odgspec.Tenant{{Pattern: "team", Repositories: []string{"ghcr.io/acme"}}},
	}
	require.NoError(t, cfg.Validate())

	cfg.Tenants = append(cfg.Tenants, odgspec.Tenant{Pattern: "other", Repositories: []string{"ghcr.io/acme/*"}})
	require.ErrorContains(t, cfg.Validate(), `tenants[1]: repositories[0]: invalid location pattern "ghcr.io/acme/*"`)
}

// FuzzParseLocation checks that reading a location never panics, that a location that
// was read is in its one spelling and is read back from its text, and that a tenant
// who is given a location as its repository may read from it and from below it, and
// from nowhere beside it.
func FuzzParseLocation(f *testing.F) {
	for _, seed := range []string{
		"ghcr.io", "ghcr.io/acme/app", "GHCR.IO:443/Acme/", "registry.example.org:5000/x", "[::1]:5000/x", "[2001:DB8::1]",
		"127.0.0.1/x", "127.1", "0x7f.0.0.1", "ghcr.io./x", "ghcr.io/../x", "ghcr.io/%2e%2e/x", "ghcr.io/a%2Fb", "ghcr.io//x",
		"https://ghcr.io/x", "someone@ghcr.io", "*.ghcr.io", "*", "", "/", ":", "[", "[]:", "a:b:c", "ghcr.io:0443", "ghcr.io/\x00",
		"ghcr.io/100%", "ghcr.io\\x", "bücher.example/x", "ghcr.io/a b", "ghcr.io/a/./b", "ghcr.io:65536",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		parsed, err := odgspec.ParseLocation(in)
		if err != nil {
			if !parsed.IsZero() {
				t.Fatalf("ParseLocation(%q) failed and returned %q", in, parsed)
			}
			return
		}

		text := parsed.String()
		again, err := odgspec.ParseLocation(text)
		if err != nil || again != parsed {
			t.Fatalf("ParseLocation(%q) = %q, which is read back as %q (%v)", in, text, again, err)
		}
		if host := parsed.Host(); host == "" || host != strings.ToLower(host) || strings.HasSuffix(host, ".") || strings.ContainsAny(host, "/@*[] \t") {
			t.Fatalf("ParseLocation(%q) has the host %q", in, host)
		}
		if port := parsed.Port(); port == "443" || strings.HasPrefix(port, "0") {
			t.Fatalf("ParseLocation(%q) has the port %q", in, port)
		}
		if path := parsed.Path(); path != "" {
			for segment := range strings.SplitSeq(path, "/") {
				if name, _, _ := strings.Cut(segment, ";"); segment == "" || name == "." || name == ".." || strings.ContainsAny(segment, "\\\x00") {
					t.Fatalf("ParseLocation(%q) has the path %q", in, path)
				}
			}
		}

		if strings.ContainsAny(parsed.Path(), "*?[]{}()|^$") {
			// A location, but no pattern: the path of a pattern has none of these.
			return
		}
		access, err := odgspec.CompileAccess([]odgspec.Tenant{{Pattern: "team", Repositories: []string{text}}})
		if err != nil {
			t.Fatalf("the location %q is no pattern: %v", text, err)
		}
		if !access.Allows("team", parsed) {
			t.Fatalf("the pattern %q does not allow itself", text)
		}
		below, err := odgspec.ParseLocation(text + "/below")
		if err != nil || !access.Allows("team", below) {
			t.Fatalf("the pattern %q does not allow %q (%v)", text, text+"/below", err)
		}
		if beside, err := odgspec.ParseLocation(text + "-beside"); err == nil && access.Allows("team", beside) {
			t.Fatalf("the pattern %q allows %q", text, beside)
		}
		if elsewhere, err := odgspec.ParseLocation("elsewhere." + text); err == nil && access.Allows("team", elsewhere) {
			t.Fatalf("the pattern %q allows %q", text, elsewhere)
		}
	})
}

// FuzzLocationOfURL checks that the location of a URL never panics and never has a
// segment in its path that could lead out of it.
func FuzzLocationOfURL(f *testing.F) {
	for _, seed := range []string{
		"https://ghcr.io/acme/app", "http://registry.example.org:80/x", "https://example.org/a%20b/c?x=1#y", "https://[::1]:8443/x",
		"https://example.org/a/../b", "https://example.org/a/%2e%2e/b", "https://example.org/a%252e%252e", "https://example.org/a%2Fb",
		"https://someone@example.org/x", "mailto:someone@example.org", "file:///etc/hosts", "//ghcr.io:443/x", "s3://bucket/key",
		"https://example.org//x", "https://example.org/%ff", "https://EXAMPLE.org./x/", "https://127.1/x", "https://example.org:0443",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		parsed, err := url.Parse(in)
		if err != nil {
			return
		}
		found, err := odgspec.LocationOfURL(parsed)
		if err != nil {
			if !found.IsZero() {
				t.Fatalf("LocationOfURL(%q) failed and returned %q", in, found)
			}
			return
		}
		if host := found.Host(); host == "" || host != strings.ToLower(host) || strings.ContainsAny(host, "/@*[] \t") {
			t.Fatalf("LocationOfURL(%q) has the host %q", in, host)
		}
		if path := found.Path(); path != "" {
			for segment := range strings.SplitSeq(path, "/") {
				if name, _, _ := strings.Cut(segment, ";"); segment == "" || name == "." || name == ".." || strings.ContainsAny(segment, "\\\x00") {
					t.Fatalf("LocationOfURL(%q) has the path %q", in, path)
				}
				if decoded, err := url.PathUnescape(segment); err == nil && (decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\")) {
					t.Fatalf("LocationOfURL(%q) has the path %q, which decodes to another place", in, path)
				}
			}
		}
		// The text of a location is one ParseLocation takes, although a port that only
		// a URL knows as no default (https on 443 read as http) may read back as none.
		if _, err := odgspec.ParseLocation(found.String()); err != nil {
			t.Fatalf("LocationOfURL(%q) = %q, which is no location: %v", in, found, err)
		}
	})
}
