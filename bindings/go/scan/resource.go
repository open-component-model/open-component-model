package scan

import (
	"maps"
	"slices"
	"strings"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

// Resource identifies a usage: one resource of one component version.
//
// The same content (Digest) can be used by many resources. Findings belong to the
// content, their assessment to the usage.
//
// It is not the resource of an OCM descriptor (descriptor.Resource), and does not
// replace it. A descriptor resource does not say which component version it is part
// of, and it carries what is needed to fetch and verify it: access, labels, relation,
// source references and a structured digest. A Resource is the opposite cut: the
// identity of the usage (component name and version, name, version, type, extra
// identity), the digest of its content as one string and the kind of artefact, and
// nothing a holder could resolve or download with. That is what a scanner is told
// about its target, what rescoring scopes and resource filters are matched on and
// what a usage is stored under. A scanner never sees a component version, a
// repository or a credential, and the scanner contract is JSON that a scanner in any
// language implements, so none of them depends on the descriptor types.
//
// FromDescriptor is the one conversion; code that holds a descriptor (Prepare, Source)
// works with descriptor.Resource.
type Resource struct {
	// ComponentName is the name of the component the resource is part of.
	ComponentName string
	// ComponentVersion is the version of that component.
	ComponentVersion string
	// Name is the resource name.
	Name string
	// Version is the resource version.
	Version string
	// Type is the resource type, for example "ociImage".
	Type string
	// ExtraIdentity is the extra identity of the resource, without the "name" attribute.
	ExtraIdentity map[string]string
	// Digest is the artifact digest in the form "<algorithm>:<hex>" (see DigestString).
	// Empty when the descriptor carries none.
	Digest string
	// Kind is the kind of artefact: KindResource, KindSource or KindRuntime. Empty means
	// KindResource; read it through EffectiveKind.
	Kind string
}

// Kinds of artefact a Resource can be. Scans are about resources. Sources and runtime
// artefacts only carry findings that were reported from outside, and they are told
// apart because findings of some types are assessed for one kind only.
const (
	// KindResource is a resource of a component version.
	KindResource = "resource"
	// KindSource is a source of a component version.
	KindSource = "source"
	// KindRuntime is something that runs and is described by no component version.
	KindRuntime = "runtime"
)

// ValidKind reports whether kind is a kind of artefact, or empty and therefore
// KindResource.
func ValidKind(kind string) bool {
	switch kind {
	case "", KindResource, KindSource, KindRuntime:
		return true
	default:
		return false
	}
}

// EffectiveKind returns the kind of the artefact: Kind, or KindResource when it is
// not set.
func (r Resource) EffectiveKind() string {
	if r.Kind == "" {
		return KindResource
	}
	return r.Kind
}

// FromDescriptor builds the Resource of a descriptor resource in the given component version.
// A nil resource yields a Resource that only names the component version.
func FromDescriptor(component, version string, r *descriptor.Resource) Resource {
	res := Resource{ComponentName: component, ComponentVersion: version}
	if r == nil {
		return res
	}
	res.Kind = KindResource
	res.Name = r.Name
	res.Version = r.Version
	res.Type = r.Type
	res.Digest = DigestString(r.Digest)
	if len(r.ExtraIdentity) > 0 {
		res.ExtraIdentity = maps.Clone(map[string]string(r.ExtraIdentity))
		// The name is not an extra identity attribute; a descriptor that repeats it there
		// must not produce another lineage than one that does not.
		delete(res.ExtraIdentity, "name")
		if len(res.ExtraIdentity) == 0 {
			res.ExtraIdentity = nil
		}
	}
	return res
}

// DigestString renders a descriptor digest as "sha256:<hex>" or "sha512:<hex>".
//
// It returns "" for a nil digest, a digest without value and any hash algorithm other than
// SHA-256 and SHA-512. The algorithm name is matched the way descriptors spell it today
// ("SHA-256") and the way older descriptors do ("sha256").
func DigestString(d *descriptor.Digest) string {
	if d == nil || d.Value == "" {
		return ""
	}
	switch strings.ToUpper(d.HashAlgorithm) {
	case "SHA-256", "SHA256":
		return "sha256:" + d.Value
	case "SHA-512", "SHA512":
		return "sha512:" + d.Value
	default:
		return ""
	}
}

// NormaliseExtraIdentity renders an extra identity as "k1:v1_k2:v2" with the keys in
// alphabetical order. With omitVersion the "version" attribute is left out, which gives
// a key that is stable across the versions of a resource.
func NormaliseExtraIdentity(id map[string]string, omitVersion bool) string {
	if len(id) == 0 {
		return ""
	}
	keys := make([]string, 0, len(id))
	size := 0
	for key, value := range id {
		if omitVersion && key == "version" {
			continue
		}
		keys = append(keys, key)
		size += len(key) + len(value) + 2
	}
	slices.Sort(keys)

	var b strings.Builder
	b.Grow(size)
	for i, key := range keys {
		if i > 0 {
			b.WriteByte('_')
		}
		b.WriteString(key)
		b.WriteByte(':')
		b.WriteString(id[key])
	}
	return b.String()
}

// LineageKey identifies the lineage a usage belongs to across component and resource
// versions: "component_name|name|type|<version-less extra identity>". For an artefact
// that is not a resource the key is prefixed with its kind, "<kind>|": a source and a
// resource of the same name are not one lineage.
func (r Resource) LineageKey() string {
	key := r.ComponentName + "|" + r.Name + "|" + r.Type + "|" + NormaliseExtraIdentity(r.ExtraIdentity, true)
	if kind := r.EffectiveKind(); kind != KindResource {
		return kind + "|" + key
	}
	return key
}
