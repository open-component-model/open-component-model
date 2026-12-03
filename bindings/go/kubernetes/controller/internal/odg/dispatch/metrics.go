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
	"ocm.software/open-component-model/bindings/go/scan"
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
	writebacks      metric.Int64Counter
	unwritten       metric.Int64ObservableGauge
	evidence        metric.Int64Counter
	evidenceBytes   metric.Int64Counter
	fetches         metric.Int64Counter

	meter metric.Meter
	// queue is what the gauge of the queue shows, and pending what the gauge of the
	// states that are still to be written back shows: each read from the database at
	// most once per time to live.
	queue   *cached.Value[[]store.TaskCount]
	pending *cached.Value[[]store.WritebackCount]
}

func newMetrics(d *Dispatcher) (*metrics, error) {
	meter := telemetry.Meter()
	m := &metrics{
		meter:   meter,
		queue:   cached.New(d.o.MetricsTTL, d.store.CountByState),
		pending: cached.New(d.o.MetricsTTL, d.store.PendingWritebackCounts),
	}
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
	m.writebacks, err = meter.Int64Counter(telemetry.MetricSourceWritebacks,
		metric.WithDescription("Triage states a scanner was asked to write to its source, by scanner and what became of them"))
	keep(err)
	m.unwritten, err = meter.Int64ObservableGauge(telemetry.MetricSourceWritebacksPending,
		metric.WithDescription("Triage states that are still to be written to the source of a scanner"))
	keep(err)
	m.evidence, err = meter.Int64Counter(telemetry.MetricEvidenceDocuments,
		metric.WithDescription("Documents stored as the evidence of scans, by scanner"))
	keep(err)
	m.evidenceBytes, err = meter.Int64Counter(telemetry.MetricEvidenceStored, metric.WithUnit(telemetry.UnitBytes),
		metric.WithDescription("Compressed size of the documents stored as the evidence of scans, by scanner"))
	keep(err)
	m.fetches, err = meter.Int64Counter(telemetry.MetricScanFetches,
		metric.WithDescription("How the content of scans got to scanners that are configured to fetch it themselves: by reference, or handed over and why"))
	keep(err)

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return m, nil
}

// observe makes the gauges show what the database says for as long as the dispatcher
// runs: the queue, and the states that are still to be written back. The returned
// function ends that.
func (m *metrics) observe() (func(), error) {
	registration, err := m.meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		// One gauge is shown although the other could not be read.
		counts, queueErr := m.queue.Get(ctx)
		for _, count := range counts {
			observer.ObserveInt64(m.tasks, count.Count, metric.WithAttributes(
				attribute.String(telemetry.AttrKind, string(count.Kind)),
				attribute.String(telemetry.AttrScanner, count.Scanner),
				attribute.String(telemetry.AttrState, string(count.State)),
			))
		}
		// One value per source the triage policy in force writes decisions back to,
		// zero included; none without such a policy.
		pending, pendingErr := m.pending.Get(ctx)
		for _, count := range pending {
			observer.ObserveInt64(m.unwritten, count.Pending, metric.WithAttributes(attribute.String(telemetry.AttrScanner, count.Scanner)))
		}
		return errors.Join(queueErr, pendingErr)
	}, m.tasks, m.unwritten)
	if err != nil {
		return nil, err
	}
	return func() { _ = registration.Unregister() }, nil
}

// writes makes the counter of the states a scanner was asked to write show the scanner
// from now on, with nothing counted yet: a counter that appears with its first failure
// shows no increase for it, and the alert on failing write-backs is about increases.
func (m *metrics) writes(ctx context.Context, scanner string) {
	for _, outcome := range []scan.AssessmentOutcome{
		scan.AssessmentWritten, scan.AssessmentUnchanged, scan.AssessmentNotFound, scan.AssessmentFailed,
	} {
		m.wrote(ctx, scanner, outcome, 0)
	}
}

// wrote counts the states a scanner was asked to write to its source, by what became
// of them.
func (m *metrics) wrote(ctx context.Context, scanner string, outcome scan.AssessmentOutcome, states int) {
	m.writebacks.Add(ctx, int64(states), metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, scanner), attribute.String(telemetry.AttrResult, string(outcome))))
}

// scanned counts a scan that came to an outcome, and how long its task took from the
// claim. A task that finds out a digest is no scan, and neither is one that writes
// back.
func (m *metrics) scanned(ctx context.Context, r *run, status string) {
	if r.task.Kind == store.TaskResolve || r.task.Kind == store.TaskWriteback {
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

// kept counts the documents a commit stored as the evidence of its scan, and their
// compressed size. A scan whose report said what the one before it said stores none.
func (m *metrics) kept(ctx context.Context, scanner string, documents int, bytes int64) {
	if documents == 0 {
		return
	}
	attributes := metric.WithAttributes(attribute.String(telemetry.AttrScanner, scanner))
	m.evidence.Add(ctx, int64(documents), attributes)
	m.evidenceBytes.Add(ctx, bytes, attributes)
}

// fetched counts how the content of a scan got to a scanner that is configured to
// fetch content itself.
func (m *metrics) fetched(ctx context.Context, scanner string, decision *fetched) {
	mode := telemetry.FetchContent
	if decision.reference {
		mode = telemetry.FetchReference
	}
	m.fetches.Add(ctx, 1, metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, scanner),
		attribute.String(telemetry.AttrFetch, mode),
		attribute.String(telemetry.AttrReason, decision.reason),
	))
}
