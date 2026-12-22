package manager

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	digestprocessorv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/digestprocessor/v1"
	mtypes "ocm.software/open-component-model/bindings/go/plugin/manager/types"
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
	config      *genericv1.Config
}

// WithPortableIdleTimeout sets the idle execution timeout for portable plugin
// calls. The zero value (default) means no timeout. It maps to
// portable.WithIdleTimeout on the runner the manager owns.
func WithPortableIdleTimeout(d time.Duration) PortableOption {
	return func(o *portableOptions) { o.idleTimeout = d }
}

// WithPortableConfiguration provides the user's OCM configuration to portable
// plugin registration. A plugin that declares consumed config types
// (PortableCapabilities.SupportedConfigTypes) receives the configuration
// entries matching those types -- the portable counterpart of the native
// --config argv channel. A plugin that declares config types for which the
// configuration has no entries fails registration, exactly as the native
// registration path does. A nil configuration provides no entries and skips
// the check, mirroring the native path.
func WithPortableConfiguration(c *genericv1.Config) PortableOption {
	return func(o *portableOptions) { o.config = c }
}

// portableIdleTimeout maps the configured idle timeout to the wire format of
// the plugin-config document: absent means no timeout (the portable default),
// mirroring how the native document always carries the native idle timeout.
func portableIdleTimeout(d time.Duration) *mtypes.Duration {
	if d <= 0 {
		return nil
	}
	t := mtypes.Duration(d)
	return &t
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
		if err := pm.registerOnePortablePlugin(ctx, d, grants, options); err != nil {
			return fmt.Errorf("registering portable plugin %q: %w", d.ID, err)
		}
	}
	return nil
}

// configForPlugin filters the user's OCM configuration down to the entries
// whose type the plugin declared in SupportedConfigTypes. The semantics mirror
// the native registration path (manager.addPlugin): an exact runtime.Type match
// per entry, no error when the plugin declares no config types or when no
// configuration was provided at all, and a fail-fast registration error when
// the plugin declared types but no entry matches -- with the same message, so
// native and portable behave identically (the S5 conformance table has one row
// for this).
func configForPlugin(ocmConfig *genericv1.Config, pluginID string, supportedTypes []runtime.Type) ([]*runtime.Raw, error) {
	if ocmConfig == nil || len(supportedTypes) == 0 {
		return nil, nil
	}
	filtered, err := genericv1.Filter(ocmConfig, &genericv1.FilterOptions{ConfigTypes: supportedTypes})
	if err != nil {
		return nil, fmt.Errorf("filtering configuration for plugin %s: %w", pluginID, err)
	}
	if len(filtered.Configurations) == 0 {
		return nil, fmt.Errorf("no configuration found for plugin %s; requested configuration types: %s", pluginID, supportedTypes)
	}
	return filtered.Configurations, nil
}

func (pm *PluginManager) registerOnePortablePlugin(ctx context.Context, d DiscoveredPlugin, grants GrantProvider, opts portableOptions) error {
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

	// Resolve the plugin's consumed configuration from the user's OCM
	// configuration and attach it: the manager builds the same wire document a
	// native plugin receives on --config and hands it to the plugin as opaque
	// bytes; the runner writes it into the descriptor directory at every
	// instantiation (portable instances are per-call, so "push at
	// instantiation" is exact).
	entries, err := configForPlugin(opts.config, d.ID, caps.SupportedConfigTypes)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		envelope := mtypes.Config{
			ID:          d.ID,
			IdleTimeout: portableIdleTimeout(opts.idleTimeout),
			ConfigTypes: entries,
		}
		data, err := json.Marshal(envelope, runtime.JSONOptions)
		if err != nil {
			return fmt.Errorf("marshaling configuration for plugin %s: %w", d.ID, err)
		}
		plugin.AttachConfig(data)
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
