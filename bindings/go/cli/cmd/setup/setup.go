package setup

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

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/spec/config/v2alpha1"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
)

func OCMConfig(cmd *cobra.Command) error {
	cfg, err := configuration.GetOCMConfigForCommand(cmd)
	if err != nil {
		if flag := cmd.Flag(configuration.OCMConfigCommandArgument); flag != nil && flag.Changed {
			return fmt.Errorf("could not load configuration: %w", err)
		}
		slog.DebugContext(cmd.Context(), "could not get configuration", slog.String("error", err.Error()))
		cfg = &genericv1.Config{}
	}
	ctx := ocmctx.WithConfiguration(cmd.Context(), cfg)
	cmd.SetContext(ctx)
	return nil
}

// PluginManager builds the plugin manager, registers the builtin plugins and the credential
// graph they resolve through, in that order: the graph is ingested against the credential
// types the registrations declare, and the plugins that address a host beyond the one their
// consumer identity names are then registered with the finished graph.
func PluginManager(cmd *cobra.Command) error {
	pluginManager := manager.NewPluginManager(cmd.Context(), manager.WithArtifactVerifier(ocitar.LayoutVerifier{}))

	if cfg := ocmctx.FromContext(cmd.Context()).Configuration(); cfg == nil {
		slog.WarnContext(cmd.Context(), "could not get configuration to initialize plugin manager")
	} else {
		pluginCfg, err := v2alpha1.LookupConfig(cfg)
		if err != nil {
			return fmt.Errorf("could not get plugin configuration: %w", err)
		}

		if defaultDir, err := cmd.Flags().GetString(ocmcmd.PluginDirectoryFlag); err == nil {
			expanded := os.ExpandEnv(defaultDir)
			pluginCfg.Locations = []string{expanded}
		}

		if pluginCfg.IdleTimeout == 0 {
			pluginCfg.IdleTimeout = typesv1.Duration(time.Hour)
		}

		var loadedAnyPlugins bool
		for _, pluginLocation := range pluginCfg.Locations {
			err := pluginManager.RegisterPlugins(cmd.Context(), pluginLocation,
				manager.WithIdleTimeout(time.Duration(pluginCfg.IdleTimeout)),
			)
			if errors.Is(err, manager.ErrNoPluginsFound) {
				slog.DebugContext(cmd.Context(), "no plugins found at location", slog.String("location", pluginLocation))
				continue
			}
			if err != nil {
				return err
			}

			loadedAnyPlugins = true
		}

		if !loadedAnyPlugins {
			slog.DebugContext(cmd.Context(), "no plugins found at any of the configured locations", slog.String("locations", strings.Join(pluginCfg.Locations, ", ")))
		}
	}

	ocmContext := ocmctx.FromContext(cmd.Context())
	filesystemConfig := ocmContext.FilesystemConfig()
	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(ocmContext.Configuration())
	if err != nil {
		return fmt.Errorf("could not get http configuration: %w", err)
	}
	slog.DebugContext(cmd.Context(), "http config resolved",
		slog.String("timeout", timeoutString(httpConfig.Timeout)),
		slog.String("tlsHandshakeTimeout", timeoutString(httpConfig.TLSHandshakeTimeout)),
		slog.Any("hosts", slices.Sorted(maps.Keys(httpConfig.Hosts))),
	)
	checksumHTTPConfig, err := checksumhttpv1alpha1.LookupConfig(ocmContext.Configuration())
	if err != nil {
		return fmt.Errorf("could not get checksum-http configuration: %w", err)
	}
	ociCacheConfig, err := ocicachev1alpha1.LookupConfig(ocmContext.Configuration())
	if err != nil {
		return fmt.Errorf("could not get oci cache configuration: %w", err)
	}
	if err := builtin.Register(pluginManager, filesystemConfig, httpConfig, checksumHTTPConfig, ociCacheConfig, slog.Default()); err != nil {
		return fmt.Errorf("could not register builtin plugins: %w", err)
	}

	// Registered before the graph is built: ingesting it can start credential plugins and
	// still fail afterwards.
	cobra.OnFinalize(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := pluginManager.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown plugin manager", slog.String("error", err.Error()))
		}
	})

	// Every credential type is declared now, so the configuration can be ingested and
	// validated; a malformed credential fails the command here rather than mid-download.
	graph, err := credentialGraph(cmd, pluginManager)
	if err != nil {
		return err
	}
	if err := builtin.RegisterCredentialAwarePlugins(pluginManager, filesystemConfig, httpConfig, graph); err != nil {
		return fmt.Errorf("could not register credential-aware builtin plugins: %w", err)
	}

	ctx, err := ocmctx.WithPluginManager(cmd.Context(), pluginManager)
	if err != nil {
		return fmt.Errorf("could not initialize plugin manager context: %w", err)
	}
	cmd.SetContext(ocmctx.WithCredentialGraph(ctx, graph))

	return nil
}

// credentialGraph ingests the credential configuration against the credential types
// pluginManager holds. It is called once every builtin plugin has declared its types.
func credentialGraph(cmd *cobra.Command, pluginManager *manager.PluginManager) (credentials.Resolver, error) {
	opts := credentials.Options{
		RepositoryPluginProvider:       pluginManager.CredentialRepositoryRegistry,
		CredentialPluginProvider:       pluginManager.CredentialPluginRegistry,
		CredentialRepositoryTypeScheme: pluginManager.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   pluginManager.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     pluginManager.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	}

	var credCfg *credentialsRuntime.Config
	var err error
	if cfg := ocmctx.FromContext(cmd.Context()).Configuration(); cfg == nil {
		slog.WarnContext(cmd.Context(), "could not get configuration to initialize credential graph")
	} else if credCfg, err = credentialsRuntime.LookupCredentialConfig(cfg); err != nil {
		return nil, fmt.Errorf("could not get credential configuration: %w", err)
	}

	if credCfg == nil {
		credCfg = &credentialsRuntime.Config{}
	}

	graph, err := credentials.ToGraph(cmd.Context(), credCfg, opts)
	if err != nil {
		return nil, fmt.Errorf("could not create credential graph: %w", err)
	}

	return graph, nil
}

func Syscalls(cmd *cobra.Command) {
	if ocmctx.FromContext(cmd.Context()).Syscalls() != nil {
		return
	}
	cmd.SetContext(ocmctx.WithSyscalls(cmd.Context(),
		&ocmctx.Syscalls{
			Stat:        os.Stat,
			Getenv:      os.Getenv,
			UserHomeDir: os.UserHomeDir,
			Getwd:       os.Getwd,
			Executable:  os.Executable,
		},
	))
}

func timeoutString(t *typesv1.Duration) string {
	if t == nil {
		return "<nil>"
	}
	return time.Duration(*t).String()
}
