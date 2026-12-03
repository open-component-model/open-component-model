package scheduler

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/cached"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// metrics are the instruments of the scheduler: the ones it records as things happen,
// and the gauges that show what the database says when they are read.
type metrics struct {
	expansions   metric.Int64Counter
	reaped       metric.Int64Counter
	maintenance  metric.Float64Gauge
	changeFeed   metric.Float64Gauge
	waveDuration metric.Float64Histogram

	oldestPending metric.Float64ObservableGauge
	waveAge       metric.Float64ObservableGauge
	expansionLag  metric.Float64ObservableGauge
	dirtyAge      metric.Float64ObservableGauge
	operationsAge metric.Float64ObservableGauge
	defaultRows   metric.Int64ObservableGauge
	stale         metric.Int64ObservableGauge
	evidenceSize  metric.Int64ObservableGauge

	meter metric.Meter
	// state is what the gauges show. Every gauge reads it, and it is read from the
	// database at most once per time to live: a scrape costs one set of queries.
	state *cached.Value[*gauges]
}

// gauges is what the observable gauges show, as of one read of the database.
type gauges struct {
	lanes         []laneAge
	waveAge       map[string]float64
	expansionLag  float64
	dirtyAge      float64
	operationsAge map[store.OperationKind]float64
	defaultRows   map[string]int64
	stale         map[string]int64
	evidenceSize  int64
}

type laneAge struct {
	kind    store.TaskKind
	scanner string
	seconds float64
}

func newMetrics(s *Scheduler) (*metrics, error) {
	meter := telemetry.Meter()
	m := &metrics{meter: meter, state: cached.New(s.o.MetricsTTL, s.readGauges)}
	seconds := metric.WithUnit(telemetry.UnitSeconds)
	var errs []error
	keep := func(err error) { errs = append(errs, err) }
	var err error

	m.expansions, err = meter.Int64Counter(telemetry.MetricPolicyExpansions,
		metric.WithDescription("Policy expansions, by outcome"))
	keep(err)
	m.reaped, err = meter.Int64Counter(telemetry.MetricScanTasksReaped,
		metric.WithDescription("Tasks taken back from a worker whose lease expired"))
	keep(err)
	m.maintenance, err = meter.Float64Gauge(telemetry.MetricMaintenanceLastSuccessTimestamp, seconds,
		metric.WithDescription("When a maintenance task last succeeded, in seconds since the Unix epoch"))
	keep(err)
	m.changeFeed, err = meter.Float64Gauge(telemetry.MetricScannerChangeFeedLastSuccessTimestamp, seconds,
		metric.WithDescription("When the change feed of a scanner was last read, in seconds since the Unix epoch"))
	keep(err)
	m.waveDuration, err = meter.Float64Histogram(telemetry.MetricRematchWaveDuration, seconds,
		metric.WithExplicitBucketBoundaries(telemetry.RematchWaveDurationBuckets()...),
		metric.WithDescription("How long a re-match wave took until it ended"))
	keep(err)

	m.oldestPending, err = meter.Float64ObservableGauge(telemetry.MetricScanTasksOldestPendingAge, seconds,
		metric.WithDescription("Age of the oldest pending task that is due, per lane"))
	keep(err)
	m.waveAge, err = meter.Float64ObservableGauge(telemetry.MetricRematchWaveAge, seconds,
		metric.WithDescription("How long the running re-match wave of a scanner has been running"))
	keep(err)
	m.expansionLag, err = meter.Float64ObservableGauge(telemetry.MetricPolicyExpansionLag, seconds,
		metric.WithDescription("How long the policy that is due the longest has been waiting for its expansion"))
	keep(err)
	m.dirtyAge, err = meter.Float64ObservableGauge(telemetry.MetricSummaryDirtyAge, seconds,
		metric.WithDescription("How long the policy summary that is outdated the longest has been outdated"))
	keep(err)
	m.operationsAge, err = meter.Float64ObservableGauge(telemetry.MetricOperationsRunningAge, seconds,
		metric.WithDescription("How long the oldest running operation of a kind has been running"))
	keep(err)
	m.defaultRows, err = meter.Int64ObservableGauge(telemetry.MetricPartitionDefaultRows,
		metric.WithDescription("Rows in the default partition of a partitioned table, where none belongs"))
	keep(err)
	m.stale, err = meter.Int64ObservableGauge(telemetry.MetricArtifactScansStale,
		metric.WithDescription("Tracked artifacts a scanner with a resync interval has not read for twice that interval"))
	keep(err)
	m.evidenceSize, err = meter.Int64ObservableGauge(telemetry.MetricEvidenceSize, metric.WithUnit(telemetry.UnitBytes),
		metric.WithDescription("Size of the stored evidence on disk, indexes included"))
	keep(err)

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return m, nil
}

// observe makes the gauges show what the database says for as long as the scheduler
// runs. The returned function ends that.
func (m *metrics) observe() (func(), error) {
	registration, err := m.meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		state, err := m.state.Get(ctx)
		if err != nil {
			return err
		}
		for _, lane := range state.lanes {
			observer.ObserveFloat64(m.oldestPending, lane.seconds, metric.WithAttributes(
				attribute.String(telemetry.AttrKind, string(lane.kind)), attribute.String(telemetry.AttrScanner, lane.scanner)))
		}
		for scanner, seconds := range state.waveAge {
			observer.ObserveFloat64(m.waveAge, seconds, metric.WithAttributes(attribute.String(telemetry.AttrScanner, scanner)))
		}
		observer.ObserveFloat64(m.expansionLag, state.expansionLag)
		observer.ObserveFloat64(m.dirtyAge, state.dirtyAge)
		for kind, seconds := range state.operationsAge {
			observer.ObserveFloat64(m.operationsAge, seconds, metric.WithAttributes(attribute.String(telemetry.AttrKind, string(kind))))
		}
		for table, rows := range state.defaultRows {
			observer.ObserveInt64(m.defaultRows, rows, metric.WithAttributes(attribute.String(telemetry.AttrTable, table)))
		}
		for scanner, artifacts := range state.stale {
			observer.ObserveInt64(m.stale, artifacts, metric.WithAttributes(attribute.String(telemetry.AttrScanner, scanner)))
		}
		observer.ObserveInt64(m.evidenceSize, state.evidenceSize)
		return nil
	}, m.oldestPending, m.waveAge, m.expansionLag, m.dirtyAge, m.operationsAge, m.defaultRows, m.stale, m.evidenceSize)
	if err != nil {
		return nil, err
	}
	return func() { _ = registration.Unregister() }, nil
}

// readGauges reads what the gauges show from the database.
//
// Ages are the distance from a time the database recorded to the clock of this process.
// The two clocks differ by less than the gauges matter: their alerts are about minutes
// and hours.
func (s *Scheduler) readGauges(ctx context.Context) (*gauges, error) {
	state := &gauges{
		waveAge:       map[string]float64{},
		operationsAge: map[store.OperationKind]float64{},
		defaultRows:   map[string]int64{},
		stale:         map[string]int64{},
	}
	now := time.Now()
	age := func(since time.Time) float64 { return max(now.Sub(since).Seconds(), 0) }

	lanes, err := s.store.OldestPending(ctx)
	if err != nil {
		return nil, err
	}
	for _, lane := range lanes {
		state.lanes = append(state.lanes, laneAge{kind: lane.Kind, scanner: lane.Scanner, seconds: age(lane.EnqueuedAt)})
	}

	lag, err := s.store.ExpansionLag(ctx)
	if err != nil {
		return nil, err
	}
	state.expansionLag = lag.Seconds()
	dirty, err := s.store.SummaryDirtyAge(ctx)
	if err != nil {
		return nil, err
	}
	state.dirtyAge = dirty.Seconds()

	// Every scanner and every kind of operation has a value, zero without anything
	// running: a series that ends would look like one that was never there.
	for _, scanner := range s.scanners.Names() {
		state.waveAge[scanner] = 0
	}
	for _, kind := range []store.OperationKind{store.OperationTriagePolicyActivation, store.OperationLegacyImport, store.OperationRematchWave} {
		state.operationsAge[kind] = 0
	}
	running, _, err := s.store.ListOperations(ctx, store.OperationFilter{States: []store.OperationState{store.OperationRunning}},
		store.Page{Size: store.MaxPageSize})
	if err != nil {
		return nil, err
	}
	for i := range running {
		operation := &running[i]
		if operation.StartedAt == nil {
			continue
		}
		seconds := age(*operation.StartedAt)
		state.operationsAge[operation.Kind] = max(state.operationsAge[operation.Kind], seconds)
		if operation.Kind == store.OperationRematchWave {
			state.waveAge[operation.Subject] = max(state.waveAge[operation.Subject], seconds)
		}
	}

	for _, table := range []string{store.TableScans, store.TableEvents} {
		if state.defaultRows[table], err = s.store.DefaultPartitionRows(ctx, table); err != nil {
			return nil, err
		}
	}
	for _, listed := range s.scanners.List() {
		if listed.ResyncInterval <= 0 {
			continue
		}
		if state.stale[listed.Name], err = s.store.StaleScans(ctx, listed.Name, 2*listed.ResyncInterval); err != nil {
			return nil, err
		}
	}
	if state.evidenceSize, err = s.store.EvidenceSize(ctx); err != nil {
		return nil, err
	}
	return state, nil
}
