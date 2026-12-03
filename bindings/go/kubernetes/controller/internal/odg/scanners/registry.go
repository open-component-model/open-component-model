// Package scanners is the registry of the scanner services an Open Delivery Gear
// process talks to: one client per scanner of scan.config.ocm.software, and what each
// scanner last said it can do.
//
// A [Registry] is built once per process. While [Registry.Run] runs, every scanner is
// asked for its capabilities every 30 seconds; the answer, or the failure, is its
// [Status]. The scheduler reads it to notice a refreshed vulnerability database, the
// dispatcher uses the clients, and the API lists both.
//
// Which scanner is asked about which resource is the registry's question as well
// ([Registry.Select]), and it is answered from what the scanners declare to scan as
// that is kept for all processes of the service ([Registry.KeepDeclarations],
// [Registry.Recall]): every answer of a scanner is handed to where the declarations are
// kept, and whoever plans scans recalls them from there first. So a scanner that has
// not answered this process (the process started while it was down) is planned with
// what it declared to another one or to an earlier one, and every process plans the
// same, whichever of them a scanner answered last.
package scanners

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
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
	// Writeback says that the configuration enables writing triage decisions back to
	// the source of the scanner. Whether they are written also takes the scanner to
	// declare that it writes assessments back ([Registry.Writeback]) and the triage
	// policy in force to map decisions to statuses of the source.
	Writeback bool
	// FetchByReference says that the configuration has the scanner fetch content
	// itself (fetch: reference). Whether it is told where content is also takes the
	// scanner to declare that it fetches, and a reference that may be handed out.
	FetchByReference bool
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
	// moment. For a scanner that has not answered this process (Known is false) they
	// are what is kept as its declaration, as far as the last Recall found one: its
	// version, its finding types, its resource types and its target kinds, and nothing
	// else. Otherwise they are the zero value. They are shared and must not be
	// modified.
	Capabilities scan.Capabilities
	// CheckedAt is when the scanner was asked last, zero when it never was.
	CheckedAt time.Time
	// SucceededAt is when the scanner answered last, zero when it never did.
	SucceededAt time.Time
}

// Known reports whether the scanner ever reported its capabilities to this process.
func (s Status) Known() bool {
	return !s.SucceededAt.IsZero()
}

// Listed is a scanner with its status.
type Listed struct {
	Scanner
	Status Status
}

// WritesBack reports whether triage decisions are written back through the scanner as
// far as the scanner and the configuration go: the configuration enables it, and the
// scanner declares that it writes assessments back, to this process or, while it has
// not answered this process, to any process of the service as of the last Recall.
func (l Listed) WritesBack() bool {
	return l.Writeback && l.Status.Capabilities.Writeback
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
	entries []*entry
	byName  map[string]*entry
	// pushOnly are the names of the scanners that only push reports (PushOnly), in the
	// order of the configuration. They are no entries: nothing is asked of them, and
	// nothing that is about the scanners the service asks knows them.
	pushOnly []string
	interval time.Duration
	timeout  time.Duration

	// polled is closed when every scanner has been asked once.
	polled     chan struct{}
	polledOnce sync.Once
	pending    sync.WaitGroup

	// kept is where what the scanners declare is kept (KeepDeclarations).
	keptMu sync.RWMutex
	kept   Declarations
	// recalled is the revision of the declarations that the entries hold (Recall).
	recallMu sync.Mutex
	recalled int64
}

// keepTimeout bounds one hand-over of an answer to where the declarations are kept. A
// hand-over is one read, unless the answer is news: then every scan policy is made due,
// which waits for the policies that are being written at that moment.
const keepTimeout = time.Minute

// Declarations is where what scanners declare is kept, for all processes of the
// service and beyond the life of each. The store of the service is one.
type Declarations interface {
	// RecordScannerDeclaration keeps the capabilities the named scanner answered with,
	// and reports whether they are news about what the scanner scans: nothing was kept
	// for it before, or other finding types, resource types or target kinds. It sees to
	// what follows from such news itself. It must not modify the capabilities.
	RecordScannerDeclaration(ctx context.Context, scanner string, declared scan.Capabilities) (news bool, err error)
	// ScannerDeclarations returns what is kept for the named scanners, without an
	// entry for a scanner nothing is kept for, and the revision of the declarations:
	// a number that grows with every news.
	ScannerDeclarations(ctx context.Context, scanners []string) (declared map[string]scan.Capabilities, revision int64, err error)
	// SetScannerWriteback keeps whether triage decisions are written back through the
	// named scanner: whether it declares that it writes assessments back and the
	// configuration of this process enables it. It reports whether that changed what
	// was kept, and sees to what follows from a change itself.
	SetScannerWriteback(ctx context.Context, scanner string, enabled bool) (changed bool, err error)
}

// KeepDeclarations makes the registry hand every answer of a scanner to kept, from then
// on, and recall from it what the scanners declared ([Registry.Recall]). That is how
// what a scanner declared is still known to a process that starts while the scanner is
// down, and how every process of the service knows what a scanner declared to any of
// them.
//
// The parts of a process hand the registry the same place: handing it over again
// changes nothing. Another place replaces the one before, and what is recalled from it
// next is taken as it is. A failure to keep an answer is logged and changes nothing;
// the next answer is handed over again.
func (r *Registry) KeepDeclarations(kept Declarations) {
	if kept == nil {
		return
	}
	r.keptMu.Lock()
	replaced := r.kept != nil && r.kept != kept
	r.kept = kept
	r.keptMu.Unlock()
	if replaced {
		// The revisions of one place say nothing about those of another.
		r.recallMu.Lock()
		r.recalled = 0
		r.recallMu.Unlock()
	}
}

func (r *Registry) declarations() Declarations {
	r.keptMu.RLock()
	defer r.keptMu.RUnlock()
	return r.kept
}

// Recall reads what is kept as the declarations of the scanners, and returns their
// revision. Whoever is about to plan scans ([Registry.Select]) or to say what the
// scanners are ([Registry.List]) calls it first: what the registry holds of the
// declarations is as old as the last call.
//
// The revision is what the caller tells the place it records its plan in, so that a
// plan that was made without a declaration that came in meanwhile is made again (the
// store: FinishExpansion, HoldScannerDeclarations). Calls may overlap: the registry
// never goes back to older declarations, and a caller that is returned an older
// revision than the registry holds plans with newer declarations than it says, which
// at worst makes it plan once more.
//
// Without a place where declarations are kept there is nothing to recall, and the
// revision is 0.
func (r *Registry) Recall(ctx context.Context) (revision int64, err error) {
	kept := r.declarations()
	if kept == nil {
		return 0, nil
	}
	declared, revision, err := kept.ScannerDeclarations(ctx, r.Names())
	if err != nil {
		return 0, fmt.Errorf("scanners: recalling what the scanners declared: %w", err)
	}
	r.recallMu.Lock()
	defer r.recallMu.Unlock()
	if revision < r.recalled {
		return revision, nil
	}
	r.recalled = revision
	for _, e := range r.entries {
		var recalled *scan.Capabilities
		if capabilities, ok := declared[e.Name]; ok {
			recalled = &capabilities
		}
		e.mu.Lock()
		e.declared = recalled
		e.mu.Unlock()
	}
	return revision, nil
}

type entry struct {
	Scanner

	mu     sync.RWMutex
	status Status
	// declared is what is kept as the declaration of the scanner, as of the last
	// Recall; nil when nothing is kept or nothing was recalled yet.
	declared *scan.Capabilities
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
			if _, ok := r.byName[configured.Name]; ok || slices.Contains(r.pushOnly, configured.Name) {
				return nil, fmt.Errorf("scanners: duplicate scanner %q", configured.Name)
			}
			if configured.PushOnly() {
				r.pushOnly = append(r.pushOnly, configured.Name)
				continue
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
				Writeback:   configured.Writeback,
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
			e.FetchByReference = configured.FetchesByReference()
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
// capabilities once, whatever the answers were, and what they answered has been handed
// to where the declarations are kept ([Registry.KeepDeclarations]). Whoever waits for
// it before it plans scans plans with declarations that are kept: a first answer that
// were still on its way there would be news a moment later, and make every scan policy
// that was just expanded due once more. With Run running that takes no longer than
// the poll timeout and the hand-over, which is a read for all but the first answer of
// a scanner.
func (r *Registry) Polled() <-chan struct{} {
	return r.polled
}

// Poll asks the named scanner for its capabilities now and returns its status.
func (r *Registry) Poll(ctx context.Context, name string) (Status, bool) {
	e, ok := r.byName[name]
	if !ok {
		return Status{}, false
	}
	r.poll(ctx, e)
	return e.current(), true
}

func (r *Registry) poll(ctx context.Context, e *entry) {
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
	if err == nil {
		r.keep(ctx, e.Name, next.Capabilities)
	}
	switch {
	case !e.Writeback:
		// Whatever the scanner says: nothing is written back through it.
		r.keepWriteback(ctx, e.Name, false)
	case err == nil:
		r.keepWriteback(ctx, e.Name, next.Capabilities.Writeback)
	}
	// Only now has the scanner been asked once: what it answered is kept (Polled).
	e.first.Do(r.pending.Done)

	switch {
	case next.Healthy && (!previous.Healthy || previous.CheckedAt.IsZero()):
		slog.InfoContext(ctx, "scanner is healthy", "scanner", e.Name, "endpoint", e.Endpoint,
			"version", next.Capabilities.Version, "db_updated_at", next.Capabilities.DBUpdatedAt)
	case !next.Healthy && !next.CheckedAt.IsZero() && (previous.Healthy || previous.CheckedAt.IsZero()):
		slog.WarnContext(ctx, "scanner is not healthy", "scanner", e.Name, "endpoint", e.Endpoint, "error", next.LastError)
	}
}

// keep hands an answer of a scanner to where the declarations are kept.
func (r *Registry) keep(ctx context.Context, scanner string, answered scan.Capabilities) {
	kept := r.declarations()
	if kept == nil {
		return
	}
	keepCtx, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	news, err := kept.RecordScannerDeclaration(keepCtx, scanner, answered)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "what a scanner declared could not be kept; its next answer is handed over again",
				"scanner", scanner, "error", err.Error())
		}
	case news:
		slog.InfoContext(ctx, "a scanner declared what it scans for the first time, or something else than before; "+
			"every scan policy is expanded again", "scanner", scanner, "version", answered.Version,
			"finding_types", answered.FindingTypes, "resource_types", answered.ResourceTypes, "target_kinds", answered.TargetKinds)
	}
}

// keepWriteback hands over whether triage decisions are written back through a scanner,
// with every answer of the scanner like its declaration: a process that is configured
// otherwise than the one before it, or a scanner that begins to write back, is taken
// note of without anything being restarted.
func (r *Registry) keepWriteback(ctx context.Context, scanner string, enabled bool) {
	kept := r.declarations()
	if kept == nil {
		return
	}
	keepCtx, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	changed, err := kept.SetScannerWriteback(keepCtx, scanner, enabled)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "whether triage decisions are written back through a scanner could not be kept; it is handed over again with its next answer",
				"scanner", scanner, "error", err.Error())
		}
	case changed && enabled:
		slog.InfoContext(ctx, "triage decisions are written back through a scanner from now on, where the triage policy in force maps them",
			"scanner", scanner)
	case changed:
		slog.InfoContext(ctx, "triage decisions are no longer written back through a scanner", "scanner", scanner)
	}
}

// Names returns the names of the scanners in the order of the configuration.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.entries))
	for _, e := range r.entries {
		names = append(names, e.Name)
	}
	return names
}

// PushOnly returns the names of the scanners that only push reports: the entries of the
// configuration without endpoint, in its order. The service accepts reports under these
// names and asks nothing of them: they have no client, no status and no tasks, and
// every other method of the registry is about the scanners with an endpoint alone.
func (r *Registry) PushOnly() []string {
	return slices.Clone(r.pushOnly)
}

// IsPushOnly reports whether name is one of PushOnly.
func (r *Registry) IsPushOnly(name string) bool {
	return slices.Contains(r.pushOnly, name)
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

// current returns the status of the scanner: what it answered this process, and for a
// scanner that has not answered it, what is kept as its declaration.
func (e *entry) current() Status {
	e.mu.RLock()
	defer e.mu.RUnlock()
	status := e.status
	if !status.Known() && e.declared != nil {
		status.Capabilities = *e.declared
	}
	return status
}

// declares returns what the scanner declares to scan, and whether anything is known
// about that: what is kept as its declaration, which is what every process of the
// service plans with; without one, what the scanner answered this process.
//
// The two differ only for a moment. An answer to this process is handed to where the
// declarations are kept before it is used, and when that fails, with the next answer.
// A declaration that another process handed over since is the newer one, although this
// process has an answer of its own.
func (e *entry) declares() (scan.Capabilities, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	switch {
	case e.declared != nil:
		return *e.declared, true
	case e.status.Known():
		return e.status.Capabilities, true
	default:
		return scan.Capabilities{}, false
	}
}

// List returns every scanner with its status, in the order of the configuration. A
// scanner that has not answered this process is listed with what is kept as its
// declaration as of the last Recall.
func (r *Registry) List() []Listed {
	listed := make([]Listed, 0, len(r.entries))
	for _, e := range r.entries {
		listed = append(listed, Listed{Scanner: e.Scanner, Status: e.current()})
	}
	return listed
}

// Writeback reports whether triage decisions are written back through the named
// scanner as far as the scanner and the configuration go ([Listed.WritesBack]); false
// for a scanner that is not registered.
func (r *Registry) Writeback(name string) bool {
	e, ok := r.byName[name]
	if !ok {
		return false
	}
	return Listed{Scanner: e.Scanner, Status: e.current()}.WritesBack()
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

// Accepting returns the names of the scanners that declare to scan resources of the
// given type, in the order of the configuration. A scanner nothing is known about, to
// this process or to any other (see Select), is not among them.
func (r *Registry) Accepting(resourceType string) []string {
	var names []string
	for _, e := range r.entries {
		if declared, ok := e.declares(); ok && declared.AcceptsResourceType(resourceType) {
			names = append(names, e.Name)
		}
	}
	return names
}

// Select returns the names of the scanners that scan the resource, in the order of the
// configuration. It is the one rule for that question: the expansion of a scan policy,
// the task that finds out the digest of a resource and a scan that is triggered by
// hand all ask it, after they recalled the declarations (Recall).
//
// With requested names (the scanners a policy or a trigger names) the answer is exactly
// those scanners, each once; a name that is not registered is an error that names it.
// What such a scanner can do is not looked at: a scanner that turns the resource down
// says so when it is asked, and the scan is recorded as skipped.
//
// Without requested names it is every registered scanner
//   - that declares to scan the type of the resource, and
//   - for at least one of whose finding types the triage policy has a configuration
//     whose filter matches the resource: a scan whose findings would all go unassessed
//     is not started.
//
// What a scanner declares is what is kept as its declaration for all processes of the
// service: what it answered when a process, this one or another, an earlier one
// included, last asked it for its capabilities. A scanner is therefore selected also
// while it is down, and by a process it has never answered: its task waits in the
// queue until it is back. Where nothing is kept for a scanner, what it answered this
// process counts. A scanner that never answered any process is selected only when it
// is requested by name: nothing is known about what it scans. When it answers, and
// whenever a scanner declares something else than before, every scan policy becomes
// due for expansion, so that none waits for its interval to be planned anew (the
// store sees to that when the answer is handed to it).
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
		declared, ok := e.declares()
		if !ok || !declared.AcceptsResourceType(res.Type) {
			continue
		}
		for _, findingType := range declared.FindingTypes {
			if cfg, ok := policy.Config(findingType); ok && cfg.Matches(res) {
				names = append(names, e.Name)
				break
			}
		}
	}
	return names, nil
}
