package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

const signed = "https://user:pass@bucket.s3.amazonaws.com/blobs/sha256?X-Amz-Security-Token=secret-token&X-Amz-Signature=secret-sig#frag"

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "signed", in: signed, want: "https://bucket.s3.amazonaws.com/blobs/sha256"},
		{name: "plain", in: "https://registry.example/v2/repo/blobs/sha256:abc", want: "https://registry.example/v2/repo/blobs/sha256:abc"},
		{name: "unparsable", in: "https://user:pass@host/%zz?token=secret-token", want: "https://host/%zz"},
		{name: "unparsable without scheme", in: "host/%zz?token=secret-token#frag", want: "host/%zz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tt.want, telemetry.RedactURL(tt.in))
		})
	}
}

func TestRedactText(t *testing.T) {
	r := require.New(t)
	in := fmt.Sprintf("fetch blob: Get %q: dial tcp: refused; see %s.", signed, signed)
	r.Equal(`fetch blob: Get "https://bucket.s3.amazonaws.com/blobs/sha256": dial tcp: refused; see https://bucket.s3.amazonaws.com/blobs/sha256.`,
		telemetry.RedactText(in))
	r.Equal("no url here", telemetry.RedactText("no url here"))
}

func newRecorder(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

func requireNoSecret(t *testing.T, s sdktrace.ReadOnlySpan) {
	t.Helper()
	r := require.New(t)
	r.NotContains(s.Status().Description, "secret-")
	for _, kv := range s.Attributes() {
		r.NotContains(kv.Value.String(), "secret-", "attribute %s", kv.Key)
	}
	for _, ev := range s.Events() {
		for _, kv := range ev.Attributes {
			r.NotContains(kv.Value.String(), "secret-", "attribute %s of event %s", kv.Key, ev.Name)
		}
	}
}

func TestFailSpan(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	_, span := tp.Tracer("test").Start(t.Context(), "op")
	err := fmt.Errorf("fetch: %w", &url.Error{Op: "Get", URL: signed, Err: errors.New("refused")})
	telemetry.FailSpan(span, err)
	telemetry.FailSpan(span, nil)
	span.End()

	ended := rec.Ended()
	r.Len(ended, 1)
	requireNoSecret(t, ended[0])
	r.Equal(codes.Error, ended[0].Status().Code)
	r.Equal(`fetch: Get "https://bucket.s3.amazonaws.com/blobs/sha256": refused`, ended[0].Status().Description)
	r.Len(ended[0].Events(), 1)
	r.Contains(ended[0].Events()[0].Attributes, attribute.String("exception.type", "*fmt.wrapError"))
}

func TestRedactingTracerProvider(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	tracer := telemetry.RedactingTracerProvider(tp).Tracer("test")
	ctx, span := tracer.Start(t.Context(), "op",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("url.full", signed), attribute.Int("n", 1)))
	r.Equal(span, trace.SpanFromContext(ctx), "context holds the wrapped span")
	span.SetAttributes(attribute.String("url.full", signed), attribute.String("note", "see "+signed))
	span.AddEvent("ev", trace.WithAttributes(attribute.String("url", signed)))
	span.RecordError(&url.Error{Op: "Get", URL: signed, Err: errors.New("refused")})
	span.SetStatus(codes.Error, "Get "+signed)
	span.End()

	ended := rec.Ended()
	r.Len(ended, 1)
	s := ended[0]
	requireNoSecret(t, s)
	r.Equal(trace.SpanKindClient, s.SpanKind())
	r.Contains(s.Attributes(), attribute.String("url.full", "https://bucket.s3.amazonaws.com/blobs/sha256"))
	r.Contains(s.Attributes(), attribute.Int("n", 1))
	r.Len(s.Events(), 2)
	r.Contains(s.Events()[1].Attributes, attribute.String("exception.type", "*url.Error"))
}

func TestRedactingTracerProvider_KeepsOptions(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	tracer := telemetry.RedactingTracerProvider(tp).Tracer("test")
	ctx, parent := tracer.Start(t.Context(), "parent")
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	evAt := start.Add(time.Second)
	_, span := tracer.Start(ctx, "op",
		trace.WithNewRoot(),
		trace.WithTimestamp(start),
		trace.WithAttributes(attribute.String("url.full", signed)))
	span.RecordError(&url.Error{Op: "Get", URL: signed, Err: errors.New("refused")}, trace.WithStackTrace(true))
	span.AddEvent("bare", trace.WithTimestamp(evAt))
	span.RecordError(nil)
	span.End()
	parent.End()

	ended := rec.Ended()
	r.Len(ended, 2)
	s := ended[0]
	r.Equal("op", s.Name())
	requireNoSecret(t, s)
	r.False(s.Parent().IsValid(), "span is a new root")
	r.Equal(start, s.StartTime())
	r.Len(s.Events(), 2, "RecordError(nil) adds no event")
	keys := make([]attribute.Key, 0, len(s.Events()[0].Attributes))
	for _, kv := range s.Events()[0].Attributes {
		keys = append(keys, kv.Key)
	}
	r.Contains(keys, attribute.Key("exception.stacktrace"))
	r.Equal(evAt, s.Events()[1].Time)
}
