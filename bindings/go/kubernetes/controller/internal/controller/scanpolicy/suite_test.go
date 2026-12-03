package scanpolicy

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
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

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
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
	// testMaxResults is the number of results per report the controller under test
	// writes at most: the default of the configuration.
	testMaxResults = 500
)

var (
	k8sClient  client.Client
	testEnv    *envtest.Environment
	restConfig *rest.Config
	// suiteCtx ends with the suite.
	suiteCtx context.Context
	// clusterUID is the UID of the cluster of the test environment.
	clusterUID string
	service    *fakeService
	api        odgv2.ClientWithResponsesInterface
	events     *eventLog
	// openReportsCRDs is the directory with the custom resource definitions of the
	// OpenReports API, as the module the controller takes its types from ships them.
	openReportsCRDs string
	// cluster counts the requests for report objects the controllers under test make.
	cluster = &clusterCalls{}
	// suiteReports is the Reports of the manager the suite runs at present.
	suiteReports *Reports
	// stopSuiteManager stops that manager.
	stopSuiteManager func()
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
	// The cluster serves the OpenReports API from its custom resource definitions, as a
	// cluster without an aggregated server for it does.
	var err error
	openReportsCRDs, err = test.OpenReportsCRDDirectory(GinkgoT().Context())
	Expect(err).NotTo(HaveOccurred())
	testEnv.CRDDirectoryPaths = append(testEnv.CRDDirectoryPaths, openReportsCRDs)

	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())
	restConfig = cfg

	Expect(v1alpha1.AddToScheme(scheme.Scheme)).Should(Succeed())
	Expect(openreportsv1alpha1.Install(scheme.Scheme)).Should(Succeed())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	komega.SetClient(k8sClient)

	suiteCtx = GinkgoT().Context()
	clusterUID, err = ClusterUID(suiteCtx, k8sClient)
	Expect(err).ToNot(HaveOccurred())
	Expect(clusterUID).NotTo(BeEmpty())

	By("starting the fake of the Open Delivery Gear service")
	fake, serviceClient, stopService, err := newFakeService()
	Expect(err).ToNot(HaveOccurred())
	service, api = fake, serviceClient
	events = &eventLog{}

	suiteReports, stopSuiteManager = startManager(events)

	DeferCleanup(func() {
		stopSuiteManager()
		// The service outlives everything that calls it.
		stopService()
		Expect(testEnv.Stop()).To(Succeed())
	})
})

// startManager runs a manager with the controller and its poller, set up as the manager
// binary sets them up, and returns its Reports and what stops it. The suite runs one
// for all specs, one at a time (see restartManager); a spec that needs to see a second
// controller start beside it, as after a change of the leader, runs another one.
func startManager(recorder record.EventRecorder) (reports *Reports, stop func()) {
	GinkgoHelper()
	gracefulTimeout := 5 * time.Second
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                  scheme.Scheme,
		GracefulShutdownTimeout: &gracefulTimeout,
		Metrics: metricserver.Options{
			BindAddress: "0",
		},
		// A second manager of the test process has a controller of the same name.
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	Expect(err).ToNot(HaveOccurred())

	ctx, cancel := context.WithCancel(suiteCtx)

	// Reports are read and written through clients that count, and read from the cluster
	// itself, as in the manager binary. The same clients, and the discovery, fail on
	// demand: as a cluster does whose server for the reports is away.
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	Expect(err).ToNot(HaveOccurred())
	reports, err = NewReports(ReportsOptions{
		API:                 api,
		Reader:              countingReader{Reader: mgr.GetAPIReader(), calls: cluster},
		Writer:              countingWriter{Writer: mgr.GetClient(), calls: cluster},
		Objects:             mgr.GetClient(),
		Discovery:           failingDiscovery{ServerResourcesInterface: discoveryClient, calls: cluster},
		MaxResultsPerReport: testMaxResults,
	})
	Expect(err).ToNot(HaveOccurred())

	poller, err := NewPoller(api, testCluster, testPollInterval,
		WithClusterUID(clusterUID), WithOrphanSweep(mgr.GetClient(), mgr.GetAPIReader()), WithReports(reports))
	Expect(err).ToNot(HaveOccurred())
	Expect(mgr.Add(poller)).To(Succeed())

	Expect((&Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:        mgr.GetClient(),
			Scheme:        testEnv.Scheme,
			EventRecorder: recorder,
		},
		API:        api,
		ClusterID:  testCluster,
		ClusterUID: clusterUID,
		Poller:     poller,
		Reports:    reports,
	}).SetupWithManager(ctx, mgr, 2)).To(Succeed())

	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		Expect(mgr.Start(ctx)).To(Or(Succeed(), MatchError(ContainSubstring("grace period"))))
	}()

	return reports, func() {
		cancel()
		<-done
	}
}

// restartManager stops the manager of the suite, does what is to happen while none
// runs, and starts another one: one that remembers nothing of the one before it, as the
// manager of a pod that was restarted. The specs after it run with the new one.
func restartManager(meanwhile func()) {
	GinkgoHelper()
	stopSuiteManager()
	// Stopped for good, whatever becomes of what follows.
	stopSuiteManager = func() {}
	meanwhile()
	suiteReports, stopSuiteManager = startManager(events)
}

// quiet waits until the controllers read nothing from the service and ask the cluster
// for no report over a number of polls: until whatever a start of the manager, or doubt
// about the reports of every ScanPolicy of the suite, set off is over.
func quiet(ctx context.Context) {
	GinkgoHelper()
	Eventually(func(ctx context.Context) bool {
		reading, asking, polled := service.reads(), cluster.now(), len(service.listed())
		Eventually(func() int { return len(service.listed()) }).
			WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", polled+polls))
		return service.reads() == reading && cluster.now() == asking
	}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
}

// inspectNow has the Reports look through the reports of the cluster with the next
// poll, as it does by itself every reportsCheckInterval.
func (r *Reports) inspectNow() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inspectDue = true
}

// clusterCalls counts requests for report objects by what they do, and makes them fail
// on demand.
type clusterCalls struct {
	mu sync.Mutex
	n  calls
	// by counts the same requests by the namespace they name; "" for a list of the
	// reports of all namespaces.
	by map[string]calls
	// failing is the error every request fails with; nil: none does.
	failing error
}

// calls are numbers of requests. Marks are the patches that mark a report with the
// revision it is published for and change nothing else of it.
type calls struct {
	Lists, Gets, Creates, Updates, Deletes, Marks int
}

// minus returns what was counted after before was taken.
func (n calls) minus(before calls) calls {
	return calls{
		Lists: n.Lists - before.Lists, Gets: n.Gets - before.Gets,
		Creates: n.Creates - before.Creates, Updates: n.Updates - before.Updates, Deletes: n.Deletes - before.Deletes,
		Marks: n.Marks - before.Marks,
	}
}

func (c *clusterCalls) count(namespace string, change func(n *calls)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(&c.n)
	if c.by == nil {
		c.by = map[string]calls{}
	}
	in := c.by[namespace]
	change(&in)
	c.by[namespace] = in
}

// now returns the numbers so far.
func (c *clusterCalls) now() calls {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// in returns the numbers so far of the requests that name the namespace: those for
// the reports of one ScanPolicy. "" is the lists of the reports of all namespaces.
func (c *clusterCalls) in(namespace string) calls {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.by[namespace]
}

// since returns what was counted after before was taken.
func (c *clusterCalls) since(before calls) calls {
	return c.now().minus(before)
}

// fail makes every request for report objects, and the discovery of their API, fail
// with the error from now on; nil ends that.
func (c *clusterCalls) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failing = err
}

// failure is the error requests fail with at present.
func (c *clusterCalls) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failing
}

// countingReader counts the reads of Report objects, also those it makes fail. The
// ClusterReport about the scanners is read with every poll and is not counted.
type countingReader struct {
	client.Reader
	calls *clusterCalls
}

func (r countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*openreportsv1alpha1.Report); ok {
		r.calls.count(key.Namespace, func(n *calls) { n.Gets++ })
	}
	if err := r.calls.failure(); err != nil {
		return err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := &client.ListOptions{}
	options.ApplyOptions(opts)
	r.calls.count(options.Namespace, func(n *calls) { n.Lists++ })
	if err := r.calls.failure(); err != nil {
		return err
	}
	return r.Reader.List(ctx, list, opts...)
}

// countingWriter counts the writes of Report objects, also those it makes fail.
type countingWriter struct {
	client.Writer
	calls *clusterCalls
}

func (w countingWriter) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*openreportsv1alpha1.Report); ok {
		w.calls.count(obj.GetNamespace(), func(n *calls) { n.Creates++ })
	}
	if err := w.calls.failure(); err != nil {
		return err
	}
	return w.Writer.Create(ctx, obj, opts...)
}

func (w countingWriter) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*openreportsv1alpha1.Report); ok {
		w.calls.count(obj.GetNamespace(), func(n *calls) { n.Updates++ })
	}
	if err := w.calls.failure(); err != nil {
		return err
	}
	return w.Writer.Update(ctx, obj, opts...)
}

func (w countingWriter) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*openreportsv1alpha1.Report); ok {
		w.calls.count(obj.GetNamespace(), func(n *calls) { n.Deletes++ })
	}
	if err := w.calls.failure(); err != nil {
		return err
	}
	return w.Writer.Delete(ctx, obj, opts...)
}

func (w countingWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	w.calls.count(obj.GetNamespace(), func(n *calls) { n.Marks++ })
	if err := w.calls.failure(); err != nil {
		return err
	}
	return w.Writer.Patch(ctx, obj, patch, opts...)
}

// failingDiscovery is the discovery of the cluster, failing with the requests for
// report objects.
type failingDiscovery struct {
	discovery.ServerResourcesInterface
	calls *clusterCalls
}

func (d failingDiscovery) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	if err := d.calls.failure(); err != nil {
		return nil, err
	}
	return d.ServerResourcesInterface.ServerResourcesForGroupVersion(groupVersion)
}
