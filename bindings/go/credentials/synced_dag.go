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

// matchAnyNode returns the vertex whose identity matches the provided identity, using
// the Identity.Match method. If more than one vertex matches, the first matching consumer
// entry in the merged credential config wins; see matchRank.beats for the full order.
// This wildcard search is the reason there can be undiscovered cycles at runtime.
func (g *syncedDag) matchAnyNode(identity runtime.Identity) (*dag.Vertex[string], error) {
	return g.matchAnyNodeExcluding(identity, nil)
}

// matchAnyNodeExcluding is matchAnyNode without the vertices whose IDs are in exclude.
func (g *syncedDag) matchAnyNodeExcluding(identity runtime.Identity, exclude map[string]struct{}) (*dag.Vertex[string], error) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()

	var best *dag.Vertex[string]
	var bestRank matchRank
	for _, vertex := range g.dag.Vertices {
		if _, excluded := exclude[vertex.ID]; excluded {
			continue
		}
		existing, ok := vertex.Attributes[attributeIdentity].(runtime.Identity)
		if !ok {
			continue
		}
		if !identity.Match(existing) {
			continue
		}
		rank := g.rankMatch(vertex)
		if best == nil || rank.beats(bestRank) {
			best, bestRank = vertex, rank
		}
	}
	if best != nil {
		return best, nil
	}
	return nil, fmt.Errorf("failed to match any node: %w", ErrNoDirectCredentials)
}

// vertexCanSupplyCredentials is canSupplyCredentials for callers that do not hold the
// DAG lock.
func (g *syncedDag) vertexCanSupplyCredentials(v *dag.Vertex[string]) bool {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	return g.canSupplyCredentials(v)
}

// canSupplyCredentials reports whether a vertex can produce credentials on its own:
// either it has credentials attached directly, or it has at least one non-cyclic edge
// to a child that resolution can follow. A dependency-only vertex (added solely because
// another entry references it) has neither.
func (g *syncedDag) canSupplyCredentials(v *dag.Vertex[string]) bool {
	if _, ok := v.Attributes[attributeCredentials].(runtime.Typed); ok {
		return true
	}
	for _, edgeAttributes := range v.Edges {
		if edgeAttributes["kind"] != "cyclic-only" {
			return true
		}
	}
	return false
}

// matchRank holds the properties that select one vertex among overlapping matches.
type matchRank struct {
	supplies bool
	order    int
	hasOrder bool
	id       string
}

func (g *syncedDag) rankMatch(v *dag.Vertex[string]) matchRank {
	order, hasOrder := v.Attributes[attributeOrder].(int)
	return matchRank{
		supplies: g.canSupplyCredentials(v),
		order:    order,
		hasOrder: hasOrder,
		id:       v.ID,
	}
}

// beats reports whether r should replace the current best match b:
//  1. A vertex that can supply credentials beats a dependency-only vertex, so a
//     credential-less vertex cannot hide a matching consumer.
//  2. A vertex from a consumer entry beats a vertex without a config position (for
//     example a credential plugin identity).
//  3. The earlier consumer entry in the merged config wins. Merging prepends the
//     configs that load later, so their entries come first.
//  4. The lexicographically smaller ID wins, for vertices without a config position and
//     for identities of the same consumer entry.
func (r matchRank) beats(b matchRank) bool {
	if r.supplies != b.supplies {
		return r.supplies
	}
	if r.hasOrder != b.hasOrder {
		return r.hasOrder
	}
	if r.hasOrder && r.order != b.order {
		return r.order < b.order
	}
	return r.id < b.id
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
