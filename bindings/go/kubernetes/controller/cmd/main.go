package main

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"time"

	// to ensure that exec-entrypoint and run can make use of them.
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/go-logr/logr"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	kubediscovery "k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/component"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer/cache"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer/dynamic"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/discovery"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/replication"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/repository"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/resource"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/scanpolicy"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
)

const (
	// defaultMaxResourceSize is a generous upper bound for Kubernetes manifests.
	// etcd's default --max-request-bytes is 1.5 MiB (https://etcd.io/docs/v3.5/dev-guide/limit/),
	// so a multi-document manifest written to the cluster will always stay well under 2 MiB.
	defaultMaxResourceSize = "2Mi"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	// The types of the reports the ScanPolicy controller writes. They are only written and read from
	// the cluster itself: no informer is started for them, and the cluster need not serve them.
	utilruntime.Must(openreportsv1alpha1.Install(scheme))
	// +kubebuilder:scaffold:scheme

	dynamic.MustRegisterMetrics(metrics.Registry)
	cache.MustRegisterMetrics(metrics.Registry)
}

//nolint:funlen,maintidx // the main function is complex enough as it is - we don't want to separate the initialization
func main() {
	var (
		metricsAddr               string
		enableLeaderElection      bool
		probeAddr                 string
		pprofAddr                 string
		secureMetrics             bool
		enableHTTP2               bool
		deployerDownloadCacheSize int
		deployerMaxResourceSize   string
		ocmConfigPaths            []string
		repositoryConcurrency     int
		componentConcurrency      int
		resourceConcurrency       int
		deployerConcurrency       int
		replicationConcurrency    int
		discoveryConcurrency      int
		// The qps values are strings because Helm's --set turns fractions into strings.
		repositoryRateLimit            ocm.RateLimit
		repositoryRateLimitQPS         string
		componentRateLimit             ocm.RateLimit
		componentRateLimitQPS          string
		resourceRateLimit              ocm.RateLimit
		resourceRateLimitQPS           string
		replicationRateLimit           ocm.RateLimit
		replicationRateLimitQPS        string
		discoveryRateLimit             ocm.RateLimit
		discoveryRateLimitQPS          string
		deployerRateLimit              ocm.RateLimit
		deployerRateLimitQPS           string
		namespacedDeployerRateLimit    ocm.RateLimit
		namespacedDeployerRateLimitQPS string
		enableDeployer                 bool
		enableNamespacedDeployer       bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metric endpoint binds to. "+
		"Use the port :8080. If not set, it will be 0 in order to disable the metrics server")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", ":6060",
		"The address the pprof endpoint binds to (only used in builds with the pprof tag).")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set the metrics endpoint is served securely")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.IntVar(&deployerDownloadCacheSize, "deployer-download-cache-size", 1_000, //nolint:mnd // no magic number
		"The maximum size of the deployer download object LRU cache.")
	flag.StringVar(&deployerMaxResourceSize, "deployer-download-max-resource-size", defaultMaxResourceSize,
		"Maximum size of a single downloadable resource as a Kubernetes resource.Quantity (e.g. \"2Mi\", \"512Ki\"). \"0\" disables the limit.")
	flag.Func("ocm-config",
		"Path to an OCM configuration file read once at startup. Accepted are oci.cache.config.ocm.software and, "+
			"for the client of the Open Delivery Gear service, odg.client.config.ocm.software, credentials.config.ocm.software "+
			"and http.config.ocm.software. Can be repeated, later files win.",
		func(path string) error {
			// An empty value means "no file", as it did when the flag took a single path.
			if path != "" {
				ocmConfigPaths = append(ocmConfigPaths, path)
			}
			return nil
		})
	flag.IntVar(&repositoryConcurrency, "repository-controller-concurrency", 4, //nolint:mnd // no magic number
		"The repository controller concurrency. This is the number of active repository controller workers that can be kept alive.")
	flag.IntVar(&componentConcurrency, "component-controller-concurrency", 4, //nolint:mnd // no magic number
		"The component controller concurrency. This is the number of active component controller workers that can be kept alive.")
	flag.IntVar(&resourceConcurrency, "resource-controller-concurrency", 4, //nolint:mnd // no magic number
		"The resource controller concurrency. This is the number of active resource controller workers that can be kept alive.")
	flag.IntVar(&deployerConcurrency, "deployer-controller-concurrency", 4, //nolint:mnd // no magic number
		"The deployer controller concurrency. This is the number of active workers per enabled deployer controller "+
			"(Deployer and NamespacedDeployer each get their own).")
	flag.IntVar(&replicationConcurrency, "replication-controller-concurrency", 4, //nolint:mnd // no magic number
		"The replication controller concurrency. This is the number of active replication controller workers that can be kept alive.")
	flag.IntVar(&discoveryConcurrency, "discovery-controller-concurrency", 4, //nolint:mnd // no magic number
		"The discovery controller concurrency. This is the number of active discovery controller workers that can be kept alive.")
	flag.StringVar(&repositoryRateLimitQPS, "repository-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Repository controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&repositoryRateLimit.Burst, "repository-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Repository controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&componentRateLimitQPS, "component-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Component controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&componentRateLimit.Burst, "component-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Component controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&resourceRateLimitQPS, "resource-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Resource controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&resourceRateLimit.Burst, "resource-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Resource controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&replicationRateLimitQPS, "replication-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Replication controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&replicationRateLimit.Burst, "replication-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Replication controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&discoveryRateLimitQPS, "discovery-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Discovery controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&discoveryRateLimit.Burst, "discovery-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Discovery controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&deployerRateLimitQPS, "deployer-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the Deployer controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&deployerRateLimit.Burst, "deployer-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the Deployer controller admits at once before its qps applies. Must be at least 1.")
	flag.StringVar(&namespacedDeployerRateLimitQPS, "namespaced-deployer-controller-rate-limit-qps", strconv.Itoa(ocm.DefaultRateLimitQPS),
		"Requeues per second the NamespacedDeployer controller admits once its burst is used up. Must be a float greater than 0, e.g. 0.1.")
	flag.IntVar(&namespacedDeployerRateLimit.Burst, "namespaced-deployer-controller-rate-limit-burst", ocm.DefaultRateLimitBurst,
		"Requeues the NamespacedDeployer controller admits at once before its qps applies. Must be at least 1.")

	flag.BoolVar(&enableDeployer, "enable-deployer", true,
		"Run the controller for the cluster-scoped Deployer.")
	flag.BoolVar(&enableNamespacedDeployer, "enable-namespaced-deployer", true,
		"Run the controller for the NamespacedDeployer.")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	maxResourceQuantity, err := apiresource.ParseQuantity(deployerMaxResourceSize)
	if err != nil {
		setupLog.Error(err, "invalid flag value", "flag", "deployer-download-max-resource-size", "value", deployerMaxResourceSize)
		os.Exit(1)
	}
	maxResourceSizeBytes := maxResourceQuantity.Value()
	if maxResourceSizeBytes < 0 {
		setupLog.Error(nil, "invalid flag value", "flag", "deployer-download-max-resource-size", "value", deployerMaxResourceSize, "reason", "must be >= 0")
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// A qps of 0 would stop a controller for good once its burst is used up.
	parseRateLimit := func(controller, qps string, burst int) float64 {
		flagName := controller + "-controller-rate-limit-qps"
		value, err := strconv.ParseFloat(qps, 64)
		if err != nil || math.IsNaN(value) {
			setupLog.Error(err, "invalid flag value", "flag", flagName, "value", qps, "reason", "must be a valid float")
			os.Exit(1)
		}
		if value <= 0 {
			setupLog.Error(nil, "invalid flag value", "flag", flagName, "value", qps, "reason", "must be > 0")
			os.Exit(1)
		}
		if burst < 1 {
			setupLog.Error(nil, "invalid flag value", "flag", controller+"-controller-rate-limit-burst", "value", burst, "reason", "must be >= 1")
			os.Exit(1)
		}
		return value
	}
	repositoryRateLimit.QPS = parseRateLimit("repository", repositoryRateLimitQPS, repositoryRateLimit.Burst)
	componentRateLimit.QPS = parseRateLimit("component", componentRateLimitQPS, componentRateLimit.Burst)
	resourceRateLimit.QPS = parseRateLimit("resource", resourceRateLimitQPS, resourceRateLimit.Burst)
	replicationRateLimit.QPS = parseRateLimit("replication", replicationRateLimitQPS, replicationRateLimit.Burst)
	discoveryRateLimit.QPS = parseRateLimit("discovery", discoveryRateLimitQPS, discoveryRateLimit.Burst)
	deployerRateLimit.QPS = parseRateLimit("deployer", deployerRateLimitQPS, deployerRateLimit.Burst)
	namespacedDeployerRateLimit.QPS = parseRateLimit("namespaced-deployer", namespacedDeployerRateLimitQPS, namespacedDeployerRateLimit.Burst)

	var (
		startupConfig  *genericv1.Config
		ociCacheConfig *ocicachev1alpha1.Config
		// odgClientConfig is set exactly when the startup configuration names the Open Delivery Gear
		// service, which is what turns the ScanPolicy controller on.
		odgClientConfig *clientv1alpha1.Config
	)
	if len(ocmConfigPaths) > 0 {
		if startupConfig, err = setup.LoadStartupConfig(ocmConfigPaths...); err != nil {
			setupLog.Error(err, "invalid flag value", "flag", "ocm-config", "value", ocmConfigPaths)
			os.Exit(1)
		}
		if ociCacheConfig, err = ocicachev1alpha1.LookupConfig(startupConfig); err != nil {
			setupLog.Error(err, "invalid flag value", "flag", "ocm-config", "value", ocmConfigPaths)
			os.Exit(1)
		}
		if odgClientConfig, err = clientv1alpha1.LookupConfig(startupConfig); err != nil && !errors.Is(err, clientv1alpha1.ErrNotConfigured) {
			setupLog.Error(err, "invalid flag value", "flag", "ocm-config", "value", ocmConfigPaths)
			os.Exit(1)
		}
	}
	setupLog.Info("FIPS 140-3 mode", "enabled", fips140.Enabled(), "module", fips140.Version())

	ctx := context.Background()

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			SecureServing: secureMetrics,
			TLSOpts:       tlsOpts,
		},
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "56490b8c.ocm.software",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,

	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if pprofEnabled {
		setupLog.Info("starting pprof server", "address", pprofAddr)
		startPprof(pprofAddr)
	}

	ocirepository.MustAddLegacyToScheme(ocirepository.Scheme)

	// Plugins use object config so they need to be request based.
	pluginLogger := slog.New(logr.ToSlogHandler(setupLog))
	// The blob cache owns its directory on disk, so the per-request plugin managers share one instance.
	blobCache, err := setup.NewBlobCache("", ociCacheConfig)
	if err != nil {
		setupLog.Error(err, "failed to create OCI blob cache")
		os.Exit(1)
	}
	newPluginManager := func(ctx context.Context, cfg *genericv1.Config) (*manager.PluginManager, error) {
		return setup.NewPluginManager(ctx, cfg, pluginLogger, setup.WithBlobCache(blobCache))
	}

	if _, err := newPluginManager(ctx, nil); err != nil {
		setupLog.Error(err, "failed to create plugin manager")
		os.Exit(1)
	}

	// TODO: migrate to mgr.GetEventRecorder() once BaseReconciler uses events.EventRecorder
	eventsRecorder := mgr.GetEventRecorderFor("ocm-k8s-toolkit") //nolint:staticcheck,nolintlint

	resolver := resolution.NewResolver(&setupLog)
	if err = (&repository.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    eventsRecorder,
			NewPluginManager: newPluginManager,
			RateLimit:        repositoryRateLimit,
		},
		Resolver: resolver,
	}).SetupWithManager(ctx, mgr, repositoryConcurrency); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Repository")
		os.Exit(1)
	}
	if err = (&component.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    eventsRecorder,
			NewPluginManager: newPluginManager,
			RateLimit:        componentRateLimit,
		},
		Resolver: resolver,
	}).SetupWithManager(ctx, mgr, componentConcurrency); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Component")
		os.Exit(1)
	}

	if err = (&resource.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    eventsRecorder,
			NewPluginManager: newPluginManager,
			RateLimit:        resourceRateLimit,
		},
		Resolver: resolver,
	}).SetupWithManager(ctx, mgr, resourceConcurrency); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Resource")
		os.Exit(1)
	}

	if err = (&replication.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    eventsRecorder,
			NewPluginManager: newPluginManager,
			RateLimit:        replicationRateLimit,
		},
		Resolver:         resolver,
		RepositoryScheme: ocirepository.Scheme,
	}).SetupWithManager(ctx, mgr, replicationConcurrency); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Replication")
		os.Exit(1)
	}

	if err = (&discovery.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    eventsRecorder,
			NewPluginManager: newPluginManager,
			RateLimit:        discoveryRateLimit,
		},
	}).SetupWithManager(ctx, mgr, discoveryConcurrency); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Discovery")
		os.Exit(1)
	}

	if odgClientConfig != nil {
		if err = setupScanPolicy(ctx, mgr, startupConfig, odgClientConfig, pluginLogger, eventsRecorder); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", v1alpha1.KindScanPolicy)
			os.Exit(1)
		}
	} else {
		setupLog.Info("controller disabled", "controller", v1alpha1.KindScanPolicy, "reason", "the startup configuration has no "+clientv1alpha1.ConfigType+" entry")
		// The logger has no level for a warning: the message says that it is one.
		if unused := unusedClientConfig(startupConfig); len(unused) > 0 {
			setupLog.Info("warning: startup configuration entries are ignored: they configure the client of the Open Delivery Gear service, "+
				"and the startup configuration has no "+clientv1alpha1.ConfigType+" entry", "types", unused)
		}
	}

	downloadCache := cache.NewMemoryDigestObjectCache[string, []*unstructured.Unstructured]("deployer_download_cache", deployerDownloadCacheSize, func(k string, v []*unstructured.Unstructured) {
		setupLog.Info("evicting deployment objects from cache", "key", k, "count", len(v))
	})
	for _, d := range []struct {
		kind       string
		rateLimit  ocm.RateLimit
		enabled    bool
		namespaced bool
	}{
		{kind: v1alpha1.KindDeployer, rateLimit: deployerRateLimit, enabled: enableDeployer},
		{kind: v1alpha1.KindNamespacedDeployer, rateLimit: namespacedDeployerRateLimit, enabled: enableNamespacedDeployer, namespaced: true},
	} {
		if !d.enabled {
			setupLog.Info("controller disabled", "controller", d.kind)
			continue
		}
		if err = (&deployer.Reconciler{
			BaseReconciler: &ocm.BaseReconciler{
				Client:           mgr.GetClient(),
				Scheme:           mgr.GetScheme(),
				EventRecorder:    eventsRecorder,
				NewPluginManager: newPluginManager,
				RateLimit:        d.rateLimit,
			},
			Namespaced:           d.namespaced,
			DownloadCache:        downloadCache,
			Resolver:             resolver,
			MaxResourceSizeBytes: maxResourceSizeBytes,
		}).SetupWithManager(ctx, mgr, deployerConcurrency); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", d.kind)
			os.Exit(1)
		}
	}
	if err = (&v1alpha1.Component{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Component")
		os.Exit(1)
	}
	if err = (&v1alpha1.Deployer{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Deployer")
		os.Exit(1)
	}
	if err = (&v1alpha1.NamespacedDeployer{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "NamespacedDeployer")
		os.Exit(1)
	}
	if err = (&v1alpha1.Repository{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Repository")
		os.Exit(1)
	}
	if err = (&v1alpha1.Resource{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Resource")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	go func() {
		// Block until our controller manager is elected leader. We presume our
		// entire process will terminate if we lose leadership, so we don't need
		// to handle that.
		<-mgr.Elected()
	}()

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// scanPolicyUserAgent is the User-Agent of the requests the manager sends to the Open Delivery Gear service.
const scanPolicyUserAgent = "ocm-k8s-toolkit"

// setupScanPolicy adds the controller that mirrors ScanPolicy objects into the Open Delivery Gear service,
// the poller that tells it which scan policies changed there and, unless the configuration turns it off,
// what publishes the findings as OpenReports objects.
func setupScanPolicy(
	ctx context.Context,
	mgr ctrl.Manager,
	startupConfig *genericv1.Config,
	cfg *clientv1alpha1.Config,
	logger *slog.Logger,
	recorder record.EventRecorder,
) error {
	api, err := newScanPolicyClient(ctx, startupConfig, cfg, logger)
	if err != nil {
		return err
	}

	// The UID tells this cluster from another one that is configured with the same cluster id. It is read
	// from the cluster itself, not from the cache: the manager has not started yet.
	clusterUID, err := scanpolicy.ClusterUID(ctx, mgr.GetAPIReader())
	if err != nil {
		return err
	}

	pollerOptions := []scanpolicy.PollerOption{
		scanpolicy.WithClusterUID(clusterUID),
		scanpolicy.WithOrphanSweep(mgr.GetClient(), mgr.GetAPIReader()),
	}
	var reports *scanpolicy.Reports
	if openReports := cfg.Controller.OpenReports; *openReports.Enabled {
		discoveryClient, err := kubediscovery.NewDiscoveryClientForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
		if err != nil {
			return fmt.Errorf("failed to create the discovery client: %w", err)
		}
		// Reports are read from the cluster itself: the cache of the manager would hold every report of
		// the cluster, and would not start in a cluster that does not serve them.
		reports, err = scanpolicy.NewReports(scanpolicy.ReportsOptions{
			API:                 api,
			Reader:              mgr.GetAPIReader(),
			Writer:              mgr.GetClient(),
			Objects:             mgr.GetClient(),
			Discovery:           discoveryClient,
			MaxResultsPerReport: openReports.MaxResultsPerReport,
		})
		if err != nil {
			return err
		}
		pollerOptions = append(pollerOptions, scanpolicy.WithReports(reports))
	} else {
		setupLog.Info("the findings of ScanPolicy objects are not published as OpenReports objects: "+
			"controller.openReports.enabled is false in the "+clientv1alpha1.ConfigType+" entry", "controller", v1alpha1.KindScanPolicy)
	}

	poller, err := scanpolicy.NewPoller(api, cfg.ClusterID, time.Duration(*cfg.Controller.PollInterval), pollerOptions...)
	if err != nil {
		return err
	}
	if err := mgr.Add(poller); err != nil {
		return fmt.Errorf("failed to add the scan policy poller: %w", err)
	}

	return (&scanpolicy.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:        mgr.GetClient(),
			Scheme:        mgr.GetScheme(),
			EventRecorder: recorder,
			RateLimit:     ocm.RateLimit{QPS: cfg.Controller.RateLimit.QPS, Burst: cfg.Controller.RateLimit.Burst},
		},
		API:        api,
		ClusterID:  cfg.ClusterID,
		ClusterUID: clusterUID,
		Poller:     poller,
		Reports:    reports,
	}).SetupWithManager(ctx, mgr, cfg.Controller.Concurrency)
}

// clientOnlyConfigTypes are the startup configuration types that are read for the client of the Open
// Delivery Gear service and for nothing else.
var clientOnlyConfigTypes = []string{credentialsv1.ConfigType, httpv1alpha1.ConfigType}

// unusedClientConfig returns the types of the startup configuration entries nothing reads because the
// configuration does not name the Open Delivery Gear service: credentials and HTTP settings without the
// client they are for. Reconciliations of objects never see them, so that such an entry is most likely a
// mistake (the client configuration was forgotten, or the entry was meant for spec.ocmConfig).
func unusedClientConfig(startupConfig *genericv1.Config) []string {
	if startupConfig == nil {
		return nil
	}
	var unused []string
	for _, entry := range startupConfig.Configurations {
		if name := entry.GetType().GetName(); slices.Contains(clientOnlyConfigTypes, name) && !slices.Contains(unused, name) {
			unused = append(unused, name)
		}
	}
	return unused
}

// newScanPolicyClient returns the client of the Open Delivery Gear service the startup configuration names.
//
// The credentials and the HTTP settings of the startup configuration are used for this client and for
// nothing else: every other reconciliation keeps using the configuration its objects reference.
func newScanPolicyClient(
	ctx context.Context,
	startupConfig *genericv1.Config,
	cfg *clientv1alpha1.Config,
	logger *slog.Logger,
) (odgv2.ClientWithResponsesInterface, error) {
	// The plugin manager is only the source of the credential repositories and credential types the
	// startup credentials may name.
	pm, err := setup.NewPluginManager(ctx, startupConfig, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create plugin manager: %w", err)
	}
	// With the identity types registered, the identity of the service may be spelled with or without version.
	if err := pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(identityv1.Provider{}); err != nil {
		return nil, fmt.Errorf("failed to register credential types: %w", err)
	}
	creds, err := setup.NewCredentialGraph(ctx, startupConfig, setup.CredentialGraphOptions{PluginManager: pm})
	if err != nil {
		return nil, err
	}
	return apiclient.New(ctx, cfg, startupConfig, creds, scanPolicyUserAgent)
}
