package dispatch

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

// What the dispatcher runs with unless Options say otherwise.
const (
	// DefaultIdleMin and DefaultIdleMax bound how long a worker waits when the queue
	// has nothing for it; every wait is somewhere between the two.
	DefaultIdleMin = 2 * time.Second
	DefaultIdleMax = 5 * time.Second
	// DefaultBusyDelay is how long a task waits after its scanner could not take it
	// (busy, not ready, not reachable). The attempt is not counted, and the delay keeps
	// a scanner that is down from being asked in a loop. It is the Retry-After the
	// scanners of the contract answer with; a scanner that asks for more is given what
	// it asks for, up to MaxBusyDelay.
	DefaultBusyDelay = 30 * time.Second
	// MaxBusyDelay is the longest a task waits because its scanner asked for it with
	// Retry-After.
	MaxBusyDelay = 10 * time.Minute
	// DefaultRateLimitDelay is how long a task waits after the registry host of its
	// content had no token left.
	DefaultRateLimitDelay = time.Second
	// DefaultSBOMWait is the longest a task of a scanner that reads the SBOMs of another
	// scanner waits before it asks again whether that scanner has scanned the artifact.
	// It is what is left when the wait is not ended sooner: the task is due at once
	// when the scan it waits for ends, by whoever ends that scan.
	DefaultSBOMWait = 2 * time.Minute
	// DefaultRetryBackoff is the base of the wait between two attempts of a task: twice
	// as long after the first failed attempt, doubling with every further one.
	DefaultRetryBackoff = time.Minute
	// MaxRetryBackoff is the longest a task waits between two attempts, and the longest
	// a scanner that accepted a scan can put off being asked for the report.
	MaxRetryBackoff = time.Hour
	// DefaultPollDelay is the shortest time before a scan that a scanner accepted for
	// later is asked for, whatever the scanner says.
	DefaultPollDelay = 2 * time.Second
	// DefaultMetricsTTL is for how long what the gauge of the queue shows is kept
	// before it is read from the database again.
	DefaultMetricsTTL = 15 * time.Second

	// settleTimeout bounds the statement that puts a task back or ends it.
	settleTimeout = 15 * time.Second
	// minCommitTimeout is the least time a report gets to be committed. Committing a
	// report that changes findings of an artifact with very many usages takes seconds.
	minCommitTimeout = time.Minute
)

// Options tune a dispatcher. A zero member is the default; the service runs with the
// zero value, tests shorten the waits.
type Options struct {
	IdleMin        time.Duration
	IdleMax        time.Duration
	BusyDelay      time.Duration
	RateLimitDelay time.Duration
	SBOMWait       time.Duration
	RetryBackoff   time.Duration
	PollDelay      time.Duration
	MetricsTTL     time.Duration
}

func (o Options) withDefaults() Options {
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&o.IdleMin, DefaultIdleMin},
		{&o.IdleMax, DefaultIdleMax},
		{&o.BusyDelay, DefaultBusyDelay},
		{&o.RateLimitDelay, DefaultRateLimitDelay},
		{&o.SBOMWait, DefaultSBOMWait},
		{&o.RetryBackoff, DefaultRetryBackoff},
		{&o.PollDelay, DefaultPollDelay},
		{&o.MetricsTTL, DefaultMetricsTTL},
	} {
		if *d.value <= 0 {
			*d.value = d.fallback
		}
	}
	o.IdleMax = max(o.IdleMax, o.IdleMin)
	return o
}

// New builds the dispatcher of a process. It is the factory the odg binary registers
// for the dispatcher role.
func New(ctx context.Context, rt *server.Runtime) (server.Component, error) {
	return NewWith(Options{})(ctx, rt)
}

// NewWith returns a factory for a dispatcher with the given options.
func NewWith(o Options) server.Factory {
	return func(_ context.Context, rt *server.Runtime) (server.Component, error) {
		d, err := newDispatcher(rt, o)
		if err != nil {
			return server.Component{}, fmt.Errorf("dispatcher: %w", err)
		}
		return server.Component{Run: d.Run}, nil
	}
}

// Dispatcher runs the workers of the dispatcher role.
type Dispatcher struct {
	store    *store.Store
	scanners *scanners.Registry
	ocm      *ocmaccess.Client
	// access is which repositories the tenants of the service may read, nil when none is
	// restricted. Content is fetched through a usage as its tenant may read.
	access *odgv1alpha1.Access
	// triagePolicy returns the triage policy in force.
	triagePolicy func(ctx context.Context) (triage.Policy, error)
	owner        string
	tempDir      string

	// lease is how long a claimed task stays this process's without a heartbeat.
	lease time.Duration
	// maxAttempts is the number of attempts after which a task that keeps failing
	// stays failed.
	maxAttempts int
	// resolveWorkers is the number of workers for tasks without scanner.
	resolveWorkers int
	rateLimit      scanv1alpha1.RateLimit
	// readers names, per scanner, the scanners that are given its stored SBOMs instead
	// of content (their sbomFrom is that scanner): their tasks wait for its scan.
	readers map[string][]string

	// notWriting holds the scanners that were asked to write back and said that they
	// do not: it is said once per scanner, until one of them writes again.
	notWriting sync.Map

	o       Options
	metrics *metrics
}

func newDispatcher(rt *server.Runtime, o Options) (*Dispatcher, error) {
	switch {
	case rt == nil || rt.Environment == nil || rt.Store == nil:
		return nil, errors.New("the runtime has no database")
	case rt.Scanners == nil || rt.OCM == nil || rt.Scan == nil || rt.ODG == nil:
		return nil, errors.New("the runtime is incomplete")
	case rt.TempDir == "":
		return nil, errors.New("the runtime has no temporary directory")
	}
	access, err := odgv1alpha1.CompileAccess(rt.ODG.Tenants)
	if err != nil {
		return nil, err
	}
	d := &Dispatcher{
		store:          rt.Store,
		scanners:       rt.Scanners,
		ocm:            rt.OCM,
		access:         access,
		triagePolicy:   rt.TriagePolicy,
		owner:          rt.Owner,
		tempDir:        rt.TempDir,
		lease:          time.Duration(*rt.Scan.LeaseDuration),
		maxAttempts:    rt.Scan.MaxAttempts,
		resolveWorkers: rt.Scan.ResolveConcurrency,
		rateLimit:      *rt.Scan.HostRateLimit,
		o:              o.withDefaults(),
		readers:        map[string][]string{},
	}
	for _, scanner := range rt.Scanners.List() {
		if scanner.SBOMFrom != "" {
			d.readers[scanner.SBOMFrom] = append(d.readers[scanner.SBOMFrom], scanner.Name)
		}
	}
	if d.metrics, err = newMetrics(d); err != nil {
		return nil, err
	}
	// What the scanners answer this process is kept for all processes of the service,
	// and what they declared is recalled from there before the scans of a resolved
	// resource are planned.
	rt.Scanners.KeepDeclarations(rt.Store)
	return d, nil
}

// Run runs the workers until ctx is done: per scanner as many as its concurrency, one
// more for the write-back lane of a scanner the configuration enables write-back for,
// and the workers for tasks without scanner. When ctx is done every worker stops the
// request it is waiting for, puts its task back without counting the attempt, and
// returns; Run returns when all of them have.
func (d *Dispatcher) Run(ctx context.Context) error {
	unregister, err := d.metrics.observe()
	if err != nil {
		return fmt.Errorf("dispatcher: %w", err)
	}
	defer unregister()

	var workers sync.WaitGroup
	start := func(scanner string, count int) {
		for i := range count {
			workers.Go(func() { d.worker(ctx, scanner, i) })
		}
	}
	for _, scanner := range d.scanners.List() {
		start(scanner.Name, scanner.Concurrency)
		if scanner.Writeback {
			workers.Go(func() { d.writer(ctx, scanner.Name) })
		}
	}
	// Tasks that find out a digest belong to no scanner: their lane is the empty name.
	start("", d.resolveWorkers)
	workers.Wait()
	return ctx.Err()
}

// worker claims and works off the tasks of one lane, one after the other. Every fourth
// claim takes the oldest task whatever its priority, so that tasks of a low priority
// are not starved by a queue that never runs out of higher ones.
func (d *Dispatcher) worker(ctx context.Context, scanner string, index int) {
	for claim := uint64(1); ctx.Err() == nil; claim++ {
		task, err := d.store.Claim(ctx, scanner, d.owner, d.lease, claim%4 == 0)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "no task could be claimed; it is tried again", "scanner", scanner, "error", err.Error())
			}
			d.idle(ctx, scanner, index, claim)
		case task == nil:
			d.idle(ctx, scanner, index, claim)
		default:
			d.work(ctx, task)
		}
	}
}

// idle waits before the next claim of a worker that found nothing to do: between the
// two bounds of the options, differently for every worker and every wait, so that the
// workers of a lane do not ask the database in step.
func (d *Dispatcher) idle(ctx context.Context, scanner string, index int, claim uint64) {
	wait := d.o.IdleMin
	if spread := d.o.IdleMax - d.o.IdleMin; spread > 0 {
		// A hash and no random number: the spread only has to differ between workers.
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(d.owner + "\x00" + scanner + "\x00" + strconv.Itoa(index) + "\x00" + strconv.FormatUint(claim, 10)))
		wait += time.Duration(hash.Sum32()) * time.Microsecond % spread
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// retryBackoff returns how long a task waits after the given number of attempts
// failed: twice base after the first, twice as long again after every further one, an
// hour at most.
func retryBackoff(base time.Duration, attempts int) time.Duration {
	wait := base
	for range min(max(attempts, 0), 30) {
		if wait >= MaxRetryBackoff {
			break
		}
		wait *= 2
	}
	return min(wait, MaxRetryBackoff)
}
