package builder

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"sigs.k8s.io/yaml"

	graphRuntime "ocm.software/open-component-model/bindings/go/transform/graph/runtime"
	"ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
)

// recordSpans sets a global tracer provider that records into the returned
// recorder until the test ends.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return rec
}

func spanAttr(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

func TestGraph_Process_SpanPerTransformation(t *testing.T) {
	r := require.New(t)
	recorder := recordSpans(t)

	b := newConcurrencyBuilder(t, newDelegate(t)).WithConcurrency(4)
	tgd := &v1alpha1.TransformationGraphDefinition{}
	r.NoError(yaml.Unmarshal([]byte(independentGraph(3)), tgd))
	graph, err := b.BuildAndCheck(tgd)
	r.NoError(err)

	ctx, root := otel.Tracer("test").Start(t.Context(), "root")
	r.NoError(graph.Process(ctx))
	root.End()

	var nodes []sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == graphRuntime.SpanTransformation {
			nodes = append(nodes, s)
		}
	}
	r.Len(nodes, 3)
	ids := map[string]bool{}
	for _, s := range nodes {
		// Nodes run in parallel, but each one is a direct child of the graph run's span.
		assert.Equal(t, root.SpanContext().SpanID(), s.Parent().SpanID())
		assert.NotEmpty(t, spanAttr(s, graphRuntime.AttrTransformationType))
		ids[spanAttr(s, graphRuntime.AttrTransformationID)] = true
	}
	assert.Len(t, ids, 3, "each node span names its own transformation")
}

func TestGraph_Process_SpanRecordsRetriesAndFailure(t *testing.T) {
	r := require.New(t)
	recorder := recordSpans(t)

	ft := &flakyTransformer{delegate: newDelegate(t), failures: 5, err: errTransient}
	b := newConcurrencyBuilder(t, ft).WithRetry(&graphRuntime.RetryPolicy{
		MaxAttempts: 3,
		Retryable:   func(err error) bool { return errors.Is(err, errTransient) },
	})
	tgd := &v1alpha1.TransformationGraphDefinition{}
	r.NoError(yaml.Unmarshal([]byte(independentGraph(1)), tgd))
	graph, err := b.BuildAndCheck(tgd)
	r.NoError(err)
	r.ErrorIs(graph.Process(t.Context()), errTransient)

	spans := recorder.Ended()
	r.Len(spans, 1)
	span := spans[0]
	assert.Equal(t, codes.Error, span.Status().Code)

	var retries int
	for _, e := range span.Events() {
		if e.Name == graphRuntime.EventRetry {
			retries++
		}
	}
	assert.Equal(t, 2, retries, "three attempts mean two retries")
}
