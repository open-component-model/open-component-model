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
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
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
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")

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

func TestProgramResource(t *testing.T) {
	tests := []struct {
		name                      string
		envName, envAttributes    string
		wantName, wantVersion     string
		wantDeploymentEnvironment string
	}{
		{
			name:        "arguments apply when the environment sets nothing",
			wantName:    "test",
			wantVersion: "1.2.3",
		},
		{
			name:                      "environment wins over the arguments",
			envName:                   "from-env",
			envAttributes:             "service.version=9.9.9,deployment.environment=prod",
			wantName:                  "from-env",
			wantVersion:               "9.9.9",
			wantDeploymentEnvironment: "prod",
		},
		{
			name:          "environment sets only the name",
			envAttributes: "service.name=from-attributes",
			wantName:      "from-attributes",
			wantVersion:   "1.2.3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			t.Setenv("OTEL_SERVICE_NAME", tt.envName)
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", tt.envAttributes)

			res, err := programResource("test", "1.2.3")
			r.NoError(err)

			name, _ := res.Set().Value("service.name")
			version, _ := res.Set().Value("service.version")
			environment, _ := res.Set().Value("deployment.environment")
			assert.Equal(t, tt.wantName, name.AsString())
			assert.Equal(t, tt.wantVersion, version.AsString())
			assert.Equal(t, tt.wantDeploymentEnvironment, environment.AsString())
		})
	}

	t.Run("empty arguments keep the SDK defaults", func(t *testing.T) {
		r := require.New(t)
		t.Setenv("OTEL_SERVICE_NAME", "")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")

		res, err := programResource("", "")
		r.NoError(err)

		// The SDK caches its default resource per process, so compare with it
		// instead of a literal unknown_service name.
		name, _ := res.Set().Value("service.name")
		assert.NotEmpty(t, name.AsString())
		assert.Equal(t, resource.Default().Attributes(), res.Attributes())
	})
}

func TestEnabled(t *testing.T) {
	const endpoint = "http://127.0.0.1:4318"
	tests := []struct {
		name, endpoint, tracesEndpoint string
		sdkDisabled, tracesExporter    string
		want                           bool
	}{
		{name: "no endpoint"},
		{name: "endpoint", endpoint: endpoint, want: true},
		{name: "traces endpoint", tracesEndpoint: endpoint + "/v1/traces", want: true},
		{name: "sdk disabled", endpoint: endpoint, sdkDisabled: "true"},
		{name: "sdk disabled in upper case", endpoint: endpoint, sdkDisabled: "TRUE"},
		{name: "sdk not disabled", endpoint: endpoint, sdkDisabled: "false", want: true},
		{name: "no traces exporter", tracesEndpoint: endpoint + "/v1/traces", tracesExporter: "none"},
		{name: "otlp traces exporter", endpoint: endpoint, tracesExporter: "otlp", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tt.endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tt.tracesEndpoint)
			t.Setenv("OTEL_SDK_DISABLED", tt.sdkDisabled)
			t.Setenv("OTEL_TRACES_EXPORTER", tt.tracesExporter)
			assert.Equal(t, tt.want, Enabled())
		})
	}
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

	t.Run("stops its own provider after the global one is replaced", func(t *testing.T) {
		r := require.New(t)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
		t.Setenv("OTEL_TRACES_SAMPLER", "")

		shutdown, err := Setup(t.Context(), "test", "1.2.3")
		r.NoError(err)
		tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
		r.True(ok)
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
		otel.SetTracerProvider(tracenoop.NewTracerProvider())

		shutdown()
		// A sampled parent makes a running provider record the span.
		parent := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    trace.TraceID{1},
			SpanID:     trace.SpanID{1},
			TraceFlags: trace.FlagsSampled,
		}))
		_, span := tp.Tracer("test").Start(parent, "after")
		defer span.End()
		assert.False(t, span.IsRecording(), "the provider is stopped")
	})
}
