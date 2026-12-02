// Command odg-apiserver is the aggregated API server of Open Delivery Gear: it serves
// the API group scan.delivery.ocm.software (resourcereports, scantasks, scanners,
// operations) to the kube-apiserver, and through it to kubectl, straight from the
// /api/v2 contract of the Open Delivery Gear service. It is read-only and stores
// nothing.
//
//	odg-apiserver --ocm-config <file> [--ocm-config <file>…]
//
// It is configured by OCM configuration files only:
//
//   - odg.client.config.ocm.software: where the service is (endpoint), the name of the
//     cluster (clusterID, as the controller that mirrors ScanPolicy objects is
//     configured with) and, in its section apiserver, where this server listens;
//   - credentials.config.ocm.software: the token this server presents to the service, as
//     the credential of a consumer with an identity of type ODG/v1 for the endpoint
//     (property bearerToken, or bearerTokenFile for a projected service account token);
//   - http.config.ocm.software: TLS trust and timeouts of the connection to the service;
//   - telemetry.config.ocm.software: traces and metrics.
//
// There are no other flags and no environment variables.
//
// The server runs in a cluster. It delegates authentication and authorization to the
// kube-apiserver with the service account of its pod, which needs the cluster role
// system:auth-delegator and, in kube-system, the role
// extension-apiserver-authentication-reader. With the same service account it reads
// the namespace kube-system once, for its UID: that is what tells this cluster from
// another one that is configured with the same clusterID, and the reports of that
// other cluster are never shown. The service account therefore needs "get" on the
// namespace kube-system. While the kube-apiserver cannot be asked, or does not allow
// that, the process does not start; it ends and is started again.
//
// It listens twice: on apiserver.bindAddress (default :8443) it serves the API over
// HTTPS, with /readyz, /livez and /healthz; on apiserver.healthBindAddress (default
// :8082) it serves /healthz, /ready and /metrics over HTTP, like every other process of
// Open Delivery Gear. Neither depends on the service being reachable: without it,
// discovery and the health endpoints keep answering and reads answer 503.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp/credentialgraph"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odgapiserver"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// flagOCMConfig is the one flag of the binary: the path of an OCM configuration
	// file. It can be given several times; entries of later files win.
	flagOCMConfig = "ocm-config"

	// userAgent is the User-Agent of the requests to the service.
	userAgent = "ocm-" + odgapiserver.Name

	// healthShutdownGrace is how long running requests of the health listener are
	// waited for when the process is told to stop.
	healthShutdownGrace = 5 * time.Second
	// telemetryFlush bounds the flush of the telemetry at the end of the process.
	telemetryFlush = 5 * time.Second
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:]))
}

// run runs the binary with the given command line until the process receives SIGINT or
// SIGTERM, and returns its exit code. Logs are written to standard error as JSON.
func run(ctx context.Context, args []string) int {
	logger := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	slog.SetDefault(logger)
	// The API server library logs through klog.
	klog.SetSlogLogger(logger)

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	command := newCommand()
	command.SetArgs(args)
	if err := command.ExecuteContext(ctx); err != nil {
		slog.ErrorContext(ctx, odgapiserver.Name+" failed", "error", err)
		return 1
	}
	return 0
}

// newCommand returns the command of the binary.
func newCommand() *cobra.Command {
	var configPaths []string
	command := &cobra.Command{
		Use:   odgapiserver.Name,
		Short: "The aggregated API server of Open Delivery Gear: a read-only view of the service for kubectl",
		Long: "The aggregated API server of Open Delivery Gear: it serves resourcereports, scantasks,\n" +
			"scanners and operations of the API group scan.delivery.ocm.software, read-only, straight\n" +
			"from the Open Delivery Gear service.\n\n" +
			"It is configured by OCM configuration files only (--" + flagOCMConfig + ", repeatable):\n" +
			"odg.client.config.ocm.software for the service, the cluster and the listeners, and\n" +
			"credentials, http and telemetry configuration for everything else.",
		Args:              cobra.NoArgs,
		SilenceUsage:      true,
		SilenceErrors:     true,
		DisableAutoGenTag: true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(configPaths)
			if err != nil {
				return err
			}
			return serve(cmd.Context(), cfg)
		},
	}
	command.Flags().StringArrayVar(&configPaths, flagOCMConfig, nil,
		"path of an OCM configuration file; can be given several times, entries of later files win")
	return command
}

// configTypes are the configuration types the binary reads; a file with an entry of
// another type is refused.
func configTypes() []ocmruntime.Type {
	var types []ocmruntime.Type
	for _, known := range []struct{ name, version string }{
		{clientv1alpha1.ConfigType, clientv1alpha1.Version},
		{credentialsv1.ConfigType, credentialsv1.Version},
		{httpv1alpha1.ConfigType, httpv1alpha1.Version},
		{telemetryv1alpha1.ConfigType, telemetryv1alpha1.Version},
	} {
		types = append(types, ocmruntime.NewVersionedType(known.name, known.version), ocmruntime.NewUnversionedType(known.name))
	}
	return types
}

// loadConfig reads the configuration files named on the command line.
func loadConfig(paths []string) (*genericv1.Config, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("--%s <file> is required: %s is configured by OCM configuration only", flagOCMConfig, odgapiserver.Name)
	}
	if slices.Contains(paths, "") {
		return nil, fmt.Errorf("--%s: the path is empty", flagOCMConfig)
	}
	cfg, err := ocmconfig.LoadConfigFiles(paths...)
	if err != nil {
		return nil, err
	}
	return ocmconfig.FilterConfig(cfg, configTypes())
}

// serve runs the process until ctx is done.
func serve(ctx context.Context, cfg *genericv1.Config) (err error) {
	clientConfig, err := clientv1alpha1.LookupConfig(cfg)
	if err != nil {
		return err
	}

	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(cfg)
	if err != nil {
		return err
	}
	telemetryConfig, err := telemetryv1alpha1.LookupConfig(cfg)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	flush, err := telemetry.Setup(ctx, telemetry.Options{
		Config:             telemetryConfig,
		DefaultServiceName: odgapiserver.Name,
		Version:            version(),
		Registerer:         registry,
		// The telemetry exports with a client that is not traced.
		HTTPClient: httpclient.New(httpclient.WithConfig(httpConfig), httpclient.WithUserAgent(userAgent)),
	})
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

	client, err := newClient(ctx, cfg, clientConfig)
	if err != nil {
		return err
	}
	options := odgapiserver.Options{
		Client:      client,
		ClusterID:   clientConfig.ClusterID,
		BindAddress: clientConfig.APIServer.BindAddress,
	}
	if tls := clientConfig.APIServer.TLS; tls.Enabled() {
		options.CertFile, options.KeyFile = tls.CertFile, tls.KeyFile
	}
	server, err := odgapiserver.New(options)
	if err != nil {
		return err
	}
	var ready atomic.Bool
	if err := server.AddPostStartHook("odg-ready", func(genericapiserver.PostStartHookContext) error {
		ready.Store(true)
		return nil
	}); err != nil {
		return err
	}

	// Opened before anything runs: an address that is taken ends the process at once.
	healthListener, err := httpserver.Listen(ctx, clientConfig.APIServer.HealthBindAddress)
	if err != nil {
		return err
	}
	health := httpserver.New(healthListener.Addr().String(),
		healthHandler(prometheus.Gatherers{registry, legacyregistry.DefaultGatherer}, &ready))
	slog.InfoContext(ctx, odgapiserver.Name+" starting",
		"service", clientConfig.URL(), "cluster_id", clientConfig.ClusterID,
		"address", clientConfig.APIServer.BindAddress, "health_address", healthListener.Addr().String(),
		"own_certificate", clientConfig.APIServer.TLS.Enabled())

	// Either listener ending ends the other.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	healthEnded := make(chan error, 1)
	go func() {
		defer stop()
		healthEnded <- httpserver.ServeListener(ctx, health, healthListener, nil, healthShutdownGrace)
	}()
	serveErr := server.PrepareRun().RunWithContext(ctx)
	stop()
	return errors.Join(serveErr, <-healthEnded)
}

// newClient returns the client of the service: traced, and with the token the
// credentials of the configuration hold for the service.
func newClient(ctx context.Context, cfg *genericv1.Config, clientConfig *clientv1alpha1.Config) (odgv2.ClientWithResponsesInterface, error) {
	// With the identity types registered, the identity of the service may be spelled
	// with or without version.
	creds, err := credentialgraph.New(ctx, cfg, identityv1.Provider{})
	if err != nil {
		return nil, fmt.Errorf("credentials of the configuration: %w", err)
	}
	return apiclient.New(ctx, clientConfig, cfg, creds, userAgent, apiclient.WithTransportWrapper(telemetry.Transport))
}

// healthHandler returns what the health listener serves. The process is ready once the
// API is served; neither endpoint asks the Open Delivery Gear service.
func healthHandler(metrics prometheus.Gatherer, ready *atomic.Bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready: the API is not served yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(metrics, promhttp.HandlerOpts{}))
	return mux
}

// version returns the version the binary was built with.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
