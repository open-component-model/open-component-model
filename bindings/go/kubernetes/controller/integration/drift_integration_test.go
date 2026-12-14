package integration_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Test_Integration_DriftWatch covers that the drift watch, which reads metadata only, still reports a change to the
// content of a deployed object, so the deployer reverts it.
func Test_Integration_DriftWatch(t *testing.T) {
	r := require.New(t)
	env := startAPIServer(t)
	ns, deployer := env.namespace(t, "drift-content")
	drift, queue := env.startDriftWatch(t, env.cfg)
	env.watch(t, drift, deployer, ns)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns, Labels: map[string]string{managedByLabel: managedBy}},
		Data:       map[string]string{"key": "applied"},
	}
	r.NoError(env.admin.Create(t.Context(), cm))
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cm)}
	r.Equal(request, nextRequest(t, queue), "the drift watch reports the new object")

	cm.Data["key"] = "changed"
	r.NoError(env.admin.Update(t.Context(), cm))
	r.Equal(request, nextRequest(t, queue), "a change to the content alone must reach the drift handler")
}

// nextRequest waits for the next request on queue and marks it done.
func nextRequest(t *testing.T, queue workqueue.TypedRateLimitingInterface[ctrl.Request]) ctrl.Request {
	t.Helper()
	require.Eventually(t, func() bool { return queue.Len() > 0 }, waitTimeout, 50*time.Millisecond)
	request, shutdown := queue.Get()
	require.False(t, shutdown)
	queue.Done(request)
	queue.Forget(request)

	return request
}
