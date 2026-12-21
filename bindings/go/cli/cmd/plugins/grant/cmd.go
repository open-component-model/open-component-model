// Package grant implements `ocm plugin grant`: given an installed portable
// plugin, it reads the privileges the plugin REQUIRES (from the plugin's
// ocm-plugin.metadata WebAssembly custom section) and emits a plugin-privileges
// configuration document that grants exactly those. The command EMITS a
// document (to stdout or --output) rather than mutating the user's OCM
// configuration: the user can then use it as-is with --config, edit it to
// narrow the grants, or merge it into another configuration (for example with
// `ocm get config`).
//
// This is the "already-installed plugin" touchpoint of grant-config generation
// described in ADR 0036; the other touchpoints (describe, download/install, the
// TOI bootstrap config) are documented there as intended future work and would
// materialize grants from the same declared-privileges source.
package grant

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	sigsyaml "sigs.k8s.io/yaml"

	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	"ocm.software/open-component-model/bindings/go/cli/cmd/setup/hooks"
	privilegesv1 "ocm.software/open-component-model/bindings/go/cli/internal/plugin/privileges/spec/config/v1"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// FlagOutput is the file to write the configuration document to; empty means
	// standard output.
	FlagOutput = "output"
	// wasmExtension is the portable-plugin file extension; the plugin ID is the
	// file name without it (the same derivation portable discovery uses).
	wasmExtension = ".wasm"
)

// New creates the `ocm plugin grant` command.
func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "grant <plugin-file>",
		Short: "Emit a configuration granting an installed portable plugin the privileges it declares it needs.",
		Long: `Emit a plugin-privileges configuration document granting an installed portable (WebAssembly) plugin
the privileges it requires.

The plugin is located by its file name in the portable-plugin directory (see --portable-plugin-directory).
Its declared required privileges are read from the plugin's embedded metadata WITHOUT executing it, and a
configuration document (type plugin.privileges.config.ocm.software, wrapped for direct use) is written to
standard output, or to the file given by --output. Privileges the plugin marks optional are NOT granted;
add them by editing the emitted document if you want the functionality they unlock.

The command does NOT modify your OCM configuration. Use the emitted document as-is with --config, edit it
to narrow the grants, or merge it into another configuration.`,
		Example: `  # Print the grant configuration an installed plugin needs.
  ocm --portable-plugin-directory ./plugins plugin grant my-plugin.wasm

  # Write it to a file, then use it when running a command.
  ocm --portable-plugin-directory ./plugins plugin grant my-plugin.wasm --output grants.yaml
  ocm --config grants.yaml --portable-plugin-directory ./plugins add component-version ...`,
		Args: cobra.ExactArgs(1),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Grant is how a user DISCOVERS what to grant: it must work
			// before anything has been granted, and it must not initialize
			// plugins the user has not opted into. Plugin registration is
			// therefore skipped (see hooks.Config.WithoutPlugins).
			return hooks.PreRunEWithConfig(cmd, hooks.Config{WithoutPlugins: true})
		},
		RunE: runGrant,
	}
	cmd.Flags().String(FlagOutput, "", "file to write the configuration document to (default: standard output)")
	return cmd
}

func runGrant(cmd *cobra.Command, args []string) error {
	pluginFile := args[0]
	if strings.ContainsRune(pluginFile, os.PathSeparator) || strings.ContainsRune(pluginFile, '/') {
		return fmt.Errorf("plugin must be given as an unqualified file name located in the portable-plugin directory, got %q", pluginFile)
	}

	portableDir, err := cmd.Flags().GetString(ocmcmd.PortablePluginDirectoryFlag)
	if err != nil {
		return fmt.Errorf("getting --%s flag: %w", ocmcmd.PortablePluginDirectoryFlag, err)
	}
	if portableDir == "" {
		return fmt.Errorf("--%s must be set to locate the plugin", ocmcmd.PortablePluginDirectoryFlag)
	}

	path := filepath.Join(os.ExpandEnv(portableDir), pluginFile)
	wasm, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading plugin %q: %w", path, err)
	}

	// The plugin ID is the file name without the .wasm extension -- the same
	// derivation portable discovery uses -- so the emitted grants key the plugin
	// exactly as it is keyed at registration time.
	pluginID := strings.TrimSuffix(pluginFile, wasmExtension)

	caps, err := readCapabilities(cmd, wasm)
	if err != nil {
		return err
	}

	// Grant exactly what the plugin NEEDS: the non-optional declarations, the
	// same set the startup gate enforces. Optional declarations describe
	// functionality the plugin can run without; granting them is the user's
	// call, by editing the emitted document.
	required := make([]portable.RequiredPrivilege, 0, len(caps.RequiredPrivileges))
	for _, rp := range caps.RequiredPrivileges {
		if !rp.Optional {
			required = append(required, rp)
		}
	}

	doc, err := emitDocument(pluginID, required)
	if err != nil {
		return err
	}

	output, err := cmd.Flags().GetString(FlagOutput)
	if err != nil {
		return fmt.Errorf("getting --%s flag: %w", FlagOutput, err)
	}
	if output == "" {
		_, err := cmd.OutOrStdout().Write(doc)
		return err
	}
	if err := os.WriteFile(output, doc, 0o600); err != nil {
		return fmt.Errorf("writing configuration to %q: %w", output, err)
	}
	return nil
}

// readCapabilities compiles the module and reads its declared capabilities from
// the metadata custom section, without executing the guest.
func readCapabilities(cmd *cobra.Command, wasm []byte) (portable.PortableCapabilities, error) {
	ctx := cmd.Context()
	runner := portable.NewRunner(ctx)
	defer func() { _ = runner.Close(ctx) }()

	plugin, err := runner.LoadModule(ctx, "grant", wasm)
	if err != nil {
		return portable.PortableCapabilities{}, fmt.Errorf("loading plugin: %w", err)
	}
	defer func() { _ = plugin.Close(ctx) }()

	caps, err := plugin.Capabilities()
	if err != nil {
		return portable.PortableCapabilities{}, fmt.Errorf("reading declared capabilities: %w", err)
	}
	return caps, nil
}

// emitDocument builds a generic OCM configuration document wrapping a single
// plugin-privileges config that grants the plugin exactly the privileges given,
// and marshals it to YAML so the output is directly usable with --config. A
// declared privilege with a specific (non-broad) target is emitted as a scoped
// grant; otherwise the grant is broad.
func emitDocument(pluginID string, required []portable.RequiredPrivilege) ([]byte, error) {
	grants := make([]privilegesv1.Grant, 0, len(required))
	for _, rp := range required {
		g := privilegesv1.Grant{Type: rp.Type}
		// A declared target that is neither empty nor the wildcard is an identity
		// string scoping the privilege; carry it through as a scoped grant.
		if rp.Target != "" && rp.Target != privilege.Wildcard {
			identity, err := runtime.ParseIdentity(rp.Target)
			if err != nil {
				return nil, fmt.Errorf("plugin declared an invalid target identity %q for privilege %q: %w", rp.Target, rp.Type, err)
			}
			g.Identity = identity
		}
		grants = append(grants, g)
	}

	privCfg := &privilegesv1.Config{
		Type: runtime.NewVersionedType(privilegesv1.ConfigType, privilegesv1.Version),
		Plugins: []privilegesv1.PluginGrants{{
			PluginID: pluginID,
			Grants:   grants,
		}},
	}
	raw, err := toRaw(privCfg)
	if err != nil {
		return nil, fmt.Errorf("encoding plugin-privileges config: %w", err)
	}
	generic := &genericv1.Config{
		Type:           runtime.NewVersionedType(genericv1.ConfigType, genericv1.ConfigTypeV1),
		Configurations: []*runtime.Raw{raw},
	}
	data, err := sigsyaml.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("marshaling configuration: %w", err)
	}
	return data, nil
}

// toRaw converts a typed object into a runtime.Raw by round-tripping through JSON.
func toRaw(obj runtime.Typed) (*runtime.Raw, error) {
	data, err := json.Marshal(obj, runtime.JSONOptions)
	if err != nil {
		return nil, err
	}
	raw := &runtime.Raw{}
	if err := json.Unmarshal(data, raw, runtime.JSONOptions); err != nil {
		return nil, err
	}
	return raw, nil
}
