package telemetry

import (
	"context"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// Exception event keys of the OpenTelemetry semantic conventions, spelled out
// to keep the semconv package out of the import list.
const (
	exceptionEvent   = "exception"
	attrExceptionTyp = "exception.type"
	attrExceptionMsg = "exception.message"
	attrExceptionStk = "exception.stacktrace"
	attrURLFull      = "url.full"
)

// FailSpan records err on span and marks the span as failed, with every URL
// in the message redacted. The event keeps the Go type of err. A nil err does
// nothing, so it can run in a defer on every exit.
//
// Pass as refs the OCM references that err may quote. Their userinfo is removed
// too, which the URL redaction misses in a reference without a scheme.
func FailSpan(span trace.Span, err error, refs ...string) {
	if err == nil {
		return
	}
	msg := err.Error()
	for _, ref := range refs {
		// Errors often print a reference with %q, which escapes quotes and backslashes.
		userinfo := userinfoOf(ref)
		quoted := strconv.Quote(userinfo)
		msg = strings.NewReplacer(userinfo, "", quoted[1:len(quoted)-1], "").Replace(msg)
	}
	msg = RedactText(msg)
	span.AddEvent(exceptionEvent, trace.WithAttributes(
		attribute.String(attrExceptionTyp, fmt.Sprintf("%T", err)),
		attribute.String(attrExceptionMsg, msg),
	))
	span.SetStatus(codes.Error, msg)
}

// RedactingTracerProvider returns tp wrapped so that the spans of its tracers
// redact URLs in string attributes, event attributes, the status description
// and recorded errors. Use it for instrumentation that writes request URLs,
// such as otelhttp.
func RedactingTracerProvider(tp trace.TracerProvider) trace.TracerProvider {
	return tracerProvider{TracerProvider: tp}
}

type tracerProvider struct {
	trace.TracerProvider
}

func (p tracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return tracer{Tracer: p.TracerProvider.Tracer(name, opts...)}
}

type tracer struct {
	trace.Tracer
}

// Start redacts the attributes passed at start too, and puts the wrapped span
// into the returned context, so code that takes the span from the context
// writes through the wrapper.
func (t tracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	ctx, inner := t.Tracer.Start(ctx, name, redactStartOptions(opts)...) //nolint:spancheck // a tracer wrapper: the caller ends the span
	s := span{Span: inner}
	return trace.ContextWithSpan(ctx, s), s //nolint:spancheck // see above
}

type span struct {
	trace.Span
}

func (s span) SetAttributes(kv ...attribute.KeyValue) {
	s.Span.SetAttributes(redactAttrs(kv)...)
}

func (s span) SetStatus(code codes.Code, description string) {
	s.Span.SetStatus(code, RedactText(description))
}

// RecordError records err as an exception event, as the SDK does, but
// through [span.AddEvent], so the message is redacted. The SDK adds the stack
// trace only in its own RecordError, so it is added here.
func (s span) RecordError(err error, opts ...trace.EventOption) {
	if err == nil {
		return
	}
	opts = append(opts, trace.WithAttributes(
		attribute.String(attrExceptionTyp, fmt.Sprintf("%T", err)),
		attribute.String(attrExceptionMsg, err.Error()),
	))
	if cfg := trace.NewEventConfig(opts...); cfg.StackTrace() {
		opts = append(opts, trace.WithAttributes(attribute.String(attrExceptionStk, string(debug.Stack()))))
	}
	s.AddEvent(exceptionEvent, opts...)
}

func (s span) AddEvent(name string, opts ...trace.EventOption) {
	s.Span.AddEvent(name, redactEventOptions(opts)...)
}

// redactStartOptions rebuilds opts with redacted attributes. Appending a
// redacted copy would not do: [trace.WithAttributes] adds to the attributes
// set before, it does not replace them.
func redactStartOptions(opts []trace.SpanStartOption) []trace.SpanStartOption {
	cfg := trace.NewSpanStartConfig(opts...)
	if len(cfg.Attributes()) == 0 {
		return opts
	}
	out := []trace.SpanStartOption{
		trace.WithAttributes(redactAttrs(cfg.Attributes())...),
		trace.WithLinks(cfg.Links()...),
		trace.WithSpanKind(cfg.SpanKind()),
	}
	if cfg.NewRoot() {
		out = append(out, trace.WithNewRoot())
	}
	if ts := cfg.Timestamp(); !ts.IsZero() {
		out = append(out, trace.WithTimestamp(ts))
	}
	return out
}

// redactEventOptions rebuilds opts with redacted attributes, for the reason
// given at [redactStartOptions].
func redactEventOptions(opts []trace.EventOption) []trace.EventOption {
	cfg := trace.NewEventConfig(opts...)
	if len(cfg.Attributes()) == 0 {
		return opts
	}
	out := []trace.EventOption{
		trace.WithAttributes(redactAttrs(cfg.Attributes())...),
		trace.WithTimestamp(cfg.Timestamp()),
	}
	if cfg.StackTrace() {
		out = append(out, trace.WithStackTrace(true))
	}
	return out
}

// redactAttrs returns kv with url.full passed through [ocmhttp.RedactURL] and every
// other string value through [RedactText]. It copies kv, so the caller's slice
// stays as it was.
func redactAttrs(kv []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, len(kv))
	for i, a := range kv {
		out[i] = a
		if a.Value.Type() != attribute.STRING {
			continue
		}
		if a.Key == attrURLFull {
			out[i] = attribute.String(string(a.Key), ocmhttp.RedactURL(a.Value.AsString()))
			continue
		}
		if v := RedactText(a.Value.AsString()); v != a.Value.AsString() {
			out[i] = attribute.String(string(a.Key), v)
		}
	}
	return out
}
