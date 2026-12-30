package telemetry

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/trace"
)

func logLine(t *testing.T, log func(*slog.Logger)) string {
	t.Helper()
	var buf bytes.Buffer
	log(slog.New(NewTraceHandler(slog.NewTextHandler(&buf, nil))))
	return buf.String()
}

func TestTraceHandler(t *testing.T) {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{2},
	})

	t.Run("adds the span of the context", func(t *testing.T) {
		for _, sampled := range []bool{true, false} {
			cfg := sc
			if sampled {
				cfg = sc.WithTraceFlags(trace.FlagsSampled)
			}
			ctx := trace.ContextWithSpanContext(t.Context(), cfg)
			line := logLine(t, func(l *slog.Logger) { l.InfoContext(ctx, "msg") })
			assert.Contains(t, line, "trace_id="+sc.TraceID().String())
			assert.Contains(t, line, "span_id="+sc.SpanID().String())
			assert.Contains(t, line, "trace_flags="+cfg.TraceFlags().String())
		}
	})

	t.Run("leaves a record without span unchanged", func(t *testing.T) {
		line := logLine(t, func(l *slog.Logger) { l.InfoContext(t.Context(), "msg") })
		assert.NotContains(t, line, "trace_id")
		assert.NotContains(t, line, "span_id")
		assert.NotContains(t, line, "trace_flags")
	})

	t.Run("keeps wrapping after WithAttrs and WithGroup", func(t *testing.T) {
		ctx := trace.ContextWithSpanContext(t.Context(), sc)
		line := logLine(t, func(l *slog.Logger) { l.With("k", "v").InfoContext(ctx, "msg") })
		assert.Contains(t, line, "k=v")
		assert.Contains(t, line, "trace_id="+sc.TraceID().String())

		line = logLine(t, func(l *slog.Logger) { l.WithGroup("g").InfoContext(ctx, "msg") })
		assert.Contains(t, line, "g.trace_id="+sc.TraceID().String())
	})
}
