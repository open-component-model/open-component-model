package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	grypespec "ocm.software/open-component-model/bindings/go/scan/grype/spec/config/v1alpha1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("grype.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*grypespec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return grypespec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns without any configuration.
func defaults() *grypespec.Config {
	return &grypespec.Config{
		Type:               configType,
		Server:             &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		MaxConcurrentScans: 2,
		ScanTimeout:        typesv1.NewDuration(10 * time.Minute),
		Binary:             "grype",
		DBRefreshInterval:  typesv1.NewDuration(6 * time.Hour),
		DBDownloadTimeout:  typesv1.NewDuration(30 * time.Minute),
		DBMaxAge:           typesv1.NewDuration(120 * time.Hour),
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the defaults", func(t *testing.T) {
		cfg, err := grypespec.LookupConfig(nil)
		require.NoError(t, err)
		require.Equal(t, defaults(), cfg)
	})

	tests := []struct {
		name string
		yaml string
		want func(*grypespec.Config)
	}{
		{
			name: "no entry gives the defaults: no cache directory, no database URL",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
			want: func(*grypespec.Config) {},
		},
		{
			name: "every setting, unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: grype.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls:
        certFile: /etc/tls/tls.crt
        keyFile: /etc/tls/tls.key
      shutdownGrace: 10m
    maxConcurrentScans: 8
    scanTimeout: 30m
    binary: /usr/local/bin/grype
    cacheDir: /var/cache/grype
    dbUpdateURL: https://mirror.example.org/databases
    dbRefreshInterval: 12h
    dbDownloadTimeout: 2h
    dbMaxAge: 240h
`,
			want: func(c *grypespec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
				}
				c.MaxConcurrentScans = 8
				c.ScanTimeout = typesv1.NewDuration(30 * time.Minute)
				c.Binary = "/usr/local/bin/grype"
				c.CacheDir = "/var/cache/grype"
				c.DBUpdateURL = "https://mirror.example.org/databases"
				c.DBRefreshInterval = typesv1.NewDuration(12 * time.Hour)
				c.DBDownloadTimeout = typesv1.NewDuration(2 * time.Hour)
				c.DBMaxAge = typesv1.NewDuration(240 * time.Hour)
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: grype.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: ":9000"
      tls:
        certFile: /etc/tls/tls.crt
    maxConcurrentScans: 4
    cacheDir: /first
    scanTimeout: 5m
  - type: grype.scanner.config.ocm.software/v1alpha1
    server:
      tls:
        keyFile: /etc/tls/tls.key
    cacheDir: /second
    binary: grype-0.122
`,
			want: func(c *grypespec.Config) {
				c.Server.BindAddress = ":9000"
				c.Server.TLS = &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"}
				c.MaxConcurrentScans = 4
				c.CacheDir = "/second"
				c.ScanTimeout = typesv1.NewDuration(5 * time.Minute)
				c.Binary = "grype-0.122"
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
		{name: "half a key pair", entry: `server: { tls: { certFile: /etc/tls/tls.crt } }`, wantErr: "certFile and keyFile must be set together"},
		{name: "a shutdown grace of zero", entry: `server: { shutdownGrace: 0s }`, wantErr: "invalid value for server.shutdownGrace"},
		{name: "a negative number of scans", entry: `maxConcurrentScans: -1`, wantErr: "invalid value for maxConcurrentScans: -1"},
		{name: "a scan timeout of zero", entry: `scanTimeout: 0s`, wantErr: "invalid value for scanTimeout"},
		{name: "a negative refresh interval", entry: `dbRefreshInterval: -6h`, wantErr: "invalid value for dbRefreshInterval"},
		{name: "a download timeout of zero", entry: `dbDownloadTimeout: 0s`, wantErr: "invalid value for dbDownloadTimeout"},
		{name: "a maximum age of zero", entry: `dbMaxAge: 0s`, wantErr: "invalid value for dbMaxAge"},
		{name: "a database URL that is a path", entry: `dbUpdateURL: /var/lib/grype`, wantErr: `invalid dbUpdateURL "/var/lib/grype"`},
		{name: "a database URL of another scheme", entry: `dbUpdateURL: "oci://registry.example.org/grype-db"`, wantErr: "must be an http or https URL"},
		{name: "a duration that is none", entry: `scanTimeout: soon`, wantErr: "failed to decode grype scanner config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: grype.scanner.config.ocm.software/v1alpha1
    `+tc.entry+"\n")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMergeAppliesNoDefaults(t *testing.T) {
	merged := grypespec.Merge(nil, &grypespec.Config{CacheDir: "/cache"}, nil)
	require.Equal(t, &grypespec.Config{Type: configType, CacheDir: "/cache"}, merged)
}
