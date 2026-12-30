package oci

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

// ScopeName is the instrumentation scope of the tracer of this package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci"

// Span names and span attribute keys of the repository reads and the local
// resource upload. A span ends when its method returns, so a lazy blob read
// later is not part of it.
const (
	SpanGetComponentVersion = "Repository.GetComponentVersion"
	SpanReadDescriptor      = "Repository.ReadDescriptor"
	SpanGetLocalResource    = "Repository.GetLocalResource"
	SpanAddLocalResource    = "Repository.AddLocalResource"

	AttrComponentName    = telemetry.AttrComponentName
	AttrComponentVersion = telemetry.AttrComponentVersion
	AttrResourceName     = telemetry.AttrResourceName
	AttrResourceVersion  = telemetry.AttrResourceVersion

	attrOCIDigest    = "ocm.oci.digest"
	attrOCIMediaType = "ocm.oci.media_type"
)

// setComponent adds the component version to the span in ctx.
func setComponent(ctx context.Context, component, version string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String(AttrComponentName, component),
		attribute.String(AttrComponentVersion, version),
	)
}
