package telemetry

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"
)

// Route wraps the handler h, which is registered under the [http.ServeMux] pattern
// pattern, so that every request it serves is a server span that continues the trace of
// the caller, and is counted in the http_server_* metrics.
//
// The span is named "<METHOD> <route>" after the pattern the request matched, which the
// mux records on the request: Route must wrap the handler that is registered for the
// pattern, not the mux and not a handler served without one (such a span is named after
// the method alone and has no route). For generated routes that is done by the router
// the generated code registers its routes with.
func Route(pattern string, h http.Handler) http.Handler {
	return otelhttp.NewHandler(h, pattern)
}

// Transport wraps rt so that every request is a client span and carries the trace
// context to the server, and is counted in the http_client_* metrics.
//
// A client of ocm.software/open-component-model/bindings/go/http can only have its
// transports cloned while they are its own: clone first, wrap last. The client given to
// [Setup] is never wrapped.
func Transport(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt)
}

// headerTraceparent is the header of the W3C trace context that names a span.
const headerTraceparent = "traceparent"

// Traceparent returns the span of ctx in the W3C traceparent form, to be stored with
// work that is done later (a queued task, a policy to expand). It is "" when ctx has no
// valid span.
func Traceparent(ctx context.Context) string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier[headerTraceparent]
}

// ContextWithTraceparent returns ctx with the span a stored traceparent names as its
// remote span: a span started on the result is a child of it, and
// [go.opentelemetry.io/otel/trace.LinkFromContext] of the result links to it. For an
// empty or malformed traceparent the result is ctx, so the next span starts a trace.
func ContextWithTraceparent(ctx context.Context, traceparent string) context.Context {
	if traceparent == "" {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{headerTraceparent: traceparent})
}
