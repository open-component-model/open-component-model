package manager

import (
	"context"
	"fmt"
	"os"
	"time"

	digestprocessorv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/digestprocessor/v1"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// GrantProvider returns the privilege grants a user has configured for the
// plugin with the given ID. The manager stays decoupled from the CLI's config
// representation: the caller translates its config into portable grants and
// passes this function. A provider that returns nil grants nothing (the plugin
// gets an empty, deny-all policy).
type GrantProvider func(pluginID string) []privilege.Grant

// portableContractForType maps a declared contract-type token (the same token
// the native CapabilitySpec uses) to the portable Contract the runner loads.
// Stage 0 supports the digest-processor contract; others are added as they are
// wired.
func portableContractForType(contractType runtime.Type) (portable.Contract, bool) {
	switch contractType.Name {
	case string(digestprocessorv1.DigestProcessorPluginType):
		return portable.DigestProcessorContract, true
	default:
		return portable.Contract{}, false
	}
}

// PortableOption configures how portable plugins are registered and run.
type PortableOption func(*portableOptions)

type portableOptions struct {
	idleTimeout time.Duration
}

// WithPortableIdleTimeout sets the idle execution timeout for portable plugin
// calls. The zero value (default) means no timeout. It maps to
// portable.WithIdleTimeout on the runner the manager owns.
func WithPortableIdleTimeout(d time.Duration) PortableOption {
	return func(o *portableOptions) { o.idleTimeout = d }
}

// RegisterPortablePlugins discovers portable (WebAssembly) plugins in portableDir,
// reads each plugin's declared capabilities, compiles its privilege policy from
// the user's grants, enforces the startup gate for required privileges, loads the
// module, and registers it into the matching per-contract registry.
//
// It is deliberately separate from RegisterPlugins (native) to keep the native
// path untouched. grants provides the user-configured grants per plugin ID.
func (pm *PluginManager) RegisterPortablePlugins(ctx context.Context, portableDir string, grants GrantProvider, opts ...PortableOption) error {
	if portableDir == "" {
		return nil
	}
	var options portableOptions
	for _, o := range opts {
		o(&options)
	}
	discovered, err := DiscoverPortablePlugins(portableDir)
	if err != nil {
		return fmt.Errorf("discovering portable plugins: %w", err)
	}
	if len(discovered) == 0 {
		return ErrNoPluginsFound
	}

	pm.mu.Lock()
	defer pm.mu.Unlock()

	if pm.portableRunner == nil {
		var runnerOpts []portable.Option
		if options.idleTimeout > 0 {
			runnerOpts = append(runnerOpts, portable.WithIdleTimeout(options.idleTimeout))
		}
		pm.portableRunner = portable.NewRunner(pm.baseCtx, runnerOpts...)
	}

	for _, d := range discovered {
		if err := pm.registerOnePortablePlugin(ctx, d, grants); err != nil {
			return fmt.Errorf("registering portable plugin %q: %w", d.ID, err)
		}
	}
	return nil
}

func (pm *PluginManager) registerOnePortablePlugin(ctx context.Context, d DiscoveredPlugin, grants GrantProvider) error {
	wasm, err := os.ReadFile(d.Path)
	if err != nil {
		return fmt.Errorf("reading module: %w", err)
	}

	// Compile the module ONCE. Its self-description is read statically from a
	// custom section (no guest code runs), and the same compiled module is then
	// verified against each declared contract and registered for dispatch.
	plugin, err := pm.portableRunner.LoadModule(ctx, d.ID, wasm)
	if err != nil {
		return fmt.Errorf("loading module: %w", err)
	}

	caps, err := plugin.Capabilities()
	if err != nil {
		return fmt.Errorf("reading declared capabilities: %w", err)
	}

	// Compile the plugin's privilege policy from the user's grants.
	var granted []privilege.Grant
	if grants != nil {
		granted = grants(d.ID)
	}
	enforcer, err := privilege.Compile(ctx, d.ID, granted)
	if err != nil {
		return fmt.Errorf("compiling privilege policy: %w", err)
	}

	// Startup gate: the plugin must be granted every REQUIRED (non-optional)
	// privilege kind it declares, or registration fails fast with an actionable
	// error. Optional declared privileges do not trip the gate.
	var required []privilege.Type
	for _, rp := range caps.RequiredPrivileges {
		if rp.Optional {
			continue
		}
		k := privilege.Type(rp.Type)
		if !privilege.Known(k) {
			return fmt.Errorf("plugin declares unknown required privilege %q", rp.Type)
		}
		required = append(required, k)
	}
	if err := enforcer.CheckStartupGate(d.ID, required); err != nil {
		return err
	}

	for _, capability := range caps.Capabilities {
		contract, ok := portableContractForType(capability.ContractType)
		if !ok {
			return fmt.Errorf("unsupported portable contract type %q", capability.ContractType)
		}
		if err := plugin.Implements(contract); err != nil {
			return fmt.Errorf("plugin declares contract %q: %w", capability.ContractType, err)
		}
		switch capability.ContractType.Name {
		case string(digestprocessorv1.DigestProcessorPluginType):
			if err := pm.DigestProcessorRegistry.RegisterPortableDigestProcessorPlugin(plugin, enforcer, capability.SupportedTypes); err != nil {
				return fmt.Errorf("registering digest processor: %w", err)
			}
		default:
			return fmt.Errorf("unsupported portable contract type %q", capability.ContractType)
		}
	}
	return nil
}
