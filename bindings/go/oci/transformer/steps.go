package transformer

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

// inSpan runs fn in a span named name with attrs, and marks the span as failed
// when fn returns an error.
func inSpan[T any](ctx context.Context, name string, attrs []attribute.KeyValue, fn func(context.Context) (T, error)) (_ T, err error) {
	ctx, span := otel.Tracer(ScopeName).Start(ctx, name, trace.WithAttributes(attrs...))
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()
	return fn(ctx)
}
