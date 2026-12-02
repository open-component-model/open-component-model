package componentgraph

import (
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

// ComponentKey identifies a component by name and version.
type ComponentKey struct {
	Name    string
	Version string
}

func (k ComponentKey) String() string {
	return k.Name + ":" + k.Version
}

// Graph is a fully resolved transitive component graph.
type Graph struct {
	// Descriptors contains the resolved descriptors, including the root.
	Descriptors []*descriptor.Descriptor
}
