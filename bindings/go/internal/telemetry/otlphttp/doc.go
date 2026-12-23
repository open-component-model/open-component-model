// Package otlphttp sends trace spans to an OpenTelemetry collector over
// OTLP/HTTP with a protobuf payload.
//
// It replaces the official otlptracehttp exporter, which links gRPC and
// grpc-gateway although it sends plain HTTP. Remove this package once
// https://github.com/open-telemetry/opentelemetry-go/issues/2579 is fixed.
//
// # Scope
//
// [Client] only uploads: batching and the conversion of spans stay with the
// OpenTelemetry SDK and otlptrace. Retries, timeouts, the proxy settings and
// private CAs come from [ocm.software/open-component-model/bindings/go/http].
//
// The package sends traces only, not metrics or logs. It does not speak
// OTLP/gRPC or OTLP/JSON, and it does not report spans that the collector
// rejects in an otherwise successful response, because the response type lives
// in a package that links gRPC.
//
// # Credentials
//
// [ConfigFromEnv] reads the standard variables. Each one also has an
// OTEL_EXPORTER_OTLP_TRACES_* form, which wins:
//
//   - OTEL_EXPORTER_OTLP_HEADERS: request headers, such as
//     "Authorization=Bearer%20<token>" or "api-key=<key>". Values are
//     URL-decoded.
//   - OTEL_EXPORTER_OTLP_CERTIFICATE: a PEM file with a private CA. It is
//     trusted in addition to the system CAs.
//   - OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE and OTEL_EXPORTER_OTLP_CLIENT_KEY:
//     PEM files for mTLS. Both are needed.
//
// OTEL_EXPORTER_OTLP_ENDPOINT, _TIMEOUT (milliseconds) and _COMPRESSION ("gzip"
// or "none") are read too. The endpoint needs an http:// or https:// scheme.
// Its userinfo, query and fragment are dropped, so a credential there is never
// sent or printed.
//
// Errors name the variable and never its value. Redirects are not followed,
// because net/http would pass custom headers, such as an API key, on to the
// new host.
//
// # Usage
//
//	cfg, err := otlphttp.ConfigFromEnv(ctx)
//	if err != nil {
//		return err
//	}
//	client, err := otlphttp.New(cfg)
//	if err != nil {
//		return err
//	}
//	exporter, err := otlptrace.New(ctx, client)
//	if err != nil {
//		return err
//	}
//	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter))
package otlphttp
