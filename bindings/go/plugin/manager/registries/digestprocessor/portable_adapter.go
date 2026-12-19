package digestprocessor

import (
	"context"
	"fmt"

	"ocm.software/open-component-model/bindings/go/constructor"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// portableDigestProcessor adapts a loaded portable (WebAssembly) plugin to the
// constructor.ResourceDigestProcessor interface the registry hands to callers.
// Each method marshals to the portable CBOR Request, invokes the matching export
// through the runner (carrying the plugin's compiled privilege Enforcer), and
// maps the Response back. It is the portable peer of the native (subprocess)
// digest-processor implementation; from the registry's and callers' point of
// view it is just another ResourceDigestProcessor.
type portableDigestProcessor struct {
	plugin   *portable.Plugin
	enforcer *privilege.Enforcer
}

var _ constructor.ResourceDigestProcessor = (*portableDigestProcessor)(nil)

// GetResourceDigestProcessorCredentialConsumerIdentity returns no identity: the
// Stage-0 digest processor needs no credentials (it computes a digest over the
// resource identity). A future portable digest processor that reads remote bytes
// of a custom access type would return a real identity here, gated by
// ocm:use-credential (see ADR 0036 per-contract credential-reduction table).
func (p *portableDigestProcessor) GetResourceDigestProcessorCredentialConsumerIdentity(_ context.Context, _ *descriptor.Resource) (runtime.Identity, error) {
	return nil, nil
}

// ProcessResourceDigest invokes the plugin's ProcessResourceDigest export and
// records the returned digest value on a copy of the resource.
func (p *portableDigestProcessor) ProcessResourceDigest(ctx context.Context, resource *descriptor.Resource, _ runtime.Typed) (*descriptor.Resource, error) {
	if resource == nil {
		return nil, fmt.Errorf("resource is required")
	}
	req := portable.Request{
		ResourceName:    resource.Name,
		ResourceVersion: resource.Version,
	}
	res, err := p.plugin.InvokeWith(ctx, portable.ExportProcessResourceDigest, req, portable.InvokeOptions{
		Enforcer: p.enforcer,
	})
	if err != nil {
		return nil, fmt.Errorf("portable digest processor invocation failed: %w", err)
	}
	if res.Err != nil {
		return nil, fmt.Errorf("portable digest processor reported an error: %s", res.Err.Message)
	}

	out := resource.DeepCopy()
	out.Digest = &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "genericBlobDigest/v1",
		Value:                  res.Response.Digest,
	}
	return out, nil
}

// RegisterPortableDigestProcessorPlugin registers a loaded portable plugin as the
// digest processor for each of the given resource types. The adapter is held in
// a dedicated portable map that GetPlugin consults first (by exact type), so a
// portable plugin needs no Go prototype registered in the scheme. enforcer
// carries the plugin's compiled, user-granted privilege policy and is consulted
// at every host-brokered operation the plugin performs.
func (r *RepositoryRegistry) RegisterPortableDigestProcessorPlugin(plugin *portable.Plugin, enforcer *privilege.Enforcer, supportedTypes []runtime.Type) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	adapter := &portableDigestProcessor{plugin: plugin, enforcer: enforcer}
	for _, typ := range supportedTypes {
		if by := r.typeClaimedBy(typ); by != "" {
			return fmt.Errorf("a digest processor for type %q is already registered by %s", typ, by)
		}
		r.portablePlugins[r.canonicalType(typ)] = adapter
	}
	return nil
}
