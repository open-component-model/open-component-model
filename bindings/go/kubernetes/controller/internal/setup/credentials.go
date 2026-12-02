package setup

import (
	"context"

	"github.com/go-logr/logr"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
)

// CredentialGraphOptions configures credential graph initialization.
type CredentialGraphOptions struct {
	PluginManager *manager.PluginManager
	Logger        *logr.Logger
}

// NewCredentialGraph creates a credential graph from the given configuration.
// The graph resolves credentials based on consumer identities using configured repositories.
func NewCredentialGraph(ctx context.Context, config *genericv1.Config, opts CredentialGraphOptions) (credentials.Resolver, error) {
	return ocmplugins.NewCredentialGraph(ctx, config, opts.PluginManager)
}
