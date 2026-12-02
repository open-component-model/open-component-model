package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
)

// TestClientOfTheContract pins what the manager links of Open Delivery Gear: the contract
// of the service, the client built on it and the configuration of that client, and
// nothing of the service itself. The ScanPolicy controller is one more client of
// /api/v2; it reads no database and runs no part of the service.
//
// The telemetry of the service is named for what it links: its OTLP exporters bring
// gRPC, which the service accepts and the manager does not carry.
func TestClientOfTheContract(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)

	const odg = "/kubernetes/controller/internal/odg/"
	allowed := []string{odg + "apiclient", odg + "spec/client/", odg + "spec/identity/"}

	linked := 0
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		for _, forbidden := range []string{"jackc/pgx", "google.golang.org/grpc"} {
			require.NotContains(t, dependency, forbidden, "the manager must stay a client of the contract")
		}
		if !strings.Contains(dependency, odg) {
			continue
		}
		linked++
		require.True(t,
			slices.ContainsFunc(allowed, func(prefix string) bool { return strings.Contains(dependency, prefix) }),
			"the manager links %s: of Open Delivery Gear it may link the client of the contract and its configuration only "+
				"(not the store, the scheduler, the dispatcher, the domain services or the telemetry)", dependency)
	}
	require.Positive(t, linked, "the manager is expected to link the client of the service")
}

// TestScanPolicyClientFromStartupConfig builds the client of the Open Delivery Gear
// service the way the manager does at startup, from the files of --ocm-config: where
// the service is from the client configuration, the token from the startup credentials
// with the identity of the service spelled either way, and the manager's User-Agent.
func TestScanPolicyClientFromStartupConfig(t *testing.T) {
	type seen struct {
		Path, Authorization, UserAgent string
	}
	requests := make(chan seen, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- seen{Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), UserAgent: r.Header.Get("User-Agent")}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"policies":[],"next_page_token":""}`))
	}))
	t.Cleanup(server.Close)
	hostname, port, found := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
	require.True(t, found)

	for name, identityType := range map[string]string{"versioned identity": "ODG/v1", "unversioned identity": "ODG"} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			dir := t.TempDir()
			tokenFile := filepath.Join(dir, "token")
			r.NoError(os.WriteFile(tokenFile, []byte("projected-value\n"), 0o600))

			// The client configuration and the credentials come from two files, as a chart
			// renders them: one from a ConfigMap, one from a Secret.
			clientFile, credentialsFile := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "credentials.yaml")
			r.NoError(os.WriteFile(clientFile, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: `+server.URL+`
    clusterID: prod-eu-1
    controller:
      pollInterval: 10s
`), 0o600))
			r.NoError(os.WriteFile(credentialsFile, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity:
          type: `+identityType+`
          hostname: `+hostname+`
          port: "`+port+`"
        credentials:
          - type: Credentials/v1
            properties:
              bearerTokenFile: `+strconv.Quote(tokenFile)+`
`), 0o600))

			startupConfig, err := setup.LoadStartupConfig(clientFile, credentialsFile)
			r.NoError(err)
			cfg, err := clientv1alpha1.LookupConfig(startupConfig)
			r.NoError(err)
			r.Equal("prod-eu-1", cfg.ClusterID)

			client, err := newScanPolicyClient(t.Context(), startupConfig, cfg, slog.New(slog.DiscardHandler))
			r.NoError(err)
			response, err := client.ListScanPoliciesWithResponse(t.Context(), &odgv2.ListScanPoliciesParams{OriginCluster: &cfg.ClusterID})
			r.NoError(err)
			r.Equal(http.StatusOK, response.StatusCode())
			r.Equal(seen{Path: "/api/v2/scan-policies", Authorization: "Bearer projected-value", UserAgent: scanPolicyUserAgent}, <-requests)
		})
	}

	t.Run("without credentials no token is sent", func(t *testing.T) {
		r := require.New(t)
		path := filepath.Join(t.TempDir(), "config.yaml")
		r.NoError(os.WriteFile(path, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: `+server.URL+`
    clusterID: kind
`), 0o600))

		startupConfig, err := setup.LoadStartupConfig(path)
		r.NoError(err)
		cfg, err := clientv1alpha1.LookupConfig(startupConfig)
		r.NoError(err)

		client, err := newScanPolicyClient(t.Context(), startupConfig, cfg, slog.New(slog.DiscardHandler))
		r.NoError(err)
		_, err = client.ListScanPoliciesWithResponse(t.Context(), nil)
		r.NoError(err)
		r.Equal(seen{Path: "/api/v2/scan-policies", UserAgent: scanPolicyUserAgent}, <-requests)
	})
}

// TestUnusedClientConfig pins what the manager warns about at startup: credentials and
// HTTP settings of the startup configuration are read for the client of the Open
// Delivery Gear service only, so that without the configuration of that client they
// are read by nothing.
func TestUnusedClientConfig(t *testing.T) {
	r := require.New(t)
	r.Empty(unusedClientConfig(nil))

	load := func(body string) []string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		r.NoError(os.WriteFile(path, []byte("type: generic.config.ocm.software/v1\nconfigurations:\n"+body), 0o600))
		startupConfig, err := setup.LoadStartupConfig(path)
		r.NoError(err)
		// The warning is for a configuration without the client.
		_, err = clientv1alpha1.LookupConfig(startupConfig)
		r.ErrorIs(err, clientv1alpha1.ErrNotConfigured)
		return unusedClientConfig(startupConfig)
	}

	r.Empty(load("  - type: oci.cache.config.ocm.software/v1alpha1\n"), "a configuration the manager reads by itself")
	r.Equal([]string{"credentials.config.ocm.software", "http.config.ocm.software"}, load(
		"  - type: credentials.config.ocm.software/v1\n"+
			"  - type: http.config.ocm.software/v1alpha1\n"+
			"  - type: credentials.config.ocm.software\n"+
			"  - type: oci.cache.config.ocm.software/v1alpha1\n"),
		"each type is named once, however it is spelled")
}
