package get

import (
	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/describe/types"
	component "ocm.software/open-component-model/bindings/go/cli/cmd/get/component"
	componentversion "ocm.software/open-component-model/bindings/go/cli/cmd/get/component-version"
	"ocm.software/open-component-model/bindings/go/cli/cmd/get/config"
)

// New represents any command that is related to retrieving ( "get"ting ) objects
func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get {component-version|component-versions|cv|cvs|components|config|cfg}",
		Short: "Get anything from OCM",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(types.New())
	cmd.AddCommand(componentversion.New())
	cmd.AddCommand(component.New())
	cmd.AddCommand(config.New())
	return cmd
}
