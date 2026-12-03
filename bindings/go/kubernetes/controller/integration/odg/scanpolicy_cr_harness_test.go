package odg_test

// The harness of the test that runs the ScanPolicy controller against the service: a
// control plane (envtest: kube-apiserver and etcd, no kubelet and no other controller)
// that serves the OpenReports API from its custom resource definitions, the controller,
// its poller and what publishes its reports set up as the manager binary sets them up, a
// client of the service that counts what the controller asks of it, and what a test
// reads back from the cluster.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/scanpolicy"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	controllertest "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

// crAssets names the environment variable that says where the control plane binaries of
// envtest are.
const crAssets = "KUBEBUILDER_ASSETS"

// crCluster is the cluster id the controller of the test runs with.
const crCluster = "kind"

// crPollInterval is how often the controller of the test asks the service for changes.
const crPollInterval = 100 * time.Millisecond

// crRequireControlPlane skips a test that needs a control plane when there is none.
func crRequireControlPlane(t *testing.T) {
	t.Helper()
	if os.Getenv(crAssets) != "" {
		return
	}
	t.Skip(crAssets + " is not set: the test needs the control plane binaries of envtest (kube-apiserver, etcd). " +
		"Install setup-envtest once, from the repository root, with\n" +
		"  task bindings/go/kubernetes/controller:envtest\n" +
		"and run the test from bindings/go with\n" +
		"  " + crAssets + "=\"$(kubernetes/controller/bin/setup-envtest-release-0.21 use 1.36.0 --bin-dir \"$PWD/kubernetes/controller/bin\" -p path)\" \\\n" +
		"    GOFIPS140=certified go test -count=1 -run Test_Integration_ScanPolicyCR ./kubernetes/controller/integration/odg/\n" +
		"(the versions are ENVTEST_VERSION and ENVTEST_K8S_VERSION of kubernetes/controller/.env; Docker is needed as for every test of this package).")
}

// crControlPlaneBinaries returns the directory of the control plane binaries.
//
// The envtest suites of the controller download the binaries themselves, into a
// directory with the name of the version inside the directory of that name that
// setup-envtest uses. Once they ran, setup-envtest names a directory that holds the
// binaries one level further down; that level is followed.
func crControlPlaneBinaries() string {
	dir := os.Getenv(crAssets)
	nested := filepath.Join(dir, filepath.Base(dir))
	if _, err := os.Stat(filepath.Join(dir, "kube-apiserver")); err == nil {
		return dir
	}
	if _, err := os.Stat(filepath.Join(nested, "kube-apiserver")); err == nil {
		return nested
	}
	return dir
}

// crCounter counts the requests a client sends, by method and by method and path, and
// how often it asked which scan policies changed: the polls of the controller.
type crCounter struct {
	next http.RoundTripper

	mu    sync.Mutex
	calls map[string]int
	paths map[string]int
	polls int
}

func (c *crCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls, c.paths = map[string]int{}, map[string]int{}
	}
	c.calls[req.Method]++
	c.paths[req.Method+" "+req.URL.Path]++
	if req.Method == http.MethodGet && req.URL.Path == "/api/v2/scan-policies" {
		c.polls++
	}
	c.mu.Unlock()
	return c.next.RoundTrip(req)
}

// asked returns how many requests with the method were sent for the path.
func (c *crCounter) asked(method, path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[method+" "+path]
}

// of returns how many requests with the method were sent.
func (c *crCounter) of(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[method]
}

// polled returns how often the controller asked which scan policies changed. Its other
// reads, for the reports it publishes, are not counted.
func (c *crCounter) polled() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.polls
}

// crEvents is an event recorder that keeps the reasons of the events of an object.
type crEvents struct {
	mu      sync.Mutex
	reasons []string
}

var _ record.EventRecorder = (*crEvents)(nil)

func (e *crEvents) Event(_ runtime.Object, _, reason, _ string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reasons = append(e.reasons, reason)
}

func (e *crEvents) Eventf(object runtime.Object, eventtype, reason, _ string, _ ...any) {
	e.Event(object, eventtype, reason, "")
}

func (e *crEvents) AnnotatedEventf(object runtime.Object, _ map[string]string, eventtype, reason, _ string, _ ...any) {
	e.Event(object, eventtype, reason, "")
}

// of returns how many events with the reason were recorded.
func (e *crEvents) of(reason string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, recorded := range e.reasons {
		if recorded == reason {
			n++
		}
	}
	return n
}

// crState is what a ScanPolicy object showed at one point in time.
type crState struct {
	generation, observed int64
	ready                bool
	reason               string
	resources            int32
}

// crEnv is a control plane with the ScanPolicy controller running against a service.
type crEnv struct {
	t *testing.T
	// cluster reads and writes the cluster directly, without a cache.
	cluster client.WithWatch
	// api is the client the controller uses; requests counts what was sent with it.
	api      odgv2.ClientWithResponsesInterface
	requests *crCounter
	events   *crEvents
	// uid is the UID of the cluster: that of its kube-system namespace.
	uid string

	mu     sync.Mutex
	states []crState
}

// crStartController starts a control plane and runs the ScanPolicy controller with its
// poller against the service at the URL, until the test ends.
func crStartController(t *testing.T, serviceURL string) *crEnv {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())

	// What the control plane and the controller log is shown when the test fails.
	logs := &syncBuffer{}
	logf.SetLogger(zap.New(zap.WriteTo(logs), zap.UseDevMode(true)))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the log of the controller:\n%s", logs.String())
		}
	})

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, openreportsv1alpha1.Install(scheme))

	// envtest reads where the binaries are from the environment.
	t.Setenv(crAssets, crControlPlaneBinaries())
	openReports, err := controllertest.OpenReportsCRDDirectory(ctx)
	require.NoError(t, err)
	controlPlane := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), openReports},
		ErrorIfCRDPathMissing: true,
		Scheme:                scheme,
	}
	cfg, err := controlPlane.Start()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, controlPlane.Stop()) })

	env := &crEnv{t: t, requests: &crCounter{}, events: &crEvents{}}
	env.cluster, err = client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	// From here on everything is set up as the manager binary sets it up.
	env.api, err = apiclient.New(ctx, &clientv1alpha1.Config{Endpoint: serviceURL, ClusterID: crCluster}, nil, nil, "test",
		apiclient.WithTransportWrapper(func(next http.RoundTripper) http.RoundTripper {
			env.requests.next = next
			return env.requests
		}))
	require.NoError(t, err)

	grace := shutdownGrace
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		GracefulShutdownTimeout: &grace,
		// The test may run several times in one process.
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	require.NoError(t, err)

	env.uid, err = scanpolicy.ClusterUID(ctx, mgr.GetAPIReader())
	require.NoError(t, err)
	discoveryClient, err := discovery.NewDiscoveryClientForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
	require.NoError(t, err)
	reports, err := scanpolicy.NewReports(scanpolicy.ReportsOptions{
		API:                 env.api,
		Reader:              mgr.GetAPIReader(),
		Writer:              mgr.GetClient(),
		Objects:             mgr.GetClient(),
		Discovery:           discoveryClient,
		MaxResultsPerReport: clientv1alpha1.DefaultMaxResultsPerReport,
	})
	require.NoError(t, err)
	poller, err := scanpolicy.NewPoller(env.api, crCluster, crPollInterval,
		scanpolicy.WithClusterUID(env.uid), scanpolicy.WithOrphanSweep(mgr.GetClient(), mgr.GetAPIReader()),
		scanpolicy.WithReports(reports))
	require.NoError(t, err)
	require.NoError(t, mgr.Add(poller))

	ctx, stop := context.WithCancel(ctx)
	require.NoError(t, (&scanpolicy.Reconciler{
		BaseReconciler: &ocm.BaseReconciler{Client: mgr.GetClient(), Scheme: scheme, EventRecorder: env.events},
		API:            env.api,
		ClusterID:      crCluster,
		ClusterUID:     env.uid,
		Poller:         poller,
		Reports:        reports,
	}).SetupWithManager(ctx, mgr, 2))

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(wait):
			assert.Fail(t, "the manager did not stop")
		}
	})
	return env
}

// namespace creates a namespace.
func (e *crEnv) namespace(name string) {
	e.t.Helper()
	require.NoError(e.t, e.cluster.Create(e.t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
}

// component creates a Component that resolved the version of a component in a
// repository, with its status set as the Component controller sets it: the specification
// of the Repository object as it is written there, and ready.
func (e *crEnv) component(namespace, name string, repository []byte, component, version string) *v1alpha1.Component {
	e.t.Helper()
	ctx := e.t.Context()
	created := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: v1alpha1.ComponentSpec{
			RepositoryRef: corev1.LocalObjectReference{Name: "repository"},
			Component:     component,
			Semver:        version,
			Interval:      metav1.Duration{Duration: time.Hour},
		},
	}
	require.NoError(e.t, e.cluster.Create(ctx, created))

	old := created.DeepCopy()
	created.Status.Component = v1alpha1.ComponentInfo{
		RepositorySpec: &apiextensionsv1.JSON{Raw: repository},
		Component:      component,
		Version:        version,
	}
	status.SetReady(created, "Applied version "+version)
	created.SetObservedGeneration(created.GetGeneration())
	require.NoError(e.t, e.cluster.Status().Patch(ctx, created, client.MergeFrom(old)))
	return created
}

// touch changes something in the status of a Component that the ScanPolicy controller
// reconciles for and that changes nothing of what it puts: the configuration the
// Component was resolved with.
func (e *crEnv) touch(component *v1alpha1.Component, n int) {
	e.t.Helper()
	old := component.DeepCopy()
	component.Status.EffectiveOCMConfig = []v1alpha1.OCMConfiguration{{
		NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
			APIVersion: "v1", Kind: "ConfigMap", Namespace: component.Namespace, Name: fmt.Sprintf("ocm-config-%d", n),
		},
		Policy: v1alpha1.ConfigurationPolicyPropagate,
	}}
	require.NoError(e.t, e.cluster.Status().Patch(e.t.Context(), component, client.MergeFrom(old)))
}

// get reads a ScanPolicy object.
func (e *crEnv) get(key client.ObjectKey) (*v1alpha1.ScanPolicy, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.t.Context()), wait)
	defer cancel()
	policy := &v1alpha1.ScanPolicy{}
	if err := e.cluster.Get(ctx, key, policy); err != nil {
		return nil, err
	}
	return policy, nil
}

// until waits until the ScanPolicy object is as the condition says and returns it.
func (e *crEnv) until(key client.ObjectKey, what string, condition func(c *assert.CollectT, policy *v1alpha1.ScanPolicy)) *v1alpha1.ScanPolicy {
	e.t.Helper()
	var found *v1alpha1.ScanPolicy
	eventually(e.t, func(c *assert.CollectT) {
		policy, err := e.get(key)
		require.NoError(c, err)
		condition(c, policy)
		found = policy
	}, what)
	return found
}

// crCondition returns a condition of a ScanPolicy object, nil when it has none of the type.
func crCondition(policy *v1alpha1.ScanPolicy, conditionType string) *metav1.Condition {
	return apimeta.FindStatusCondition(policy.Status.Conditions, conditionType)
}

// crReady is the Ready condition of a ScanPolicy object: whether it is ready, and why not.
func crReady(policy *v1alpha1.ScanPolicy) (bool, string, string) {
	ready := crCondition(policy, v1alpha1.ReadyCondition)
	if ready == nil {
		return false, "", ""
	}
	return ready.Status == metav1.ConditionTrue, ready.Reason, ready.Message
}

// follow records every state the ScanPolicy objects of a namespace go through, until
// the test ends.
func (e *crEnv) follow(namespace string) {
	e.t.Helper()
	ctx, stop := context.WithCancel(context.WithoutCancel(e.t.Context()))
	watcher, err := e.cluster.Watch(ctx, &v1alpha1.ScanPolicyList{}, client.InNamespace(namespace))
	require.NoError(e.t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range watcher.ResultChan() {
			policy, ok := event.Object.(*v1alpha1.ScanPolicy)
			if !ok || event.Type == watch.Deleted {
				continue
			}
			ready, reason, _ := crReady(policy)
			e.mu.Lock()
			e.states = append(e.states, crState{
				generation: policy.Generation, observed: policy.Status.ObservedGeneration,
				ready: ready, reason: reason, resources: policy.Status.Resources,
			})
			e.mu.Unlock()
		}
	}()
	e.t.Cleanup(func() {
		watcher.Stop()
		stop()
		select {
		case <-done:
		case <-time.After(wait):
		}
	})
}

// seen returns the states recorded so far.
func (e *crEnv) seen() []crState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.states)
}

// polls waits until the controller has asked the service for changes a few more times:
// whatever a change in the service could cause in the cluster has happened by then.
func (e *crEnv) polls() {
	e.t.Helper()
	before := e.requests.polled()
	eventually(e.t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, e.requests.polled(), before+5)
	}, "the controller stopped polling")
}

// policy returns the scan policy as the service stores it.
func (e *crEnv) policy(id string) *odgv2.ScanPolicy {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.t.Context()), wait)
	defer cancel()
	response, err := e.api.GetScanPolicyWithResponse(ctx, id)
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusOK, response.StatusCode(), "%s", response.Body)
	return response.JSON200
}
