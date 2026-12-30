package telemetry

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry/otlphttp"
)

// Init sets up the global tracer provider and propagator and returns the
// function that flushes and stops the provider. serviceName and
// serviceVersion become the service.name and service.version resource
// attributes, which every span of the program carries. OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES win over both, and an empty argument sets no
// attribute. It samples 10% of the root traces, unless OTEL_TRACES_SAMPLER
// sets another sampler. Child spans get the component and resource attributes
// of their parent, see [InheritingSpanProcessor].
func Init(
	ctx context.Context,
	serviceName string,
	serviceVersion string,
) (func(context.Context) error, error) {
	res, err := programResource(serviceName, serviceVersion)
	if err != nil {
		return nil, err
	}

	exporterCfg, err := otlphttp.ConfigFromEnv(ctx)
	if err != nil {
		return nil, err
	}
	client, err := otlphttp.New(exporterCfg)
	if err != nil {
		return nil, err
	}
	exporter, err := otlptrace.New(ctx, client)
	if err != nil {
		return nil, err
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSpanProcessor(InheritingSpanProcessor{}),
		sdktrace.WithBatcher(exporter),
	}
	// Without a sampler option the SDK takes the sampler from OTEL_TRACES_SAMPLER.
	if os.Getenv("OTEL_TRACES_SAMPLER") == "" {
		opts = append(opts, sdktrace.WithSampler(
			sdktrace.ParentBased(
				sdktrace.TraceIDRatioBased(0.10),
			),
		))
	}
	tp := sdktrace.NewTracerProvider(opts...)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		),
	)

	return tp.Shutdown, nil
}

// programResource returns the resource that every span of the program carries.
// The environment is merged last, on its own: resource.Default reads it too,
// but also holds the unknown_service fallback, which must not replace
// serviceName.
func programResource(serviceName, serviceVersion string) (*resource.Resource, error) {
	var attrs []attribute.KeyValue
	if serviceName != "" {
		attrs = append(attrs, attribute.String("service.name", serviceName))
	}
	if serviceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", serviceVersion))
	}

	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attrs...))
	if err != nil {
		return nil, err
	}
	return resource.Merge(res, resource.Environment())
}

// Setup starts tracing for a program when [Enabled], through [Init], and
// returns the function that flushes and stops the provider Init created, also
// when the global provider was replaced since. That function takes at most
// [ShutdownTimeout] and logs a failure. Without an endpoint Setup changes
// nothing and returns a function that does nothing.
//
// A CLI passes the returned function to cobra.OnFinalize; a long-running
// program, such as a controller, defers it in main.
func Setup(ctx context.Context, serviceName, serviceVersion string) (func(), error) {
	if !Enabled() {
		return func() {}, nil
	}
	shutdown, err := Init(ctx, serviceName, serviceVersion)
	if err != nil {
		return nil, err
	}
	return func() {
		// ctx may be cancelled by the time the program ends.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
		defer cancel()

		if err := shutdown(ctx); err != nil {
			slog.ErrorContext(ctx, "tracing shutdown failed", "error", err)
		}
	}, nil
}

// ShutdownTimeout bounds the flush of the last spans in the function that
// [Setup] returns.
const ShutdownTimeout = 5 * time.Second

// Enabled reports whether an OTLP endpoint is set and tracing is not turned
// off. Without an endpoint there is no collector, and every flush would fail.
// OTEL_SDK_DISABLED=true and OTEL_TRACES_EXPORTER=none turn tracing off, so a
// user can silence one program where the endpoint is set for all of them.
func Enabled() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")), "none") {
		return false
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}
