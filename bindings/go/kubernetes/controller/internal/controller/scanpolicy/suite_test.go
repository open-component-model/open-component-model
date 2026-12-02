package scanpolicy

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

const (
	// testCluster is the cluster id the controller under test runs with.
	testCluster = "envtest"
	// testPollInterval is short, so that a change in the fake service reaches the cluster
	// quickly and a test can wait for several polls.
	testPollInterval = 50 * time.Millisecond
)

var (
	k8sClient client.Client
	testEnv   *envtest.Environment
	service   *fakeService
	events    *eventLog
)

func TestControllers(t *testing.T) {
	t.Parallel()
	RegisterFailHandler(Fail)

	RunSpecs(t, "ScanPolicy Controller Suite")
}

// recordedEvent is an event the controller emitted for an object.
type recordedEvent struct {
	Namespace, Name string
	Type, Reason    string
	Message         string
}

// eventLog is an event recorder that keeps what was recorded, for tests that count events.
type eventLog struct {
	mu     sync.Mutex
	events []recordedEvent
}

var _ record.EventRecorder = (*eventLog)(nil)

func (l *eventLog) Event(object runtime.Object, eventtype, reason, message string) {
	l.AnnotatedEventf(object, nil, eventtype, reason, "%s", message)
}

func (l *eventLog) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...any) {
	l.AnnotatedEventf(object, nil, eventtype, reason, messageFmt, args...)
}

func (l *eventLog) AnnotatedEventf(object runtime.Object, _ map[string]string, eventtype, reason, messageFmt string, args ...any) {
	recorded := recordedEvent{Type: eventtype, Reason: reason, Message: fmt.Sprintf(messageFmt, args...)}
	if named, ok := object.(client.Object); ok {
		recorded.Namespace, recorded.Name = named.GetNamespace(), named.GetName()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, recorded)
}

// of returns the events of an object with the given reason.
func (l *eventLog) of(object client.Object, reason string) []recordedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []recordedEvent
	for _, e := range l.events {
		if e.Namespace == object.GetNamespace() && e.Name == object.GetName() && e.Reason == reason {
			found = append(found, e)
		}
	}
	return found
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = test.NewEnvTest()

	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	Expect(v1alpha1.AddToScheme(scheme.Scheme)).Should(Succeed())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	komega.SetClient(k8sClient)

	gracefulTimeout := 5 * time.Second
	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme.Scheme,
		GracefulShutdownTimeout: &gracefulTimeout,
		Metrics: metricserver.Options{
			BindAddress: "0",
		},
	})
	Expect(err).ToNot(HaveOccurred())

	ctx, cancel := context.WithCancel(GinkgoT().Context())

	By("starting the fake of the Open Delivery Gear service")
	fake, api, stopService, err := newFakeService()
	Expect(err).ToNot(HaveOccurred())
	service = fake
	events = &eventLog{}

	poller, err := NewPoller(api, testCluster, testPollInterval)
	Expect(err).ToNot(HaveOccurred())
	Expect(k8sManager.Add(poller)).To(Succeed())

	Expect((&Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:        k8sManager.GetClient(),
			Scheme:        testEnv.Scheme,
			EventRecorder: events,
		},
		API:       api,
		ClusterID: testCluster,
		Events:    poller.Events(),
	}).SetupWithManager(ctx, k8sManager, 2)).To(Succeed())

	mgrDone := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(mgrDone)
		Expect(k8sManager.Start(ctx)).To(Or(Succeed(), MatchError(ContainSubstring("grace period"))))
	}()

	DeferCleanup(func() {
		cancel()
		<-mgrDone
		// The service outlives everything that calls it.
		stopService()
		Expect(testEnv.Stop()).To(Succeed())
	})
})
