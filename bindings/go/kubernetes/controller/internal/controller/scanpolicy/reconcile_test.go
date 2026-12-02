package scanpolicy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	conditions "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
)

// testScheme knows the kinds the reconciler reads.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return scheme
}

// readyComponent is a Component as its controller leaves it.
func readyComponent(namespace, name string) *v1alpha1.Component {
	component := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: v1alpha1.ComponentStatus{Component: v1alpha1.ComponentInfo{
			RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(repositoryJSON)},
			Component:      "example.org/app",
			Version:        "1.2.3",
		}},
	}
	conditions.SetReady(component, "resolved")
	return component
}

// reconcilerFor returns a reconciler on a cluster that holds the given objects, with a
// client of the given service.
func reconcilerFor(t *testing.T, api odgv2.ClientWithResponsesInterface, clusterID string, funcs interceptor.Funcs, objects ...client.Object) *Reconciler {
	t.Helper()
	cluster := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.ScanPolicy{}).
		WithInterceptorFuncs(funcs).
		Build()
	return &Reconciler{
		BaseReconciler: &ocm.BaseReconciler{Client: cluster, Scheme: cluster.Scheme(), EventRecorder: record.NewFakeRecorder(16)},
		API:            api,
		ClusterID:      clusterID,
	}
}

func scanPolicy(namespace, name string) *v1alpha1.ScanPolicy {
	return &v1alpha1.ScanPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Generation: 1},
		Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}},
	}
}

func reconcileOnce(t *testing.T, r *Reconciler, policy *v1alpha1.ScanPolicy) (*v1alpha1.ScanPolicy, error) {
	t.Helper()
	key := client.ObjectKeyFromObject(policy)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	after := &v1alpha1.ScanPolicy{}
	require.NoError(t, r.Get(t.Context(), key, after))
	return after, err
}

// An object whose id the service cannot accept is told so and the service is not asked.
// The custom resource definition bounds the name of new objects; this is for one that
// was stored before it did.
func TestReconcileRefusesAnIDTheServiceCannotAccept(t *testing.T) {
	r := require.New(t)
	service, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	name := strings.Repeat("n", 200)
	policy := scanPolicy("team-a", name)
	reconciler := reconcilerFor(t, api, strings.Repeat("c", 63), interceptor.Funcs{}, policy, readyComponent("team-a", "app"))
	id := odgv2.PolicyID(reconciler.ClusterID, "team-a", name)
	r.Greater(len(id), maxPolicyIDLength)

	after, err := reconcileOnce(t, reconciler, policy)
	r.ErrorIs(err, reconcile.TerminalError(nil), "the same object would be refused again: it is not retried")
	r.ErrorContains(err, fmt.Sprintf("has %d characters and the service accepts 253", len(id)))
	r.True(conditions.IsStalled(after))
	ready := conditions.FindCondition(after, v1alpha1.ReadyCondition)
	r.Equal(v1alpha1.ScanPolicyRejectedReason, ready.Reason)
	r.Contains(ready.Message, "the object needs a shorter name")
	r.Empty(service.putsOf(id))

	// Nothing can be stored under such an id: the object goes without the service being asked.
	r.NoError(reconciler.Delete(t.Context(), after))
	_, err = reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(policy)})
	r.NoError(err)
	r.Empty(service.gets)
	r.Empty(service.deletes)
	r.True(apierrors.IsNotFound(reconciler.Get(t.Context(), client.ObjectKeyFromObject(policy), &v1alpha1.ScanPolicy{})), "the object is gone")
}

// stuckService accepts every request and answers none until the test ends.
func stuckService(t *testing.T) odgv2.ClientWithResponsesInterface {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// The handlers are let go before the server waits for them.
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	api, err := odgv2.NewClientWithResponses(server.URL)
	require.NoError(t, err)
	return api
}

// A service that accepts a connection and never answers does not hold a worker: every
// request is bounded, and the object says that the service cannot be reached.
func TestRequestsAreBounded(t *testing.T) {
	api := stuckService(t)

	t.Run("a put", func(t *testing.T) {
		r := require.New(t)
		policy := scanPolicy("team-a", "web")
		reconciler := reconcilerFor(t, api, "kind", interceptor.Funcs{}, policy, readyComponent("team-a", "app"))
		reconciler.timeout = 50 * time.Millisecond

		after, err := reconcileOnce(t, reconciler, policy)
		r.ErrorIs(err, context.DeadlineExceeded)
		r.NotErrorIs(err, reconcile.TerminalError(nil), "a request without answer is repeated")
		ready := conditions.FindCondition(after, v1alpha1.ReadyCondition)
		r.Equal(v1alpha1.ScanServiceFailedReason, ready.Reason)
		r.False(conditions.IsStalled(after))
	})

	t.Run("a delete", func(t *testing.T) {
		r := require.New(t)
		policy := scanPolicy("team-a", "web")
		policy.Finalizers = []string{v1alpha1.ScanPolicyFinalizer}
		policy.Status.PolicyID = "kind.team-a.web"
		reconciler := reconcilerFor(t, api, "kind", interceptor.Funcs{}, policy)
		reconciler.timeout = 50 * time.Millisecond
		r.NoError(reconciler.Delete(t.Context(), policy))

		after, err := reconcileOnce(t, reconciler, policy)
		r.ErrorIs(err, context.DeadlineExceeded)
		r.Equal(v1alpha1.DeletionFailedReason, conditions.FindCondition(after, v1alpha1.ReadyCondition).Reason)
		r.Contains(after.Finalizers, v1alpha1.ScanPolicyFinalizer)
	})

	t.Run("a poll", func(t *testing.T) {
		poller, err := NewPoller(api, "kind", time.Hour)
		require.NoError(t, err)
		poller.timeout = 50 * time.Millisecond
		require.ErrorIs(t, poller.poll(t.Context()), context.DeadlineExceeded)
	})
}

// A status that could not be written is written by the next attempt: the error of the
// write is returned, and it is no terminal one although the reconciliation was.
func TestAStatusThatWasNotWrittenIsRetried(t *testing.T) {
	r := require.New(t)
	service, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	policy := scanPolicy("team-a", "web")
	policy.Finalizers = []string{v1alpha1.ScanPolicyFinalizer}
	id := odgv2.PolicyID("kind", "team-a", "web")
	service.fail(id, odgv2.ErrorCodeInvalidArgument, "spec.component is required")

	written := errors.New("the cluster is away")
	reconciler := reconcilerFor(t, api, "kind", interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return written
		},
	}, policy, readyComponent("team-a", "app"))

	after, err := reconcileOnce(t, reconciler, policy)
	r.ErrorIs(err, written)
	r.NotErrorIs(err, reconcile.TerminalError(nil))
	r.ErrorContains(err, "the service answered 400 invalid_argument: spec.component is required", "the error says what the reconciliation ended with")
	r.Empty(after.Status.Conditions, "nothing was written")
}

func TestRejected(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "no error"},
		{name: "invalid", err: &ResponseError{Status: http.StatusBadRequest}, want: true},
		{name: "conflict", err: &ResponseError{Status: http.StatusConflict}, want: true},
		{name: "cannot be processed", err: &ResponseError{Status: http.StatusUnprocessableEntity}, want: true},
		{name: "wrapped", err: fmt.Errorf("failed to put scan policy: %w", &ResponseError{Status: http.StatusConflict}), want: true},
		{name: "the tenant may not read the repository", err: &ResponseError{Status: http.StatusUnprocessableEntity, Code: odgv2.ErrorCodeRepositoryNotAllowed}, want: true},
		{name: "not authenticated", err: &ResponseError{Status: http.StatusUnauthorized}},
		{name: "not permitted", err: &ResponseError{Status: http.StatusForbidden}},
		{name: "not found", err: &ResponseError{Status: http.StatusNotFound}},
		{name: "too many requests", err: &ResponseError{Status: http.StatusTooManyRequests}},
		{name: "a failure of the service", err: &ResponseError{Status: http.StatusInternalServerError}},
		{name: "a failure of a proxy", err: &ResponseError{Status: http.StatusBadGateway}},
		{name: "the service is away", err: &ResponseError{Status: http.StatusServiceUnavailable}},
		{name: "no answer", err: context.DeadlineExceeded},
		{name: "no connection", err: errors.New("dial tcp: connection refused")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rejected(tc.err))
		})
	}
}

func TestUpToDate(t *testing.T) {
	spec := odgv2.ScanPolicySpec{Repository: []byte(repositoryJSON), Component: "example.org/app", Mode: odgv2.ScanModeBinary}
	request := &odgv2.PutScanPolicyRequest{
		Tenant: "kind/team-a",
		Origin: odgv2.Origin{Cluster: "kind", ClusterUID: "uid-1", Namespace: "team-a", Name: "web"},
		Spec:   spec,
	}
	stored := func(change func(policy *odgv2.ScanPolicy)) *odgv2.ScanPolicy {
		policy := &odgv2.ScanPolicy{
			ID: "kind.team-a.web", Tenant: request.Tenant, Origin: request.Origin, Spec: spec,
			Generation: 3, ExpandedGeneration: 3, SummaryGeneration: 3,
		}
		change(policy)
		return policy
	}

	r := require.New(t)
	r.True(upToDate(stored(func(*odgv2.ScanPolicy) {}), request))
	r.True(upToDate(stored(func(policy *odgv2.ScanPolicy) { policy.Spec.Mode = "" }), request), "an absent member is its default")

	for name, change := range map[string]func(policy *odgv2.ScanPolicy){
		"deleted":                    func(policy *odgv2.ScanPolicy) { policy.DeletedAt = new(time.Now()) },
		"another tenant":             func(policy *odgv2.ScanPolicy) { policy.Tenant = "kind/team-b" },
		"no cluster UID yet":         func(policy *odgv2.ScanPolicy) { policy.Origin.ClusterUID = "" },
		"the UID of another cluster": func(policy *odgv2.ScanPolicy) { policy.Origin.ClusterUID = "uid-2" },
		"another origin":             func(policy *odgv2.ScanPolicy) { policy.Origin.Name = "worker" },
		"not expanded yet":           func(policy *odgv2.ScanPolicy) { policy.Generation = 4 },
		// Not "not summarised yet": the listed policy is the latest there is, a put would
		// return nothing newer, and the summary arrives with a revision of its own.
		"another spec": func(policy *odgv2.ScanPolicy) { policy.Spec.Component = "example.org/other" },
	} {
		r.False(upToDate(stored(change), request), name)
	}
}

func TestClusterUID(t *testing.T) {
	r := require.New(t)
	scheme := testScheme(t)

	system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID("2f4a1c9e-uid")}}
	uid, err := ClusterUID(t.Context(), fake.NewClientBuilder().WithScheme(scheme).WithObjects(system).Build())
	r.NoError(err)
	r.Equal("2f4a1c9e-uid", uid)

	_, err = ClusterUID(t.Context(), fake.NewClientBuilder().WithScheme(scheme).Build())
	r.ErrorContains(err, "failed to read the UID of namespace kube-system")

	unidentified := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	_, err = ClusterUID(t.Context(), fake.NewClientBuilder().WithScheme(scheme).WithObjects(unidentified).Build())
	r.ErrorContains(err, "namespace kube-system has no UID")
}

// Without a poller the reconciler puts on every reconciliation, and what it puts carries
// the UID of the cluster.
func TestReconcileWithoutPoller(t *testing.T) {
	r := require.New(t)
	service, api, stop, err := newFakeService()
	r.NoError(err)
	t.Cleanup(stop)

	policy := scanPolicy("team-a", "web")
	reconciler := reconcilerFor(t, api, "kind", interceptor.Funcs{}, policy, readyComponent("team-a", "app"))
	reconciler.ClusterUID = "uid-1"
	id := odgv2.PolicyID("kind", "team-a", "web")

	after, err := reconcileOnce(t, reconciler, policy)
	r.NoError(err)
	r.Contains(after.Finalizers, v1alpha1.ScanPolicyFinalizer)
	r.Equal(id, after.Status.PolicyID)
	r.Equal(v1alpha1.ScanPendingReason, conditions.FindCondition(after, v1alpha1.ReadyCondition).Reason)
	r.Zero(after.Status.ObservedGeneration)

	service.change(id, expanded(odgv2.PolicySummary{Resources: 1, Artifacts: 1, Scanned: 1}))
	after, err = reconcileOnce(t, reconciler, policy)
	r.NoError(err)
	r.True(conditions.IsReady(after))
	r.Equal(int64(1), after.Status.ObservedGeneration)

	puts := service.putsOf(id)
	r.Len(puts, 2)
	r.Equal(odgv2.Origin{Cluster: "kind", ClusterUID: "uid-1", Namespace: "team-a", Name: "web"}, puts[1].Request.Origin)
}
