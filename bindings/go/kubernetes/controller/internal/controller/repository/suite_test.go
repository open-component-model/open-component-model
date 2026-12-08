package repository

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// +kubebuilder:scaffold:imports

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg       *rest.Config
	k8sClient client.Client
	testEnv   *envtest.Environment
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = test.NewEnvTest()

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	Expect(v1alpha1.AddToScheme(scheme.Scheme)).Should(Succeed())
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	komega.SetClient(k8sClient)

	ctx, cancel := context.WithCancel(context.Background())

	events := make(chan string)
	recorder := &record.FakeRecorder{
		Events:        events,
		IncludeObject: true,
	}

	go func() {
		for {
			select {
			case event := <-events:
				GinkgoLogr.Info("Event received", "event", event)
			case <-ctx.Done():
				return
			}
		}
	}()

	mgrDone := startManager(ctx, cfg, recorder)

	DeferCleanup(func() {
		cancel()
		<-mgrDone
		Expect(testEnv.Stop()).To(Succeed())
	})
})

// startManager runs the Repository controller against cfg until ctx is done, which closes the returned channel. The
// authorizer of the controller is built with opts.
func startManager(ctx context.Context, cfg *rest.Config, recorder record.EventRecorder, opts ...serviceaccount.Option) <-chan struct{} {
	GinkgoHelper()

	gracefulTimeout := 5 * time.Second
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme.Scheme,
		GracefulShutdownTimeout: &gracefulTimeout,
		Metrics: metricserver.Options{
			BindAddress: "0",
		},
		// The strict mode specs run a second manager with the same controller.
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	Expect(err).ToNot(HaveOccurred())

	pm := manager.NewPluginManager(ctx)
	repositoryScheme := ocmruntime.NewScheme()
	repositoryScheme.MustRegisterWithAlias(&ociv1.Repository{},
		ocmruntime.NewVersionedType(ociv1.Type, ociv1.Version),
		ocmruntime.NewUnversionedType(ociv1.Type),
		ocmruntime.NewVersionedType(ociv1.ShortType, ociv1.Version),
		ocmruntime.NewUnversionedType(ociv1.ShortType),
		ocmruntime.NewVersionedType(ociv1.ShortType2, ociv1.Version),
		ocmruntime.NewUnversionedType(ociv1.ShortType2),
		ocmruntime.NewVersionedType(ociv1.LegacyRegistryType, ociv1.Version),
		ocmruntime.NewUnversionedType(ociv1.LegacyRegistryType),
		ocmruntime.NewVersionedType(ociv1.LegacyRegistryType2, ociv1.Version),
		ocmruntime.NewUnversionedType(ociv1.LegacyRegistryType2),
	)
	repositoryScheme.MustRegisterWithAlias(&ctfv1.Repository{},
		ocmruntime.NewVersionedType(ctfv1.Type, ctfv1.Version),
		ocmruntime.NewUnversionedType(ctfv1.Type),
		ocmruntime.NewVersionedType(ctfv1.ShortType, ctfv1.Version),
		ocmruntime.NewUnversionedType(ctfv1.ShortType),
		ocmruntime.NewVersionedType(ctfv1.ShortType2, ctfv1.Version),
		ocmruntime.NewUnversionedType(ctfv1.ShortType2),
	)
	repositoryProvider := provider.NewComponentVersionRepositoryProvider(provider.WithScheme(repositoryScheme))
	Expect(pm.ComponentVersionRepositoryRegistry.RegisterInternalComponentVersionRepositoryPlugin(repositoryProvider)).To(Succeed())

	resolutionLogger := logf.Log.WithName("resolution")
	resolver := resolution.NewResolver(&resolutionLogger)

	repositoryKey = "metadata.name"
	// Register reconcilers
	Expect((&Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			EventRecorder:    recorder,
			NewPluginManager: test.StaticPluginManager(pm),
		},
		Resolver:   resolver,
		Authorizer: serviceaccount.NewAuthorizer(mgr.GetAPIReader(), mgr.GetClient(), opts...),
	}).SetupWithManager(ctx, mgr, 1)).To(Succeed())

	mgrDone := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(mgrDone)
		Expect(mgr.Start(ctx)).To(Or(Succeed(), MatchError(ContainSubstring("grace period"))))
	}()

	return mgrDone
}
