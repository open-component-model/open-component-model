package digestprocessor

import (
	"context"
	"fmt"
	"sync"

	"ocm.software/open-component-model/bindings/go/constructor"
	digestprocessorv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/digestprocessor/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	mtypes "ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type constructedPlugin struct {
	Plugin  digestprocessorv1.ResourceDigestProcessorContract
	process plugins.Process
}

// NewDigestProcessorRegistry creates a new registry and initializes maps.
func NewDigestProcessorRegistry(ctx context.Context) *RepositoryRegistry {
	return &RepositoryRegistry{
		ctx:                            ctx,
		capabilities:                   make(map[string]digestprocessorv1.CapabilitySpec),
		scheme:                         runtime.NewScheme(runtime.WithAllowUnknown()),
		registry:                       make(map[runtime.Type]mtypes.Plugin),
		constructedPlugins:             make(map[string]*constructedPlugin),
		internalDigestProcessorPlugins: make(map[runtime.Type]constructor.ResourceDigestProcessor),
		portablePlugins:                make(map[runtime.Type]constructor.ResourceDigestProcessor),
	}
}

// RegisterInternalDigestProcessorPlugin can be called by actual implementations in the source.
// It will register any implementations directly for a given type and capability.
func (r *RepositoryRegistry) RegisterInternalDigestProcessorPlugin(
	plugin BuiltinDigestProcessorPlugin,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for providerType, providerTypeAliases := range plugin.GetResourceRepositoryScheme().GetTypes() {
		if err := r.scheme.RegisterSchemeType(plugin.GetResourceRepositoryScheme(), providerType); err != nil {
			return fmt.Errorf("failed to register provider type %v: %w", providerType, err)
		}

		// Reject a type already served by a portable or native plugin: a type is
		// served by exactly one plugin across all sources. Built-ins normally
		// register first at startup, but enforce the invariant symmetrically.
		if by := r.typeClaimedBy(providerType); by != "" {
			return fmt.Errorf("a digest processor for type %q is already registered by %s", providerType, by)
		}

		r.internalDigestProcessorPlugins[providerType] = plugin
		for _, alias := range providerTypeAliases {
			r.internalDigestProcessorPlugins[alias] = r.internalDigestProcessorPlugins[providerType]
		}
	}

	return nil
}

// RepositoryRegistry holds all plugins that implement digest processor capabilities.
type RepositoryRegistry struct {
	ctx                            context.Context
	mu                             sync.Mutex
	scheme                         *runtime.Scheme
	capabilities                   map[string]digestprocessorv1.CapabilitySpec
	registry                       map[runtime.Type]mtypes.Plugin
	constructedPlugins             map[string]*constructedPlugin
	internalDigestProcessorPlugins map[runtime.Type]constructor.ResourceDigestProcessor
	// portablePlugins holds portable (WebAssembly) digest processors keyed by the
	// resource type they handle. They are looked up BEFORE the scheme-based
	// internal/external routing so a portable plugin need not have a Go prototype
	// registered in the scheme.
	portablePlugins map[runtime.Type]constructor.ResourceDigestProcessor
}

// Shutdown shuts down all _STARTED_ plugins.
func (r *RepositoryRegistry) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	processes := make([]plugins.Process, 0, len(r.constructedPlugins))
	for _, p := range r.constructedPlugins {
		processes = append(processes, p.process)
	}

	return plugins.ShutdownAll(ctx, processes)
}

// AddPlugin takes a plugin discovered by the manager and adds it to the stored plugin registry.
// This function will return an error if the given capability + type already has a registered plugin.
// Multiple plugins for the same cap+typ is not allowed.
func (r *RepositoryRegistry) AddPlugin(plugin mtypes.Plugin, spec runtime.Typed) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	capability := digestprocessorv1.CapabilitySpec{}
	if err := digestprocessorv1.Scheme.Convert(spec, &capability); err != nil {
		return fmt.Errorf("failed to convert object: %w", err)
	}
	if _, ok := r.capabilities[plugin.ID]; ok {
		return fmt.Errorf("plugin with ID %s already registered", plugin.ID)
	}
	r.capabilities[plugin.ID] = capability

	for _, typ := range capability.SupportedAccessTypes {
		if by := r.typeClaimedBy(typ.Type); by != "" {
			return fmt.Errorf("a digest processor for type %q is already registered by %s", typ.Type, by)
		}
		// Note: No need to be more intricate because we know the endpoints, and we have a specific plugin here.
		r.registry[r.canonicalType(typ.Type)] = plugin
	}

	return nil
}

func startAndReturnPlugin(ctx context.Context, r *RepositoryRegistry, plugin *mtypes.Plugin) (digestprocessorv1.ResourceDigestProcessorContract, error) {
	if err := plugin.Cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start plugin: %s, %w", plugin.ID, err)
	}

	client, loc, err := plugins.WaitForPlugin(ctx, plugin)
	if err != nil {
		return nil, fmt.Errorf("failed to wait for plugin to start: %w", err)
	}

	go plugins.StartLogStreamer(r.ctx, plugin)

	digestPlugin := NewDigestProcessorPlugin(client, plugin.ID, plugin.Path, plugin.Config, loc, r.capabilities[plugin.ID])
	r.constructedPlugins[plugin.ID] = &constructedPlugin{
		Plugin:  digestPlugin,
		process: plugins.NewProcess(plugin, client, loc),
	}

	return digestPlugin, nil
}

// canonicalType resolves typ to its canonical (default) form via the scheme so
// that alias spellings of a scheme-known type collapse to one key. The scheme
// only knows an alias->canonical mapping for types a built-in has registered
// (RegisterSchemeType); portable and native plugins supply raw types with no
// alias metadata, so differing spellings of a type that no built-in defines
// have no canonical authority to unify them and are returned unchanged.
func (r *RepositoryRegistry) canonicalType(typ runtime.Type) runtime.Type {
	if canon, ok := r.scheme.ResolveCanonicalType(typ); ok {
		return canon
	}
	return typ
}

// typeClaimedBy reports whether the (canonicalized) type is already claimed by
// a digest processor from ANY source -- internal (built-in), portable, or
// native -- returning a human description of the claimant, or "" if unclaimed.
// A resource type may be served by exactly one plugin across all sources; this
// is the cross-source enforcement of that invariant (mirroring the native
// AddPlugin and credential-type registration behavior).
func (r *RepositoryRegistry) typeClaimedBy(typ runtime.Type) string {
	canon := r.canonicalType(typ)
	// Only the native claimant is named by ID: mtypes.Plugin carries a stable
	// ID, whereas built-ins are identified solely by their Go type (no ID) and a
	// portable plugin's id is unexported and not reachable through the stored
	// constructor.ResourceDigestProcessor interface -- so those name only the
	// source kind. The error also names the conflicting type, which is what the
	// operator needs to locate the offending registration.
	if _, ok := r.internalDigestProcessorPlugins[canon]; ok {
		return "an internal (built-in) plugin"
	}
	if _, ok := r.portablePlugins[canon]; ok {
		return "a portable plugin"
	}
	if v, ok := r.registry[canon]; ok {
		return fmt.Sprintf("native plugin %q", v.ID)
	}
	return ""
}

func (r *RepositoryRegistry) GetPlugin(ctx context.Context, spec runtime.Typed) (constructor.ResourceDigestProcessor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Canonicalize the request so alias spellings resolve to the type the
	// plugins were registered under. DefaultType mutates spec in place to its
	// default/canonical type when the scheme knows it.
	_, _ = r.scheme.DefaultType(spec)
	typ := r.canonicalType(spec.GetType())

	// Resolution order is internal (built-in) -> portable -> native. Collisions
	// across sources are rejected at registration time, so at most one source
	// can serve a given type and the order is purely a fast path: internal
	// built-ins are the common case and are a cheap map lookup, portable next,
	// and only a type served by neither falls through to the external plugin.
	if r.scheme.IsRegistered(typ) {
		p, ok := r.internalDigestProcessorPlugins[typ]
		if !ok {
			return nil, fmt.Errorf("no internal plugin registered for type %v", typ)
		}
		return p, nil
	}
	if p, ok := r.portablePlugins[typ]; ok {
		return p, nil
	}

	plugin, err := r.getPlugin(ctx, typ)
	if err != nil {
		return nil, fmt.Errorf("failed to get plugin for typ %q: %w", typ, err)
	}

	return r.externalToResourceDigestProcessorPluginConverter(plugin, r.scheme), nil
}

func (r *RepositoryRegistry) getPlugin(ctx context.Context, typ runtime.Type) (digestprocessorv1.ResourceDigestProcessorContract, error) {
	plugin, ok := r.registry[typ]
	if !ok {
		return nil, fmt.Errorf("failed to get plugin for typ %q", typ)
	}

	if existingPlugin, ok := r.constructedPlugins[plugin.ID]; ok {
		return existingPlugin.Plugin, nil
	}

	return startAndReturnPlugin(ctx, r, &plugin)
}
