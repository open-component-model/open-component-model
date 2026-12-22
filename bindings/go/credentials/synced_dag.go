package credentials

import (
	"errors"
	"fmt"
	"sync"

	"ocm.software/open-component-model/bindings/go/dag"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	attributeIdentity = "attributes.ocm.software/identity"
	//nolint:gosec // gosec thinks this is a hardcoded credential, but it's not.
	attributeCredentials = "attributes.ocm.software/credentials"
)

// ErrNoDirectCredentials is returned when a node in the graph does not have any directly
// attached credentials. There might still be credentials available through
// plugins which can be resolved at runtime.
var ErrNoDirectCredentials = errors.New("no direct credentials found in graph")

func newSyncedDag() *syncedDag {
	return &syncedDag{
		dag:      dag.NewDirectedAcyclicGraph[string](),
		resolved: make(map[string]runtime.Typed),
	}
}

type syncedDag struct {
	dagMu sync.RWMutex
	dag   *dag.DirectedAcyclicGraph[string]
	// resolved caches plugin-resolved credentials keyed by the exact requesting identity
	// string, so repeated versioned lookups reuse the cached result while keeping
	// different requesting spellings isolated.
	resolved map[string]runtime.Typed
	// lookup holds the configured consumer entries in config order and is the order in
	// which matchAnyNode searches. A vertex that is not in it, such as the target of a
	// plugin edge, is never selected by a lookup.
	lookup []lookupEntry
}

// lookupEntry is the identity of a configured consumer entry and the ID of the vertex
// that carries its credentials.
type lookupEntry struct {
	identity runtime.Identity
	node     string
}

func (g *syncedDag) getVertex(id string) (v *dag.Vertex[string], ok bool) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	v, ok = g.dag.Vertices[id]
	return v, ok
}

// attributeOf reads a vertex attribute. Attributes are written while credentials
// resolve, so reads are guarded as well.
func attributeOf[T any](g *syncedDag, id, attribute string) (value T, ok bool) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	v, ok := g.dag.Vertices[id]
	if !ok {
		return value, false
	}
	value, ok = v.Attributes[attribute].(T)
	return value, ok
}

// setAttribute writes a vertex attribute. An unknown vertex is ignored.
func (g *syncedDag) setAttribute(id, attribute string, value any) {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	v, ok := g.dag.Vertices[id]
	if !ok {
		return
	}
	v.Attributes[attribute] = value
}

func (g *syncedDag) getIdentity(id string) (runtime.Identity, bool) {
	return attributeOf[runtime.Identity](g, id, attributeIdentity)
}

func (g *syncedDag) getCredentials(id string) (runtime.Typed, bool) {
	return attributeOf[runtime.Typed](g, id, attributeCredentials)
}

func (g *syncedDag) setCredentials(id string, credentials runtime.Typed) {
	g.setAttribute(id, attributeCredentials, credentials)
}

func (g *syncedDag) getResolved(id string) (runtime.Typed, bool) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	creds, ok := g.resolved[id]
	return creds, ok
}

func (g *syncedDag) setResolved(id string, credentials runtime.Typed) {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	g.resolved[id] = credentials
}

func (g *syncedDag) addEdge(from, to string, attributes ...map[string]any) error {
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	return g.dag.AddEdge(from, to, attributes...)
}

// addConsumer adds the identity of a consumer entry to the graph and appends it to the
// lookup order. Callers pass the identities in config order, with the ones that an
// earlier entry already configures removed.
func (g *syncedDag) addConsumer(identity runtime.Identity) (string, error) {
	if err := g.addIdentity(identity); err != nil {
		return "", err
	}
	node := identity.String()
	g.dagMu.Lock()
	defer g.dagMu.Unlock()
	g.lookup = append(g.lookup, lookupEntry{identity: identity, node: node})
	return node, nil
}

// matchAnyNode returns the vertex of the first consumer entry in lookup order whose
// identity matches the provided identity, using the Identity.Match method. Merging the
// credential configs prepends the consumers of a config that loads later, so the config
// that loads last is searched first.
func (g *syncedDag) matchAnyNode(identity runtime.Identity) (*dag.Vertex[string], error) {
	g.dagMu.RLock()
	defer g.dagMu.RUnlock()
	for _, entry := range g.lookup {
		if identity.Match(entry.identity) {
			return g.dag.Vertices[entry.node], nil
		}
	}
	return nil, fmt.Errorf("failed to match any node: %w", ErrNoDirectCredentials)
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
