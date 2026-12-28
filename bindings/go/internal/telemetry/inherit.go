package telemetry

import (
	"context"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Span attribute keys that name the component version and the resource a span
// works on. They live here, not in the oci package, because oci imports this
// package.
const (
	AttrComponentName    = "ocm.component.name"
	AttrComponentVersion = "ocm.component.version"
	AttrResourceName     = "ocm.resource.name"
	AttrResourceVersion  = "ocm.resource.version"
)

// inheritedPairs lists the keys [InheritingSpanProcessor] copies. A name and
// its version go together: a child that names another resource must not get the
// version of the parent's resource.
var inheritedPairs = [][2]attribute.Key{
	{AttrComponentName, AttrComponentVersion},
	{AttrResourceName, AttrResourceVersion},
}

// InheritingSpanProcessor copies the component and resource attributes of the
// parent span to each span that starts without them. OpenTelemetry does not do
// this itself, and a backend such as Jaeger matches tags on single spans only,
// so without it the HTTP spans of a component version cannot be searched.
//
// Every span gets the attributes, not only HTTP spans, so they also pass
// through the spans in between. Attributes set on the parent after the child
// started are not copied.
type InheritingSpanProcessor struct{}

var _ sdktrace.SpanProcessor = InheritingSpanProcessor{}

// OnStart copies the attributes. A remote or unsampled parent holds none that
// can be read, so its children stay as they are.
func (InheritingSpanProcessor) OnStart(ctx context.Context, s sdktrace.ReadWriteSpan) {
	current := trace.SpanFromContext(ctx)
	// A span of [RedactingTracerProvider] hides the SDK span, and only the SDK
	// span has readable attributes.
	if wrapped, ok := current.(span); ok {
		current = wrapped.Span
	}
	parent, ok := current.(sdktrace.ReadOnlySpan)
	// The SDK passes the caller's context even for a span started with
	// trace.WithNewRoot, so the span in it is not always the parent.
	if !ok || !s.Parent().Equal(parent.SpanContext()) {
		return
	}
	// Attributes returns the span's own slice and NewSet sorts its input in
	// place, so without a copy children that start at the same time would race.
	inherited := attribute.NewSet(slices.Clone(parent.Attributes())...)
	own := attribute.NewSet(slices.Clone(s.Attributes())...)
	for _, pair := range inheritedPairs {
		if own.HasValue(pair[0]) || own.HasValue(pair[1]) {
			continue
		}
		for _, key := range pair {
			if v, ok := inherited.Value(key); ok {
				s.SetAttributes(attribute.KeyValue{Key: key, Value: v})
			}
		}
	}
}

// OnEnd does nothing.
func (InheritingSpanProcessor) OnEnd(sdktrace.ReadOnlySpan) {}

// Shutdown does nothing.
func (InheritingSpanProcessor) Shutdown(context.Context) error { return nil }

// ForceFlush does nothing.
func (InheritingSpanProcessor) ForceFlush(context.Context) error { return nil }
