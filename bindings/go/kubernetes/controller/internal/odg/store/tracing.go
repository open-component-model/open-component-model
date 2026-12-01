package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// spanName is the name of the span of one statement.
const spanName = "postgres.query"

// maxQueryText bounds the statement text kept on a span. The longest statements of the
// package are a few kilobytes; only a migration file is longer.
const maxQueryText = 4096

// queryTracer records one client span per statement sent to the database.
//
// The span carries the statement text. That text only ever holds placeholders: the store
// passes every value as an argument, and arguments are not recorded.
//
// A statement is traced as part of the work it belongs to and never starts a trace of
// its own: without a span in the context (a worker polling an empty queue, a maintenance
// tick) nothing is recorded.
type queryTracer struct {
	tracer trace.Tracer
}

func newQueryTracer() *queryTracer {
	return &queryTracer{tracer: telemetry.Tracer()}
}

var _ pgx.QueryTracer = (*queryTracer)(nil)

// tracedQueryKey is the context key of a tracedQuery.
type tracedQueryKey struct{}

// tracedQuery is what TraceQueryStart notes for TraceQueryEnd.
type tracedQuery struct {
	start time.Time
	text  string
}

// TraceQueryStart notes when a statement started. The span itself is made when the
// statement has ended, with this start time: nothing has to stay open in between.
func (t *queryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	text := data.SQL
	if len(text) > maxQueryText {
		text = text[:maxQueryText]
	}
	return context.WithValue(ctx, tracedQueryKey{}, tracedQuery{start: time.Now(), text: text})
}

// TraceQueryEnd records the span of the statement TraceQueryStart noted.
func (t *queryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	query, ok := ctx.Value(tracedQueryKey{}).(tracedQuery)
	if !ok {
		return
	}
	_, span := t.tracer.Start(ctx, spanName,
		trace.WithTimestamp(query.start),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(semconv.DBSystemNamePostgreSQL, semconv.DBQueryText(query.text)),
	)
	defer span.End()
	// A statement that returns no row is not a failed statement.
	if data.Err != nil && !errors.Is(data.Err, pgx.ErrNoRows) {
		span.RecordError(data.Err)
		span.SetStatus(codes.Error, data.Err.Error())
		if pgErr, ok := errors.AsType[*pgconn.PgError](data.Err); ok {
			span.SetAttributes(semconv.DBResponseStatusCode(pgErr.Code))
		}
	}
}
