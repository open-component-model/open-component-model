package bootstrap

import (
	"context"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	versioningspec "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type resolverOptions struct {
	config            *genericv1.Config
	repository        runtime.Typed
	componentPatterns []string
}

// ResolverOption configures [NewComponentVersionRepositoryResolver] and
// [Instance.NewComponentVersionRepositoryResolver].
type ResolverOption func(*resolverOptions)

// WithResolverConfig overrides the central configuration used to extract
// repository resolvers and versioning schemes. Passing nil disables
// configuration-based resolvers for this call.
func WithResolverConfig(cfg *genericv1.Config) ResolverOption {
	return func(o *resolverOptions) {
		o.config = cfg
	}
}

// WithRepository sets the base repository specification.
func WithRepository(repo runtime.Typed) ResolverOption {
	return func(o *resolverOptions) {
		o.repository = repo
	}
}

// WithComponentPatterns sets component name patterns for high-priority
// resolvers.
func WithComponentPatterns(patterns []string) ResolverOption {
	return func(o *resolverOptions) {
		o.componentPatterns = patterns
	}
}

// WithComponentRef sets the repository and (when non-empty) component pattern
// from a parsed component reference.
func WithComponentRef(ref *compref.Ref) ResolverOption {
	return func(o *resolverOptions) {
		if ref == nil {
			return
		}
		o.repository = ref.Repository
		if ref.Component != "" {
			o.componentPatterns = []string{ref.Component}
		}
	}
}

// ComponentVersionRepositoryResolver creates a repository resolver honoring the
// instance's configured repository resolvers, versioning schemes, credentials,
// and the optional component reference.
//
// Pass nil for ref to resolve solely from the instance's OCM configuration.
func (i *Instance) ComponentVersionRepositoryResolver(
	ctx context.Context,
	ref *compref.Ref,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	return i.NewComponentVersionRepositoryResolver(ctx, WithComponentRef(ref))
}

// NewComponentVersionRepositoryResolver creates a repository resolver using the
// instance's plugin manager, credential graph, and configuration, customized by
// opts.
func (i *Instance) NewComponentVersionRepositoryResolver(
	ctx context.Context,
	opts ...ResolverOption,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	allOpts := make([]ResolverOption, 0, len(opts)+1)
	allOpts = append(allOpts, WithResolverConfig(i.config))
	allOpts = append(allOpts, opts...)
	return NewComponentVersionRepositoryResolver(
		ctx,
		i.pluginManager.ComponentVersionRepositoryRegistry,
		i.credentials,
		allOpts...,
	)
}

// NewComponentVersionRepositoryResolver creates a component version repository
// resolver backed by repoProvider and credentialGraph, honoring any path
// matcher or fallback resolvers and versioning schemes in the configured
// central OCM config.
func NewComponentVersionRepositoryResolver(
	ctx context.Context,
	repoProvider repository.ComponentVersionRepositoryProvider,
	credentialGraph credentials.Resolver,
	opts ...ResolverOption,
) (resolvers.ComponentVersionRepositoryResolver, error) {
	o := &resolverOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	fallbackResolvers, pathMatchers, err := resolvers.ExtractResolvers(o.config, ocirepository.Scheme)
	if err != nil {
		return nil, err
	}

	registry, err := versioningspec.RegistryFromConfig(o.config)
	if err != nil {
		return nil, err
	}

	providerOpts := resolvers.Options{
		RepoProvider:       repoProvider,
		CredentialGraph:    credentialGraph,
		PathMatchers:       pathMatchers,
		FallbackResolvers:  fallbackResolvers,
		ComponentPatterns:  o.componentPatterns,
		VersioningRegistry: registry,
	}

	return resolvers.New(ctx, providerOpts, o.repository)
}
