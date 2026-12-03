package credentials

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"ocm.software/open-component-model/bindings/go/dag"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	attributeIdentity = "attributes.ocm.software/identity"
	//nolint:gosec // gosec thinks this is a hardcoded credential, but it's not.
	attributeCredentials = "attributes.ocm.software/credentials"
	// attributeResolved caches credentials that plugins resolved for the vertex's own
	// identity. It is kept apart from the configured credentials, because a plugin
	// result is only valid for the identity it was resolved for.
	attributeResolved = "attributes.ocm.software/resolved-credentials"
	// attributeOrder is the position of the consumer entry in the merged credential config.
	attributeOrder = "attributes.ocm.software/order"
)

// ErrNoDirectCredentials is returned when a node in the graph does not have any directly
// attached credentials. There might still be credentials available through
// plugins which can be resolved at runtime.
var ErrNoDirectCredentials = errors.New("no direct credentials found in graph")

func newSyncedDag() *syncedDag {
	return &syncedDag{
		dag: dag.NewDirectedAcyclicGraph[string](),
	}
}

type syncedDag struct {
	dagMu sync.RWMutex
	dag   *dag.DirectedAcyclicGraph[string]
}

func (g *syncedDag) getVertex(id string) (v *dag.Vertex[string], ok bool) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	v, ok = g.dag.Vertices[id]
	return v, ok
}

func (g *syncedDag) getIdentity(id string) (runtime.Identity, bool) {
	v, ok := g.getVertex(id)
	if !ok {
		return nil, false
	}
	identity, ok := v.Attributes[attributeIdentity].(runtime.Identity)
	return identity, ok
}

func (g *syncedDag) getCredentials(id string) (runtime.Typed, bool) {
	v, ok := g.getVertex(id)
	if !ok {
		return nil, false
	}
	credentials, ok := v.Attributes[attributeCredentials].(runtime.Typed)
	return credentials, ok
}

func (g *syncedDag) getResolved(id string) (runtime.Typed, bool) {
	v, ok := g.getVertex(id)
	if !ok {
		return nil, false
	}
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	credentials, ok := v.Attributes[attributeResolved].(runtime.Typed)
	return credentials, ok
}

func (g *syncedDag) setResolved(id string, credentials runtime.Typed) {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	v, ok := g.dag.Vertices[id]
	if !ok {
		return
	}
	v.Attributes[attributeResolved] = credentials
}

func (g *syncedDag) setCredentials(id string, credentials runtime.Typed) {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	v, ok := g.dag.Vertices[id]
	if !ok {
		return
	}
	v.Attributes[attributeCredentials] = credentials
}

// setOrder records the position of the consumer entry that configured the vertex. The
// lowest position is kept, because the first matching entry wins.
func (g *syncedDag) setOrder(id string, order int) {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	v, ok := g.dag.Vertices[id]
	if !ok {
		return
	}
	if existing, ok := v.Attributes[attributeOrder].(int); ok && existing <= order {
		return
	}
	v.Attributes[attributeOrder] = order
}

// orderedIdentity is the identity of a configured consumer vertex with its position in
// the merged credential config.
type orderedIdentity struct {
	order    int
	identity runtime.Identity
}

// orderedIdentities returns the identities of all vertices that have a config position,
// sorted by position and then by ID.
func (g *syncedDag) orderedIdentities() []orderedIdentity {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()

	var result []orderedIdentity
	for _, v := range g.dag.Vertices {
		order, ok := v.Attributes[attributeOrder].(int)
		if !ok {
			continue
		}
		identity, ok := v.Attributes[attributeIdentity].(runtime.Identity)
		if !ok {
			continue
		}
		result = append(result, orderedIdentity{order: order, identity: identity})
	}
	slices.SortFunc(result, func(a, b orderedIdentity) int {
		if c := cmp.Compare(a.order, b.order); c != 0 {
			return c
		}
		return strings.Compare(a.identity.String(), b.identity.String())
	})
	return result
}

func (g *syncedDag) addEdge(from, to string, attributes ...map[string]any) error {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	return g.dag.AddEdge(from, to, attributes...)
}

// matchAnyNode returns the vertex of the first consumer entry in the merged credential
// config whose identity matches the provided identity, using the Identity.Match method.
// Merging prepends the configs that load later, so their entries come first. Vertices
// without a config position, such as the targets of plugin edges, are never selected.
// If more than one identity of the same entry matches, the smallest ID wins; all
// identities of an entry have the same credentials.
func (g *syncedDag) matchAnyNode(identity runtime.Identity) (*dag.Vertex[string], error) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()

	var best *dag.Vertex[string]
	bestOrder := 0
	for _, vertex := range g.dag.Vertices {
		order, ok := vertex.Attributes[attributeOrder].(int)
		if !ok {
			continue
		}
		existing, ok := vertex.Attributes[attributeIdentity].(runtime.Identity)
		if !ok || !identity.Match(existing) {
			continue
		}
		if best == nil || order < bestOrder || (order == bestOrder && vertex.ID < best.ID) {
			best, bestOrder = vertex, order
		}
	}
	if best == nil {
		return nil, fmt.Errorf("failed to match any node: %w", ErrNoDirectCredentials)
	}
	return best, nil
}

// addIdentity ensures that a given identity is represented as a vertex in the graph.
// It also establishes edges between the new node and any existing nodes that match with each other.
func (g *syncedDag) addIdentity(identity runtime.Identity) error {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()

	node := identity.String()
	if g.dag.Contains(node) {
		return nil
	}
	if err := g.dag.AddVertex(node, map[string]any{
		attributeIdentity: identity,
	}); err != nil {
		return err
	}
	for _, vertex := range g.dag.Vertices {
		if vertex.ID == node {
			continue
		}
		existing, ok := vertex.Attributes[attributeIdentity].(runtime.Identity)
		if !ok {
			continue
		}
		if identity.Match(existing) {
			if err := g.dag.AddEdge(vertex.ID, node, map[string]any{
				"kind": "cyclic-only",
			}); err != nil {
				return err
			}
		}
		if existing.Match(identity) {
			if err := g.dag.AddEdge(node, vertex.ID, map[string]any{
				"kind": "cyclic-only",
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
