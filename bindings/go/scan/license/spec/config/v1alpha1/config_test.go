package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	licensespec "ocm.software/open-component-model/bindings/go/scan/license/spec/config/v1alpha1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("license.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*licensespec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return licensespec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns without any configuration.
func defaults() *licensespec.Config {
	return &licensespec.Config{
		Type:               configType,
		Server:             &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		MaxConcurrentScans: 8,
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the defaults", func(t *testing.T) {
		cfg, err := licensespec.LookupConfig(nil)
		require.NoError(t, err)
		require.Equal(t, defaults(), cfg)
	})

	tests := []struct {
		name string
		yaml string
		want func(*licensespec.Config)
	}{
		{
			name: "no entry gives the defaults",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
			want: func(*licensespec.Config) {},
		},
		{
			name: "every setting, unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: license.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls:
        certFile: /etc/tls/tls.crt
        keyFile: /etc/tls/tls.key
      shutdownGrace: 10m
    maxConcurrentScans: 16
`,
			want: func(c *licensespec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
				}
				c.MaxConcurrentScans = 16
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: license.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: ":9000"
      tls:
        certFile: /etc/tls/tls.crt
    maxConcurrentScans: 4
  - type: license.scanner.config.ocm.software/v1alpha1
    server:
      tls:
        keyFile: /etc/tls/tls.key
  - type: license.scanner.config.ocm.software/v1alpha1
    maxConcurrentScans: 2
`,
			want: func(c *licensespec.Config) {
				c.Server.BindAddress = ":9000"
				c.Server.TLS = &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"}
				c.MaxConcurrentScans = 2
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
		})
	}
}

func TestLookupConfigRejects(t *testing.T) {
	tests := []struct {
		name    string
		entry   string
		wantErr string
	}{
		{name: "a bind address without port", entry: `server: { bindAddress: "localhost" }`, wantErr: `invalid server.bindAddress "localhost"`},
		{name: "half a key pair", entry: `server: { tls: { keyFile: /etc/tls/tls.key } }`, wantErr: "certFile and keyFile must be set together"},
		{name: "a shutdown grace of zero", entry: `server: { shutdownGrace: 0s }`, wantErr: "invalid value for server.shutdownGrace"},
		{name: "a negative number of scans", entry: `maxConcurrentScans: -1`, wantErr: "invalid value for maxConcurrentScans: -1"},
		{name: "a number of scans that is none", entry: `maxConcurrentScans: many`, wantErr: "failed to decode license scanner config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: license.scanner.config.ocm.software/v1alpha1
    `+tc.entry+"\n")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMergeAppliesNoDefaults(t *testing.T) {
	merged := licensespec.Merge(nil, &licensespec.Config{MaxConcurrentScans: 3}, nil)
	require.Equal(t, &licensespec.Config{Type: configType, MaxConcurrentScans: 3}, merged)
}
