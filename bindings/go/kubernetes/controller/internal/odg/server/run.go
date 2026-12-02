package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
	triagev1alpha1 "ocm.software/open-component-model/bindings/go/triage/spec/config/v1alpha1"
)

// telemetryFlush bounds the flush of the telemetry at the end of the process.
const telemetryFlush = 5 * time.Second

// Options configures Run.
type Options struct {
	// Version is the version the process reports in its telemetry. Default: the
	// version of the main module the binary was built from.
	Version string
	// Components are the parts of the service this binary is built with. Run builds
	// and runs the ones whose role the configuration names. A configured role without
	// any component is an error: the binary cannot do what it is asked to.
	Components []Registration
	// Listening, when set, is told the address of the listener once it is open. It is
	// how a caller that configured port 0 learns the port.
	Listening func(net.Addr)
}

// Run runs the roles of odg.config.ocm.software in this process until ctx is done or a
// component fails, and returns nil after a clean shutdown.
//
// It starts in this order, and nothing of a later step runs when an earlier one fails:
//
//  1. The configuration is read and checked as a whole, including that every
//     configured role has a component.
//  2. Telemetry is set up, and the listener is opened: from here on /healthz answers
//     200, /ready 503 and /metrics the metrics.
//  3. The environment is opened (see Open), the schema is migrated and the partitions
//     of the history tables are created. A migration another process is doing, or a
//     Job did before, leaves nothing to do.
//  4. The triage policy the configuration proposes is stored. When no policy is in
//     force yet it is put in force; otherwise the one in force stays, and a different
//     proposal is only reported: a process never changes how findings are assessed by
//     being started.
//  5. The scanners are asked for their capabilities once, and from then on regularly.
//     What they declare is kept in the database from the first answer on.
//  6. The components are built and mount their routes; then they run, and /ready
//     answers 200.
//
// On shutdown /ready answers 503, the listener stops accepting and waits for the
// running requests, and the components are told to stop, both for at most
// server.shutdownGrace. Then the database is closed and the telemetry is flushed. A
// component that is still running then makes Run return an error.
//
// Run sets process-wide state (the OpenTelemetry providers): a process runs it once.
func Run(ctx context.Context, cfg *genericv1.Config, o Options) (err error) {
	p, err := configure(cfg, o)
	if err != nil {
		return err
	}

	flush, err := p.setupTelemetry(ctx)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telemetryFlush)
		defer cancel()
		if flushErr := flush(flushCtx); flushErr != nil {
			slog.WarnContext(ctx, "telemetry could not be flushed", "error", flushErr)
		}
	}()

	if err := p.listen(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.stopServing()) }()

	env, err := Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, env.Close()) }()

	active, err := p.prepareDatabase(ctx, env)
	if err != nil {
		return err
	}
	ocm, err := ocmaccess.New(ocmaccess.Options{Config: cfg, Plugins: env.Plugins, Credentials: env.Credentials})
	if err != nil {
		return err
	}
	return p.work(ctx, &Runtime{
		Environment: env,
		Scan:        p.scan,
		HTTPClient:  p.client,
		OCM:         ocm,
		Scanners:    p.scanners,
		Version:     p.version,
		policy:      &activePolicy{read: env.Store.ActiveTriagePolicy, ttl: TriagePolicyCacheTTL},
	}, active)
}

// process is a service process between its start and its end.
type process struct {
	options Options
	version string
	grace   time.Duration

	// What the configuration says, read and checked before anything is started.
	odg        *odgv1alpha1.Config
	scan       *scanv1alpha1.Config
	telemetry  *telemetryv1alpha1.Config
	http       *httpv1alpha1.Config
	proposed   triage.Policy
	components []Registration
	scanners   *scanners.Registry

	// client is the HTTP client for outbound requests other than scans, traced.
	client  *http.Client
	metrics *prometheus.Registry

	state  *health
	routes *router

	address     net.Addr
	stopServer  context.CancelFunc
	served      chan error
	servingOnce sync.Once
}

// configure reads everything the process needs from the configuration and checks it as
// a whole, so that a process that cannot run says so before it starts anything.
func configure(cfg *genericv1.Config, o Options) (*process, error) {
	p := &process{options: o, version: version(o.Version), state: newHealth(), routes: new(router)}
	var err error
	if p.odg, err = odgv1alpha1.LookupConfig(cfg); err != nil {
		return nil, err
	}
	if p.components, err = selectComponents(p.odg.Roles, o.Components); err != nil {
		return nil, err
	}
	if p.scan, err = scanv1alpha1.LookupConfig(cfg); err != nil {
		return nil, err
	}
	if p.proposed, err = ProposedTriagePolicy(cfg); err != nil {
		return nil, err
	}
	if p.telemetry, err = telemetryv1alpha1.LookupConfig(cfg); err != nil {
		return nil, err
	}
	if p.http, err = httpv1alpha1.ResolveHTTPConfig(cfg); err != nil {
		return nil, err
	}
	scannerClient, err := scanners.NewHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	if p.scanners, err = scanners.New(p.scan, scannerClient); err != nil {
		return nil, err
	}
	p.grace = time.Duration(*p.odg.Server.ShutdownGrace)
	return p, nil
}

// setupTelemetry installs the telemetry of the process and returns the function that
// flushes it.
func (p *process) setupTelemetry(ctx context.Context) (func(context.Context) error, error) {
	// The telemetry exports with the client as it is; everything else gets a traced copy.
	plain := httpclient.New(httpclient.WithConfig(p.http), httpclient.WithUserAgent(UserAgent))
	p.metrics = prometheus.NewRegistry()
	flush, err := telemetry.Setup(ctx, telemetry.Options{
		Config:             p.telemetry,
		DefaultServiceName: Name,
		Version:            p.version,
		Registerer:         p.metrics,
		HTTPClient:         plain,
	})
	if err != nil {
		return nil, err
	}
	traced := *plain
	traced.Transport = telemetry.Transport(plain.Transport)
	p.client = &traced
	return flush, nil
}

// listen opens the listener and serves the endpoints of the process on it. It is opened
// before anything else runs: an address that is taken ends the process at once, and a
// process that takes long to start is alive meanwhile.
func (p *process) listen(ctx context.Context) error {
	listener, err := httpserver.Listen(ctx, p.odg.Server.BindAddress)
	if err != nil {
		return err
	}
	p.address = listener.Addr()
	srv := httpserver.New(p.address.String(), root(p.metrics, p.state, p.routes))
	var tls *httpserver.TLS
	if p.odg.Server.TLS.Enabled() {
		tls = &httpserver.TLS{CertFile: p.odg.Server.TLS.CertFile, KeyFile: p.odg.Server.TLS.KeyFile}
	}
	// The listener outlives ctx: it is stopped when the process shuts down in order.
	serveCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	p.stopServer = stop
	p.served = make(chan error, 1)
	go func() { p.served <- httpserver.ServeListener(serveCtx, srv, listener, tls, p.grace) }()

	slog.InfoContext(ctx, "odg is listening", "address", p.address.String(), "tls", tls != nil, "roles", p.odg.Roles)
	if p.options.Listening != nil {
		p.options.Listening(p.address)
	}
	return nil
}

// stopServing stops the listener, waits for the running requests up to the shutdown
// grace and returns what the server ended with. Only its first call does anything.
func (p *process) stopServing() (err error) {
	p.servingOnce.Do(func() {
		p.stopServer()
		err = <-p.served
	})
	return err
}

// prepareDatabase brings the schema up to date and makes sure a triage policy is in
// force. It returns that policy.
func (p *process) prepareDatabase(ctx context.Context, env *Environment) (triage.Policy, error) {
	if err := env.Store.Migrate(ctx); err != nil {
		return triage.Policy{}, err
	}
	if err := env.Store.EnsurePartitions(ctx); err != nil {
		return triage.Policy{}, err
	}
	active, err := env.Store.EnsureTriagePolicy(ctx, p.proposed, env.Owner)
	if err != nil {
		return triage.Policy{}, fmt.Errorf("triage policy: %w", err)
	}
	if active.Hash != p.proposed.Hash {
		slog.InfoContext(ctx, fmt.Sprintf("triage.config proposes policy %s; active is %s; run \"odg triage-policy activate %s\" to apply",
			p.proposed.Hash, active.Hash, p.proposed.Hash), "proposed", p.proposed.Hash, "active", active.Hash)
	}
	return active, nil
}

// worker is a component with background work.
type worker struct {
	name string
	role odgv1alpha1.Role
	run  func(ctx context.Context) error
}

// build builds the components of the process and mounts their routes.
func (p *process) build(ctx context.Context, rt *Runtime) (workers []worker, checks []check, err error) {
	checks = []check{{name: "database", run: rt.Store.Ping}}
	for _, registration := range p.components {
		component, err := registration.New(ctx, rt)
		if err != nil {
			return nil, nil, fmt.Errorf("component %q of role %q: %w", registration.Name, registration.Role, err)
		}
		if component.Mount != nil {
			p.routes.mounting(registration.Name)
			if err := component.Mount(p.routes); err != nil {
				return nil, nil, fmt.Errorf("component %q of role %q: %w", registration.Name, registration.Role, err)
			}
		}
		if component.Ready != nil {
			checks = append(checks, check{name: registration.Name, run: component.Ready})
		}
		if component.Run != nil {
			workers = append(workers, worker{name: registration.Name, role: registration.Role, run: component.Run})
		}
	}
	if err := p.routes.build(p.odg.Server); err != nil {
		return nil, nil, err
	}
	return workers, checks, nil
}

// work runs the scanner registry and the components until ctx is done, a component
// fails or the server ends, and shuts the process down in order.
func (p *process) work(ctx context.Context, rt *Runtime, active triage.Policy) error {
	// What works in the background outlives ctx: it is stopped, and waited for, when
	// the process shuts down.
	workCtx, stopWork := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWork()
	var work sync.WaitGroup
	// What the scanners answer is kept for all processes of the service from the first
	// answer on, whatever the roles of this process are: a component that hands the
	// registry the store only when it is built would let the first answer go by, and a
	// process that has no scheduler would keep it with the next poll at the earliest.
	p.scanners.KeepDeclarations(rt.Store)
	work.Go(func() { _ = p.scanners.Run(workCtx) })
	select {
	case <-p.scanners.Polled():
	case <-ctx.Done():
		return ctx.Err()
	}

	workers, checks, err := p.build(ctx, rt)
	if err != nil {
		return err
	}
	failed := make(chan error, len(workers))
	for _, component := range workers {
		work.Go(func() {
			err := component.run(workCtx)
			switch {
			case err == nil:
				slog.InfoContext(ctx, "component has nothing more to do", "component", component.name, "role", component.role)
			case workCtx.Err() != nil && errors.Is(err, context.Canceled):
				// Stopped by the shutdown: that it says so is no failure.
			default:
				failed <- fmt.Errorf("component %q of role %q failed: %w", component.name, component.role, err)
			}
		})
	}
	p.state.serving(checks)
	slog.InfoContext(ctx, "odg is serving", "address", p.address.String(), "roles", p.odg.Roles,
		"components", names(p.components), "triage_policy", active.Hash, "scanners", p.scanners.Names())

	var cause, serveErr error
	select {
	case <-ctx.Done():
	case cause = <-failed:
		// Without one of its components the process would do half its work silently.
	case serveErr = <-p.served:
		// The server ended by itself, for example because its key pair cannot be read.
		p.servingOnce.Do(p.stopServer)
		if serveErr == nil {
			serveErr = errors.New("the listener was closed")
		}
	}

	slog.InfoContext(ctx, "odg is shutting down")
	p.state.stopping()
	stopWork()
	stopped := make(chan struct{})
	go func() {
		work.Wait()
		close(stopped)
	}()
	// Requests and components get the same time, at once: the grace is the bound of
	// the shutdown as a whole.
	deadline := time.NewTimer(p.grace)
	defer deadline.Stop()
	serveErr = errors.Join(serveErr, p.stopServing())
	var workErr error
	select {
	case <-stopped:
	case <-deadline.C:
		workErr = fmt.Errorf("components were still running %s after they were told to stop", p.grace)
	}
	// A component that is still running may fail later; nobody waits for that.
	for drained := false; !drained; {
		select {
		case late := <-failed:
			workErr = errors.Join(workErr, late)
		default:
			drained = true
		}
	}
	return errors.Join(cause, serveErr, workErr)
}

// selectComponents returns the components of the configured roles, in the order of the
// roles and, within a role, of their registration.
func selectComponents(roles []odgv1alpha1.Role, registered []Registration) ([]Registration, error) {
	var selected []Registration
	var errs []error
	seen := make(map[string]struct{}, len(registered))
	for _, registration := range registered {
		switch {
		case registration.Name == "" || registration.New == nil:
			errs = append(errs, fmt.Errorf("a component of role %q is registered without a name or without a factory", registration.Role))
		case !slices.Contains(odgv1alpha1.Roles(), registration.Role):
			errs = append(errs, fmt.Errorf("component %q is registered for the unknown role %q", registration.Name, registration.Role))
		default:
			if _, ok := seen[registration.Name]; ok {
				errs = append(errs, fmt.Errorf("component %q is registered twice", registration.Name))
			}
			seen[registration.Name] = struct{}{}
		}
	}
	for _, role := range roles {
		before := len(selected)
		for _, registration := range registered {
			if registration.Role == role {
				selected = append(selected, registration)
			}
		}
		if len(selected) == before {
			errs = append(errs, fmt.Errorf("role %q is configured in %s (roles) but this binary has no implementation of it", role, odgv1alpha1.ConfigType))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return selected, nil
}

func names(registrations []Registration) []string {
	result := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		result = append(result, registration.Name)
	}
	return result
}

// ProposedTriagePolicy returns the triage policy a configuration proposes: the one of
// its triage.config.ocm.software, the built-in one without such an entry. Whether it is
// in force says the database.
func ProposedTriagePolicy(cfg *genericv1.Config) (triage.Policy, error) {
	triageConfig, err := triagev1alpha1.LookupConfig(cfg)
	if err != nil {
		return triage.Policy{}, err
	}
	return triageConfig.Policy()
}

// version returns the configured version, or the one the binary was built with.
func version(configured string) string {
	if configured != "" {
		return configured
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
