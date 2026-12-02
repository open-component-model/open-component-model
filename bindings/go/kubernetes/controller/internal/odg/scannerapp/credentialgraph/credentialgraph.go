// Package credentialgraph gives a scanner driver that has a secret to look up (an API
// token, for example) the credential graph of its OCM configuration.
//
// It is a package of its own because of what it links: the credential graph is built by
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins,
// the package of the built-in OCM plugins. It is free of Kubernetes, but a scanner
// binary without secrets (Trivy) has no use for it; such a binary does not import this
// package.
package credentialgraph

import (
	"context"
	"fmt"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/credentialtyperepository"
)

// New returns the credential graph of the credentials.config entries in cfg, which is
// the configuration of [scannerapp.BuildContext].
//
// identityTypes are the providers of the consumer identity types the driver resolves.
// With its type registered, a configured identity may be spelled with or without
// version, and the driver resolves with the unversioned type.
//
// The graph knows the credentials written into the configuration. It has no credential
// repository plugins (a docker config, for example): a scanner process has no use for
// registry credentials.
func New(ctx context.Context, cfg *genericv1.Config, identityTypes ...credentialtyperepository.BuiltinCredentialTypeSchemeProviderPlugin) (credentials.Resolver, error) {
	plugins := manager.NewPluginManager(ctx)
	for _, provider := range identityTypes {
		if err := plugins.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(provider); err != nil {
			return nil, fmt.Errorf("register credential types: %w", err)
		}
	}
	return ocmplugins.NewCredentialGraph(ctx, cfg, plugins)
}
