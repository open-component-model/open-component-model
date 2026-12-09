package component

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/internal/componentlister"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/enum"
	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/cli/internal/repository/ocm"
)

const FlagOutput = "output"

func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:        "components {reference}",
		Aliases:    []string{"component", "comp", "comps", "c"},
		SuggestFor: []string{"component-name", "component-names"},
		Short:      "Get the component names of an OCM repository",
		Args:       cobra.MatchAll(cobra.ExactArgs(1), repositoryReferenceAsFirstPositional),
		Long: `Get the component names of an OCM repository.

This lists the component names of a repository from the registry catalog (for an OCI registry) or from the
index (for a CTF archive). The catalog scan is usually one or two requests; a registry that pages its catalog
can need more. It lists no versions and fetches no component descriptors, so it is the fastest way to answer
"which components are in this repository".

The argument is a repository reference, for example a registry (with an optional sub-path) or a CTF archive.
A component reference (repo//component) is rejected: use "ocm get cv <reference>" instead.

To list the versions of the components, use "ocm get cv <repository>". To list the versions of one
component, use "ocm get cv <repository>//<component>".

The aliases "component", "comp", "comps" and "c" moved here from "ocm get cv". They now list
component names; the versions of a component are still "ocm get cv".
`,
		Example: strings.TrimSpace(`
# List the component names of an OCI registry
get components ghcr.io/open-component-model

# List the component names below a sub-path
get components ghcr.io/open-component-model/sub/path

# List the component names of a CTF archive
get components ./path/to/ctf

# As a JSON list of objects
get components ghcr.io/open-component-model -o json
`),
		RunE:              GetComponents,
		DisableAutoGenTag: true,
	}

	enum.VarP(cmd.Flags(), FlagOutput, "o", []string{
		render.OutputFormatTable.String(),
		render.OutputFormatJSON.String(),
		render.OutputFormatYAML.String(),
		render.OutputFormatNDJSON.String(),
	}, `output format:
  table (default): a single COMPONENT column
  json, yaml, ndjson: a list of {"component": "<name>"} objects`)

	return cmd
}

// repositoryReferenceAsFirstPositional validates that the argument parses as a
// repository reference or a component reference, so a malformed argument fails
// in Args. A component reference is accepted here and rejected with a helpful
// message in RunE.
func repositoryReferenceAsFirstPositional(_ *cobra.Command, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing repository reference as first positional argument")
	}
	if _, err := ocm.ParseComponentOrRepository(args[0]); err != nil {
		return err
	}
	return nil
}

func GetComponents(cmd *cobra.Command, args []string) error {
	octx := ocmctx.FromContext(cmd.Context())
	pluginManager := octx.PluginManager()
	if pluginManager == nil {
		return fmt.Errorf("could not retrieve plugin manager from context")
	}
	credentialGraph := octx.CredentialGraph()
	if credentialGraph == nil {
		return fmt.Errorf("could not retrieve credential graph from context")
	}

	output, err := enum.Get(cmd.Flags(), FlagOutput)
	if err != nil {
		return fmt.Errorf("getting output flag failed: %w", err)
	}

	reference := args[0]
	parsed, err := ocm.ParseComponentOrRepository(reference)
	if err != nil {
		return err
	}
	if !parsed.IsRepository() {
		return fmt.Errorf("%q is a component reference; \"ocm get components\" lists the component names of a repository. To list the versions of one component use \"ocm get cv %s\"", reference, reference)
	}

	// This command does not accept a component reference, so the "did you mean"
	// hint names the command that does.
	componentNames, err := componentlister.List(cmd.Context(), pluginManager, credentialGraph, parsed.Repository, reference,
		componentlister.WithHintCommand("ocm get cv"))
	if err != nil {
		return err
	}

	return renderNames(cmd.OutOrStdout(), output, componentNames)
}
