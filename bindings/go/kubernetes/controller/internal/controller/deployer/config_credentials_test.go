package deployer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/pkg/configuration"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func testCredentialsConfiguration(t *testing.T) *configuration.Configuration {
	t.Helper()
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(`type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: OCIRegistry
          hostname: registry.example.com
        credentials:
          - type: Credentials/v1
            properties:
              registry: example
              tenant: deployer
`), &cfg))
	return &configuration.Configuration{Config: &cfg}
}

func TestConfigCredentials(t *testing.T) {
	t.Run("resolves the credentials the configuration holds for an identity", func(t *testing.T) {
		r := require.New(t)
		creds := newConfigCredentials(testCredentialsConfiguration(t), manager.NewPluginManager(t.Context()))
		r.NotNil(creds)

		resolved, err := creds.Resolve(t.Context(), ocmruntime.Identity{"type": "OCIRegistry", "hostname": "registry.example.com"})
		r.NoError(err)
		direct, ok := resolved.(*credentialsv1.DirectCredentials)
		r.True(ok, "got %T", resolved)
		r.Equal(map[string]string{"registry": "example", "tenant": "deployer"}, direct.Properties)
	})

	t.Run("reports an identity the configuration holds no credentials for as not found", func(t *testing.T) {
		r := require.New(t)
		creds := newConfigCredentials(testCredentialsConfiguration(t), manager.NewPluginManager(t.Context()))

		_, err := creds.Resolve(t.Context(), ocmruntime.Identity{"type": "OCIRegistry", "hostname": "other.example.com"})
		r.ErrorIs(err, credentials.ErrNotFound)
	})

	t.Run("fails when the credential graph cannot be built", func(t *testing.T) {
		r := require.New(t)
		creds := newConfigCredentials(testCredentialsConfiguration(t), nil)

		_, err := creds.Resolve(t.Context(), ocmruntime.Identity{"type": "OCIRegistry", "hostname": "registry.example.com"})
		r.ErrorContains(err, "failed to create credential graph")
		r.NotErrorIs(err, credentials.ErrNotFound, "a broken setup must not be mistaken for anonymous access")
	})

	t.Run("is nil without a configuration, so that access is anonymous", func(t *testing.T) {
		pm := manager.NewPluginManager(t.Context())
		// The interface itself must be nil: download.Resource treats exactly that as "no credentials".
		var none credentials.Resolver
		require.Equal(t, none, newConfigCredentials(nil, pm))
		require.Equal(t, none, newConfigCredentials(&configuration.Configuration{}, pm))
	})
}
