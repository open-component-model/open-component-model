package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
	trivyspec "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("trivy.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*trivyspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return trivyspec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns without any configuration.
func defaults() *trivyspec.Config {
	return &trivyspec.Config{
		Type:               configType,
		Server:             &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		MaxConcurrentScans: 2,
		ScanTimeout:        typesv1.NewDuration(10 * time.Minute),
		Binary:             "trivy",
		DBRefreshInterval:  typesv1.NewDuration(6 * time.Hour),
		DBDownloadTimeout:  typesv1.NewDuration(30 * time.Minute),
		DBMaxAge:           typesv1.NewDuration(120 * time.Hour),
		LayerCacheMaxBytes: 256 << 20,
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the defaults", func(t *testing.T) {
		cfg, err := trivyspec.LookupConfig(nil)
		require.NoError(t, err)
		require.Equal(t, defaults(), cfg)
	})

	tests := []struct {
		name string
		yaml string
		want func(*trivyspec.Config)
	}{
		{
			name: "no entry gives the defaults: no cache directory, no repositories",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
			want: func(*trivyspec.Config) {},
		},
		{
			name: "the configuration of the plan",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: trivy.scanner.config.ocm.software/v1alpha1
    server: { bindAddress: ":8080", tls: { certFile: "", keyFile: "" } }
    maxConcurrentScans: 2
    scanTimeout: 10m
    binary: trivy
    cacheDir: /tmp/trivy
    dbRepository: ""
    javaDBRepository: ""
    dbRefreshInterval: 6h
`,
			want: func(c *trivyspec.Config) {
				c.Server.TLS = &serverspec.TLS{}
				c.CacheDir = "/tmp/trivy"
			},
		},
		{
			name: "every setting, unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: trivy.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls:
        certFile: /etc/tls/tls.crt
        keyFile: /etc/tls/tls.key
      shutdownGrace: 10m
    maxConcurrentScans: 8
    scanTimeout: 30m
    binary: /usr/local/bin/trivy
    cacheDir: /var/cache/trivy
    dbRepository: registry.example.org/trivy-db:2,ghcr.io/aquasecurity/trivy-db:2
    javaDBRepository: registry.example.org/trivy-java-db:1
    dbRefreshInterval: 12h
    dbDownloadTimeout: 2h
    dbMaxAge: 48h
`,
			want: func(c *trivyspec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
				}
				c.MaxConcurrentScans = 8
				c.ScanTimeout = typesv1.NewDuration(30 * time.Minute)
				c.Binary = "/usr/local/bin/trivy"
				c.CacheDir = "/var/cache/trivy"
				c.DBRepository = "registry.example.org/trivy-db:2,ghcr.io/aquasecurity/trivy-db:2"
				c.JavaDBRepository = "registry.example.org/trivy-java-db:1"
				c.DBRefreshInterval = typesv1.NewDuration(12 * time.Hour)
				c.DBDownloadTimeout = typesv1.NewDuration(2 * time.Hour)
				c.DBMaxAge = typesv1.NewDuration(48 * time.Hour)
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: trivy.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: ":9000"
      tls:
        certFile: /etc/tls/tls.crt
    maxConcurrentScans: 4
    cacheDir: /first
    scanTimeout: 5m
  - type: trivy.scanner.config.ocm.software/v1alpha1
    server:
      tls:
        keyFile: /etc/tls/tls.key
    cacheDir: /second
    binary: trivy-0.76
`,
			want: func(c *trivyspec.Config) {
				c.Server.BindAddress = ":9000"
				c.Server.TLS = &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"}
				c.MaxConcurrentScans = 4
				c.CacheDir = "/second"
				c.ScanTimeout = typesv1.NewDuration(5 * time.Minute)
				c.Binary = "trivy-0.76"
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
		{name: "a negative number of scans", entry: `maxConcurrentScans: -1`, wantErr: "invalid value for maxConcurrentScans: -1"},
		{name: "a scan timeout of zero", entry: `scanTimeout: 0s`, wantErr: "invalid value for scanTimeout"},
		{name: "a negative refresh interval", entry: `dbRefreshInterval: -6h`, wantErr: "invalid value for dbRefreshInterval"},
		{name: "a download timeout of zero", entry: `dbDownloadTimeout: 0s`, wantErr: "invalid value for dbDownloadTimeout"},
		{name: "a maximum age of zero", entry: `dbMaxAge: 0s`, wantErr: "invalid value for dbMaxAge: 0s, must be positive"},
		{name: "a negative number of scans", entry: `maxConcurrentScans: -1`, wantErr: "invalid value for maxConcurrentScans: -1, must not be negative (0 means the default of 2)"},
		{name: "a shutdown grace of zero", entry: `server: { shutdownGrace: 0s }`, wantErr: "invalid value for server.shutdownGrace"},
		{name: "a duration that is none", entry: `scanTimeout: soon`, wantErr: "failed to decode trivy scanner config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: trivy.scanner.config.ocm.software/v1alpha1
    `+tc.entry+"\n")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMergeAppliesNoDefaults(t *testing.T) {
	merged := trivyspec.Merge(nil, &trivyspec.Config{CacheDir: "/cache"}, nil)
	require.Equal(t, &trivyspec.Config{Type: configType, CacheDir: "/cache"}, merged)
}
