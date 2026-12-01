package app

import (
	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
)

func init() { commands = append(commands, newServeCommand) }

// newServeCommand returns the command that runs the service.
func newServeCommand(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the roles of odg.config.ocm.software in this process",
		Long: "Run the roles of odg.config.ocm.software (api, scheduler, dispatcher) in this process\n" +
			"until it is told to stop.\n\n" +
			"The process migrates the database schema when that is still to do, makes sure a\n" +
			"triage policy is in force, and serves /healthz, /ready and /metrics on\n" +
			"server.bindAddress, whatever its roles are.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := o.config()
			if err != nil {
				return err
			}
			return server.Run(cmd.Context(), cfg, server.Options{Components: Components()})
		},
	}
}
