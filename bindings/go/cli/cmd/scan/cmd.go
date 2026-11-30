// Package scan holds the commands that scan what component versions describe for
// compliance findings.
package scan

import (
	"github.com/spf13/cobra"

	componentversion "ocm.software/open-component-model/bindings/go/cli/cmd/scan/component-version"
)

// New represents any command that is related to scanning objects.
func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan {component-version|cv}",
		Short: "Scan component versions for compliance findings",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
		DisableAutoGenTag: true,
	}
	cmd.AddCommand(componentversion.New())
	return cmd
}
