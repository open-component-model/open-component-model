package main

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/license"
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
		r.Equal(scannerapp.ServerConfig{BindAddress: ":8080", MaxConcurrentScans: 8, ShutdownGrace: 25 * time.Second}, built.Server)
		r.Nil(built.Background, "there is nothing to keep fresh")

		// Ready at once.
		r.IsType(&license.Scanner{}, built.Scanner)
		capabilities, err := built.Scanner.Capabilities(t.Context())
		r.NoError(err)
		r.Equal("license", capabilities.Name)
		r.Equal([]scan.FindingType{scan.FindingTypeLicense}, capabilities.FindingTypes)
	})

	t.Run("the configuration is applied", func(t *testing.T) {
		built, err := build(t.Context(), scannerapp.BuildContext{TempDir: t.TempDir(), Config: config(t, `
  - type: license.scanner.config.ocm.software/v1alpha1
    server:
      bindAddress: "127.0.0.1:9443"
      tls: { certFile: /etc/tls/tls.crt, keyFile: /etc/tls/tls.key }
      shutdownGrace: 10m
    maxConcurrentScans: 3
`)})
		require.NoError(t, err)
		require.Equal(t, scannerapp.ServerConfig{
			BindAddress:        "127.0.0.1:9443",
			TLS:                &httpserver.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
			MaxConcurrentScans: 3,
			ShutdownGrace:      10 * time.Minute,
		}, built.Server)
	})

	t.Run("an invalid configuration is an error", func(t *testing.T) {
		_, err := build(t.Context(), scannerapp.BuildContext{TempDir: t.TempDir(), Config: config(t, `
  - type: license.scanner.config.ocm.software/v1alpha1
    server: { tls: { keyFile: /etc/tls/tls.key } }
`)})
		require.ErrorContains(t, err, "invalid license scanner config")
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
