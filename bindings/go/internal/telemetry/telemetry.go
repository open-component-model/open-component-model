package telemetry

import (
	"context"
	"log/slog"
	"os"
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
// attributes, which every span of the program carries. It samples 10% of the
// root traces, unless OTEL_TRACES_SAMPLER sets another sampler. Child spans
// get the component and resource attributes of their parent, see
// [InheritingSpanProcessor].
func Init(
	ctx context.Context,
	serviceName string,
	serviceVersion string,
) (func(context.Context) error, error) {
	res, err := resource.Merge(
		resource.Default(),
		resource.NewSchemaless(
			attribute.String("service.name", serviceName),
			attribute.String("service.version", serviceVersion),
		),
	)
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

// Setup starts tracing for a program when [Enabled], through [Init], and
// returns the function that flushes and stops it, see [Shutdown]. Without an
// endpoint it changes nothing and returns a function that does nothing.
//
// A CLI passes the returned function to cobra.OnFinalize; a long-running
// program, such as a controller, defers it in main.
func Setup(ctx context.Context, serviceName, serviceVersion string) (func(), error) {
	if !Enabled() {
		return func() {}, nil
	}
	if _, err := Init(ctx, serviceName, serviceVersion); err != nil {
		return nil, err
	}
	return Shutdown, nil
}

// ShutdownTimeout bounds the flush of the last spans in [Shutdown].
const ShutdownTimeout = 5 * time.Second

// Enabled reports whether an OTLP endpoint is set. Without one there is no
// collector, and every flush would fail.
func Enabled() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Shutdown flushes and stops the global tracer provider that [Init] set,
// within [ShutdownTimeout], and logs a failure. It does nothing when the
// global provider is not an SDK provider. Its signature fits
// cobra.OnFinalize.
func Shutdown() {
	tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()

	if err := tp.Shutdown(ctx); err != nil {
		slog.Error("tracing shutdown failed", "error", err)
	}
}
