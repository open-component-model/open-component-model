package cmd

import (
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/add"
	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	"ocm.software/open-component-model/bindings/go/cli/cmd/describe"
	"ocm.software/open-component-model/bindings/go/cli/cmd/download"
	"ocm.software/open-component-model/bindings/go/cli/cmd/generate"
	"ocm.software/open-component-model/bindings/go/cli/cmd/get"
	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	pluginregistry "ocm.software/open-component-model/bindings/go/cli/cmd/plugins"
	"ocm.software/open-component-model/bindings/go/cli/cmd/setup/hooks"
	"ocm.software/open-component-model/bindings/go/cli/cmd/sign"
	"ocm.software/open-component-model/bindings/go/cli/cmd/transfer"
	"ocm.software/open-component-model/bindings/go/cli/cmd/verify"
	"ocm.software/open-component-model/bindings/go/cli/cmd/version"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/log"
	"ocm.software/open-component-model/bindings/go/http/redact"
)

var pluginDirectoryDefault = filepath.Join("$HOME", ".config", "ocm", "plugins")

// Execute adds all child commands to the Cmd command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the Cmd.
func Execute() {
	if err := execute(New()); err != nil {
		os.Exit(1)
	}
}

func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ocm [sub-command]",
		Short: "The official Open Component Model (OCM) CLI",
		Long: `The Open Component Model command line client supports the work with OCM
  artifacts, like Component Archives, Common Transport Archive,
  Component Repositories, and Component Versions.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if versionRequested(cmd) {
				return version.Write(cmd.OutOrStdout(), version.OutputText)
			}
			return cmd.Help()
		},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if versionRequested(cmd) {
				return nil
			}
			return hooks.PreRunE(cmd, args)
		},
		DisableAutoGenTag: true,
		SilenceUsage:      true,
	}

	// Hand-rolled instead of cobra's Version + SetVersionTemplate: any custom cobra
	// template links text/template, whose reflective method calls disable the
	// linker's dead-method elimination and grew the binary by ~50%.
	cmd.Flags().BoolP(versionFlag, "v", false, "version for ocm")

	configuration.RegisterConfigFlag(cmd)

	cmd.PersistentFlags().String(ocmcmd.TempFolderFlag, "", `Specify a custom temporary folder path for filesystem operations.`)
	cmd.PersistentFlags().Duration(ocmcmd.PluginShutdownTimeoutFlag, ocmcmd.PluginShutdownTimeoutDefault,
		`Timeout for plugin shutdown. If a plugin does not shut down within this time, it is forcefully killed`)
	cmd.PersistentFlags().String(ocmcmd.PluginDirectoryFlag, pluginDirectoryDefault, `default directory path for ocm plugins.`)
	cmd.PersistentFlags().String(ocmcmd.WorkingDirectoryFlag, "", `Specify a custom working directory path to load resources from.`)
	log.RegisterLoggingFlags(cmd.PersistentFlags())
	cmd.AddCommand(generate.New())
	cmd.AddCommand(get.New())
	cmd.AddCommand(add.New())
	cmd.AddCommand(version.New())
	cmd.AddCommand(download.New())
	cmd.AddCommand(verify.New())
	cmd.AddCommand(sign.New())
	cmd.AddCommand(pluginregistry.New())
	cmd.AddCommand(transfer.New())
	cmd.AddCommand(describe.New())
	return cmd
}

const versionFlag = "version"

// versionRequested reports whether --version was passed to the root command.
// Subcommands may define their own "version" flag, so only the root is checked.
func versionRequested(cmd *cobra.Command) bool {
	if cmd.HasParent() {
		return false
	}
	v, _ := cmd.Flags().GetBool(versionFlag)
	return v
}

// execute runs cmd and prints its error itself, so that no error leaves the CLI with the
// credentials of a URL in it, whichever library the error comes from.
func execute(cmd *cobra.Command) error {
	cmd.SilenceErrors = true
	err := cmd.Execute()
	if err != nil {
		cmd.PrintErrln(cmd.ErrPrefix(), redact.Text(err.Error()))
	}

	return err
}
