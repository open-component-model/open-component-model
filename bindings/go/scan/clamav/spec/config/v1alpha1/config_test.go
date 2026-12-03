package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	clamavspec "ocm.software/open-component-model/bindings/go/scan/clamav/spec/config/v1alpha1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("clamav.scanner.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*clamavspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return clamavspec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns without any configuration.
func defaults() *clamavspec.Config {
	return &clamavspec.Config{
		Type:               configType,
		Server:             &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)},
		MaxConcurrentScans: 2,
		ScanTimeout:        typesv1.NewDuration(30 * time.Minute),
		Binary:             "clamscan",
		FreshclamBinary:    "freshclam",
		DBRefreshInterval:  typesv1.NewDuration(6 * time.Hour),
		DBDownloadTimeout:  typesv1.NewDuration(30 * time.Minute),
		DBMaxAge:           typesv1.NewDuration(168 * time.Hour),
		MaxFileSize:        2147483647,
		MaxScanSize:        21474836480,
		MaxRecursion:       50,
		MaxFiles:           1000000,
		MaxFileScanTime:    typesv1.NewDuration(30 * time.Minute),
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the defaults", func(t *testing.T) {
		cfg, err := clamavspec.LookupConfig(nil)
		require.NoError(t, err)
		require.Equal(t, defaults(), cfg)
	})

	tests := []struct {
		name string
		yaml string
		want func(*clamavspec.Config)
	}{
		{
			name: "no entry gives the defaults: no cache directory, no mirror",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
			want: func(*clamavspec.Config) {},
		},
		{
			name: "every setting, unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: clamav.scanner.config.ocm.software
    server:
      bindAddress: "127.0.0.1:9443"
      tls:
        certFile: /etc/tls/tls.crt
        keyFile: /etc/tls/tls.key
      shutdownGrace: 10m
    maxConcurrentScans: 8
    scanTimeout: 2h
    binary: /usr/local/bin/clamscan
    freshclamBinary: /usr/local/bin/freshclam
    cacheDir: /var/cache/clamav
    dbMirror: https://mirror.example.org/clamav
    dbRefreshInterval: 12h
    dbDownloadTimeout: 2h
    dbMaxAge: 240h
    maxFileSize: 1048576
    maxScanSize: 4194304
    maxRecursion: 17
    maxFiles: 10000
    maxFileScanTime: 2m
`,
			want: func(c *clamavspec.Config) {
				c.Server = &serverspec.Server{
					BindAddress:   "127.0.0.1:9443",
					TLS:           &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
					ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
				}
				c.MaxConcurrentScans = 8
				c.ScanTimeout = typesv1.NewDuration(2 * time.Hour)
				c.Binary = "/usr/local/bin/clamscan"
				c.FreshclamBinary = "/usr/local/bin/freshclam"
				c.CacheDir = "/var/cache/clamav"
				c.DBMirror = "https://mirror.example.org/clamav"
				c.DBRefreshInterval = typesv1.NewDuration(12 * time.Hour)
				c.DBDownloadTimeout = typesv1.NewDuration(2 * time.Hour)
				c.DBMaxAge = typesv1.NewDuration(240 * time.Hour)
				c.MaxFileSize = 1048576
				c.MaxScanSize = 4194304
				c.MaxRecursion = 17
				c.MaxFiles = 10000
				c.MaxFileScanTime = typesv1.NewDuration(2 * time.Minute)
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: clamav.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: ":9000"
      tls:
        certFile: /etc/tls/tls.crt
    maxConcurrentScans: 4
    cacheDir: /first
    dbMirror: mirror.cluster.local:8080
    maxRecursion: 10
    maxFileSize: 1000
  - type: clamav.scanner.config.ocm.software/v1alpha1
    server:
      tls:
        keyFile: /etc/tls/tls.key
    cacheDir: /second
    binary: clamscan-1.5
    maxRecursion: 20
`,
			want: func(c *clamavspec.Config) {
				c.Server.BindAddress = ":9000"
				c.Server.TLS = &serverspec.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"}
				c.MaxConcurrentScans = 4
				c.CacheDir = "/second"
				c.DBMirror = "mirror.cluster.local:8080"
				c.Binary = "clamscan-1.5"
				c.MaxRecursion = 20
				c.MaxFileSize = 1000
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
		{name: "a maximum age of zero", entry: `dbMaxAge: 0s`, wantErr: "invalid value for dbMaxAge"},
		{name: "a file scan time of zero", entry: `maxFileScanTime: 0s`, wantErr: "invalid value for maxFileScanTime"},
		{name: "a negative file size", entry: `maxFileSize: -1`, wantErr: "invalid value for maxFileSize: -1"},
		{name: "a file size ClamAV cannot scan", entry: `maxFileSize: 2147483648`, wantErr: "ClamAV scans no file larger than 2147483647 bytes"},
		{name: "a negative scan size", entry: `maxScanSize: -1`, wantErr: "invalid value for maxScanSize: -1"},
		{name: "a negative recursion", entry: `maxRecursion: -1`, wantErr: "invalid value for maxRecursion: -1"},
		{name: "a negative number of files", entry: `maxFiles: -1`, wantErr: "invalid value for maxFiles: -1"},
		{name: "a mirror that is a path", entry: `dbMirror: /var/lib/clamav`, wantErr: `invalid dbMirror "/var/lib/clamav"`},
		{name: "a mirror of another scheme", entry: `dbMirror: "ftp://mirror.example.org/clamav"`, wantErr: "must be a host name, with a port if needed, or an http or https URL"},
		{name: "a mirror with a login", entry: `dbMirror: "https://someone@mirror.example.org"`, wantErr: "without credentials"},
		{name: "a mirror of two words", entry: `dbMirror: "mirror.example.org PrivateMirror other"`, wantErr: "invalid dbMirror"},
		{name: "a mirror URL with a line break", entry: `dbMirror: "https://mirror.example.org/a\nScriptedUpdates no"`, wantErr: "invalid dbMirror"},
		{name: "a duration that is none", entry: `scanTimeout: soon`, wantErr: "failed to decode clamav scanner config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: clamav.scanner.config.ocm.software/v1alpha1
    `+tc.entry+"\n")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMirrors(t *testing.T) {
	for _, mirror := range []string{
		"database.clamav.net", "mirror", "10.0.0.7:8080", "freshclam.odg.svc.cluster.local:8080",
		"http://mirror.example.org", "https://mirror.example.org:8443/clamav/",
	} {
		t.Run(mirror, func(t *testing.T) {
			require.NoError(t, (&clamavspec.Config{DBMirror: mirror}).Validate())
		})
	}
}

func TestMergeAppliesNoDefaults(t *testing.T) {
	merged := clamavspec.Merge(nil, &clamavspec.Config{CacheDir: "/cache"}, nil)
	require.Equal(t, &clamavspec.Config{Type: configType, CacheDir: "/cache"}, merged)
}
