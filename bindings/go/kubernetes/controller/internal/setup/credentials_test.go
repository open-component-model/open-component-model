package setup_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// The credential graph error ends up in controller status conditions and events,
// so it must name the credential type but never its content.
func TestNewCredentialGraphErrorDoesNotLeakCredential(t *testing.T) {
	r := require.New(t)

	const secret = "S3CR3T-canary"
	cfg := &genericv1.Config{
		Type: runtime.NewVersionedType(genericv1.ConfigType, genericv1.ConfigTypeV1),
		Configurations: []*runtime.Raw{{
			Type: runtime.NewUnversionedType("credentials.config.ocm.software"),
			Data: []byte(`{"type":"credentials.config.ocm.software","consumers":[{` +
				`"identity":{"type":"OCIRepository","hostname":"ghcr.io"},` +
				`"credentials":[{"type":"HashiCorpVault/v1","serverURL":"https://vault","secretId":"` + secret + `"}]}]}`),
		}},
	}

	_, err := setup.NewCredentialGraph(t.Context(), cfg, setup.CredentialGraphOptions{
		PluginManager: manager.NewPluginManager(t.Context()),
	})
	r.Error(err)
	r.Contains(err.Error(), "HashiCorpVault/v1")
	r.NotContains(err.Error(), secret)
}

func TestNewCredentialGraphResolvesCanonicalizedConsumerIdentities(t *testing.T) {
	ctx := t.Context()

	cfg := &genericv1.Config{
		Type: runtime.NewVersionedType(genericv1.ConfigType, genericv1.ConfigTypeV1),
		Configurations: []*runtime.Raw{{
			Type: runtime.NewUnversionedType("credentials.config.ocm.software"),
			Data: []byte(`{"type":"credentials.config.ocm.software","consumers":[` +
				`{"identity":{"type":"HelmChartRepository/v1","hostname":"charts.example.com","path":"stable"},` +
				`"credentials":[{"type":"HelmHTTPCredentials/v1","username":"helm-user","password":"helm-token"}]},` +
				`{"identity":{"type":"RSA/v1","signature":"default"},` +
				`"credentials":[{"type":"Credentials/v1","properties":{"public_key_pem":"rsa-pub"}}]},` +
				`{"identity":{"type":"GPG","signature":"default"},` +
				`"credentials":[{"type":"Credentials/v1","properties":{"public_key":"gpg-pub"}}]}` +
				`]}`),
		}},
	}

	pm, err := setup.NewPluginManager(ctx, cfg, slog.Default(), setup.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = pm.Shutdown(t.Context())
	})

	graph, err := setup.NewCredentialGraph(ctx, cfg, setup.CredentialGraphOptions{
		PluginManager: pm,
	})
	require.NoError(t, err)

	t.Run("HelmChartRepository/v1 matches HelmChartRepository lookup", func(t *testing.T) {
		r := require.New(t)
		resolved, err := graph.Resolve(ctx, runtime.Identity{
			runtime.IdentityAttributeType:     "HelmChartRepository",
			runtime.IdentityAttributeHostname: "charts.example.com",
			runtime.IdentityAttributePath:     "stable",
		})
		r.NoError(err)

		creds, ok := resolved.(*helmcredsv1.HelmHTTPCredentials)
		r.True(ok, "expected *HelmHTTPCredentials, got %T", resolved)
		r.Equal("helm-user", creds.Username)
		r.Equal("helm-token", creds.Password)
	})

	t.Run("RSA/v1 matches RSA/v1alpha1 lookup", func(t *testing.T) {
		r := require.New(t)
		resolved, err := graph.Resolve(ctx, runtime.Identity{
			runtime.IdentityAttributeType: "RSA/v1alpha1",
			"signature":                   "default",
		})
		r.NoError(err)

		creds, ok := resolved.(*credentialsv1.DirectCredentials)
		r.True(ok, "expected *DirectCredentials, got %T", resolved)
		r.Equal("rsa-pub", creds.Properties["public_key_pem"])
	})

	t.Run("GPG matches GPG/v1alpha1 lookup", func(t *testing.T) {
		r := require.New(t)
		resolved, err := graph.Resolve(ctx, runtime.Identity{
			runtime.IdentityAttributeType: "GPG/v1alpha1",
			"signature":                   "default",
		})
		r.NoError(err)

		creds, ok := resolved.(*credentialsv1.DirectCredentials)
		r.True(ok, "expected *DirectCredentials, got %T", resolved)
		r.Equal("gpg-pub", creds.Properties["public_key"])
	})
}
