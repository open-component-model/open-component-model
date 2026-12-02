package componentgraph

import (
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

func newReference(name, component, version string) descriptor.Reference {
	ref := descriptor.Reference{Component: component}
	ref.Name = name
	ref.Version = version
	return ref
}

type descriptorOption func(*descriptor.Descriptor)

func withReferences(refs ...descriptor.Reference) descriptorOption {
	return func(d *descriptor.Descriptor) { d.Component.References = refs }
}

func newDescriptor(name, version string, opts ...descriptorOption) *descriptor.Descriptor {
	d := &descriptor.Descriptor{}
	d.Meta.Version = "v2"
	d.Component.Name = name
	d.Component.Version = version
	d.Component.Provider = descriptor.Provider{Name: "ocm.software"}
	for _, opt := range opts {
		opt(d)
	}
	return d
}
