package oci

import (
	"errors"
	"log/slog"

	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/cache"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ocires "ocm.software/open-component-model/bindings/go/oci/repository/resource"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/transformer"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/blobtransformer"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/componentlister"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/componentversionrepository"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/credentialtyperepository"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/digestprocessor"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/resource"
)

const creator = "Builtin OCI Repository Plugin"

func Register(
	compverRegistry *componentversionrepository.RepositoryRegistry,
	resRegistry *resource.ResourceRegistry,
	digRegistry *digestprocessor.RepositoryRegistry,
	blobTransformerRegistry *blobtransformer.Registry,
	compListRegistry *componentlister.ComponentListerRegistry,
	credTypeRegistry *credentialtyperepository.CredentialTypeRegistry,
	filesystemConfig *filesystemv1alpha1.Config,
	httpConfig *httpv1alpha1.Config,
	cacheConfig *ocicachev1alpha1.Config,
	logger *slog.Logger,
	userAgent string,
) error {
	if userAgent == "" {
		userAgent = creator
	}
	var tempDir string
	if filesystemConfig != nil && filesystemConfig.TempFolder != nil {
		tempDir = *filesystemConfig.TempFolder
	}
	CachingComponentVersionRepositoryProvider := provider.NewComponentVersionRepositoryProvider(
		provider.WithTempDir(tempDir),
		provider.WithUserAgent(userAgent),
		provider.WithHTTPConfig(httpConfig),
		provider.WithBlobCacheOptions(&cache.Options{}),
		provider.WithReferenceCacheOptions(&cache.Options{}),
		provider.WithOCICacheConfig(cacheConfig),
	)

	resourceRepoPlugin := ocires.NewResourceRepository(
		filesystemConfig,
		ocires.WithUserAgent(userAgent),
		ocires.WithHTTPConfig(httpConfig),
	)
	ociBlobTransformerPlugin := transformer.New(logger)

	return errors.Join(
		compverRegistry.RegisterInternalComponentVersionRepositoryPlugin(
			CachingComponentVersionRepositoryProvider,
		),
		resRegistry.RegisterInternalResourcePlugin(
			resourceRepoPlugin,
		),
		digRegistry.RegisterInternalDigestProcessorPlugin(
			resourceRepoPlugin,
		),
		credTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(
			resourceRepoPlugin,
		),
		blobTransformerRegistry.RegisterInternalBlobTransformerPlugin(
			ociBlobTransformerPlugin,
		),
		compListRegistry.RegisterInternalComponentListerPlugin(
			&CTFComponentListerPlugin{},
		),
	)
}
