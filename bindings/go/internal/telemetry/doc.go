// Package telemetry sets up OpenTelemetry tracing for an OCM program, such as
// the ocm CLI, and keeps URL queries and userinfo out of its trace spans.
//
// [Init] builds an OTLP/HTTP tracer provider and sets it, with the W3C trace
// context and baggage propagators, as the global one. The exporter is
// [ocm.software/open-component-model/bindings/go/internal/telemetry/otlphttp],
// which lists the OTEL_EXPORTER_OTLP_* variables it reads. Sampling is parent-based and keeps
// 10% of root traces. [Setup] calls Init only when [Enabled] finds an OTLP
// endpoint and neither OTEL_SDK_DISABLED=true nor OTEL_TRACES_EXPORTER=none
// is set, and returns the function that flushes and stops that provider.
//
// Init also registers [InheritingSpanProcessor], which copies the ocm.component.*
// and ocm.resource.* name and version from a span to its children, so the HTTP
// spans of a component version can be found by tag.
//
// [NewTraceHandler] wraps a slog.Handler so that records logged with a
// context that holds a span carry trace_id, span_id and trace_flags.
//
// Libraries never call Init or Setup: they start their spans with otel.Tracer
// on the global tracer provider, which records nothing until Init sets one.
// Only the program's entry point calls Init. Libraries do use the redaction
// helpers below.
//
// # Redaction
//
// A registry often answers a blob GET with a redirect to a pre-signed storage
// URL, whose query holds the credential (X-Amz-Security-Token,
// X-Amz-Signature and the like). otelhttp writes the full request URL of each
// hop to url.full, and a *url.Error names the same URL in its text, so
// without redaction the trace backend receives a live token.
//
// [RedactText], [FailSpan] and [RedactingTracerProvider] redact URLs only and
// keep scheme, host and path, so a span still names the resource. In free text
// they drop the userinfo, the query and the fragment. In url.full they keep the
// names of the query parameters and mask the values, like [ocmhttp.RedactURL].
// They do not touch other secrets in free text. [RedactReference] cleans a
// single OCM reference, also when it has no scheme. FailSpan removes the
// userinfo of the references passed to it from the error text.
//
// # Usage
//
// [Setup] is the entry point of a program. In a cobra CLI:
//
//	shutdown, err := telemetry.Setup(cmd.Context(), "ocm-cli", version.Version())
//	if err != nil {
//		return err
//	}
//	cobra.OnFinalize(shutdown)
//
// In a controller's main:
//
//	shutdown, err := telemetry.Setup(ctx, "ocm-controller", version)
//	if err != nil {
//		return err
//	}
//	defer shutdown()
//
// Wrap the tracer provider that instruments an HTTP client, and record errors
// on own spans through [FailSpan]:
//
//	transport := otelhttp.NewTransport(http.DefaultTransport,
//		otelhttp.WithTracerProvider(telemetry.RedactingTracerProvider(tp)))
//
//	ctx, span := tracer.Start(ctx, "Fetch")
//	defer span.End()
//	if err := fetch(ctx); err != nil {
//		telemetry.FailSpan(span, err)
//		return err
//	}
package telemetry
