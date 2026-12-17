package setup_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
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
