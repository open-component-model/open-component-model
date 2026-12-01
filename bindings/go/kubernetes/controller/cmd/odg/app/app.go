// Package app is the odg binary without its main function: its commands, and the parts
// of the service it is built with. It is a package of its own so that tests can run the
// commands, and the service with exactly the components of the binary, in their own
// process.
//
// # Adding to the binary
//
// A command adds itself in the init function of its file:
//
//	func init() { commands = append(commands, newImportLegacyCommand) }
//
// and so does a part of the service, for the role it belongs to (see
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server):
//
//	func init() {
//		components = append(components, server.Registration{
//			Role: odgv1alpha1.RoleScheduler, Name: "scheduler", New: scheduler.New,
//		})
//	}
//
// A process whose configuration names a role this binary has no component for does not
// start.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/spf13/cobra"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// FlagOCMConfig is the one flag of the binary: the path of an OCM configuration file.
// It can be given several times; entries of later files win.
const FlagOCMConfig = "ocm-config"

// commands are the commands of the binary, each added by the init function of its file.
var commands []func(*options) *cobra.Command

// components are the parts of the service the binary is built with, each added by the
// init function of a file of this package.
var components []server.Registration

// Components returns the parts of the service the binary is built with.
func Components() []server.Registration {
	return slices.Clone(components)
}

// options is what the commands share: the flags of the root command.
type options struct {
	configPaths []string
}

// config reads the configuration files named on the command line.
func (o *options) config() (*genericv1.Config, error) {
	if len(o.configPaths) == 0 {
		return nil, fmt.Errorf("--%s <file> is required: odg is configured by OCM configuration only", FlagOCMConfig)
	}
	if slices.Contains(o.configPaths, "") {
		return nil, fmt.Errorf("--%s: the path is empty", FlagOCMConfig)
	}
	return server.LoadConfig(o.configPaths...)
}

// New returns the root command of the binary. Results of commands are written to its
// output, logs to the default logger.
func New() *cobra.Command {
	o := &options{}
	root := &cobra.Command{
		Use:   "odg",
		Short: "Open Delivery Gear: the central service for scan policies, findings and triage",
		Long: "Open Delivery Gear: the central service for scan policies, findings and triage.\n\n" +
			"It is configured by OCM configuration files only (--" + FlagOCMConfig + ", repeatable):\n" +
			"odg.config.ocm.software for the process and its database, and the configuration\n" +
			"types of the subsystems it uses for everything else.",
		// With arguments refused and help as what it runs, a command that does not
		// exist is an error instead of the help text and exit code 0.
		Args:              cobra.NoArgs,
		RunE:              func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		SilenceUsage:      true,
		SilenceErrors:     true,
		DisableAutoGenTag: true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.PersistentFlags().StringArrayVar(&o.configPaths, FlagOCMConfig, nil,
		"path of an OCM configuration file; can be given several times, entries of later files win")
	for _, command := range commands {
		root.AddCommand(command(o))
	}
	return root
}

// Main runs the binary with the given command line until the command has ended or the
// process receives SIGINT or SIGTERM, and returns its exit code. Logs are written to
// standard error as JSON, with the ids of the trace they belong to; results of commands
// to standard output.
func Main(ctx context.Context, args []string) int {
	slog.SetDefault(slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(os.Stderr, nil))))
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := New()
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		slog.WarnContext(ctx, "odg was interrupted", "error", err)
		return 1
	default:
		slog.ErrorContext(ctx, "odg failed", "error", err)
		return 1
	}
}
