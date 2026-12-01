package builtin

import (
	"fmt"
	"log/slog"

	ocicredentialplugin "ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/credentials/oci"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/git"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/github"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/gpg"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/input/dir"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/input/file"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/input/helm"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/input/utf8"
	ociplugin "ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/oci"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/oidc"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/rsa"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/s3"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/tsa"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin/wget"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	helmdigest "ocm.software/open-component-model/bindings/go/helm/digest"
	helmresource "ocm.software/open-component-model/bindings/go/helm/repository/resource"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
)

// Register wires the builtin plugins into manager and declares every credential type they
// consume, so that a credential graph can be ingested against them. The plugins that need the
// finished graph are registered afterwards by RegisterCredentialAwarePlugins.
func Register(manager *manager.PluginManager, filesystemConfig *filesystemv1alpha1.Config, httpConfig *httpv1alpha1.Config, checksumHTTPConfig *checksumhttpv1alpha1.Config, ociCacheConfig *ocicachev1alpha1.Config, logger *slog.Logger) error {
	if err := ocicredentialplugin.Register(manager.CredentialRepositoryRegistry); err != nil {
		return fmt.Errorf("could not register OCI inbuilt credential plugin: %w", err)
	}

	if err := ociplugin.Register(
		manager.ComponentVersionRepositoryRegistry,
		manager.ResourcePluginRegistry,
		manager.DigestProcessorRegistry,
		manager.BlobTransformerRegistry,
		manager.ComponentListerRegistry,
		manager.CredentialTypeRegistry,
		filesystemConfig,
		httpConfig,
		ociCacheConfig,
		logger,
	); err != nil {
		return fmt.Errorf("could not register OCI inbuilt plugin: %w", err)
	}

	if err := file.Register(manager.InputRegistry, filesystemConfig); err != nil {
		return fmt.Errorf("could not register file input plugin: %w", err)
	}
	if err := utf8.Register(manager.InputRegistry); err != nil {
		return fmt.Errorf("could not register utf8 input plugin: %w", err)
	}
	if err := dir.Register(manager.InputRegistry, filesystemConfig); err != nil {
		return fmt.Errorf("could not register dir input plugin: %w", err)
	}
	if err := helm.Register(manager.InputRegistry, manager.CredentialTypeRegistry, filesystemConfig, httpConfig); err != nil {
		return fmt.Errorf("could not register helm input plugin: %w", err)
	}

	if err := wget.Register(manager.InputRegistry,
		manager.ResourcePluginRegistry,
		manager.DigestProcessorRegistry,
		manager.CredentialTypeRegistry,
		httpConfig,
		checksumHTTPConfig); err != nil {
		return fmt.Errorf("could not register wget inbuilt plugin: %w", err)
	}

	if err := github.RegisterCredentialTypes(manager.CredentialTypeRegistry); err != nil {
		return fmt.Errorf("could not register github credential types: %w", err)
	}

	if err := s3.Register(manager.InputRegistry,
		manager.ResourcePluginRegistry,
		manager.DigestProcessorRegistry,
		manager.CredentialTypeRegistry,
		httpConfig,
		filesystemConfig); err != nil {
		return fmt.Errorf("could not register s3 inbuilt plugin: %w", err)
	}

	if err := git.Register(manager.InputRegistry,
		manager.ResourcePluginRegistry,
		manager.DigestProcessorRegistry,
		manager.CredentialTypeRegistry,
		filesystemConfig,
		httpConfig); err != nil {
		return fmt.Errorf("could not register git inbuilt plugin: %w", err)
	}

	var tempFolder string
	if filesystemConfig.TempFolder != nil {
		tempFolder = *filesystemConfig.TempFolder
	}
	if err := manager.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(
		helmdigest.NewDigestProcessor(tempFolder, helmdigest.WithHTTPConfig(httpConfig)),
	); err != nil {
		return fmt.Errorf("could not register helm digest processor plugin: %w", err)
	}
	if err := rsa.Register(manager.SigningRegistry, manager.CredentialTypeRegistry, filesystemConfig); err != nil {
		return fmt.Errorf("could not register RSA signing plugin: %w", err)
	}
	if err := oidc.Register(manager.SigningRegistry, manager.CredentialTypeRegistry, filesystemConfig); err != nil {
		return fmt.Errorf("could not register Sigstore signing plugin: %w", err)
	}
	if err := oidc.RegisterCredentialPlugin(manager.CredentialPluginRegistry); err != nil {
		return fmt.Errorf("could not register OIDC credential plugin: %w", err)
	}
	if err := gpg.Register(manager.SigningRegistry, manager.CredentialTypeRegistry); err != nil {
		return fmt.Errorf("could not register GPG signing plugin: %w", err)
	}
	if err := tsa.Register(manager.CredentialTypeRegistry); err != nil {
		return fmt.Errorf("could not register TSA credential types: %w", err)
	}

	return nil
}

// RegisterCredentialAwarePlugins wires the builtin plugins whose access can address a host
// beyond the one its consumer identity names, so they need the finished credential graph:
// the GitHub API host an access may override, and the registry a Helm index may resolve a
// chart to. It runs after Register, whose credential types the graph was ingested against.
func RegisterCredentialAwarePlugins(manager *manager.PluginManager, filesystemConfig *filesystemv1alpha1.Config, httpConfig *httpv1alpha1.Config, credentialResolver credentials.Resolver) error {
	if err := github.Register(manager.ResourcePluginRegistry,
		manager.DigestProcessorRegistry,
		httpConfig,
		credentialResolver); err != nil {
		return fmt.Errorf("could not register github inbuilt plugin: %w", err)
	}

	if err := manager.ResourcePluginRegistry.RegisterInternalResourcePlugin(
		helmresource.NewResourceRepository(filesystemConfig,
			helmresource.WithHTTPConfig(httpConfig),
			helmresource.WithCredentialResolver(credentialResolver)),
	); err != nil {
		return fmt.Errorf("could not register helm resource repository plugin: %w", err)
	}

	return nil
}
