package component_version_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	transfercv "ocm.software/open-component-model/bindings/go/cli/cmd/transfer/component-version"
	"ocm.software/open-component-model/bindings/go/oci"
	graphRuntime "ocm.software/open-component-model/bindings/go/transform/graph/runtime"
)

// recordSpans sets a global tracer provider that records into the returned
// recorder until the test ends. The command must not replace it, so the OTLP
// endpoint variables are cleared.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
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

func TestTransferComponentVersion_Trace(t *testing.T) {
	r := require.New(t)
	recorder := recordSpans(t)

	componentName, componentVersion := "ocm.software/trace-test", "0.0.1"
	sourceRef := setupSourceRef(t, componentName, componentVersion)
	targetRef := fmt.Sprintf("ctf::%s", t.TempDir())

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", sourceRef, targetRef),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	spans := recorder.Ended()
	roots := spansNamed(spans, transfercv.SpanTransfer)
	r.Len(roots, 1)
	root := roots[0]
	assert.False(t, root.Parent().IsValid(), "the transfer span is the root of the trace")
	assert.Equal(t, codes.Unset, root.Status().Code)

	for _, s := range spans {
		assert.Equal(t, root.SpanContext().TraceID(), s.SpanContext().TraceID(), "span %s belongs to the transfer trace", s.Name())
	}

	phases := map[string]sdktrace.ReadOnlySpan{}
	for _, name := range []string{
		transfercv.SpanResolveComponentVersions,
		transfercv.SpanBuildGraph,
		transfercv.SpanProcessGraph,
	} {
		phase := spansNamed(spans, name)
		r.Len(phase, 1, "one %s span", name)
		assert.Equal(t, root.SpanContext().SpanID(), phase[0].Parent().SpanID(), "%s is a child of the transfer span", name)
		phases[name] = phase[0]
	}
	assert.Empty(t, spansNamed(spans, transfercv.SpanLoadSpec), "no --transfer-spec, so no loading")

	nodes := spansNamed(spans, graphRuntime.SpanTransformation)
	r.NotEmpty(nodes)
	for _, s := range nodes {
		assert.Equal(t, phases[transfercv.SpanProcessGraph].SpanContext().SpanID(), s.Parent().SpanID(), "graph node spans are children of the process graph span")
	}

	assert.NotEmpty(t, spansNamed(spans, oci.SpanGetComponentVersion), "the OCI library spans are part of the trace")
}

func TestTransferComponentVersion_TraceTransferSpecDryRun(t *testing.T) {
	r := require.New(t)
	sourceRef := setupSourceRef(t, "ocm.software/trace-spec-test", "0.0.1")
	specFile := writeSpecFile(t, dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", t.TempDir())))
	recorder := recordSpans(t)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", specFile, "--dry-run", "-o", "yaml"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	spans := recorder.Ended()
	roots := spansNamed(spans, transfercv.SpanTransfer)
	r.Len(roots, 1)
	root := roots[0]

	for _, name := range []string{
		transfercv.SpanLoadSpec,
		transfercv.SpanBuildGraph,
	} {
		phase := spansNamed(spans, name)
		r.Len(phase, 1, "one %s span", name)
		assert.Equal(t, root.SpanContext().SpanID(), phase[0].Parent().SpanID(), "%s is a child of the transfer span", name)
	}
	assert.Empty(t, spansNamed(spans, transfercv.SpanResolveComponentVersions), "the spec is loaded, not resolved")
	assert.Empty(t, spansNamed(spans, transfercv.SpanProcessGraph), "a dry run does not process the graph")
}

func TestTransferComponentVersion_TraceRecordsFailure(t *testing.T) {
	recorder := recordSpans(t)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "ctf::"+t.TempDir()+"//ocm.software/missing:0.0.1", "ctf::"+t.TempDir()),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.Error(t, err)

	spans := recorder.Ended()
	roots := spansNamed(spans, transfercv.SpanTransfer)
	require.Len(t, roots, 1)
	assert.Equal(t, codes.Error, roots[0].Status().Code)

	resolve := spansNamed(spans, transfercv.SpanResolveComponentVersions)
	require.Len(t, resolve, 1)
	assert.Equal(t, codes.Error, resolve[0].Status().Code, "the failed phase is marked as failed")
}

func TestTransferComponentVersion_TraceRedactsReferences(t *testing.T) {
	r := require.New(t)
	recorder := recordSpans(t)

	// The unknown type fails the command before it contacts a registry.
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version",
			"unknown::user:secret@registry.example/repo//ocm.software/app:1.0.0",
			"user:secret@target.example/repo"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.Error(err)

	roots := spansNamed(recorder.Ended(), transfercv.SpanTransfer)
	r.Len(roots, 1)
	assert.Contains(t, roots[0].Attributes(), attribute.String(transfercv.AttrSource, "unknown::registry.example/repo//ocm.software/app:1.0.0"))
	assert.Contains(t, roots[0].Attributes(), attribute.String(transfercv.AttrTarget, "target.example/repo"))
}

func TestTransferComponentVersion_TraceRedactsReferencesInErrors(t *testing.T) {
	validSource := setupSourceRef(t, "ocm.software/trace-redact-test", "0.0.1")
	tests := []struct {
		name   string
		source string
		target string
		want   string
	}{
		{
			name:   "source with unknown type",
			source: "unknown::user:secret@registry.example/repo//ocm.software/app:1.0.0",
			target: "target.example/repo",
			want:   `"unknown::registry.example/repo//ocm.software/app:1.0.0"`,
		},
		{
			name:   "source with invalid port",
			source: "user:secret@registry.example:bad/repo//ocm.software/app:1.0.0",
			target: "target.example/repo",
			want:   `"registry.example:bad/repo"`,
		},
		{
			name:   "target with invalid port",
			source: validSource,
			target: "oci::user:secret@target.example:bad/repo",
			want:   `"target.example:bad/repo"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			recorder := recordSpans(t)

			_, err := test.OCM(t,
				test.WithArgs("transfer", "component-version", tt.source, tt.target),
				test.WithOutput(new(bytes.Buffer)),
				test.WithErrorOutput(test.NewJSONLogReader()),
			)
			r.Error(err)

			spans := recorder.Ended()
			for _, name := range []string{transfercv.SpanTransfer, transfercv.SpanResolveComponentVersions} {
				failed := spansNamed(spans, name)
				r.Len(failed, 1, "one %s span", name)
				assert.Contains(t, failed[0].Status().Description, tt.want, "the %s span still names the reference", name)
			}
			for _, s := range spans {
				assert.NotContains(t, s.Status().Description, "secret", "status of span %s", s.Name())
				for _, ev := range s.Events() {
					for _, kv := range ev.Attributes {
						assert.NotContains(t, kv.Value.String(), "secret", "attribute %s of span %s", kv.Key, s.Name())
					}
				}
			}
		})
	}
}

// otlpCollector is an OTLP/HTTP trace receiver that keeps the request bodies.
type otlpCollector struct {
	*httptest.Server
	mu     sync.Mutex
	bodies [][]byte
}

func newOTLPCollector(t *testing.T) *otlpCollector {
	t.Helper()
	c := &otlpCollector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			c.mu.Lock()
			c.bodies = append(c.bodies, body)
			c.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.Close)
	return c
}

// received returns everything the collector got, as one byte slice.
func (c *otlpCollector) received() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Join(c.bodies, nil)
}

// TestTransferComponentVersion_OTLPEndpoint runs the command as a user does,
// with and without an OTLP endpoint in the environment.
func TestTransferComponentVersion_OTLPEndpoint(t *testing.T) {
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	transfer := func(t *testing.T) {
		t.Helper()
		componentName, componentVersion := "ocm.software/trace-test", "0.0.1"
		sourceRef := setupSourceRef(t, componentName, componentVersion)
		_, err := test.OCM(t,
			test.WithArgs("transfer", "component-version", sourceRef, fmt.Sprintf("ctf::%s", t.TempDir())),
			test.WithOutput(new(bytes.Buffer)),
			test.WithErrorOutput(test.NewJSONLogReader()),
		)
		require.NoError(t, err)
	}

	t.Run("without endpoint the command sets no tracer provider", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

		transfer(t)

		assert.Same(t, prevTP, otel.GetTracerProvider())
	})

	t.Run("with an invalid endpoint the command still runs", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

		transfer(t)

		assert.Same(t, prevTP, otel.GetTracerProvider())
	})

	t.Run("with endpoint the trace reaches the collector", func(t *testing.T) {
		collector := newOTLPCollector(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		// The default sampler keeps 10% of the traces.
		t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

		transfer(t)

		// The command flushes on exit, so the spans are there when it returns.
		// Names are plain text in the protobuf payload.
		got := collector.received()
		require.NotEmpty(t, got, "the collector received a trace export")
		for _, want := range []string{
			"ocm-cli",
			transfercv.SpanTransfer,
			transfercv.SpanProcessGraph,
			graphRuntime.SpanTransformation,
			oci.SpanGetComponentVersion,
		} {
			assert.Contains(t, string(got), want)
		}
	})
}
