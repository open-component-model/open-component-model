package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/component-base/metrics/legacyregistry"

	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
)

// TestClientOfTheContract pins what the aggregated API server is: a client of the
// /api/v2 contract. It links the Kubernetes API server library, as the one binary of
// Open Delivery Gear that does, and nothing of the service: not the database driver,
// and none of the packages that read or write the database.
func TestClientOfTheContract(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)

	const odg = "/kubernetes/controller/internal/odg/"
	// What a client needs: the client of the contract with its configuration and
	// identity, and what every process of Open Delivery Gear shares (telemetry, the
	// health listener, the credentials of its configuration).
	allowed := []string{
		odg + "apiclient", odg + "spec/client/", odg + "spec/identity/", odg + "spec/telemetry/",
		odg + "telemetry", odg + "httpserver", odg + "scannerapp/credentialgraph",
	}

	var linksAPIServer bool
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		require.NotContains(t, dependency, "jackc/pgx", "the aggregated API server must stay a client of the contract")
		if strings.HasPrefix(dependency, "k8s"+".io/apiserver/pkg/server") {
			linksAPIServer = true
		}
		if !strings.Contains(dependency, odg) {
			continue
		}
		require.True(t,
			slices.ContainsFunc(allowed, func(prefix string) bool { return strings.Contains(dependency, prefix) }),
			"the aggregated API server links %s: of Open Delivery Gear it may link the client of the contract and what "+
				"every process shares (not the store, the scheduler, the dispatcher, the domain services, the legacy "+
				"routes or the importer)", dependency)
	}
	require.True(t, linksAPIServer, "the aggregated API server is built on the Kubernetes API server library")
}

func writeConfig(t *testing.T, entries string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("type: generic.config.ocm.software/v1\nconfigurations:\n"+entries), 0o600))
	return path
}

func TestLoadConfig(t *testing.T) {
	t.Run("the configuration types of the binary", func(t *testing.T) {
		r := require.New(t)
		client := writeConfig(t, `
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://odg:80
    clusterID: prod
    apiserver:
      bindAddress: ":9443"
  - type: telemetry.config.ocm.software
    serviceName: kubectl-view
`)
		secret := writeConfig(t, `
  - type: credentials.config.ocm.software
  - type: http.config.ocm.software/v1alpha1
`)
		cfg, err := loadConfig([]string{client, secret})
		r.NoError(err)
		r.Len(cfg.Configurations, 4)

		clientConfig, err := clientv1alpha1.LookupConfig(cfg)
		r.NoError(err)
		r.Equal("prod", clientConfig.ClusterID)
		r.Equal(":9443", clientConfig.APIServer.BindAddress)
		r.Equal(clientv1alpha1.DefaultAPIServerHealthBindAddress, clientConfig.APIServer.HealthBindAddress)
		r.False(clientConfig.APIServer.TLS.Enabled())
	})

	t.Run("a type the binary does not read is refused", func(t *testing.T) {
		_, err := loadConfig([]string{writeConfig(t, "  - type: odg.config.ocm.software/v1alpha1\n")})
		require.ErrorContains(t, err, "odg.config.ocm.software/v1alpha1")
	})

	t.Run("a configuration file is required", func(t *testing.T) {
		_, err := loadConfig(nil)
		require.ErrorContains(t, err, "--ocm-config <file> is required")
		_, err = loadConfig([]string{""})
		require.ErrorContains(t, err, "the path is empty")
		_, err = loadConfig([]string{filepath.Join(t.TempDir(), "missing.yaml")})
		require.Error(t, err)
	})
}

func TestCommand(t *testing.T) {
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		var output strings.Builder
		command := newCommand()
		command.SetArgs(args)
		command.SetOut(&output)
		command.SetErr(&output)
		err := command.ExecuteContext(t.Context())
		return output.String(), err
	}

	t.Run("help names the one flag", func(t *testing.T) {
		output, err := run(t, "--help")
		require.NoError(t, err)
		assert.Contains(t, output, "--ocm-config")
		assert.Equal(t, 1, strings.Count(output, "\n      --"), "no flag besides --ocm-config:\n%s", output)
	})

	t.Run("anything else on the command line is refused", func(t *testing.T) {
		_, err := run(t, "serve")
		require.Error(t, err)
		_, err = run(t, "--kubeconfig", "x")
		require.Error(t, err)
		_, err = run(t)
		require.ErrorContains(t, err, "--ocm-config <file> is required")
	})

	t.Run("the service has to be configured", func(t *testing.T) {
		_, err := run(t, "--ocm-config", writeConfig(t, "  - type: telemetry.config.ocm.software\n"))
		require.ErrorIs(t, err, clientv1alpha1.ErrNotConfigured)
	})

	t.Run("outside a cluster the server does not start", func(t *testing.T) {
		// Not the pod of a cluster, wherever the test runs.
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		// The address is taken when the server is built; any free one will do.
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())

		tokenFile := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("projected-value\n"), 0o600))
		_, err = run(t, "--ocm-config", writeConfig(t, `
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://odg.example:80
    clusterID: prod
    apiserver:
      bindAddress: "`+address+`"
      healthBindAddress: "127.0.0.1:0"
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: ODG
          hostname: odg.example
          port: "80"
        credentials:
          - type: Credentials/v1
            properties:
              bearerTokenFile: `+tokenFile+`
`))
		// Everything of the configuration was accepted: what is missing is the
		// kube-apiserver to delegate authentication to.
		require.ErrorContains(t, err, "delegated authentication")
	})
}

func TestHealthHandler(t *testing.T) {
	registry := prometheus.NewRegistry()
	own := prometheus.NewCounter(prometheus.CounterOpts{Name: "odg_apiserver_test_total", Help: "A metric of the process itself."})
	registry.MustRegister(own)
	own.Inc()

	var ready atomic.Bool
	server := httptest.NewServer(healthHandler(prometheus.Gatherers{registry, legacyregistry.DefaultGatherer}, &ready))
	t.Cleanup(server.Close)
	get := func(t *testing.T, path string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		require.NoError(t, err)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(body)
	}

	status, _ := get(t, "/healthz")
	assert.Equal(t, http.StatusOK, status)
	status, body := get(t, "/ready")
	assert.Equal(t, http.StatusServiceUnavailable, status, "before the API is served")
	assert.Contains(t, body, "not ready")
	ready.Store(true)
	status, _ = get(t, "/ready")
	assert.Equal(t, http.StatusOK, status)

	status, body = get(t, "/metrics")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "odg_apiserver_test_total 1", "the metrics of the process")
	assert.Contains(t, body, "go_goroutines", "the metrics of the API server library")

	status, _ = get(t, "/api/v2/scanners")
	assert.Equal(t, http.StatusNotFound, status, "the health listener serves nothing else")
}
