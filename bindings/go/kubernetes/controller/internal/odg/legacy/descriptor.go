package legacy

import (
	"encoding/json/jsontext"

	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// The descriptor as odg-core writes it.
//
// odg-core serialises the dataclasses of its OCM model with dataclasses.asdict
// (util.dict_serialisation): every member of a class is written, whether or not the
// descriptor names it. A member the descriptor leaves out has its default there: an
// empty list for labels, source references, signatures and nested digests, an empty
// object for an extra identity, null for a digest, the version of a label or a source
// and the creation time. Clients read these members without asking whether they exist
// (the dashboard iterates the extra identity of every resource), so the types of this
// file write all of them, always. The v2 types of the OCM bindings leave empty members
// out, which is right for a descriptor and wrong for this answer.

// wireLabel is a label (ocm.Label).
type wireLabel struct {
	Name    string         `json:"name"`
	Value   jsontext.Value `json:"value"`
	Version *string        `json:"version"`
	Signing bool           `json:"signing"`
}

// wireSourceRef is a reference of a resource to a source (ocm.SourceReference).
type wireSourceRef struct {
	IdentitySelector map[string]string `json:"identitySelector"`
	Labels           []wireLabel       `json:"labels"`
}

// wireResource is a resource (ocm.Resource).
type wireResource struct {
	Name          string              `json:"name"`
	Version       string              `json:"version"`
	Type          string              `json:"type"`
	Access        *ocmruntime.Raw     `json:"access"`
	Digest        *v2.Digest          `json:"digest"`
	ExtraIdentity map[string]string   `json:"extraIdentity"`
	Relation      v2.ResourceRelation `json:"relation"`
	Labels        []wireLabel         `json:"labels"`
	SrcRefs       []wireSourceRef     `json:"srcRefs"`
}

// wireSource is a source (ocm.Source).
type wireSource struct {
	Name          string            `json:"name"`
	Access        *ocmruntime.Raw   `json:"access"`
	Version       *string           `json:"version"`
	ExtraIdentity map[string]string `json:"extraIdentity"`
	Type          string            `json:"type"`
	Labels        []wireLabel       `json:"labels"`
}

// wireReference is a reference to a component version (ocm.ComponentReference).
type wireReference struct {
	Name          string            `json:"name"`
	ComponentName string            `json:"componentName"`
	Version       string            `json:"version"`
	Digest        *v2.Digest        `json:"digest"`
	ExtraIdentity map[string]string `json:"extraIdentity"`
	Labels        []wireLabel       `json:"labels"`
}

// wireComponent is a component version (ocm.Component).
type wireComponent struct {
	Name               string            `json:"name"`
	Version            string            `json:"version"`
	RepositoryContexts []*ocmruntime.Raw `json:"repositoryContexts"`
	Provider           string            `json:"provider"`
	Sources            []wireSource      `json:"sources"`
	References         []wireReference   `json:"componentReferences"`
	Resources          []wireResource    `json:"resources"`
	Labels             []wireLabel       `json:"labels"`
	CreationTime       *string           `json:"creationTime"`
}

// wireDescriptor is a component descriptor (ocm.ComponentDescriptor).
type wireDescriptor struct {
	Meta          v2.Meta           `json:"meta"`
	Component     wireComponent     `json:"component"`
	Signatures    []v2.Signature    `json:"signatures"`
	NestedDigests []v2.NestedDigest `json:"nestedDigests"`
}

// listed returns a list that is written as a list also when it is empty.
func listed[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

func wireLabels(labels []v2.Label) []wireLabel {
	out := make([]wireLabel, 0, len(labels))
	for _, label := range labels {
		out = append(out, wireLabel{Name: label.Name, Value: label.Value, Version: orNull(label.Version), Signing: label.Signing})
	}
	return out
}

func wireIdentity(identity ocmruntime.Identity) map[string]string {
	out := make(map[string]string, len(identity))
	for name, value := range identity {
		out[name] = value
	}
	return out
}

// wireComponentOf returns a component of a v2 descriptor as odg-core writes it.
func wireComponentOf(component *v2.Component) wireComponent {
	out := wireComponent{
		Name:               component.Name,
		Version:            component.Version,
		RepositoryContexts: listed(component.RepositoryContexts),
		Provider:           component.Provider,
		Sources:            make([]wireSource, 0, len(component.Sources)),
		References:         make([]wireReference, 0, len(component.References)),
		Resources:          make([]wireResource, 0, len(component.Resources)),
		Labels:             wireLabels(component.Labels),
		CreationTime:       orNull(component.CreationTime),
	}
	for i := range component.Sources {
		source := &component.Sources[i]
		out.Sources = append(out.Sources, wireSource{
			Name: source.Name, Access: source.Access, Version: orNull(source.Version),
			ExtraIdentity: wireIdentity(source.ExtraIdentity), Type: source.Type, Labels: wireLabels(source.Labels),
		})
	}
	for i := range component.References {
		reference := &component.References[i]
		wire := wireReference{
			Name: reference.Name, ComponentName: reference.Component, Version: reference.Version,
			ExtraIdentity: wireIdentity(reference.ExtraIdentity), Labels: wireLabels(reference.Labels),
		}
		if reference.Digest != (v2.Digest{}) {
			wire.Digest = &reference.Digest
		}
		out.References = append(out.References, wire)
	}
	for i := range component.Resources {
		resource := &component.Resources[i]
		wire := wireResource{
			Name: resource.Name, Version: resource.Version, Type: resource.Type, Access: resource.Access, Digest: resource.Digest,
			ExtraIdentity: wireIdentity(resource.ExtraIdentity), Relation: resource.Relation, Labels: wireLabels(resource.Labels),
			SrcRefs: make([]wireSourceRef, 0, len(resource.SourceRefs)),
		}
		for _, ref := range resource.SourceRefs {
			wire.SrcRefs = append(wire.SrcRefs, wireSourceRef{IdentitySelector: wireIdentity(ref.IdentitySelector), Labels: wireLabels(ref.Labels)})
		}
		out.Resources = append(out.Resources, wire)
	}
	return out
}

// wireDescriptorOf returns a v2 descriptor as odg-core writes it.
func wireDescriptorOf(desc *v2.Descriptor) wireDescriptor {
	return wireDescriptor{
		Meta:          desc.Meta,
		Component:     wireComponentOf(&desc.Component),
		Signatures:    listed(desc.Signatures),
		NestedDigests: listed(desc.NestedDigests),
	}
}
