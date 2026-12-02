// Package scanners is the registry of the scanner services an Open Delivery Gear
// process talks to: one client per scanner of scan.config.ocm.software, and what each
// scanner last said it can do.
//
// A [Registry] is built once per process. While [Registry.Run] runs, every scanner is
// asked for its capabilities every 30 seconds; the answer, or the failure, is its
// [Status]. The scheduler reads it to decide which scanner is asked about which
// resource and to notice a refreshed vulnerability database, the dispatcher uses the
// clients, and the API lists both.
package scanners

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	// PollInterval is how often a scanner is asked for its capabilities.
	PollInterval = 30 * time.Second
	// PollTimeout bounds one such request.
	PollTimeout = 5 * time.Second
)

// Scanner is a scanner service as scan.config.ocm.software describes it, with the
// client to talk to it.
type Scanner struct {
	// Name identifies the scanner. It is the datasource of its findings and the lane of
	// its tasks in the queue.
	Name string
	// Endpoint is the base URL of the scanner service.
	Endpoint string
	// Concurrency is the number of scans in flight per dispatcher process.
	Concurrency int
	// Timeout bounds one scan request.
	Timeout time.Duration
	// SBOMFrom names the scanner whose stored SBOMs this scanner is given instead of
	// content; empty for a scanner that is given content.
	SBOMFrom string
	// ResyncInterval is how often every tracked artifact is read again from the
	// scanner; 0 means never.
	ResyncInterval time.Duration
	// Client talks to the scanner service. Its requests have no timeout of their own:
	// the caller bounds them with the context.
	Client *service.Client
}

// Status is what the registry knows about a scanner from asking it for its capabilities.
type Status struct {
	// Healthy says that the last request was answered.
	Healthy bool
	// LastError is why the last request failed, empty when it did not.
	LastError string
	// Capabilities are the ones the scanner reported last, also when it has failed
	// since: what a scanner can do does not change because it is unreachable for a
	// moment. They are the zero value until SucceededAt is set. They are shared and
	// must not be modified.
	Capabilities scan.Capabilities
	// CheckedAt is when the scanner was asked last, zero when it never was.
	CheckedAt time.Time
	// SucceededAt is when the scanner answered last, zero when it never did.
	SucceededAt time.Time
}

// Known reports whether the scanner ever reported its capabilities.
func (s Status) Known() bool {
	return !s.SucceededAt.IsZero()
}

// Listed is a scanner with its status.
type Listed struct {
	Scanner
	Status Status
}

// Option configures a Registry.
type Option func(*Registry)

// WithPollInterval sets how often a scanner is asked for its capabilities. Default:
// PollInterval.
func WithPollInterval(interval time.Duration) Option {
	return func(r *Registry) {
		if interval > 0 {
			r.interval = interval
		}
	}
}

// WithPollTimeout bounds one request for capabilities. Default: PollTimeout.
func WithPollTimeout(timeout time.Duration) Option {
	return func(r *Registry) {
		if timeout > 0 {
			r.timeout = timeout
		}
	}
}

// Registry holds the scanners of a process. It is safe for concurrent use.
type Registry struct {
	entries  []*entry
	byName   map[string]*entry
	interval time.Duration
	timeout  time.Duration

	// polled is closed when every scanner has been asked once.
	polled     chan struct{}
	polledOnce sync.Once
	pending    sync.WaitGroup

	// recorders keep what the scanners declare (RecordDeclarations).
	recordersMu sync.RWMutex
	recorders   []Recorder
}

// recordTimeout bounds one call of a Recorder.
const recordTimeout = 5 * time.Second

// Recorder keeps what scanners declare beyond the life of a process. The store of the
// service is one.
type Recorder interface {
	// RecordScannerDeclaration keeps the capabilities the named scanner answered
	// with. It must not modify them.
	RecordScannerDeclaration(ctx context.Context, scanner string, declared scan.Capabilities) error
}

// RecordDeclarations makes the registry hand every answer of a scanner to recorder,
// from then on. That is how what a scanner declared is still known to a process that
// starts while the scanner is down, for reading: a list of the scanners can say what
// the findings stored for such a scanner are findings of.
//
// The registry itself never reads a record. Its [Status], [Registry.Select] and
// everything else that decides which scanner is asked about which resource know only
// what the scanner answered this process: nothing is scheduled on a declaration that
// may be stale.
//
// A recorder that is registered again is kept once. A failure to record is logged and
// changes nothing; the next answer is recorded again.
func (r *Registry) RecordDeclarations(recorder Recorder) {
	if recorder == nil {
		return
	}
	r.recordersMu.Lock()
	defer r.recordersMu.Unlock()
	for _, known := range r.recorders {
		if known == recorder {
			return
		}
	}
	r.recorders = append(r.recorders, recorder)
}

type entry struct {
	Scanner

	mu     sync.RWMutex
	status Status
	// first is done when the scanner has been asked once.
	first sync.Once
}

// New returns the registry of the scanners of cfg, which is the configuration
// scanv1alpha1.LookupConfig returned. Every scanner talks through hc, the client
// NewHTTPClient returned. Nothing is asked before Run.
func New(cfg *scanv1alpha1.Config, hc *http.Client, opts ...Option) (*Registry, error) {
	if hc == nil {
		return nil, errors.New("scanners: an HTTP client is required")
	}
	r := &Registry{
		byName:   make(map[string]*entry),
		interval: PollInterval,
		timeout:  PollTimeout,
		polled:   make(chan struct{}),
	}
	for _, opt := range opts {
		opt(r)
	}
	if cfg != nil {
		for _, configured := range cfg.Scanners {
			if _, ok := r.byName[configured.Name]; ok {
				return nil, fmt.Errorf("scanners: duplicate scanner %q", configured.Name)
			}
			client, err := service.NewClient(configured.Endpoint, hc, service.WithUserAgent(UserAgent))
			if err != nil {
				return nil, fmt.Errorf("scanners: scanner %q: %w", configured.Name, err)
			}
			e := &entry{Scanner: Scanner{
				Name:        configured.Name,
				Endpoint:    configured.Endpoint,
				Concurrency: configured.Concurrency,
				Timeout:     scanv1alpha1.DefaultScannerTimeout,
				SBOMFrom:    configured.SBOMFrom,
				Client:      client,
			}}
			if e.Concurrency == 0 {
				e.Concurrency = scanv1alpha1.DefaultScannerConcurrency
			}
			if configured.Timeout != nil {
				e.Timeout = time.Duration(*configured.Timeout)
			}
			if configured.ResyncInterval != nil {
				e.ResyncInterval = time.Duration(*configured.ResyncInterval)
			}
			r.entries = append(r.entries, e)
			r.byName[e.Name] = e
		}
	}
	r.pending.Add(len(r.entries))
	if len(r.entries) == 0 {
		r.polledOnce.Do(func() { close(r.polled) })
	}
	return r, nil
}

// Run asks every scanner for its capabilities, at once and then at the poll interval,
// until ctx is done. It returns nil then. It must not be called more than once.
func (r *Registry) Run(ctx context.Context) error {
	go func() {
		r.pending.Wait()
		r.polledOnce.Do(func() { close(r.polled) })
	}()

	var wg sync.WaitGroup
	for _, e := range r.entries {
		wg.Go(func() {
			ticker := time.NewTicker(r.interval)
			defer ticker.Stop()
			for {
				r.poll(ctx, e)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	wg.Wait()
	// A scanner that was not asked before ctx ended is not waited for any longer.
	for _, e := range r.entries {
		e.first.Do(r.pending.Done)
	}
	return nil
}

// Polled returns a channel that is closed when every scanner has been asked for its
// capabilities once, whatever the answers were. With Run running that takes no longer
// than the poll timeout.
func (r *Registry) Polled() <-chan struct{} {
	return r.polled
}

// Poll asks the named scanner for its capabilities now and returns its status.
func (r *Registry) Poll(ctx context.Context, name string) (Status, bool) {
	e, ok := r.byName[name]
	if !ok {
		return Status{}, false
	}
	return r.poll(ctx, e), true
}

func (r *Registry) poll(ctx context.Context, e *entry) Status {
	requestCtx, cancel := context.WithTimeout(ctx, r.timeout)
	capabilities, err := e.Client.Capabilities(requestCtx)
	cancel()
	now := time.Now()

	e.mu.Lock()
	previous := e.status
	next := previous
	next.CheckedAt = now
	if err != nil {
		next.Healthy, next.LastError = false, err.Error()
	} else {
		next.Healthy, next.LastError = true, ""
		next.Capabilities, next.SucceededAt = *capabilities, now
	}
	// The process is ending: that the request was cut off says nothing about the scanner.
	if err != nil && ctx.Err() != nil {
		next = previous
	}
	e.status = next
	e.mu.Unlock()
	e.first.Do(r.pending.Done)
	if err == nil {
		r.recordersMu.RLock()
		recorders := r.recorders
		r.recordersMu.RUnlock()
		for _, recorder := range recorders {
			recordCtx, cancel := context.WithTimeout(ctx, recordTimeout)
			if recordErr := recorder.RecordScannerDeclaration(recordCtx, e.Name, next.Capabilities); recordErr != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "what a scanner declared could not be recorded", "scanner", e.Name, "error", recordErr.Error())
			}
			cancel()
		}
	}

	switch {
	case next.Healthy && (!previous.Healthy || previous.CheckedAt.IsZero()):
		slog.InfoContext(ctx, "scanner is healthy", "scanner", e.Name, "endpoint", e.Endpoint,
			"version", next.Capabilities.Version, "db_updated_at", next.Capabilities.DBUpdatedAt)
	case !next.Healthy && !next.CheckedAt.IsZero() && (previous.Healthy || previous.CheckedAt.IsZero()):
		slog.WarnContext(ctx, "scanner is not healthy", "scanner", e.Name, "endpoint", e.Endpoint, "error", next.LastError)
	}
	return next
}

// Names returns the names of the scanners in the order of the configuration.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.entries))
	for _, e := range r.entries {
		names = append(names, e.Name)
	}
	return names
}

// Get returns the named scanner.
func (r *Registry) Get(name string) (Scanner, bool) {
	e, ok := r.byName[name]
	if !ok {
		return Scanner{}, false
	}
	return e.Scanner, true
}

// Client returns the client of the named scanner.
func (r *Registry) Client(name string) (*service.Client, bool) {
	e, ok := r.byName[name]
	if !ok {
		return nil, false
	}
	return e.Client, true
}

// Status returns the status of the named scanner.
func (r *Registry) Status(name string) (Status, bool) {
	e, ok := r.byName[name]
	if !ok {
		return Status{}, false
	}
	return e.current(), true
}

func (e *entry) current() Status {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.status
}

// List returns every scanner with its status, in the order of the configuration.
func (r *Registry) List() []Listed {
	listed := make([]Listed, 0, len(r.entries))
	for _, e := range r.entries {
		listed = append(listed, Listed{Scanner: e.Scanner, Status: e.current()})
	}
	return listed
}

// SBOMFrom returns the scanner whose stored SBOMs the named scanner is given, "" when it
// is given content or is not registered.
func (r *Registry) SBOMFrom(name string) string {
	if e, ok := r.byName[name]; ok {
		return e.SBOMFrom
	}
	return ""
}

// SBOMOnly reports whether the named scanner never gets content: its configuration
// names an sbomFrom, or it said that SBOMs are the only target it accepts.
func (r *Registry) SBOMOnly(name string) bool {
	e, ok := r.byName[name]
	if !ok {
		return false
	}
	if e.SBOMFrom != "" {
		return true
	}
	status := e.current()
	return status.Known() && status.Capabilities.SBOMOnly()
}

// Accepting returns the names of the scanners that said they scan resources of the
// given type, in the order of the configuration. A scanner that never reported its
// capabilities is not among them: nothing is known about it yet.
func (r *Registry) Accepting(resourceType string) []string {
	var names []string
	for _, e := range r.entries {
		if status := e.current(); status.Known() && status.Capabilities.AcceptsResourceType(resourceType) {
			names = append(names, e.Name)
		}
	}
	return names
}

// Select returns the names of the scanners that scan the resource, in the order of the
// configuration. It is the one rule for that question: the expansion of a scan policy
// and a scan that is triggered by hand both ask it.
//
// With requested names (the scanners a policy or a trigger names) the answer is exactly
// those scanners, each once; a name that is not registered is an error that names it.
// What such a scanner can do is not looked at: a scanner that turns the resource down
// says so when it is asked, and the scan is recorded as skipped.
//
// Without requested names it is every registered scanner
//   - whose capabilities accept the type of the resource, and
//   - for at least one of whose finding types the triage policy has a configuration
//     whose filter matches the resource: a scan whose findings would all go unassessed
//     is not started.
//
// The capabilities are the ones the scanner reported last, also when it has failed
// since. A scanner that never reported its capabilities is selected only when it is
// requested by name: nothing is known about what it scans. A caller that selects
// periodically (the expansion of a policy) picks it up on the first run after the
// scanner answered.
func (r *Registry) Select(res scan.Resource, policy triage.Policy, requested []string) ([]string, error) {
	if len(requested) > 0 {
		wanted := make(map[string]bool, len(requested))
		for _, name := range requested {
			if _, ok := r.byName[name]; !ok {
				return nil, fmt.Errorf("scanners: scanner %q is not registered", name)
			}
			wanted[name] = true
		}
		names := make([]string, 0, len(wanted))
		for _, e := range r.entries {
			if wanted[e.Name] {
				names = append(names, e.Name)
			}
		}
		return names, nil
	}

	var names []string
	for _, e := range r.entries {
		status := e.current()
		if !status.Known() || !status.Capabilities.AcceptsResourceType(res.Type) {
			continue
		}
		for _, findingType := range status.Capabilities.FindingTypes {
			if cfg, ok := policy.Config(findingType); ok && cfg.Matches(res) {
				names = append(names, e.Name)
				break
			}
		}
	}
	return names, nil
}
