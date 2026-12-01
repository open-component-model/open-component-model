package store_test

import (
	"context"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// This test swaps the global tracer provider, so it does not run in parallel: the tests
// that do are paused until it is done.
func Test_Integration_QueryTracing(t *testing.T) {
	storetest.Shared(t) // skips with -short, before anything global is touched

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		_ = provider.Shutdown(context.WithoutCancel(t.Context()))
	})
	// The store is opened with the provider in place, as a process does after telemetry.Setup.
	db := storetest.New(t)

	attr := func(span tracetest.SpanStub, key string) string {
		for _, kv := range span.Attributes {
			if string(kv.Key) == key {
				return kv.Value.AsString()
			}
		}
		return ""
	}

	t.Run("a statement outside a trace starts none", func(t *testing.T) {
		_, err := db.Store.GetPolicy(t.Context(), "p")
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Empty(t, exporter.GetSpans())
	})

	t.Run("inside a trace every statement is a client span with the statement text and no values", func(t *testing.T) {
		exporter.Reset()
		ctx, parent := provider.Tracer("test").Start(t.Context(), "odg.policy_expansion")
		const secretLooking = "value-that-must-not-be-traced"
		_, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{ID: "p", Tenant: secretLooking, Spec: jsontext.Value(`{"x":"` + secretLooking + `"}`)})
		require.NoError(t, err)
		parent.End()

		spans := exporter.GetSpans()
		require.NotEmpty(t, spans)
		var queries int
		for _, span := range spans {
			if span.Name != "postgres.query" {
				continue
			}
			queries++
			assert.Equal(t, trace.SpanKindClient, span.SpanKind)
			assert.Equal(t, parent.SpanContext().TraceID(), span.SpanContext.TraceID())
			assert.Equal(t, "postgresql", attr(span, "db.system.name"))
			assert.NotEmpty(t, attr(span, "db.query.text"))
			for _, kv := range span.Attributes {
				assert.NotContains(t, kv.Value.String(), secretLooking, "attribute %s", kv.Key)
			}
		}
		// begin, the insert, commit: PutPolicy is atomic on a Store.
		assert.GreaterOrEqual(t, queries, 3)
		var texts []string
		for _, span := range spans {
			texts = append(texts, attr(span, "db.query.text"))
		}
		assert.Contains(t, texts, "begin")
		assert.Contains(t, texts, "commit")
	})

	t.Run("a failing statement is an error span with the SQLSTATE; no row is not a failure", func(t *testing.T) {
		exporter.Reset()
		ctx, parent := provider.Tracer("test").Start(t.Context(), "test")
		_, err := db.Store.GetPolicy(ctx, "unknown")
		require.ErrorIs(t, err, store.ErrNotFound)
		// A foreign key that does not hold.
		_, err = db.Store.Enqueue(ctx, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: 424242, Priority: store.PriorityLow})
		require.Error(t, err)
		parent.End()

		var failed []tracetest.SpanStub
		for _, span := range exporter.GetSpans() {
			if span.Name == "postgres.query" && span.Status.Code == codes.Error {
				failed = append(failed, span)
			}
		}
		require.Len(t, failed, 1)
		assert.Contains(t, attr(failed[0], "db.query.text"), "INSERT INTO scan_tasks")
		assert.Equal(t, "23503", attr(failed[0], "db.response.status_code"))
	})
}
