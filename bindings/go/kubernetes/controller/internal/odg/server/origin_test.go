package server_test

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
)

func TestOriginOf(t *testing.T) {
	for raw, want := range map[string]string{
		"https://odg.example.org":           "https://odg.example.org",
		"https://odg.example.org/":          "https://odg.example.org",
		"https://odg.example.org:443/x?y#z": "https://odg.example.org",
		"HTTPS://ODG.Example.ORG:8443/":     "https://odg.example.org:8443",
		"http://localhost:80":               "http://localhost",
		"http://localhost:8082":             "http://localhost:8082",
		"http://[::1]:8082/":                "http://[::1]:8082",
		"https://[2001:db8::1]:443":         "https://[2001:db8::1]",
		"https://odg.example.org:80":        "https://odg.example.org:80",
		"http://odg.example.org:443":        "http://odg.example.org:443",
		"https://user@odg.example.org":      "",
		"ftp://odg.example.org":             "",
		"odg.example.org":                   "",
		"//odg.example.org":                 "",
		"mailto:someone@example.org":        "",
		"https://":                          "",
		"":                                  "",
	} {
		parsed, err := url.Parse(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, server.OriginOf(parsed), raw)
	}
	assert.Empty(t, server.OriginOf(nil))
}

func TestRequestOrigin(t *testing.T) {
	for header, want := range map[string]string{
		"https://ui.example.org":      "https://ui.example.org",
		"https://UI.example.org:443":  "https://ui.example.org",
		"https://ui.example.org/":     "https://ui.example.org",
		"http://localhost:3000":       "http://localhost:3000",
		"null":                        "",
		"":                            "",
		"https://ui.example.org/page": "",
		"https://ui.example.org?x=1":  "",
		"https://ui.example.org#x":    "",
		"https://a@ui.example.org":    "",
		"ui.example.org":              "",
		"https://ui.example.org\n":    "",
	} {
		assert.Equal(t, want, server.RequestOrigin(header), "%q", header)
	}
}
