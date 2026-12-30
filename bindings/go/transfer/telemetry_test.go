package transfer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer/internal"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
)

// recordSpans sets a global tracer provider that records into the returned
// recorder until the test ends. Tests that call it must not run in parallel.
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

func spansNamed(spans []sdktrace.ReadOnlySpan, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

func spanAttributes(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	out := make(map[attribute.Key]attribute.Value)
	for _, kv := range s.Attributes() {
		out[kv.Key] = kv.Value
	}
	return out
}

func TestBuildGraphDefinition_Trace(t *testing.T) {
	r := require.New(t)
	recorder := recordSpans(t)

	sourceRepo := testOCITarget("ghcr.io/source")
	childDesc := testDescriptor("ocm.software/child", "2.0.0", nil)
	parentDesc := testDescriptor("ocm.software/parent", "1.0.0", []descriptor.Reference{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "child-ref", Version: "2.0.0"},
			},
			Component: "ocm.software/child",
		},
	})
	resolver := testMultiComponentResolver(map[string]struct {
		spec runtime.Typed
		desc *descriptor.Descriptor
	}{
		"ocm.software/parent:1.0.0": {spec: sourceRepo, desc: parentDesc},
		"ocm.software/child:2.0.0":  {spec: sourceRepo, desc: childDesc},
	})

	_, err := BuildGraphDefinition(t.Context(),
		&transferv1alpha1.Config{Recursive: transferv1alpha1.RecursiveInfinite},
		nil,
		Mapping{
			Components: []ComponentID{{Component: "ocm.software/parent", Version: "1.0.0"}},
			Target:     testOCITarget("ghcr.io/target"),
			Resolver:   resolver,
		},
	)
	r.NoError(err)

	spans := recorder.Ended()
	builds := spansNamed(spans, SpanBuildGraphDefinition)
	r.Len(builds, 1)
	build := builds[0]
	assert.Equal(t, codes.Unset, build.Status().Code)
	assert.Equal(t, int64(1), spanAttributes(build)[AttrMappings].AsInt64())

	collects := spansNamed(spans, SpanCollectTransferRoots)
	r.Len(collects, 1)
	collect := collects[0]
	assert.Equal(t, build.SpanContext().SpanID(), collect.Parent().SpanID())
	assert.Equal(t, int64(1), spanAttributes(collect)[AttrRoots].AsInt64())

	mappings := spansNamed(spans, SpanResolveMapping)
	r.Len(mappings, 1)
	assert.Equal(t, collect.SpanContext().SpanID(), mappings[0].Parent().SpanID())
	assert.Equal(t, int64(1), spanAttributes(mappings[0])[AttrComponents].AsInt64())

	resolved := spansNamed(spans, internal.SpanResolveComponentVersion)
	r.Len(resolved, 2, "one span per discovered component version")
	versions := map[string]string{}
	for _, s := range resolved {
		assert.Equal(t, build.SpanContext().TraceID(), s.SpanContext().TraceID())
		attrs := spanAttributes(s)
		versions[attrs[oci.AttrComponentName].AsString()] = attrs[oci.AttrComponentVersion].AsString()
	}
	assert.Equal(t, map[string]string{"ocm.software/parent": "1.0.0", "ocm.software/child": "2.0.0"}, versions)
}

func TestBuildGraphDefinition_TraceRecordsFailure(t *testing.T) {
	recorder := recordSpans(t)

	_, err := BuildGraphDefinition(t.Context(), nil, nil)
	require.Error(t, err)

	spans := recorder.Ended()
	for _, name := range []string{SpanBuildGraphDefinition, SpanCollectTransferRoots} {
		found := spansNamed(spans, name)
		require.Len(t, found, 1, name)
		assert.Equal(t, codes.Error, found[0].Status().Code, name)
	}
}
