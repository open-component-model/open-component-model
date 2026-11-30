// Package telemetry sets up the OpenTelemetry traces and metrics of an Open Delivery Gear
// process and names what these processes measure.
//
// [Setup] is called once per process. Metrics can then be scraped in the Prometheus
// format from the registry it was given; with an OTLP endpoint in telemetry.config,
// traces and metrics are pushed over OTLP/HTTP as well. [Route] and [Transport] put
// inbound and outbound HTTP into traces, [NewLogHandler] puts trace ids into log lines.
//
// The package does not create instruments. Every package records what it measures on
// [Meter], under the names of this package: the Metric… constants are the contract that
// dashboards and alerts are written against.
//
// The OTLP/HTTP exporters link gRPC packages. A binary that must stay free of them (the
// controller manager, the ocm CLI) must not import this package.
package telemetry
