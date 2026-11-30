package shared

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/log"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/descriptor/v2"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/sbom"
)

// GetContextItems extracts common dependencies from cobra command
func GetContextItems(cmd *cobra.Command) (*manager.PluginManager, credentials.Resolver, *slog.Logger, error) {
	pluginManager := ocmctx.FromContext(cmd.Context()).PluginManager()
	if pluginManager == nil {
		return nil, nil, nil, fmt.Errorf("could not retrieve plugin manager from context")
	}

	credentialGraph := ocmctx.FromContext(cmd.Context()).CredentialGraph()
	if credentialGraph == nil {
		return nil, nil, nil, fmt.Errorf("could not retrieve credential graph from context")
	}

	logger, err := log.GetBaseLogger(cmd)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("could not retrieve logger: %w", err)
	}

	return pluginManager, credentialGraph, logger, nil
}

// DownloadResourceData downloads the content of res, a resource of desc, read through repo.
//
// The content is bound to the digest of res: resource repositories verify what they download
// against the resource they are handed, and local resources are bound by
// [repository.GetLocalResource].
func DownloadResourceData(ctx context.Context, pluginManager *manager.PluginManager, credentialGraph credentials.Resolver, desc *descriptor.Descriptor, repo repository.ComponentVersionRepository, res *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	access := res.GetAccess()
	if v2.IsLocalBlob(access) || ociaccess.IsRelativeOCIReference(access) {
		return repository.GetLocalResource(ctx, repo, desc.Component.Name, desc.Component.Version, res)
	}

	if access == nil {
		return nil, fmt.Errorf("access was empty for resource %s", res.Name)
	}
	plugin, err := pluginManager.ResourcePluginRegistry.GetResourcePlugin(ctx, access)
	if err != nil {
		return nil, fmt.Errorf("getting resource plugin for access %q failed: %w", access.GetType(), err)
	}
	var creds runtime.Typed
	if credIdentity, err := plugin.GetResourceCredentialConsumerIdentity(ctx, res); err == nil {
		if creds, err = credentialGraph.Resolve(ctx, credIdentity); err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return nil, fmt.Errorf("getting credentials for resource %q failed: %w", res.Name, err)
		}
	}
	return plugin.DownloadResource(ctx, res, creds)
}

// DiscoverSBOMs returns the SBOMs describing res, a resource of desc read through repo:
// those of resources of the component version that declare to describe it, else those
// attached to its artifact (see [sbom.Discover]). opts say which SBOMs are wanted, for
// example [repository.WithAllSBOMPlatforms].
//
// The error matches [sbom.ErrNoSBOM] when nothing describes the resource.
func DiscoverSBOMs(ctx context.Context, pluginManager *manager.PluginManager, credentialGraph credentials.Resolver, logger *slog.Logger,
	repo repository.ComponentVersionRepository, desc *descriptor.Descriptor, res *descriptor.Resource,
	opts ...repository.SBOMOption,
) ([]repository.SBOM, error) {
	// A repository that stores the artifact itself is asked first; not every one can.
	localSBOMDiscoverer, _ := repo.(repository.LocalSBOMDiscoverer)

	return sbom.Discover(ctx, sbom.Request{
		Descriptor:    desc,
		Resource:      res,
		PluginManager: pluginManager,
		Credentials:   credentialGraph,
		Logger:        logger,
		Download: func(ctx context.Context, res *descriptor.Resource, _ runtime.Identity) (blob.ReadOnlyBlob, error) {
			return DownloadResourceData(ctx, pluginManager, credentialGraph, desc, repo, res)
		},
		DiscoverLocal: localSBOMDiscoverer,
		Options:       opts,
	})
}

// SaveBlobToFile writes blob data to file with directory creation
func SaveBlobToFile(data blob.ReadOnlyBlob, outputPath string) error {
	// Ensure output directory exists
	outputDir := filepath.Dir(outputPath)
	if outputDir != "." && outputDir != "" {
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			return fmt.Errorf("creating output directory %q failed: %w", outputDir, err)
		}
	}

	if err := filesystem.CopyBlobToOSPath(data, outputPath); err != nil {
		return fmt.Errorf("writing resource to %q failed: %w", outputPath, err)
	}
	return nil
}
