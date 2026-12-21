package setup

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func newTracingCmd(t *testing.T) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	return cmd
}

func TestTracing(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	t.Run("without endpoint keeps the global provider", func(t *testing.T) {
		cmd := newTracingCmd(t)
		require.NoError(t, Tracing(cmd))
		assert.Same(t, prevTP, otel.GetTracerProvider())
	})

	t.Run("with endpoint sets the global SDK provider", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")

		cmd := newTracingCmd(t)
		require.NoError(t, Tracing(cmd))
		tp := otel.GetTracerProvider()
		require.IsType(t, &sdktrace.TracerProvider{}, tp)
		require.NoError(t, tp.(*sdktrace.TracerProvider).Shutdown(t.Context()))
	})
}
