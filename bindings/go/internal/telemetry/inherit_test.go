package telemetry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

var (
	component = []attribute.KeyValue{
		attribute.String(telemetry.AttrComponentName, "ocm.software/a"),
		attribute.String(telemetry.AttrComponentVersion, "1.0.0"),
	}
	resource = []attribute.KeyValue{
		attribute.String(telemetry.AttrResourceName, "image"),
		attribute.String(telemetry.AttrResourceVersion, "2.0.0"),
	}
)

func newInheritingProvider(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(telemetry.InheritingSpanProcessor{}),
		sdktrace.WithSpanProcessor(rec),
	)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

func TestInheritingSpanProcessor(t *testing.T) {
	both := append(append([]attribute.KeyValue{}, component...), resource...)
	otherResource := attribute.String(telemetry.AttrResourceName, "chart")

	tests := []struct {
		name   string
		parent []attribute.KeyValue
		child  []attribute.KeyValue
		opts   []trace.SpanStartOption
		want   []attribute.KeyValue
	}{
		{name: "copies component and resource", parent: both, want: both},
		{name: "copies only the ocm identity keys", parent: append([]attribute.KeyValue{attribute.String("oci.digest", "sha256:abc")}, component...), want: component},
		{name: "parent without the keys", parent: []attribute.KeyValue{attribute.String("oci.digest", "sha256:abc")}},
		{
			name:   "child keeps its own value and gets no version of another resource",
			parent: both,
			child:  []attribute.KeyValue{otherResource},
			want:   append([]attribute.KeyValue{otherResource}, component...),
		},
		{name: "new root inherits nothing", parent: both, opts: []trace.SpanStartOption{trace.WithNewRoot()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tp, rec := newInheritingProvider(t)
			tracer := tp.Tracer("test")

			ctx, parent := tracer.Start(t.Context(), "parent", trace.WithAttributes(tt.parent...))
			_, child := tracer.Start(ctx, "child", append(tt.opts, trace.WithAttributes(tt.child...))...)
			child.End()
			parent.End()

			r.Len(rec.Ended(), 2)
			r.ElementsMatch(tt.want, rec.Ended()[0].Attributes())
		})
	}
}

func TestInheritingSpanProcessor_Grandchild(t *testing.T) {
	r := require.New(t)
	tp, rec := newInheritingProvider(t)
	tracer := tp.Tracer("test")

	// The keys are set after start, as the oci repository does.
	ctx, parent := tracer.Start(t.Context(), "parent")
	parent.SetAttributes(component...)
	ctx, child := tracer.Start(ctx, "child")
	_, grandchild := tracer.Start(ctx, "grandchild")
	grandchild.End()
	child.End()
	parent.End()

	r.Len(rec.Ended(), 3)
	r.Equal("grandchild", rec.Ended()[0].Name())
	r.ElementsMatch(component, rec.Ended()[0].Attributes())
}

// The order checks fail without the race detector too, the unsynchronized access
// itself shows only with -race.
func TestInheritingSpanProcessor_ConcurrentChildrenKeepAttributeOrder(t *testing.T) {
	r := require.New(t)
	tp, rec := newInheritingProvider(t)
	tracer := tp.Tracer("test")
	parentAttrs := append(append([]attribute.KeyValue{}, resource...), component...)
	childAttrs := []attribute.KeyValue{attribute.String("z", "1"), attribute.String("a", "2")}

	ctx, parent := tracer.Start(t.Context(), "parent", trace.WithAttributes(parentAttrs...))
	const children = 16
	var wg sync.WaitGroup
	for range children {
		wg.Go(func() {
			_, child := tracer.Start(ctx, "child", trace.WithAttributes(childAttrs...))
			child.End()
		})
	}
	wg.Wait()
	parent.End()

	ended := rec.Ended()
	r.Len(ended, children+1)
	for _, child := range ended[:children] {
		r.Subset(child.Attributes(), parentAttrs)
		r.Equal(childAttrs, child.Attributes()[:len(childAttrs)])
	}
	r.Equal(parentAttrs, ended[children].Attributes())
}

func TestInheritingSpanProcessor_RedactedParent(t *testing.T) {
	tests := []struct {
		name string
		opts []trace.SpanStartOption
		want []attribute.KeyValue
	}{
		{name: "child inherits", want: component},
		{name: "new root inherits nothing", opts: []trace.SpanStartOption{trace.WithNewRoot()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tp, rec := newInheritingProvider(t)

			ctx, parent := telemetry.RedactingTracerProvider(tp).Tracer("test").
				Start(t.Context(), "parent", trace.WithAttributes(component...))
			_, child := tp.Tracer("test").Start(ctx, "child", tt.opts...)
			child.End()
			parent.End()

			r.Len(rec.Ended(), 2)
			r.ElementsMatch(tt.want, rec.Ended()[0].Attributes())
		})
	}
}

func TestInheritingSpanProcessor_HTTPClientSpan(t *testing.T) {
	r := require.New(t)
	tp, rec := newInheritingProvider(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	client := &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport,
		otelhttp.WithTracerProvider(telemetry.RedactingTracerProvider(tp)))}

	ctx, parent := tp.Tracer("test").Start(t.Context(), "parent", trace.WithAttributes(component...))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	r.NoError(err)
	resp, err := client.Do(req)
	r.NoError(err)
	r.NoError(resp.Body.Close())
	parent.End()

	r.Len(rec.Ended(), 2)
	r.Equal(trace.SpanKindClient, rec.Ended()[0].SpanKind())
	r.Subset(rec.Ended()[0].Attributes(), component)
}

func TestInit_InheritsAttributes(t *testing.T) {
	r := require.New(t)
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL+"/v1/traces")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	shutdown, err := telemetry.Init(t.Context(), "test", "1.2.3")
	r.NoError(err)
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	ctx, parent := otel.Tracer("test").Start(t.Context(), "parent", trace.WithAttributes(component...))
	defer parent.End()
	_, child := otel.Tracer("test").Start(ctx, "child")
	defer child.End()
	ro, ok := child.(sdktrace.ReadOnlySpan)
	r.True(ok)
	r.ElementsMatch(component, ro.Attributes())
}
