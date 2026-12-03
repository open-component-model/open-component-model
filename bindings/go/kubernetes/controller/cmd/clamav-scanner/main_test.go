package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	"ocm.software/open-component-model/bindings/go/scan/clamav"
)

func config(t *testing.T, entry string) *genericv1.Config {
	t.Helper()
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(
		"type: generic.config.ocm.software/v1\nconfigurations:\n"+entry), &cfg))
	return &cfg
}

func TestBuild(t *testing.T) {
	t.Run("without configuration the defaults apply", func(t *testing.T) {
		r := require.New(t)
		built, err := build(t.Context(), scannerapp.BuildContext{Config: config(t, ""), TempDir: t.TempDir()})
		r.NoError(err)
		r.Equal(scannerapp.ServerConfig{BindAddress: ":8080", MaxConcurrentScans: 2, ShutdownGrace: 25 * time.Second}, built.Server)
		r.NotNil(built.Background, "the signature database is kept fresh in the background")

		// Alive, not ready: nothing has looked at the database yet.
		r.IsType(&clamav.Scanner{}, built.Scanner)
		_, err = built.Scanner.Capabilities(t.Context())
		r.ErrorIs(err, clamav.ErrNotReady)
	})

	t.Run("the configuration is applied", func(t *testing.T) {
		r := require.New(t)
		cacheDir := filepath.Join(t.TempDir(), "cache")
		built, err := build(t.Context(), scannerapp.BuildContext{TempDir: t.TempDir(), Config: config(t, `
  - type: clamav.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: "127.0.0.1:9443"
      tls: { certFile: /etc/tls/tls.crt, keyFile: /etc/tls/tls.key }
      shutdownGrace: 10m
    maxConcurrentScans: 6
    binary: `+filepath.Join(t.TempDir(), "no-clamscan-here")+`
    cacheDir: `+cacheDir+`
`)})
		r.NoError(err)
		r.Equal(scannerapp.ServerConfig{
			BindAddress:        "127.0.0.1:9443",
			TLS:                &httpserver.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
			MaxConcurrentScans: 6,
			ShutdownGrace:      10 * time.Minute,
		}, built.Server)

		// The configured executable is the one that is run: it does not exist, and
		// that ends the background work, and with it the process.
		r.ErrorIs(built.Background(t.Context()), clamav.ErrNoExecutable)
		_, err = os.Stat(cacheDir)
		r.ErrorIs(err, os.ErrNotExist, "nothing was downloaded")
	})

	t.Run("an empty key pair serves without TLS", func(t *testing.T) {
		built, err := build(t.Context(), scannerapp.BuildContext{TempDir: t.TempDir(), Config: config(t, `
  - type: clamav.scanner.config.ocm.software/v1alpha1
    server: { bindAddress: ":8080", tls: { certFile: "", keyFile: "" } }
`)})
		require.NoError(t, err)
		require.Nil(t, built.Server.TLS)
	})

	t.Run("an invalid configuration is an error", func(t *testing.T) {
		_, err := build(t.Context(), scannerapp.BuildContext{TempDir: t.TempDir(), Config: config(t, `
  - type: clamav.scanner.config.ocm.software/v1alpha1
    maxFileSize: 4294967296
`)})
		require.ErrorContains(t, err, "invalid clamav scanner config")
	})
}

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins that the scanner binary links no Kubernetes package: it is a
// plain HTTP service, and a package of the controller imported on its way would add
// several hundred packages and tens of megabytes to it.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "the scanner binary links %s", dependency)
		require.NotContains(t, dependency, "controller-runtime", "the scanner binary links %s", dependency)
	}
}
