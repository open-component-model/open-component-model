package ocmplugins

import (
	"context"
	"fmt"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsConfig "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// NewCredentialGraph creates a credential graph from the credentials.config.ocm.software of config.
// The graph resolves credentials based on consumer identities, using the credential repositories and
// the credential and consumer identity types registered with the plugin manager.
func NewCredentialGraph(ctx context.Context, config *genericv1.Config, pm *manager.PluginManager) (credentials.Resolver, error) {
	if pm == nil {
		return nil, fmt.Errorf("plugin manager is required for credential graph")
	}

	credCfg, err := credentialsConfig.LookupCredentialConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to extract credential configuration: %w", err)
	}
	if credCfg == nil {
		credCfg = &credentialsConfig.Config{}
	}

	credOpts := credentials.Options{
		RepositoryPluginProvider: pm.CredentialRepositoryRegistry,
		CredentialPluginProvider: credentials.GetCredentialPluginFn(
			// TODO: Implement credential plugins when available
			func(ctx context.Context, typed runtime.Typed) (credentials.CredentialPlugin, error) {
				return nil, fmt.Errorf("no credential plugin found for type %s", typed)
			},
		),
		CredentialRepositoryTypeScheme: pm.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   pm.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	}

	graph, err := credentials.ToGraph(ctx, credCfg, credOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to create credential graph: %w", err)
	}

	return graph, nil
}
