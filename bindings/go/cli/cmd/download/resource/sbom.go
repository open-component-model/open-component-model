package resource

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/download/shared"
	"ocm.software/open-component-model/bindings/go/cli/internal/sbom"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// downloadContext defines all the items needed to fetch the SBOM.
type downloadContext struct {
	pluginManager   *manager.PluginManager
	credentialGraph credentials.Resolver
	logger          *slog.Logger
	repo            repository.ComponentVersionRepository
	descriptor      *descriptor.Descriptor
	resource        *descriptor.Resource
	output          string
	identity        runtime.Identity
}

// downloadSBOMs writes every SBOM describing the resource into a directory, one file
// each, and prints the paths written so they can be piped into a scanner.
func downloadSBOMs(cmd *cobra.Command, dc downloadContext) error {
	ctx := cmd.Context()

	dc.logger.Warn("--sbom is experimental: the set of SBOMs discovered, the layout written and the flags themselves may change in a future release")

	discovered, err := shared.DiscoverSBOMs(ctx, dc.pluginManager, dc.credentialGraph, dc.logger,
		dc.repo, dc.descriptor, dc.resource, repository.WithAllSBOMPlatforms())
	if err != nil {
		return err
	}

	directory := dc.output
	if directory == "" {
		directory = sbom.Directory(dc.identity)
	}

	written, err := sbom.Write(discovered, directory)
	if err != nil {
		return err
	}

	dc.logger.Info("wrote discovered sboms",
		slog.String("resource", dc.resource.ToIdentity().String()),
		slog.String("directory", directory),
		slog.Int("documents", len(written)))

	for _, path := range written {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), path); err != nil {
			return fmt.Errorf("writing sbom output paths failed: %w", err)
		}
	}

	return nil
}
