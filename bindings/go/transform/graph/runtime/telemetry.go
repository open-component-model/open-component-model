package runtime

import (
	"go.opentelemetry.io/otel/attribute"

	"ocm.software/open-component-model/bindings/go/transform/graph"
)

// ScopeName is the instrumentation scope of the graph runtime tracer.
const ScopeName = "ocm.software/open-component-model/bindings/go/transform/graph/runtime"

// SpanTransformation covers one transformation node, from resolving its
// expressions to the end of its last Transform attempt. Nodes run in parallel,
// so their spans are siblings below the span in the context of the graph run.
const SpanTransformation = "Transformation.Process"

// Span attribute keys and the retry event.
const (
	AttrTransformationID    = "ocm.transformation.id"
	AttrTransformationType  = "ocm.transformation.type"
	AttrTransformationLabel = "ocm.transformation.label"

	// EventRetry is added to the node span before each retry, with
	// [AttrAttempt] (the failed attempt, from 1) and [AttrError].
	EventRetry  = "retry"
	AttrAttempt = "ocm.retry.attempt"
	AttrError   = "error.message"
)

func transformationAttrs(t *graph.Transformation) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(AttrTransformationID, t.ID),
		attribute.String(AttrTransformationType, t.Type.String()),
	}
	if t.Label != "" {
		attrs = append(attrs, attribute.String(AttrTransformationLabel, t.Label))
	}
	return attrs
}
