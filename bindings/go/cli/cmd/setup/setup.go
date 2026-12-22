package setup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin"
	privilegesv1 "ocm.software/open-component-model/bindings/go/cli/internal/plugin/privileges/spec/config/v1"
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
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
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

func PluginManager(cmd *cobra.Command) error {
	pluginManager := manager.NewPluginManager(cmd.Context(), manager.WithArtifactVerifier(ocitar.LayoutVerifier{}))

	// nativeLocations records the resolved native plugin directories so the
	// portable registration below can enforce the ADR 0036 kind-by-directory
	// invariant (portable dir must not coincide with a native one).
	var nativeLocations []string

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
		nativeLocations = pluginCfg.Locations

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

	// Register portable (WebAssembly) plugins from the portable directory, if
	// configured. Grants come from the plugin-privileges configuration
	// (plugin.privileges.config.ocm.software); a plugin missing a required
	// privilege fails registration via the startup gate.
	if portableDir, err := cmd.Flags().GetString(ocmcmd.PortablePluginDirectoryFlag); err == nil && portableDir != "" {
		expandedPortableDir := os.ExpandEnv(portableDir)

		// ADR 0036 invariant: the directory a plugin is discovered in is the
		// unambiguous signal of its kind, so the portable directory must not
		// coincide with any native plugin location. Otherwise the same
		// executable could be treated as both kinds.
		if nativeDir, clash := sharesLocation(expandedPortableDir, nativeLocations); clash {
			return fmt.Errorf("portable plugin directory %q must differ from the native plugin location %q (a directory determines plugin kind)", expandedPortableDir, nativeDir)
		}

		privCfg, err := privilegesv1.LookupConfig(ocmctx.FromContext(cmd.Context()).Configuration())
		if err != nil {
			return fmt.Errorf("could not get plugin-privileges configuration: %w", err)
		}
		grantProvider := func(pluginID string) []privilege.Grant {
			var out []privilege.Grant
			for _, g := range privCfg.GrantsFor(pluginID) {
				target := privilege.Wildcard
				if len(g.Identity) > 0 {
					target = g.Identity.String()
				}
				out = append(out, privilege.Grant{Type: privilege.Type(g.Type), Target: target})
			}
			return out
		}

		var portableOpts []manager.PortableOption
		if d, err := cmd.Flags().GetDuration(ocmcmd.PortableIdleTimeoutFlag); err == nil && d > 0 {
			portableOpts = append(portableOpts, manager.WithPortableIdleTimeout(d))
		}
		// Consumed-config delivery: plugins declaring supportedConfigTypes get
		// the matching entries from the user's OCM configuration (the portable
		// counterpart of the native --config channel). nil configuration skips
		// the check, mirroring the native path.
		portableOpts = append(portableOpts, manager.WithPortableConfiguration(ocmctx.FromContext(cmd.Context()).Configuration()))
		if err := pluginManager.RegisterPortablePlugins(cmd.Context(), expandedPortableDir, grantProvider, portableOpts...); err != nil &&
			!errors.Is(err, manager.ErrNoPluginsFound) {
			return fmt.Errorf("could not register portable plugins: %w", err)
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

	ctx, err := ocmctx.WithPluginManager(cmd.Context(), pluginManager)
	if err != nil {
		return fmt.Errorf("could not initialize plugin manager context: %w", err)
	}
	cmd.SetContext(ctx)

	cobra.OnFinalize(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := pluginManager.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown plugin manager", slog.String("error", err.Error()))
		}
	})

	return nil
}

// sharesLocation reports whether portableDir resolves to the same directory as
// any of the given native locations, returning the clashing native location.
// Paths are compared after cleaning and resolving to absolute form so that
// equivalent spellings (relative vs absolute, trailing separators) are caught.
func sharesLocation(portableDir string, nativeLocations []string) (string, bool) {
	portableAbs := absClean(portableDir)
	for _, nativeDir := range nativeLocations {
		if nativeDir == "" {
			continue
		}
		if absClean(nativeDir) == portableAbs {
			return nativeDir, true
		}
	}
	return "", false
}

// absClean returns the cleaned absolute form of p, falling back to the cleaned
// path if the absolute form cannot be determined.
func absClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func CredentialGraph(cmd *cobra.Command) error {
	pluginManager := ocmctx.FromContext(cmd.Context()).PluginManager()
	if pluginManager == nil {
		return fmt.Errorf("could not get plugin manager to initialize credential graph")
	}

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
		return fmt.Errorf("could not get credential configuration: %w", err)
	}

	if credCfg == nil {
		credCfg = &credentialsRuntime.Config{}
	}

	graph, err := credentials.ToGraph(cmd.Context(), credCfg, opts)
	if err != nil {
		return fmt.Errorf("could not create credential graph: %w", err)
	}

	cmd.SetContext(ocmctx.WithCredentialGraph(cmd.Context(), graph))

	return nil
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
