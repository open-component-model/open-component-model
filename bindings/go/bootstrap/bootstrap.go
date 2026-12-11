package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/bootstrap/internal/builtin"
	"ocm.software/open-component-model/bindings/go/configuration"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	pluginv2alpha1 "ocm.software/open-component-model/bindings/go/plugin/spec/config/v2alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Instance holds an initialized OCM runtime: central configuration, filesystem
// configuration, plugin manager (builtin + optional external plugins), and
// credential graph.
//
// Call [Instance.Close] when done to shut down any running external plugins.
type Instance struct {
	config           *genericv1.Config
	filesystemConfig *filesystemv1alpha1.Config
	pluginManager    *manager.PluginManager
	credentials      credentials.Resolver
}

// New initializes a complete OCM runtime instance using the given options.
func New(ctx context.Context, opts ...Option) (*Instance, error) {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}

	cfg, err := resolveCentralConfig(ctx, &o)
	if err != nil {
		return nil, err
	}

	fsCfg := resolveFilesystemConfig(ctx, cfg, &o)

	pm, err := initPluginManager(ctx, cfg, fsCfg, &o)
	if err != nil {
		return nil, err
	}

	credGraph, err := initCredentialGraph(ctx, cfg, pm)
	if err != nil {
		_ = pm.Shutdown(ctx)
		return nil, err
	}

	return &Instance{
		config:           cfg,
		filesystemConfig: fsCfg,
		pluginManager:    pm,
		credentials:      credGraph,
	}, nil
}

// Close shuts down the underlying plugin manager and any external plugins it
// started.
func (i *Instance) Close(ctx context.Context) error {
	if i == nil || i.pluginManager == nil {
		return nil
	}
	return i.pluginManager.Shutdown(ctx)
}

// Config returns the effective central OCM configuration.
func (i *Instance) Config() *genericv1.Config {
	if i == nil {
		return nil
	}
	return i.config
}

// FilesystemConfig returns the effective filesystem configuration.
func (i *Instance) FilesystemConfig() *filesystemv1alpha1.Config {
	if i == nil {
		return nil
	}
	return i.filesystemConfig
}

// PluginManager returns the initialized plugin manager with all builtin (and
// any configured external) plugins registered.
func (i *Instance) PluginManager() *manager.PluginManager {
	if i == nil {
		return nil
	}
	return i.pluginManager
}

// Credentials returns the credential graph built from the OCM configuration and
// registered credential plugins.
func (i *Instance) Credentials() credentials.Resolver {
	if i == nil {
		return nil
	}
	return i.credentials
}

func resolveCentralConfig(ctx context.Context, o *options) (*genericv1.Config, error) {
	if o.configSet {
		if o.config == nil {
			return &genericv1.Config{}, nil
		}
		return o.config, nil
	}
	if len(o.configFiles) > 0 {
		cfg, err := loadConfigFilesWithLogger(o.configFiles, true, o.logger)
		if err != nil {
			return nil, fmt.Errorf("could not load configuration: %w", err)
		}
		return cfg, nil
	}

	paths, err := DiscoverConfigPaths(o.discoveryOpts)
	if err != nil {
		o.logger.DebugContext(ctx, "could not get configuration", slog.String("error", err.Error()))
		return &genericv1.Config{}, nil
	}
	return loadConfigFilesWithLogger(paths, false, o.logger)
}

func resolveFilesystemConfig(ctx context.Context, cfg *genericv1.Config, o *options) *filesystemv1alpha1.Config {
	var fsCfg *filesystemv1alpha1.Config
	if cfg == nil {
		o.logger.WarnContext(ctx, "could not get configuration to initialize filesystem config")
		fsCfg = &filesystemv1alpha1.Config{}
	} else {
		lookedUp, err := filesystemv1alpha1.LookupConfig(cfg)
		if err != nil {
			o.logger.DebugContext(ctx, "could not get filesystem configuration", slog.String("error", err.Error()))
			fsCfg = &filesystemv1alpha1.Config{}
		} else {
			fsCfg = lookedUp
		}
	}
	_, _ = configuration.Scheme.DefaultType(fsCfg)

	if o.tempFolderSet {
		if fsCfg.TempFolder != nil && *fsCfg.TempFolder != "" {
			o.logger.WarnContext(ctx, "temp folder was defined in ocm config with value, will be overwritten by value",
				slog.String("original", *fsCfg.TempFolder), slog.String("new", o.tempFolder))
		}
		val := o.tempFolder
		fsCfg.TempFolder = &val
	}

	if o.workingDirectorySet {
		if fsCfg.WorkingDirectory != nil && *fsCfg.WorkingDirectory != "" {
			o.logger.WarnContext(ctx, "working-directory was defined in ocm config with value, will be overwritten by value",
				slog.String("original", *fsCfg.WorkingDirectory), slog.String("new", o.workingDirectory))
		}
		val := o.workingDirectory
		fsCfg.WorkingDirectory = &val
	}

	if cfg != nil && !hasFilesystemConfig(cfg) {
		if err := addFilesystemConfigToCentralConfig(cfg, fsCfg); err != nil {
			o.logger.WarnContext(ctx, "could not add filesystem config to central configuration", slog.String("error", err.Error()))
		}
	}

	return fsCfg
}

func hasFilesystemConfig(cfg *genericv1.Config) bool {
	if cfg == nil {
		return false
	}
	filtered, err := genericv1.Filter(cfg, &genericv1.FilterOptions{
		ConfigTypes: []runtime.Type{
			runtime.NewVersionedType(filesystemv1alpha1.ConfigType, filesystemv1alpha1.Version),
			runtime.NewUnversionedType(filesystemv1alpha1.ConfigType),
		},
	})
	if err != nil {
		return false
	}
	return len(filtered.Configurations) > 0
}

func addFilesystemConfigToCentralConfig(cfg *genericv1.Config, fsCfg *filesystemv1alpha1.Config) error {
	if cfg == nil {
		return fmt.Errorf("no central configuration available")
	}
	raw := &runtime.Raw{}
	if err := configuration.Scheme.Convert(fsCfg, raw); err != nil {
		return fmt.Errorf("failed to convert filesystem config to raw: %w", err)
	}
	cfg.Configurations = append(cfg.Configurations, raw)
	return nil
}

func initPluginManager(
	ctx context.Context,
	cfg *genericv1.Config,
	fsCfg *filesystemv1alpha1.Config,
	o *options,
) (*manager.PluginManager, error) {
	pm := manager.NewPluginManager(ctx, manager.WithArtifactVerifier(ocitar.LayoutVerifier{}))

	if !o.builtinsOnly {
		if err := registerExternalPlugins(ctx, pm, cfg, o); err != nil {
			_ = pm.Shutdown(ctx)
			return nil, err
		}
	}

	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(cfg)
	if err != nil {
		_ = pm.Shutdown(ctx)
		return nil, fmt.Errorf("could not get http configuration: %w", err)
	}
	o.logger.DebugContext(ctx, "http config resolved",
		slog.String("timeout", timeoutString(httpConfig.Timeout)),
		slog.String("tlsHandshakeTimeout", timeoutString(httpConfig.TLSHandshakeTimeout)),
		slog.Any("hosts", slices.Sorted(maps.Keys(httpConfig.Hosts))),
	)

	checksumHTTPConfig, err := checksumhttpv1alpha1.LookupConfig(cfg)
	if err != nil {
		_ = pm.Shutdown(ctx)
		return nil, fmt.Errorf("could not get checksum-http configuration: %w", err)
	}

	ociCacheConfig, err := ocicachev1alpha1.LookupConfig(cfg)
	if err != nil {
		_ = pm.Shutdown(ctx)
		return nil, fmt.Errorf("could not get oci cache configuration: %w", err)
	}

	if err := builtin.Register(pm, fsCfg, httpConfig, checksumHTTPConfig, ociCacheConfig, o.logger, o.userAgent); err != nil {
		_ = pm.Shutdown(ctx)
		return nil, fmt.Errorf("could not register builtin plugins: %w", err)
	}

	return pm, nil
}

func registerExternalPlugins(ctx context.Context, pm *manager.PluginManager, cfg *genericv1.Config, o *options) error {
	pluginCfg, err := pluginv2alpha1.LookupConfig(cfg)
	if err != nil {
		return fmt.Errorf("could not get plugin configuration: %w", err)
	}

	locations := pluginCfg.Locations
	if o.pluginLocationsSet {
		locations = o.pluginLocations
	} else if len(locations) == 0 {
		locations = []string{DefaultPluginDirectory}
	}

	expandedLocations := make([]string, 0, len(locations))
	for _, loc := range locations {
		if expanded := os.ExpandEnv(loc); expanded != "" {
			expandedLocations = append(expandedLocations, expanded)
		}
	}

	idleTimeout := time.Duration(pluginCfg.IdleTimeout)
	if idleTimeout == 0 {
		if o.pluginIdleTimeout > 0 {
			idleTimeout = o.pluginIdleTimeout
		} else {
			idleTimeout = DefaultPluginIdleTimeout
		}
	}

	var loadedAnyPlugins bool
	for _, pluginLocation := range expandedLocations {
		err := pm.RegisterPlugins(ctx, pluginLocation, manager.WithIdleTimeout(idleTimeout))
		if errors.Is(err, manager.ErrNoPluginsFound) {
			o.logger.DebugContext(ctx, "no plugins found at location", slog.String("location", pluginLocation))
			continue
		}
		if err != nil {
			return err
		}
		loadedAnyPlugins = true
	}

	if !loadedAnyPlugins {
		o.logger.DebugContext(ctx, "no plugins found at any of the configured locations",
			slog.String("locations", strings.Join(expandedLocations, ", ")))
	}

	return nil
}

func initCredentialGraph(ctx context.Context, cfg *genericv1.Config, pm *manager.PluginManager) (credentials.Resolver, error) {
	credOpts := credentials.Options{
		RepositoryPluginProvider:       pm.CredentialRepositoryRegistry,
		CredentialPluginProvider:       pm.CredentialPluginRegistry,
		CredentialRepositoryTypeScheme: pm.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   pm.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	}

	var credCfg *credentialsRuntime.Config
	var err error
	if cfg != nil {
		credCfg, err = credentialsRuntime.LookupCredentialConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("could not get credential configuration: %w", err)
		}
	}
	if credCfg == nil {
		credCfg = &credentialsRuntime.Config{}
	}

	graph, err := credentials.ToGraph(ctx, credCfg, credOpts)
	if err != nil {
		return nil, fmt.Errorf("could not create credential graph: %w", err)
	}
	return graph, nil
}

func timeoutString(t *typesv1.Duration) string {
	if t == nil {
		return "<nil>"
	}
	return time.Duration(*t).String()
}
