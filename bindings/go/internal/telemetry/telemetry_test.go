package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

func TestInit(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	var requests atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/traces" {
			requests.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL+"/v1/traces")

	shutdown, err := Init(t.Context(), "test", "1.2.3")
	require.NoError(t, err)
	require.IsType(t, &sdktrace.TracerProvider{}, otel.GetTracerProvider())
	assert.ElementsMatch(t, []string{"traceparent", "tracestate", "baggage"}, otel.GetTextMapPropagator().Fields())

	// A sampled parent makes the child sampled, whatever the ratio.
	parent := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	}))
	_, span := otel.Tracer("test").Start(parent, "span")
	ro, ok := span.(sdktrace.ReadOnlySpan)
	require.True(t, ok)
	res := ro.Resource().Set()
	name, _ := res.Value("service.name")
	ver, _ := res.Value("service.version")
	assert.Equal(t, "test", name.AsString())
	assert.Equal(t, "1.2.3", ver.AsString())
	span.End()
	// Shutdown flushes the batch, so the span has reached the collector when it returns.
	require.NoError(t, shutdown(t.Context()))
	assert.Equal(t, int32(1), requests.Load())
}

func TestInit_SamplerFromEnvironment(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")

	shutdown, err := Init(t.Context(), "test", "1.2.3")
	require.NoError(t, err)
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	// With the default sampler a sampled parent would make this span sampled.
	parent := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	}))
	_, span := otel.Tracer("test").Start(parent, "span")
	defer span.End()
	assert.False(t, span.SpanContext().IsSampled())
}

func TestEnabled(t *testing.T) {
	tests := []struct {
		name, endpoint, tracesEndpoint string
		want                           bool
	}{
		{name: "no endpoint"},
		{name: "endpoint", endpoint: "http://127.0.0.1:4318", want: true},
		{name: "traces endpoint", tracesEndpoint: "http://127.0.0.1:4318/v1/traces", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tt.endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tt.tracesEndpoint)
			assert.Equal(t, tt.want, Enabled())
		})
	}
}

func TestShutdown(t *testing.T) {
	prev := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	t.Run("flushes the global SDK provider", func(t *testing.T) {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		otel.SetTracerProvider(tp)

		_, span := otel.Tracer("test").Start(t.Context(), "span")
		span.End()
		Shutdown()

		assert.Len(t, rec.Ended(), 1)
		// A stopped provider starts no more recording spans.
		_, after := tp.Tracer("test").Start(t.Context(), "after")
		defer after.End()
		assert.False(t, after.IsRecording())
	})

	t.Run("ignores a non-SDK provider", func(t *testing.T) {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		assert.NotPanics(t, Shutdown)
	})
}

func TestSetup(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	t.Run("without endpoint changes nothing", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		before := otel.GetTracerProvider()

		shutdown, err := Setup(t.Context(), "test", "1.2.3")
		require.NoError(t, err)
		assert.Same(t, before, otel.GetTracerProvider())
		assert.NotPanics(t, shutdown)
	})

	t.Run("with endpoint sets and stops the global SDK provider", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")

		shutdown, err := Setup(t.Context(), "test", "1.2.3")
		require.NoError(t, err)
		tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
		require.True(t, ok)

		shutdown()
		_, span := tp.Tracer("test").Start(t.Context(), "after")
		defer span.End()
		assert.False(t, span.IsRecording(), "the provider is stopped")
	})
}
