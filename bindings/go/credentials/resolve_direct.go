package credentials

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"

	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/dag"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// resolveFromGraph resolves credentials for a given identity by traversing the graph.
// Returns a runtime.Typed credential stored on the matching node.
func (g *Graph) resolveFromGraph(ctx context.Context, identity runtime.Identity) (runtime.Typed, error) {
	// Canonicalize only for node lookup so plugins still receive the original identity.
	lookup := g.canonicalizeConsumerIdentity(identity)
	vertex, err := g.matchAnyNode(lookup)
	if err != nil {
		return nil, err
	}
	return g.resolveVertex(ctx, vertex, identity)
}

// resolveVertex resolves credentials for identity from the given vertex. Plugin edges
// are followed by vertex ID: the edge already names its target, and matching the child
// identity again could select a different, earlier consumer entry. A target without a
// consumer entry of its own has no credentials, so its plugin receives none.
func (g *Graph) resolveVertex(ctx context.Context, vertex *dag.Vertex[string], identity runtime.Identity) (runtime.Typed, error) {
	// Check for cancellation to exit early
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Leaf node: return the configured credentials directly.
	if creds, configured := g.getCredentials(vertex.ID); configured {
		return creds, nil
	}

	node := identity.String()
	cacheable := g.canonicalizeConsumerIdentity(identity).String() == vertex.ID

	// A plugin result is only reused for the exact requesting identity it was resolved for,
	// because the plugin receives the requesting identity.
	if cacheable {
		if creds, cached := g.getResolved(node); cached {
			return creds, nil
		}
	}

	// Non–leaf node: recursively resolve each child and merge the results.
	var resolved []runtime.Typed
	for edgeID, edgeAttributes := range vertex.Edges {
		if edgeAttributes["kind"] == "cyclic-only" {
			continue
		}
		childVertex, ok := g.getVertex(edgeID)
		if !ok {
			return nil, fmt.Errorf("no credentials for node %q available: child node %q not found", vertex.ID, edgeID)
		}
		childID, ok := g.getIdentity(edgeID)
		if !ok {
			return nil, fmt.Errorf("no credentials for node %q available: child node %q has no identity", vertex.ID, edgeID)
		}
		childCredentials, err := g.resolveVertex(ctx, childVertex, childID)
		if err != nil {
			return nil, err
		}
		plugin, err := g.credentialPluginProvider.GetCredentialPlugin(ctx, childID)
		if err != nil {
			return nil, fmt.Errorf("could not get credential plugin for node %q: %w", edgeID, err)
		}

		// Let the plugin resolve the child's credentials.
		credentials, err := plugin.Resolve(ctx, identity, childCredentials)
		if err != nil {
			return nil, fmt.Errorf("no credentials for node %q resolved from plugin: %w", edgeID, err)
		}
		if credentials != nil {
			resolved = append(resolved, credentials)
		}
	}

	// Merge the resolved credentials into the result
	merged, err := mergeTyped(resolved, g.credentialTypeScheme())
	if err != nil {
		return nil, fmt.Errorf("merging credentials for node %q: %w", node, err)
	}

	// Cache the result only for the vertex's own identity (keyed by the exact requesting
	// identity string). A different identity may name another vertex, and the plugin result
	// for one identity is not valid for another.
	if cacheable {
		g.setResolved(node, merged)
	}

	return merged, nil
}

// mergeTyped combines multiple resolved typed credentials into a single value,
// preserving the original map-merge semantic (later entries override earlier
// ones per field).
//
// The scheme must know every input's runtime type so scheme.Convert can
// serialize it to runtime.Raw.
func mergeTyped(creds []runtime.Typed, scheme *runtime.Scheme) (runtime.Typed, error) {
	switch len(creds) {
	case 0:
		return nil, nil
	case 1:
		return creds[0], nil
	}

	if scheme == nil {
		return nil, fmt.Errorf("scheme is nil")
	}

	// Using [runtime.Unstructured] here is not beneficial,
	// since we are working with shallow map[string]string data and not with nested JSON types.
	merged := make(map[string]string)
	for _, c := range creds {
		// DirectCredentials nests its values under "properties", every other
		// typed credential carries its fields at the top level.
		if dc, ok := c.(*v1.DirectCredentials); ok {
			maps.Copy(merged, dc.Properties)
			continue
		}

		var raw runtime.Raw
		if err := scheme.Convert(c, &raw); err != nil {
			return nil, fmt.Errorf("converting credential of type %T to raw: %w", c, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw.Data, &fields); err != nil {
			return nil, fmt.Errorf("unmarshaling raw credential of type %s: %w", raw.Type, err)
		}
		for k, v := range fields {
			if k == "type" {
				continue
			}
			if v == nil {
				continue
			}
			merged[k] = fmt.Sprint(v)
		}
	}

	return &v1.DirectCredentials{
		Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
		Properties: merged,
	}, nil
}
