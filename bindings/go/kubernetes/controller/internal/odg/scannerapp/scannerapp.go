package scannerapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

const (
	// FlagOCMConfig is the one flag of a scanner binary: the path of an OCM
	// configuration file. It can be given several times; entries of later files win.
	FlagOCMConfig = "ocm-config"

	// DefaultShutdownGrace is how long running scans are waited for when the process is
	// told to stop, unless [ServerConfig.ShutdownGrace] says otherwise. It leaves room
	// for the flush of the telemetry within the 30 s Kubernetes gives a pod by default.
	DefaultShutdownGrace = 25 * time.Second

	// telemetryFlush bounds the flush of the telemetry at the end of the process.
	telemetryFlush = 5 * time.Second
)

// Options describes a scanner binary.
type Options struct {
	// Name is the name of the binary, for example "odg-trivy-scanner": the service name
	// in its telemetry unless telemetry.config names another, and with the prefix
	// "ocm-" the User-Agent of its HTTP client.
	Name string
	// Version is the version the binary reports in its telemetry. Default: the version
	// of the main module the binary was built from.
	Version string
	// ConfigTypes are the configuration types of the driver. Besides them the
	// configuration files may hold telemetry, filesystem, http and credentials
	// configuration; anything else is an error.
	ConfigTypes []ocmruntime.Type
	// Build creates the driver. It is called once, before the listener is opened.
	Build func(ctx context.Context, b BuildContext) (Built, error)
}

// BuildContext is what [Run] has prepared for the driver.
//
// A driver that needs a secret builds the credential graph of Config itself, with
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp/credentialgraph.
// It is not part of the context so that a binary without secrets does not link it.
type BuildContext struct {
	// Config is the configuration of the --ocm-config files, in the order given.
	Config *genericv1.Config
	// HTTPClient is the client for the requests of the driver: built from http.config
	// (TLS trust and timeouts per host) and traced, so that its requests are part of
	// the trace of the scan they belong to. It has no retry layer of its own beyond the
	// one of http.config.
	HTTPClient *http.Client
	// TempDir is a directory of this process below the tempFolder of filesystem.config.
	// It is removed when the process ends.
	TempDir string
}

// ServerConfig configures the listener of a scanner service.
type ServerConfig struct {
	// BindAddress is the address to listen on as "host:port" or ":port".
	BindAddress string
	// TLS makes the service serve HTTPS; nil serves HTTP/1.1 and cleartext HTTP/2.
	TLS *httpserver.TLS
	// MaxConcurrentScans is the number of scans that run at once; a further request is
	// answered 429. At least 1.
	MaxConcurrentScans int
	// ShutdownGrace is how long running scans are waited for when the process is told
	// to stop. Default: [DefaultShutdownGrace].
	ShutdownGrace time.Duration
}

// Built is the driver of a scanner binary.
type Built struct {
	// Scanner is served over the scanner contract. Its Capabilities are asked on every
	// scan request and every readiness probe, so they must be cheap; the process is
	// ready while they succeed.
	Scanner scan.Scanner
	// Server configures the listener.
	Server ServerConfig
	// Background is optional work that runs beside the service until its context is
	// done, for example the refresh of a vulnerability database. It is stopped after
	// the last scan has ended. An error it returns ends the process.
	Background func(ctx context.Context) error
}

// Run runs a scanner service until ctx is done or the process receives SIGINT or
// SIGTERM, and returns nil after a clean shutdown.
//
// The command line of the process is --ocm-config <file>, at least once. On shutdown
// the service stops accepting connections, waits for the running scans up to the
// shutdown grace and cuts off those still running then (their callers see a broken
// connection and repeat the scan), stops the background work, removes its temporary
// directory and flushes its telemetry.
func Run(ctx context.Context, o Options) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, o, os.Args[1:], nil)
}

// run is Run with the command line as argument. listening, when set, is told the address
// of the listener once it is open.
func run(ctx context.Context, o Options, args []string, listening func(net.Addr)) (err error) {
	paths, err := configPaths(o.Name, args)
	if err != nil || paths == nil {
		return err
	}
	cfg, err := loadConfig(paths, o.ConfigTypes)
	if err != nil {
		return err
	}

	logger := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil)))
	slog.SetDefault(logger)

	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(cfg)
	if err != nil {
		return err
	}
	// The telemetry exports with the client as it is; the driver gets a traced copy.
	client := httpclient.New(httpclient.WithConfig(httpConfig), httpclient.WithUserAgent("ocm-"+o.Name))
	telemetryConfig, err := telemetryv1alpha1.LookupConfig(cfg)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	flush, err := telemetry.Setup(ctx, telemetry.Options{
		Config:             telemetryConfig,
		DefaultServiceName: o.Name,
		Version:            version(o.Version),
		Registerer:         registry,
		HTTPClient:         client,
	})
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telemetryFlush)
		defer cancel()
		if flushErr := flush(flushCtx); flushErr != nil {
			logger.WarnContext(ctx, "telemetry could not be flushed", "error", flushErr)
		}
	}()
	traced := *client
	traced.Transport = telemetry.Transport(client.Transport)

	tempDir, removeTempDir, err := ocmconfig.TempDir(cfg, o.Name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeTempDir()) }()

	built, err := o.Build(ctx, BuildContext{Config: cfg, HTTPClient: &traced, TempDir: tempDir})
	if err != nil {
		return fmt.Errorf("%s: %w", o.Name, err)
	}
	switch {
	case built.Scanner == nil:
		return fmt.Errorf("%s: no scanner was built", o.Name)
	case built.Server.MaxConcurrentScans < 1:
		return fmt.Errorf("%s: invalid number of concurrent scans %d, must be at least 1", o.Name, built.Server.MaxConcurrentScans)
	}
	grace := built.Server.ShutdownGrace
	if grace <= 0 {
		grace = DefaultShutdownGrace
	}

	// Opened before anything runs: an address that is taken ends the process at once.
	listener, err := httpserver.Listen(ctx, built.Server.BindAddress)
	if err != nil {
		return err
	}
	server := httpserver.New(listener.Addr().String(), handler(built, registry, tempDir))
	logger.InfoContext(ctx, "scanner service listening",
		"name", o.Name, "address", listener.Addr().String(), "tls", built.Server.TLS != nil,
		"max_concurrent_scans", built.Server.MaxConcurrentScans)
	if listening != nil {
		listening(listener.Addr())
	}

	// The background work outlives the signal that ends the process: it is stopped when
	// the last scan has ended.
	backgroundCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBackground()
	background := make(chan error, 1)
	go func() {
		if built.Background == nil {
			background <- nil
			return
		}
		background <- built.Background(backgroundCtx)
	}()

	serveCtx, stopServing := context.WithCancel(ctx)
	defer stopServing()
	served := make(chan error, 1)
	go func() { served <- httpserver.ServeListener(serveCtx, server, listener, built.Server.TLS, grace) }()

	var (
		serveErr, backgroundErr error
		backgroundEnded         bool
	)
	select {
	case serveErr = <-served:
	case backgroundErr = <-background:
		backgroundEnded = true
		if backgroundErr != nil {
			// Without its background work the service would go stale silently.
			backgroundErr = fmt.Errorf("%s: background work failed: %w", o.Name, backgroundErr)
			stopServing()
		}
		// Background work that has nothing more to do does not end the service.
		serveErr = <-served
	}
	logger.InfoContext(ctx, "scanner service stopped serving")
	stopBackground()
	if !backgroundEnded {
		// Stopped by us: that it says so is no failure.
		if backgroundErr = <-background; errors.Is(backgroundErr, context.Canceled) {
			backgroundErr = nil
		}
	}
	return errors.Join(serveErr, backgroundErr)
}

// readyCheck is the name of the one check of a scanner process: that its scanner can
// say what it is. It is what the readiness endpoint answers with when the check fails.
const readyCheck = "scanner"

// readyLogInterval is how often the log repeats that the check keeps failing for the
// same reason.
const readyLogInterval = time.Minute

// readiness logs why a scanner is not ready. The readiness endpoint answers with the
// name of the check and never with the error: the error of a driver may name hosts,
// paths and accounts, and whoever can reach the endpoint may ask it. The error goes to
// the log: when it is another one than the one logged last, and once per
// readyLogInterval while it stays the same, so that a probe every few seconds does not
// write a line every few seconds.
type readiness struct {
	mu         sync.Mutex
	reported   string
	reportedAt time.Time
}

func (h *readiness) report(ctx context.Context, err error) {
	failure := err.Error()
	now := time.Now()
	h.mu.Lock()
	repeated := failure == h.reported && now.Sub(h.reportedAt) < readyLogInterval
	if !repeated {
		h.reported, h.reportedAt = failure, now
	}
	h.mu.Unlock()
	if !repeated {
		slog.WarnContext(ctx, "the scanner service is not ready: a check failed", "check", readyCheck, "error", err)
	}
}

// handler returns everything the process serves: the scanner contract, traced route by
// route, and the endpoints of the process itself, which are not traced.
func handler(built Built, registry *prometheus.Registry, tempDir string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", service.NewHandler(built.Scanner, built.Server.MaxConcurrentScans, tempDir,
		service.WithRouteMiddleware(telemetry.Route)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	var ready readiness
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := built.Scanner.Capabilities(r.Context()); err != nil {
			ready.report(r.Context(), err)
			http.Error(w, "not ready: "+readyCheck, http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	return mux
}

// configPaths returns the files named by --ocm-config. It returns nil without an error
// when the command line asked for help.
func configPaths(name string, args []string) ([]string, error) {
	var paths []string
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.Func(FlagOCMConfig, "path of an OCM configuration file; can be given several times, entries of later files win", func(path string) error {
		if path == "" {
			return errors.New("the path is empty")
		}
		paths = append(paths, path)
		return nil
	})
	switch err := flags.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return nil, nil
	case err != nil:
		return nil, err
	case flags.NArg() > 0:
		return nil, fmt.Errorf("unexpected arguments %q: the only argument is --%s <file>", flags.Args(), FlagOCMConfig)
	case len(paths) == 0:
		return nil, fmt.Errorf("--%s <file> is required: a scanner is configured by OCM configuration only", FlagOCMConfig)
	}
	return paths, nil
}

// loadConfig reads the configuration files and rejects every entry that is neither of a
// type of the driver nor of a type every scanner binary reads.
func loadConfig(paths []string, driverTypes []ocmruntime.Type) (*genericv1.Config, error) {
	cfg, err := ocmconfig.LoadConfigFiles(paths...)
	if err != nil {
		return nil, err
	}
	allowed := append([]ocmruntime.Type{}, driverTypes...)
	for _, common := range []struct{ name, version string }{
		{telemetryv1alpha1.ConfigType, telemetryv1alpha1.Version},
		{filesystemv1alpha1.ConfigType, filesystemv1alpha1.Version},
		{httpv1alpha1.ConfigType, httpv1alpha1.Version},
		{credentialsv1.ConfigType, credentialsv1.Version},
	} {
		allowed = append(allowed, ocmruntime.NewVersionedType(common.name, common.version), ocmruntime.NewUnversionedType(common.name))
	}
	return ocmconfig.FilterConfig(cfg, allowed)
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
