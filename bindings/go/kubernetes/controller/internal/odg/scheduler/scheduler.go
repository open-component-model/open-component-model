package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	versioningv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
	"ocm.software/open-component-model/bindings/go/triage"
)

// What the scheduler runs with unless Options say otherwise.
const (
	// DefaultExpansionWorkers is the number of policies that are expanded at a time.
	DefaultExpansionWorkers = 4
	// DefaultExpansionPoll is how long an expansion worker waits when no policy is due.
	DefaultExpansionPoll = 5 * time.Second
	// DefaultExpansionBackoff is how long a policy waits after its first failed
	// expansion; the wait doubles with every further failure in a row.
	DefaultExpansionBackoff = time.Minute
	// MaxExpansionBackoff is the longest a policy waits after a failed expansion.
	MaxExpansionBackoff = time.Hour
	// DefaultRematchInterval is how often the vulnerability database of every scanner
	// is looked at and the progress of its waves is recorded.
	DefaultRematchInterval = 30 * time.Second
	// DefaultWaveRecovery is for how long the database time recorded for a scanner may
	// be without a wave before a process starts the wave itself: the process that
	// recorded the time is taken to have died before it enqueued the wave.
	DefaultWaveRecovery = 2 * time.Minute
	// DefaultChangeFeedInterval is how often the change feed of a scanner is read.
	DefaultChangeFeedInterval = time.Minute
	// DefaultChangeFeedTimeout bounds one read of a change feed.
	DefaultChangeFeedTimeout = 30 * time.Second
	// DefaultSummaryInterval is how often dirty policy summaries are looked for.
	DefaultSummaryInterval = 2 * time.Second
	// DefaultSummaryDebounce is for how long a summary must have been dirty before it
	// is computed, so that a burst of changes costs one computation.
	DefaultSummaryDebounce = 5 * time.Second
	// DefaultMaintenanceInterval is how often the maintenance tasks run.
	DefaultMaintenanceInterval = time.Minute
	// DefaultOperationsPoll is how often an operation to run is looked for.
	DefaultOperationsPoll = 5 * time.Second
	// DefaultOperationLease is how long an operation stays its runner's after each of
	// its batches. A runner that dies is replaced once it has passed.
	DefaultOperationLease = 2 * time.Minute
	// DefaultMetricsTTL is for how long what the gauges show is kept before it is read
	// from the database again.
	DefaultMetricsTTL = 15 * time.Second

	// summaryBatch is the number of summaries one round of the summariser claims.
	summaryBatch = 100
	// summaryLease is how long a claimed summary stays the summariser's.
	summaryLease = 2 * time.Minute
	// progressInterval is how often the progress of a running operation is logged.
	progressInterval = 10 * time.Second
	// finishTimeout bounds what a loop still writes when its work is done or the
	// process is stopping.
	finishTimeout = 10 * time.Second
)

// Options tune a scheduler. A zero member is the default; the service runs with the
// zero value, tests shorten the waits.
type Options struct {
	ExpansionWorkers   int
	ExpansionPoll      time.Duration
	ExpansionBackoff   time.Duration
	RematchInterval    time.Duration
	WaveRecovery       time.Duration
	ChangeFeedInterval time.Duration
	ChangeFeedTimeout  time.Duration
	SummaryInterval    time.Duration
	// SummaryDebounce is for how long a summary must have been dirty before it is
	// computed. A negative value computes it at once.
	SummaryDebounce     time.Duration
	MaintenanceInterval time.Duration
	OperationsPoll      time.Duration
	OperationLease      time.Duration
	MetricsTTL          time.Duration
	// Progress, when set, is called after every batch an operation this process runs
	// has committed, with the operation, how much of it is processed and its total.
	Progress func(operation int64, processed int64, total *int64)
}

func (o Options) withDefaults() Options {
	if o.ExpansionWorkers <= 0 {
		o.ExpansionWorkers = DefaultExpansionWorkers
	}
	switch {
	case o.SummaryDebounce == 0:
		o.SummaryDebounce = DefaultSummaryDebounce
	case o.SummaryDebounce < 0:
		o.SummaryDebounce = 0
	}
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&o.ExpansionPoll, DefaultExpansionPoll},
		{&o.ExpansionBackoff, DefaultExpansionBackoff},
		{&o.RematchInterval, DefaultRematchInterval},
		{&o.WaveRecovery, DefaultWaveRecovery},
		{&o.ChangeFeedInterval, DefaultChangeFeedInterval},
		{&o.ChangeFeedTimeout, DefaultChangeFeedTimeout},
		{&o.SummaryInterval, DefaultSummaryInterval},
		{&o.MaintenanceInterval, DefaultMaintenanceInterval},
		{&o.OperationsPoll, DefaultOperationsPoll},
		{&o.OperationLease, DefaultOperationLease},
		{&o.MetricsTTL, DefaultMetricsTTL},
	} {
		if *d.value <= 0 {
			*d.value = d.fallback
		}
	}
	return o
}

// New builds the scheduler of a process. It is the factory the odg binary registers for
// the scheduler role.
func New(ctx context.Context, rt *server.Runtime) (server.Component, error) {
	return NewWith(Options{})(ctx, rt)
}

// NewWith returns a factory for a scheduler with the given options.
func NewWith(o Options) server.Factory {
	return func(_ context.Context, rt *server.Runtime) (server.Component, error) {
		s, err := newScheduler(rt, o)
		if err != nil {
			return server.Component{}, fmt.Errorf("scheduler: %w", err)
		}
		return server.Component{Run: s.Run}, nil
	}
}

// Scheduler runs the loops of the scheduler role.
type Scheduler struct {
	store    *store.Store
	scanners *scanners.Registry
	ocm      *ocmaccess.Client
	// access is which repositories the tenants of the service may read, nil when none is
	// restricted. A policy is expanded as its tenant may read.
	access *odgv1alpha1.Access
	// versioning compares and filters the versions of components the way the process is
	// configured to.
	versioning *versioning.Registry
	// triagePolicy returns the triage policy in force.
	triagePolicy func(ctx context.Context) (triage.Policy, error)
	owner        string

	// lease is how long a claimed policy stays this process's without an extension.
	lease time.Duration
	// resolveInterval is how often a policy is expanded that names no interval.
	resolveInterval time.Duration
	// retention is for how long the history of a partitioned table is kept; zero keeps
	// it for ever.
	retention map[string]time.Duration
	// evidenceRetention is for how long evidence that nothing references any more is
	// kept; zero keeps it for ever.
	evidenceRetention time.Duration

	o       Options
	metrics *metrics
	// waves remembers, per scanner, since when a recorded database time has been
	// without a wave. Each scanner has one loop, which is the only one to use its entry.
	waves map[string]*waveWatch
}

func newScheduler(rt *server.Runtime, o Options) (*Scheduler, error) {
	switch {
	case rt == nil || rt.Environment == nil || rt.Store == nil:
		return nil, errors.New("the runtime has no database")
	case rt.Scanners == nil || rt.OCM == nil || rt.Scan == nil || rt.ODG == nil:
		return nil, errors.New("the runtime is incomplete")
	}
	versions, err := versioningv1alpha1.RegistryFromConfig(rt.Config)
	if err != nil {
		return nil, err
	}
	access, err := odgv1alpha1.CompileAccess(rt.ODG.Tenants)
	if err != nil {
		return nil, err
	}
	s := &Scheduler{
		store:           rt.Store,
		scanners:        rt.Scanners,
		ocm:             rt.OCM,
		access:          access,
		versioning:      versions,
		triagePolicy:    rt.TriagePolicy,
		owner:           rt.Owner,
		lease:           time.Duration(*rt.Scan.LeaseDuration),
		resolveInterval: time.Duration(*rt.Scan.ResolveInterval),
		retention:       map[string]time.Duration{},
		o:               o.withDefaults(),
		waves:           map[string]*waveWatch{},
	}
	if retention := rt.ODG.Retention; retention != nil {
		if retention.Scans != nil {
			s.retention[store.TableScans] = time.Duration(*retention.Scans)
		}
		if retention.Events != nil {
			s.retention[store.TableEvents] = time.Duration(*retention.Events)
		}
		if retention.Evidence != nil {
			s.evidenceRetention = time.Duration(*retention.Evidence)
		}
	}
	for _, name := range s.scanners.Names() {
		s.waves[name] = &waveWatch{}
	}
	if s.metrics, err = newMetrics(s); err != nil {
		return nil, err
	}
	// What the scanners answer this process is kept for all processes of the service,
	// and what they declared is recalled from there before a policy is planned.
	rt.Scanners.KeepDeclarations(rt.Store)
	return s, nil
}

// Run runs every loop until ctx is done and returns when all of them have stopped. A
// loop never ends the process: what fails is logged and tried again.
func (s *Scheduler) Run(ctx context.Context) error {
	unregister, err := s.metrics.observe()
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	defer unregister()

	var loops sync.WaitGroup
	for range s.o.ExpansionWorkers {
		loops.Go(func() { s.expansionWorker(ctx) })
	}
	loops.Go(func() { s.every(ctx, "summariser", s.o.SummaryInterval, s.summarise) })
	loops.Go(func() { s.every(ctx, "maintenance", s.o.MaintenanceInterval, s.maintain) })
	loops.Go(func() { s.every(ctx, "operations runner", s.o.OperationsPoll, s.runOperations) })
	for _, name := range s.scanners.Names() {
		loops.Go(func() {
			s.every(ctx, "re-match trigger", s.o.RematchInterval, func(ctx context.Context) error { return s.rematch(ctx, name) })
		})
		loops.Go(func() {
			s.every(ctx, "change-feed trigger", s.o.ChangeFeedInterval, func(ctx context.Context) error { return s.changeFeed(ctx, name) })
		})
	}
	loops.Wait()
	return ctx.Err()
}

// every runs step now and then once per interval until ctx is done. A step that fails
// is logged; the next round tries again.
func (s *Scheduler) every(ctx context.Context, loop string, interval time.Duration, step func(ctx context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := step(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "a round of the scheduler failed; it is tried again", "loop", loop, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pause waits for d or until ctx is done, and reports whether ctx is still good.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// finishing returns a context for what is still written when work is done, also while
// the process is stopping: it outlives ctx, for a bounded time.
func finishing(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
}
