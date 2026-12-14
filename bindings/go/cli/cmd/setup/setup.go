package setup

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
)

// FilesystemConfigOptions holds fallback filesystem overrides supplied by
// subcommands (e.g. defaulting working-directory to the constructor file's dir).
// Explicitly set CLI flags always take precedence.
type FilesystemConfigOptions struct {
	WorkingDirectory string
	TempFolder       string
}

// Bootstrap reads CLI flags, loads the OCM configuration (including --config
// and stdin), initializes the OCM runtime via [bootstrap.New], stores it on
// cmd's context, and registers a Cobra finalizer to shut it down on exit.
func Bootstrap(cmd *cobra.Command, fsOpts FilesystemConfigOptions) error {
	cfg, err := loadOCMConfig(cmd)
	if err != nil {
		return fmt.Errorf("setup ocm config: %w", err)
	}

	opts := []bootstrap.Option{
		bootstrap.WithConfig(cfg),
		bootstrap.WithLogger(slog.Default()),
	}

	if flag := cmd.Flags().Lookup(ocmcmd.TempFolderFlag); flag != nil && flag.Changed {
		opts = append(opts, bootstrap.WithTempFolder(flag.Value.String()))
	} else if fsOpts.TempFolder != "" {
		opts = append(opts, bootstrap.WithTempFolder(fsOpts.TempFolder))
	}

	if flag := cmd.Flags().Lookup(ocmcmd.WorkingDirectoryFlag); flag != nil && flag.Changed {
		opts = append(opts, bootstrap.WithWorkingDirectory(flag.Value.String()))
	} else if fsOpts.WorkingDirectory != "" {
		opts = append(opts, bootstrap.WithWorkingDirectory(fsOpts.WorkingDirectory))
	}

	// The flag applies at its default too: discovery executes every plugin it finds,
	// so a discovered .ocmconfig must not be able to choose the directory.
	if flag := cmd.Flags().Lookup(ocmcmd.PluginDirectoryFlag); flag != nil {
		opts = append(opts, bootstrap.WithPluginLocations(flag.Value.String()))
	}

	inst, err := bootstrap.New(cmd.Context(), opts...)
	if err != nil {
		return err
	}

	ctx, err := ocmctx.WithBootstrapInstance(cmd.Context(), inst)
	if err != nil {
		_ = inst.Close(cmd.Context())
		return fmt.Errorf("could not initialize bootstrap context: %w", err)
	}
	cmd.SetContext(ctx)

	shutdownTimeout := ocmcmd.PluginShutdownTimeoutDefault
	if t, err := cmd.Flags().GetDuration(ocmcmd.PluginShutdownTimeoutFlag); err == nil && t > 0 {
		shutdownTimeout = t
	}
	cobra.OnFinalize(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := inst.Close(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown plugin manager", slog.String("error", err.Error()))
		}
	})

	return nil
}

func loadOCMConfig(cmd *cobra.Command) (*genericv1.Config, error) {
	cfg, err := configuration.GetOCMConfigForCommand(cmd)
	if err != nil {
		if flag := cmd.Flag(configuration.OCMConfigCommandArgument); flag != nil && flag.Changed {
			return nil, fmt.Errorf("could not load configuration: %w", err)
		}
		slog.DebugContext(cmd.Context(), "could not get configuration", slog.String("error", err.Error()))
		return &genericv1.Config{}, nil
	}
	return cfg, nil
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
