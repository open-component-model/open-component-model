package setup

import (
	"context"
	"fmt"
	"log/slog"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	helmdigest "ocm.software/open-component-model/bindings/go/helm/digest"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	ocicache "ocm.software/open-component-model/bindings/go/oci/cache"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
)

// creator controller user-agent.
const creator = "ocm.software/open-component-model/bindings/go/kubernetes/controller"

// PluginOptions since TempDir is dependent on the Pod and mounted temp folder
// we set it separately from the ocm config. Also, filesystem config is not allowed.
type PluginOptions struct {
	// TempDir used to write temporary files into.
	TempDir string
	// BlobCache is the OCI blob cache shared by every plugin manager of the process.
	BlobCache *ocicache.BlobCache
}

// PluginOption configures [NewPluginManager].
type PluginOption func(*PluginOptions)

// WithTempDir sets the root for ephemeral files written by plugins.
func WithTempDir(dir string) PluginOption {
	return func(o *PluginOptions) {
		o.TempDir = dir
	}
}

// WithBlobCache shares the OCI blob cache between plugin managers. Without it, OCI caching is disabled,
// because the cache owns its directory and per-request plugin managers must not each build their own.
func WithBlobCache(bc *ocicache.BlobCache) PluginOption {
	return func(o *PluginOptions) {
		o.BlobCache = bc
	}
}

// NewBlobCache creates the blob cache to pass to [WithBlobCache]. There is no reference cache:
// it never serves tag lookups from cache, and those are what the controller resolves.
// A nil cfg uses the cache defaults.
func NewBlobCache(tempDir string, cfg *ocicachev1alpha1.Config) (*ocicache.BlobCache, error) {
	return ocmplugins.NewBlobCache(tempDir, cfg)
}

// NewPluginManager build a per-request plugin manager: the plugins of [ocmplugins.NewPluginManager],
// which every binary below kubernetes/controller shares, and the Helm digest processor. That one is
// added here because it links Helm's client stack, and with it the Kubernetes client, which only the
// controller is to carry.
func NewPluginManager(ctx context.Context, cfg *genericv1.Config, logger *slog.Logger, opts ...PluginOption) (*manager.PluginManager, error) {
	options := &PluginOptions{}
	for _, opt := range opts {
		opt(options)
	}

	httpCfg, err := httpv1alpha1.LookupConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to look up http configuration: %w", err)
	}

	pm, err := ocmplugins.NewPluginManager(ctx, cfg, logger,
		ocmplugins.WithTempDir(options.TempDir),
		ocmplugins.WithBlobCache(options.BlobCache),
		ocmplugins.WithUserAgent(creator),
	)
	if err != nil {
		return nil, err
	}

	helmDigestProcessor := helmdigest.NewDigestProcessor(options.TempDir, helmdigest.WithHTTPConfig(httpCfg))

	if err := pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(helmDigestProcessor); err != nil {
		return nil, fmt.Errorf("failed to register internal plugins: %w", err)
	}
	if err := pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(helmDigestProcessor); err != nil {
		return nil, fmt.Errorf("failed to register credential types: %w", err)
	}

	return pm, nil
}
