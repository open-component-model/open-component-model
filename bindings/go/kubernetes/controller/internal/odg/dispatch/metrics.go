package dispatch

import (
	"context"
	"errors"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/cached"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// metrics are the instruments of the dispatcher.
type metrics struct {
	scans           metric.Int64Counter
	duration        metric.Float64Histogram
	releases        metric.Int64Counter
	rateLimited     metric.Int64Counter
	externalChanges metric.Int64Counter
	silentChanges   metric.Int64Counter
	tasks           metric.Int64ObservableGauge

	meter metric.Meter
	// queue is what the gauge of the queue shows, read from the database at most once
	// per time to live.
	queue *cached.Value[[]store.TaskCount]
}

func newMetrics(d *Dispatcher) (*metrics, error) {
	meter := telemetry.Meter()
	m := &metrics{meter: meter, queue: cached.New(d.o.MetricsTTL, d.store.CountByState)}
	var errs []error
	keep := func(err error) { errs = append(errs, err) }
	var err error

	m.scans, err = meter.Int64Counter(telemetry.MetricScans,
		metric.WithDescription("Executed scans, by scanner, kind and status"))
	keep(err)
	m.duration, err = meter.Float64Histogram(telemetry.MetricScanDuration, metric.WithUnit(telemetry.UnitSeconds),
		metric.WithExplicitBucketBoundaries(telemetry.ScanDurationBuckets()...),
		metric.WithDescription("How long a scan took, from the claim of its task to its outcome"))
	keep(err)
	m.releases, err = meter.Int64Counter(telemetry.MetricScanTaskReleases,
		metric.WithDescription("Tasks given back to the queue, by scanner and reason"))
	keep(err)
	m.rateLimited, err = meter.Int64Counter(telemetry.MetricRateLimitDenied,
		metric.WithDescription("Downloads put off because the registry host had no token left"))
	keep(err)
	m.externalChanges, err = meter.Int64Counter(telemetry.MetricExternalAssessmentChanges,
		metric.WithDescription("Changes of what a source says about a finding"))
	keep(err)
	m.silentChanges, err = meter.Int64Counter(telemetry.MetricSourceSilentChanges,
		metric.WithDescription("Changes a resync found that the change feed of the scanner had not announced"))
	keep(err)
	m.tasks, err = meter.Int64ObservableGauge(telemetry.MetricScanTasks,
		metric.WithDescription("Tasks in the queue, by kind, scanner and state"))
	keep(err)

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return m, nil
}

// observe makes the gauge of the queue show what the database says for as long as the
// dispatcher runs. The returned function ends that.
func (m *metrics) observe() (func(), error) {
	registration, err := m.meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		counts, err := m.queue.Get(ctx)
		if err != nil {
			return err
		}
		for _, count := range counts {
			observer.ObserveInt64(m.tasks, count.Count, metric.WithAttributes(
				attribute.String(telemetry.AttrKind, string(count.Kind)),
				attribute.String(telemetry.AttrScanner, count.Scanner),
				attribute.String(telemetry.AttrState, string(count.State)),
			))
		}
		return nil
	}, m.tasks)
	if err != nil {
		return nil, err
	}
	return func() { _ = registration.Unregister() }, nil
}

// scanned counts a scan that came to an outcome, and how long its task took from the
// claim. A task that finds out a digest is no scan.
func (m *metrics) scanned(ctx context.Context, r *run, status string) {
	if r.task.Kind == store.TaskResolve {
		return
	}
	attributes := metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, r.task.Scanner),
		attribute.String(telemetry.AttrKind, string(r.task.Kind)),
		attribute.String(telemetry.AttrStatus, status),
	)
	m.scans.Add(ctx, 1, attributes)
	m.duration.Record(ctx, time.Since(r.claimedAt).Seconds(), attributes)
}

// released counts a task that went back to the queue.
func (m *metrics) released(ctx context.Context, scanner, reason string) {
	m.releases.Add(ctx, 1, metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, scanner), attribute.String(telemetry.AttrReason, reason)))
}

// denied counts a download that was put off because the host had no token left.
func (m *metrics) denied(ctx context.Context, host string) {
	m.rateLimited.Add(ctx, 1, metric.WithAttributes(attribute.String(telemetry.AttrHost, host)))
}

// externalChange counts a change of what the source of a finding says about it.
func (m *metrics) externalChange(ctx context.Context, source string, change store.ExternalChange) {
	m.externalChanges.Add(ctx, 1, metric.WithAttributes(
		attribute.String(telemetry.AttrSource, source),
		attribute.String(telemetry.AttrStatus, change.Status),
		attribute.String(telemetry.AttrAutomated, strconv.FormatBool(change.Automated)),
	))
}

// silentChange counts a change a resync found that no change feed had announced.
func (m *metrics) silentChange(ctx context.Context, scanner string) {
	m.silentChanges.Add(ctx, 1, metric.WithAttributes(attribute.String(telemetry.AttrScanner, scanner)))
}
