package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	blackduckspec "ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("blackduck.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*blackduckspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return blackduckspec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns for a configuration that names the URL only.
func defaults() *blackduckspec.Config {
	return &blackduckspec.Config{
		Type:                     configType,
		Server:                   &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		URL:                      "https://blackduck.example.com",
		ProjectName:              "odg",
		MaxConcurrentScans:       4,
		ScanTimeout:              typesv1.NewDuration(25 * time.Minute),
		PollInterval:             typesv1.NewDuration(30 * time.Second),
		FeedOverlap:              typesv1.NewDuration(10 * time.Minute),
		RateLimit:                &blackduckspec.RateLimit{RequestsPerSecond: 5, Burst: 10},
		AutomatedCommentPatterns: []string{"^BDSA Auto-remediated:"},
		SystemUsers:              []string{"blackduck_system"},
		Report:                   "CYCLONEDX_16",
		ReportTimeout:            typesv1.NewDuration(5 * time.Minute),
		Justifications:           map[string]string{"NOT_AFFECTED": "NOT_CONTROLLED"},
	}
}

func TestLookupConfig(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want func(*blackduckspec.Config)
	}{
		{
			name: "only the URL: everything else is a default",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: blackduck.scanner.config.ocm.software/v1alpha1
    url: https://blackduck.example.com/
`,
			want: func(*blackduckspec.Config) {},
		},
		{
			name: "the unversioned type and every setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: blackduck.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls: { certFile: /etc/tls/tls.crt, keyFile: /etc/tls/tls.key }
      shutdownGrace: 1m
    url: https://tools.example.com:8443/blackduck
    projectName: scans
    maxConcurrentScans: 8
    scanTimeout: 1h
    pollInterval: 10s
    feedOverlap: 0s
    rateLimit: { requestsPerSecond: 0.5, burst: 3 }
    automatedCommentPatterns: ["^\\[bot\\]", "(?i)auto-remediated"]
    systemUsers: [blackduck_system, triage-bot]
    report: CYCLONEDX_14
    reportTimeout: 90s
    justifications: { NOT_AFFECTED: NO_CODE, AFFECTED: NO_FIX_PLANNED }
`,
			want: func(c *blackduckspec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(time.Minute),
				}
				c.URL = "https://tools.example.com:8443/blackduck"
				c.ProjectName = "scans"
				c.MaxConcurrentScans = 8
				c.ScanTimeout = typesv1.NewDuration(time.Hour)
				c.PollInterval = typesv1.NewDuration(10 * time.Second)
				c.FeedOverlap = typesv1.NewDuration(0)
				c.RateLimit = &blackduckspec.RateLimit{RequestsPerSecond: 0.5, Burst: 3}
				c.AutomatedCommentPatterns = []string{`^\[bot\]`, "(?i)auto-remediated"}
				c.SystemUsers = []string{"blackduck_system", "triage-bot"}
				c.Report = blackduckspec.ReportCycloneDX14
				c.ReportTimeout = typesv1.NewDuration(90 * time.Second)
				c.Justifications = map[string]string{"NOT_AFFECTED": "NO_CODE", "AFFECTED": "NO_FIX_PLANNED"}
			},
		},
		{
			name: "lists and maps that are configured as empty stay empty, and no report is a setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: blackduck.scanner.config.ocm.software/v1alpha1
    url: https://blackduck.example.com
    automatedCommentPatterns: []
    systemUsers: []
    report: none
    justifications: {}
`,
			want: func(c *blackduckspec.Config) {
				c.AutomatedCommentPatterns = []string{}
				c.SystemUsers = []string{}
				c.Report = blackduckspec.ReportNone
				c.Justifications = map[string]string{}
			},
		},
		{
			name: "later entries win setting by setting; a list or map is replaced as a whole",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: blackduck.scanner.config.ocm.software/v1alpha1
    url: https://old.example.com
    projectName: scans
    pollInterval: 10s
    rateLimit: { requestsPerSecond: 2 }
    systemUsers: [first, second]
    report: CYCLONEDX_15
    justifications: { NOT_AFFECTED: NO_CODE, AFFECTED: WORKAROUND }
    server: { tls: { certFile: /etc/tls/tls.crt } }
  - type: http.config.ocm.software/v1alpha1
  - type: blackduck.scanner.config.ocm.software/v1alpha1
    url: https://blackduck.example.com
    rateLimit: { burst: 4 }
    systemUsers: [third]
    justifications: { NOT_AFFECTED: NOT_EXECUTED }
    server: { tls: { keyFile: /etc/tls/tls.key } }
`,
			want: func(c *blackduckspec.Config) {
				c.ProjectName = "scans"
				c.PollInterval = typesv1.NewDuration(10 * time.Second)
				c.RateLimit = &blackduckspec.RateLimit{RequestsPerSecond: 2, Burst: 4}
				c.SystemUsers = []string{"third"}
				c.Report = blackduckspec.ReportCycloneDX15
				c.Justifications = map[string]string{"NOT_AFFECTED": "NOT_EXECUTED"}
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
	t.Run("without a configuration there is no URL", func(t *testing.T) {
		_, err := blackduckspec.LookupConfig(nil)
		require.ErrorContains(t, err, "invalid blackduck scanner config: url is required")

		_, err = lookup(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: http.config.ocm.software/v1alpha1\n")
		require.ErrorContains(t, err, "url is required")
	})

	tests := []struct {
		name, setting, wantErr string
	}{
		{name: "a URL without scheme", setting: "url: blackduck.example.com", wantErr: "must be an http or https URL"},
		{name: "a URL of another scheme", setting: "url: ftp://blackduck.example.com", wantErr: "must be an http or https URL"},
		{name: "a URL without host", setting: `url: "https:///blackduck"`, wantErr: "must name a host"},
		{name: "a URL with a user", setting: "url: https://user@blackduck.example.com", wantErr: "must be a base URL without user, query and fragment"},
		{name: "a URL with a query", setting: "url: https://blackduck.example.com/?x=1", wantErr: "must be a base URL without user, query and fragment"},
		{name: "a project name with white space around it", setting: `projectName: " odg"`, wantErr: "must not begin or end with white space"},
		{name: "a negative number of scans", setting: "maxConcurrentScans: -1", wantErr: "maxConcurrentScans: -1, must not be negative (0 means the default of 4)"},
		{name: "a scan timeout of zero", setting: "scanTimeout: 0s", wantErr: "scanTimeout: 0s, must be positive"},
		{name: "a negative poll interval", setting: "pollInterval: -1s", wantErr: "pollInterval: -1s, must be positive"},
		{name: "a negative feed overlap", setting: "feedOverlap: -1m", wantErr: "feedOverlap: -1m0s, must not be negative"},
		{name: "a negative rate", setting: "rateLimit: { requestsPerSecond: -1 }", wantErr: "rateLimit.requestsPerSecond: -1, must not be negative (0 means the default of 5)"},
		{name: "a negative burst", setting: "rateLimit: { burst: -2 }", wantErr: "rateLimit.burst: -2, must not be negative (0 means the default of 10)"},
		{name: "a pattern that is none", setting: `automatedCommentPatterns: ["^ok", "("]`, wantErr: "automatedCommentPatterns[1]"},
		{name: "a system user without a name", setting: `systemUsers: [""]`, wantErr: "systemUsers[0]: a user has a name"},
		{name: "a report black duck does not write", setting: "report: SPDX_23", wantErr: `report: "SPDX_23", must be one of CYCLONEDX_14, CYCLONEDX_15, CYCLONEDX_16 or none`},
		{name: "a report timeout of zero", setting: "reportTimeout: 0s", wantErr: "reportTimeout: 0s, must be positive"},
		{name: "a status without a justification", setting: `justifications: { NOT_AFFECTED: "" }`, wantErr: `justifications: "NOT_AFFECTED": "", a status and its justification are both named`},
		{name: "half a key pair", setting: "server: { tls: { keyFile: /etc/tls/tls.key } }", wantErr: "tls"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			yaml := "type: generic.config.ocm.software/v1\nconfigurations:\n" +
				"  - type: blackduck.scanner.config.ocm.software/v1alpha1\n    url: https://blackduck.example.com\n" +
				"  - type: blackduck.scanner.config.ocm.software/v1alpha1\n    " + tc.setting + "\n"
			_, err := lookup(t, yaml)
			require.ErrorContains(t, err, "invalid blackduck scanner config")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMerge(t *testing.T) {
	merged := blackduckspec.Merge()
	require.Equal(t, &blackduckspec.Config{Type: configType}, merged, "no defaults are applied")

	first := &blackduckspec.Config{
		URL: "https://a.example.com", SystemUsers: []string{"a"}, RateLimit: &blackduckspec.RateLimit{Burst: 2},
		Justifications: map[string]string{"NOT_AFFECTED": "NO_CODE"},
	}
	merged = blackduckspec.Merge(first, nil, &blackduckspec.Config{ProjectName: "scans"})
	require.Equal(t, "https://a.example.com", merged.URL)
	require.Equal(t, "scans", merged.ProjectName)

	// The result shares nothing with what was merged.
	merged.SystemUsers[0] = "changed"
	merged.RateLimit.Burst = 9
	merged.Justifications["NOT_AFFECTED"] = "changed"
	require.Equal(t, []string{"a"}, first.SystemUsers)
	require.Equal(t, 2, first.RateLimit.Burst)
	require.Equal(t, map[string]string{"NOT_AFFECTED": "NO_CODE"}, first.Justifications)
}
