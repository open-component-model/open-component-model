package main

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

func config(t *testing.T, entries string) *genericv1.Config {
	t.Helper()
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(
		"type: generic.config.ocm.software/v1\nconfigurations:\n"+entries), &cfg))
	return &cfg
}

// scannerEntry is a scanner configuration for the BDBA server at the given URL.
func scannerEntry(url, settings string) string {
	return fmt.Sprintf("  - type: bdba.scanner.config.ocm.software/v1alpha1\n    url: %s\n%s", url, settings)
}

// credentialsEntry is a credentials configuration with one consumer.
func credentialsEntry(identity, property, value string) string {
	return fmt.Sprintf(`
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity: %s
        credentials:
          - type: Credentials/v1
            properties: {%s: %q}
`, identity, property, value)
}

func buildContext(t *testing.T, cfg *genericv1.Config) scannerapp.BuildContext {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return scannerapp.BuildContext{Config: cfg, HTTPClient: &http.Client{Transport: transport}, TempDir: t.TempDir()}
}

func TestBuild(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(bdbatest.Component{
		Name: "zlib", Version: "1.2.11", Licenses: []string{"Zlib"},
		Vulnerabilities: []bdbatest.Vulnerability{{CVE: "CVE-2018-25032", CVSS3: 7.5}},
	})
	host := strings.TrimPrefix(fake.URL, "http://")
	forServer := fmt.Sprintf("{type: BDBA/v1, hostname: %s, port: %q}", host[:strings.LastIndex(host, ":")], host[strings.LastIndex(host, ":")+1:])
	group := fmt.Sprintf("    group: %d\n", fake.Group)

	t.Run("the scanner connects in the background and scans with the token of the configuration", func(t *testing.T) {
		built, err := build(t.Context(), buildContext(t, config(t,
			scannerEntry(fake.URL, group+"    pollInterval: 1ms\n")+credentialsEntry(forServer, "apiToken", fake.APIToken))))
		require.NoError(t, err)
		require.Equal(t, scannerapp.ServerConfig{BindAddress: ":8080", MaxConcurrentScans: 2, ShutdownGrace: 25 * time.Second}, built.Server)
		require.IsType(t, &bdba.Scanner{}, built.Scanner)
		require.NotNil(t, built.Background, "the connection is made and kept in the background")

		_, err = built.Scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, scan.ErrNotReady, "alive at once, ready when bdba has accepted the token")

		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() { ended <- built.Background(ctx) }()
		t.Cleanup(func() {
			stop()
			select {
			case err := <-ended:
				assert.NoError(t, err)
			case <-time.After(30 * time.Second):
				assert.Fail(t, "the background work did not end")
			}
		})
		require.Eventually(t, func() bool {
			declared, err := built.Scanner.Capabilities(t.Context())
			return err == nil && declared.Name == "bdba"
		}, 30*time.Second, time.Millisecond)

		digest := strings.Repeat("ab", 32)
		report, err := built.Scanner.Scan(t.Context(), scan.Request{
			Resource: scan.Resource{Name: "tool", Version: "1.0.0", Type: "executable", Digest: "sha256:" + digest},
			Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("an executable"))}}},
		})
		require.NoError(t, err)
		require.Len(t, report.Results[0].Vulnerabilities, 1)
		require.Len(t, report.Results[0].Other, 1)
		require.Len(t, fake.Products(map[string]string{bdba.CustomDataDigest: digest}), 1)
	})

	t.Run("the configuration is applied", func(t *testing.T) {
		built, err := build(t.Context(), buildContext(t, config(t, scannerEntry(fake.URL, group+`
    server:
      bindAddress: "127.0.0.1:9443"
      tls: { certFile: /etc/tls/tls.crt, keyFile: /etc/tls/tls.key }
      shutdownGrace: 10m
    maxConcurrentScans: 3
`)+credentialsEntry(forServer, "apiToken", fake.APIToken))))
		require.NoError(t, err)
		require.Equal(t, scannerapp.ServerConfig{
			BindAddress:        "127.0.0.1:9443",
			TLS:                &httpserver.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
			MaxConcurrentScans: 3,
			ShutdownGrace:      10 * time.Minute,
		}, built.Server)
	})

	t.Run("without credentials for the server the binary does not start", func(t *testing.T) {
		const server = "https://tools.example.com:8443/bdba"
		elsewhere := "{type: BDBA/v1, hostname: elsewhere.example.com}"
		for name, entries := range map[string]string{
			"no credentials at all":                 scannerEntry(server, group),
			"credentials for another server":        scannerEntry(server, group) + credentialsEntry(elsewhere, "apiToken", "value"),
			"credentials without the token":         scannerEntry(server, group) + credentialsEntry("{type: BDBA/v1, hostname: tools.example.com}", "username", "somebody"),
			"credentials of another kind of server": scannerEntry(server, group) + credentialsEntry("{type: BlackDuck/v1, hostname: tools.example.com}", "apiToken", "value"),
		} {
			_, err := build(t.Context(), buildContext(t, config(t, entries)))
			require.ErrorContains(t, err, "no credentials for BDBA server "+server, name)
			require.ErrorContains(t, err, `{type: BDBA/v1, scheme: https, hostname: tools.example.com, port: "8443", path: bdba}`, "%s: the error names the identity to configure", name)
			require.ErrorContains(t, err, "apiToken", name)
		}
	})

	t.Run("an invalid configuration is an error", func(t *testing.T) {
		_, err := build(t.Context(), buildContext(t, config(t, "")))
		require.ErrorContains(t, err, "invalid bdba scanner config: url is required")

		_, err = build(t.Context(), buildContext(t, config(t, scannerEntry(fake.URL, ""))))
		require.ErrorContains(t, err, "group is required")

		_, err = build(t.Context(), buildContext(t, config(t, scannerEntry(fake.URL, group+"    scanTimeout: 0s\n"))))
		require.ErrorContains(t, err, "scanTimeout")
	})
}

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins that the scanner binary links no Kubernetes package: it is a
// plain HTTP service, and a package of the controller imported on its way would add
// several hundred packages and tens of megabytes to it. Nor does it link the BDBA
// server for tests: only this test file imports that.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "the scanner binary links %s", dependency)
		require.NotContains(t, dependency, "controller-runtime", "the scanner binary links %s", dependency)
		require.NotContains(t, dependency, "/bdbatest", "the scanner binary links %s", dependency)
		require.NotContains(t, dependency, "/scantest", "the scanner binary links %s", dependency)
	}
}
