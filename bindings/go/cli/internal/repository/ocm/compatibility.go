package ocm

import (
	"context"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// RepositoryResolverOption configures [NewComponentRepositoryResolver].
type RepositoryResolverOption = bootstrap.ResolverOption

// NewComponentRepositoryResolver creates a provider that resolves and returns
// the appropriate repository for a given component name.
func NewComponentRepositoryResolver(
	ctx context.Context,
	repoProvider repository.ComponentVersionRepositoryProvider,
	credentialGraph credentials.Resolver,
	opts ...RepositoryResolverOption,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	return bootstrap.NewComponentVersionRepositoryResolver(ctx, repoProvider, credentialGraph, opts...)
}

// WithConfig sets the configuration containing resolver definitions.
func WithConfig(config *genericv1.Config) RepositoryResolverOption {
	return bootstrap.WithResolverConfig(config)
}

// WithRepository sets the repository specification.
func WithRepository(repo runtime.Typed) RepositoryResolverOption {
	return bootstrap.WithRepository(repo)
}

// WithComponentPatterns sets the component name patterns for high-priority resolvers.
func WithComponentPatterns(patterns []string) RepositoryResolverOption {
	return bootstrap.WithComponentPatterns(patterns)
}

// WithComponentRef sets the repository and component pattern from a component reference.
func WithComponentRef(ref *compref.Ref) RepositoryResolverOption {
	return bootstrap.WithComponentRef(ref)
}

// NewComponentVersionRepositoryForComponentProvider creates a provider based on the provided
// component reference and configuration.
func NewComponentVersionRepositoryForComponentProvider(
	ctx context.Context,
	repoProvider repository.ComponentVersionRepositoryProvider,
	credentialGraph credentials.Resolver,
	config *genericv1.Config,
	ref *compref.Ref,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	return bootstrap.NewComponentVersionRepositoryResolver(
		ctx,
		repoProvider,
		credentialGraph,
		bootstrap.WithResolverConfig(config),
		bootstrap.WithComponentRef(ref),
	)
}
