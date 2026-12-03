package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	bdbaspec "ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("bdba.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*bdbaspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return bdbaspec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns for a configuration that names the URL and the
// group only.
func defaults() *bdbaspec.Config {
	return &bdbaspec.Config{
		Type:                     configType,
		Server:                   &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		URL:                      "https://bdba.example.com",
		Group:                    42,
		MaxConcurrentScans:       2,
		ScanTimeout:              typesv1.NewDuration(25 * time.Minute),
		PollInterval:             typesv1.NewDuration(30 * time.Second),
		RateLimit:                &bdbaspec.RateLimit{RequestsPerSecond: 5, Burst: 10},
		AutomatedCommentPatterns: []string{"^auto-assessed as irrelevant based on cve-categorisation$"},
	}
}

func TestLookupConfig(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want func(*bdbaspec.Config)
	}{
		{
			name: "only the URL and the group: everything else is a default",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: bdba.scanner.config.ocm.software/v1alpha1
    url: https://bdba.example.com/
    group: 42
`,
			want: func(*bdbaspec.Config) {},
		},
		{
			name: "the unversioned type and every setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: bdba.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls: { certFile: /etc/tls/tls.crt, keyFile: /etc/tls/tls.key }
      shutdownGrace: 1m
    url: https://tools.example.com:8443/bdba
    group: 7
    maxConcurrentScans: 8
    scanTimeout: 1h
    pollInterval: 10s
    rateLimit: { requestsPerSecond: 0.5, burst: 3 }
    automatedCommentPatterns: ["^\\[bot\\]", "(?i)auto-triaged"]
`,
			want: func(c *bdbaspec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(time.Minute),
				}
				c.URL = "https://tools.example.com:8443/bdba"
				c.Group = 7
				c.MaxConcurrentScans = 8
				c.ScanTimeout = typesv1.NewDuration(time.Hour)
				c.PollInterval = typesv1.NewDuration(10 * time.Second)
				c.RateLimit = &bdbaspec.RateLimit{RequestsPerSecond: 0.5, Burst: 3}
				c.AutomatedCommentPatterns = []string{`^\[bot\]`, "(?i)auto-triaged"}
			},
		},
		{
			name: "a list that is configured as empty stays empty",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: bdba.scanner.config.ocm.software/v1alpha1
    url: https://bdba.example.com
    group: 42
    automatedCommentPatterns: []
`,
			want: func(c *bdbaspec.Config) {
				c.AutomatedCommentPatterns = []string{}
			},
		},
		{
			name: "later entries win setting by setting; the list is replaced as a whole",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: bdba.scanner.config.ocm.software/v1alpha1
    url: https://old.example.com
    group: 1
    pollInterval: 10s
    rateLimit: { requestsPerSecond: 2 }
    automatedCommentPatterns: [first, second]
    server: { tls: { certFile: /etc/tls/tls.crt } }
  - type: http.config.ocm.software/v1alpha1
  - type: bdba.scanner.config.ocm.software/v1alpha1
    url: https://bdba.example.com
    rateLimit: { burst: 4 }
    automatedCommentPatterns: [third]
    server: { tls: { keyFile: /etc/tls/tls.key } }
  - type: bdba.scanner.config.ocm.software/v1alpha1
    group: 42
`,
			want: func(c *bdbaspec.Config) {
				c.PollInterval = typesv1.NewDuration(10 * time.Second)
				c.RateLimit = &bdbaspec.RateLimit{RequestsPerSecond: 2, Burst: 4}
				c.AutomatedCommentPatterns = []string{"third"}
				c.Server.TLS = &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := lookup(t, tc.yaml)
			require.NoError(t, err)
			want := defaults()
			tc.want(want)
			require.Equal(t, want, cfg)
			require.NoError(t, cfg.Validate(), "what LookupConfig returns is valid")
		})
	}
}

func TestLookupConfig_Invalid(t *testing.T) {
	t.Run("without a configuration there is neither a URL nor a group", func(t *testing.T) {
		_, err := bdbaspec.LookupConfig(nil)
		require.ErrorContains(t, err, "invalid bdba scanner config: url is required")
		require.ErrorContains(t, err, "group is required")

		_, err = lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: http.config.ocm.software/v1alpha1\n")
		require.ErrorContains(t, err, "url is required")

		_, err = lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: bdba.scanner.config.ocm.software/v1alpha1\n    url: https://bdba.example.com\n")
		require.ErrorContains(t, err, "group is required: the id of the BDBA group")
		require.NotContains(t, err.Error(), "url is required")
	})

	tests := []struct {
		name, setting, wantErr string
	}{
		{name: "a URL without scheme", setting: "url: bdba.example.com", wantErr: "must be an http or https URL"},
		{name: "a URL of another scheme", setting: "url: ftp://bdba.example.com", wantErr: "must be an http or https URL"},
		{name: "a URL without host", setting: `url: "https:///bdba"`, wantErr: "must name a host"},
		{name: "a URL with a user", setting: "url: https://user@bdba.example.com", wantErr: "must be a base URL without user, query and fragment"},
		{name: "a URL with a query", setting: "url: https://bdba.example.com/?x=1", wantErr: "must be a base URL without user, query and fragment"},
		{name: "a group that is no id", setting: "group: -1", wantErr: "group: -1, must be the id of a BDBA group"},
		{name: "a negative number of scans", setting: "maxConcurrentScans: -1", wantErr: "maxConcurrentScans: -1, must not be negative (0 means the default of 2)"},
		{name: "a scan timeout of zero", setting: "scanTimeout: 0s", wantErr: "scanTimeout: 0s, must be positive"},
		{name: "a negative poll interval", setting: "pollInterval: -1s", wantErr: "pollInterval: -1s, must be positive"},
		{name: "a negative rate", setting: "rateLimit: { requestsPerSecond: -1 }", wantErr: "rateLimit.requestsPerSecond: -1, must not be negative (0 means the default of 5)"},
		{name: "a negative burst", setting: "rateLimit: { burst: -2 }", wantErr: "rateLimit.burst: -2, must not be negative (0 means the default of 10)"},
		{name: "a pattern that is none", setting: `automatedCommentPatterns: ["^ok", "("]`, wantErr: "automatedCommentPatterns[1]"},
		{name: "half a key pair", setting: "server: { tls: { keyFile: /etc/tls/tls.key } }", wantErr: "tls"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			yaml := "type: generic.config.ocm.software/v1\nconfigurations:\n" +
				"  - type: bdba.scanner.config.ocm.software/v1alpha1\n    url: https://bdba.example.com\n    group: 42\n" +
				"  - type: bdba.scanner.config.ocm.software/v1alpha1\n    " + tc.setting + "\n"
			_, err := lookup(t, yaml)
			require.ErrorContains(t, err, "invalid bdba scanner config")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMerge(t *testing.T) {
	merged := bdbaspec.Merge()
	require.Equal(t, &bdbaspec.Config{Type: configType}, merged, "no defaults are applied")

	first := &bdbaspec.Config{URL: "https://a.example.com", AutomatedCommentPatterns: []string{"a"}, RateLimit: &bdbaspec.RateLimit{Burst: 2}}
	merged = bdbaspec.Merge(first, nil, &bdbaspec.Config{Group: 3})
	require.Equal(t, "https://a.example.com", merged.URL)
	require.Equal(t, 3, merged.Group)

	// The result shares nothing with what was merged.
	merged.AutomatedCommentPatterns[0] = "changed"
	merged.RateLimit.Burst = 9
	require.Equal(t, []string{"a"}, first.AutomatedCommentPatterns)
	require.Equal(t, 2, first.RateLimit.Burst)
}
