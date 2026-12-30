package transformer

import (
	"go.opentelemetry.io/otel/attribute"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// ScopeName is the instrumentation scope of the tracer of this package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci/transformer"

// Span names of the transformer steps. The graph runtime wraps each Transform
// call in a Transformation.Process span that names the transformer, so these
// spans are its children and are named per step, not per transformer. A blob
// returned by a get or download step is read lazily, so the time to read it
// falls into the step that consumes it (BufferBlob, UploadResource, or
// oci.SpanAddLocalResource of the target repository).
const (
	SpanGetRepository          = "Transformer.GetRepository"
	SpanGetComponentVersion    = "Transformer.GetComponentVersion"
	SpanAddComponentVersion    = "Transformer.AddComponentVersion"
	SpanGetLocalResource       = "Transformer.GetLocalResource"
	SpanOpenBlob               = "Transformer.OpenBlob"
	SpanBufferBlob             = "Transformer.BufferBlob"
	SpanDownloadResource       = "Transformer.DownloadResource"
	SpanUploadResource         = "Transformer.UploadResource"
	SpanDownloadResourceStream = "Transformer.DownloadResourceStream"
	SpanUploadResourceStream   = "Transformer.UploadResourceStream"
)

// Span attribute keys. Component attributes use oci.AttrComponentName and
// oci.AttrComponentVersion.
const (
	AttrResourceName    = oci.AttrResourceName
	AttrResourceVersion = oci.AttrResourceVersion
	AttrRepositoryType  = "ocm.repository.type"
)

func resourceAttrs(res *descriptor.Resource) []attribute.KeyValue {
	if res == nil {
		return nil
	}
	return []attribute.KeyValue{
		attribute.String(AttrResourceName, res.Name),
		attribute.String(AttrResourceVersion, res.Version),
	}
}

// identityAttrs names the resource of a resource identity. A missing version
// is left out.
func identityAttrs(identity runtime.Identity) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String(AttrResourceName, identity[descriptor.IdentityAttributeName])}
	if v, ok := identity[descriptor.IdentityAttributeVersion]; ok {
		attrs = append(attrs, attribute.String(AttrResourceVersion, v))
	}
	return attrs
}

func repositoryAttrs(spec runtime.Typed) []attribute.KeyValue {
	if spec == nil {
		return nil
	}
	return []attribute.KeyValue{attribute.String(AttrRepositoryType, spec.GetType().String())}
}
