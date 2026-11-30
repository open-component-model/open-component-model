package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
)

// Name is the instrumentation scope of the tracers and meters of Open Delivery Gear.
const Name = "ocm.software/open-component-model/bindings/go/kubernetes/controller/odg"

// DefaultExportTimeout bounds one OTLP export request when the HTTP client given to
// [Setup] has no timeout of its own.
const DefaultExportTimeout = 10 * time.Second

// Tracer returns the tracer of Open Delivery Gear.
func Tracer() trace.Tracer {
	return otel.Tracer(Name)
}

// Meter returns the meter the metrics of Open Delivery Gear are recorded on.
func Meter() metric.Meter {
	return otel.Meter(Name)
}

// Options configures [Setup].
type Options struct {
	// Config is the telemetry configuration of the process. Nil is the empty
	// configuration.
	Config *telemetryv1alpha1.Config
	// DefaultServiceName is the service.name reported when the configuration has none.
	DefaultServiceName string
	// Version is the service.version reported.
	Version string
	// Registerer is the Prometheus registry the metrics are exposed on. It is required.
	// Every process has a registry of its own.
	Registerer prometheus.Registerer
	// HTTPClient carries the TLS trust and the timeouts of the connection to the OTLP
	// endpoint. It is required when an endpoint is configured.
	//
	// It is the client of ocm.software/open-component-model/bindings/go/http as it is,
	// NOT wrapped with [Transport]: the exporters would otherwise trace their own
	// exports, and every export would cause another one.
	HTTPClient *http.Client
}

// Setup installs the telemetry of the process and returns the function that flushes and
// stops it. Callers give that function a context with a timeout (5 s).
//
// Setup is called once per process, before any other goroutine uses OpenTelemetry. It
// sets process-wide state:
//
//   - the W3C trace context and baggage propagator;
//   - a meter provider whose metrics are exposed on o.Registerer under the names the
//     Metric… constants document, without scope and target labels;
//   - an error handler that reports failures of OpenTelemetry itself through [slog].
//
// With an OTLP endpoint in the configuration, traces and metrics are also pushed to it
// over HTTP and a tracer provider is installed. Without one nothing is pushed and the
// tracer provider is left alone: spans cost nothing and are not recorded.
//
// The resource names the service and its version. Attributes in the environment
// variable OTEL_RESOURCE_ATTRIBUTES are added, which is how a deployment adds the
// identity of the pod; the service name and version given here win over it.
func Setup(ctx context.Context, o Options) (shutdown func(context.Context) error, err error) {
	if o.Registerer == nil {
		return nil, errors.New("telemetry: a prometheus registerer is required")
	}
	serviceName, endpoint := o.DefaultServiceName, ""
	if o.Config != nil {
		if err := o.Config.Validate(); err != nil {
			return nil, fmt.Errorf("telemetry: %w", err)
		}
		if o.Config.ServiceName != "" {
			serviceName = o.Config.ServiceName
		}
		endpoint = o.Config.OTLP.BaseURL()
	}
	if endpoint != "" && o.HTTPClient == nil {
		return nil, errors.New("telemetry: an HTTP client is required to export to the otlp endpoint")
	}

	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(semconv.ServiceVersion(o.Version), semconv.ServiceName(serviceName)),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}

	// Without scope and target info the series carry exactly the attributes they were
	// recorded with, and the default name translation gives the documented names.
	scrape, err := otelprom.New(
		otelprom.WithRegisterer(o.Registerer),
		otelprom.WithoutScopeInfo(),
		otelprom.WithoutTargetInfo(),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: prometheus reader: %w", err)
	}
	meterOptions := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(scrape),
		// otelhttp labels its metrics with the Host header of the request, which a
		// client chooses freely.
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Scope: instrumentation.Scope{Name: otelhttp.ScopeName}},
			sdkmetric.Stream{AttributeFilter: attribute.NewDenyKeysFilter("server.address", "server.port")},
		)),
	}

	var tracers *sdktrace.TracerProvider
	if endpoint != "" {
		// The client replaces the timeout of the exporters, so it must have one.
		client := *o.HTTPClient
		if client.Timeout == 0 {
			client.Timeout = DefaultExportTimeout
		}
		spans, err := otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"),
			otlptracehttp.WithHTTPClient(&client),
		)
		if err != nil {
			return nil, fmt.Errorf("telemetry: otlp trace exporter: %w", err)
		}
		metrics, err := otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(endpoint+"/v1/metrics"),
			otlpmetrichttp.WithHTTPClient(&client),
		)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("telemetry: otlp metric exporter: %w", err), spans.Shutdown(ctx))
		}
		tracers = sdktrace.NewTracerProvider(sdktrace.WithBatcher(spans), sdktrace.WithResource(res))
		meterOptions = append(meterOptions, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metrics)))
	} else {
		slog.InfoContext(ctx, "telemetry.config has no otlp.endpoint; OTLP export disabled")
	}
	meters := sdkmetric.NewMeterProvider(meterOptions...)

	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Error("opentelemetry failed", "error", err)
	}))
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	otel.SetMeterProvider(meters)
	if tracers != nil {
		otel.SetTracerProvider(tracers)
	}

	return func(ctx context.Context) error {
		var errs []error
		if tracers != nil {
			errs = append(errs, tracers.Shutdown(ctx))
		}
		errs = append(errs, meters.Shutdown(ctx))
		return errors.Join(errs...)
	}, nil
}
