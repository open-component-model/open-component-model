package ocmplugins_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	helmcredentialsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// helmCredentials is a credentials.config entry with a credential of the helm binding,
// as an OCM configuration written for the controller may hold one.
const helmCredentials = `  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: HelmChartRepository/v1
          hostname: charts.example.org
        credentials:
          - type: HelmHTTPCredentials/v1
            certFile: /etc/tls/client.crt
            keyFile: /etc/tls/client.key
      - identity:
          type: Example/v1
          hostname: example.org
        credentials:
          - type: Credentials/v1
            properties:
              tenant: blue
`

func TestNewCredentialGraph(t *testing.T) {
	t.Run("a plugin manager is required", func(t *testing.T) {
		_, err := ocmplugins.NewCredentialGraph(t.Context(), nil, nil)
		require.ErrorContains(t, err, "plugin manager is required")
	})

	t.Run("without credentials configuration nothing is found", func(t *testing.T) {
		graph, err := ocmplugins.NewCredentialGraph(t.Context(), nil, newPluginManager(t, nil))
		require.NoError(t, err)
		_, err = graph.Resolve(t.Context(), ocmruntime.Identity{"type": "Example/v1", "hostname": "example.org"})
		require.ErrorIs(t, err, credentials.ErrNotFound)
	})

	t.Run("credentials of the configuration", func(t *testing.T) {
		cfg := configuration(t, helmCredentials)
		graph, err := ocmplugins.NewCredentialGraph(t.Context(), cfg, newPluginManager(t, cfg))
		require.NoError(t, err)

		resolved, err := graph.Resolve(t.Context(), ocmruntime.Identity{"type": "Example/v1", "hostname": "example.org"})
		require.NoError(t, err)
		direct, ok := resolved.(*credentialsv1.DirectCredentials)
		require.True(t, ok, "got %T", resolved)
		require.Equal(t, map[string]string{"tenant": "blue"}, direct.Properties)
	})

	// The Helm plugins are not registered here (they link the Kubernetes client), but
	// one OCM configuration serves the controller and the service: a credential of the
	// helm binding in it must not keep the service from starting.
	t.Run("a credential of the helm binding is known", func(t *testing.T) {
		cfg := configuration(t, helmCredentials)
		graph, err := ocmplugins.NewCredentialGraph(t.Context(), cfg, newPluginManager(t, cfg))
		require.NoError(t, err)

		resolved, err := graph.Resolve(t.Context(), ocmruntime.Identity{"type": "HelmChartRepository/v1", "hostname": "charts.example.org"})
		require.NoError(t, err)
		helm, ok := resolved.(*helmcredentialsv1.HelmHTTPCredentials)
		require.True(t, ok, "got %T", resolved)
		require.Equal(t, "/etc/tls/client.crt", helm.CertFile)
	})

	t.Run("a credential type nobody registered fails the graph", func(t *testing.T) {
		_, err := ocmplugins.NewCredentialGraph(t.Context(), configuration(t, helmCredentials), manager.NewPluginManager(t.Context()))
		require.ErrorContains(t, err, "HelmHTTPCredentials")
	})
}
