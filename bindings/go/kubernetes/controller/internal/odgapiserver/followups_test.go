package odgapiserver

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/kubernetes/fake"

	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
)

// testClusterUID is the UID of the kube-system namespace of the cluster of the tests.
const testClusterUID = "4c0f6a1e-7b1d-4f43-9f43-2f0a8f6f5c11"

// kubeSystem returns the namespace a cluster is told apart by.
func kubeSystem(uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: types.UID(uid)}}
}

// TestResourceReportsSayWhyAResourceIsNotScanned pins how a report shows a resource
// that is not linked to its artifact: the reason in status.linkError, and in the table
// a worst severity that does not claim the resource is clean, with the reason in the
// wide output only.
func TestResourceReportsSayWhyAResourceIsNotScanned(t *testing.T) {
	const reason = "location not allowed for the tenant: resource secret is read from registry.example/secret"
	f := newFakeService(t)
	f.mu.Lock()
	f.reports = append(f.reports, fakeReport{
		tenant: "prod/team-a", policyID: "prod.team-a.app", originCluster: "prod", originName: "app", id: 30, linkError: reason,
	})
	f.mu.Unlock()
	storage := storageOf(t, f, scanv1alpha1.ResourceReports, 0)
	adapter := &resourceReports{}

	listed, err := list(t, storage, "team-a", listOptions{})
	require.NoError(t, err)
	reports, ok := listed.(*scanv1alpha1.ResourceReportList)
	require.True(t, ok)
	byName := map[string]*scanv1alpha1.ResourceReport{}
	for i := range reports.Items {
		byName[reports.Items[i].Name] = &reports.Items[i]
	}
	require.Contains(t, byName, "app.30")
	require.Contains(t, byName, "app.7")

	columns := adapter.Columns()
	var narrow, wide []string
	for _, column := range columns {
		if column.Priority == 0 {
			narrow = append(narrow, column.Name)
		} else {
			wide = append(wide, column.Name)
		}
	}
	assert.Equal(t, []string{"Name", "Component", "Version", "Resource", "Worst", "Open", "Due", "Pending", "Last Scan"}, narrow,
		"the default table is as narrow as it was")
	assert.Equal(t, []string{"Reason"}, wide)
	const worst, reasonCell = 4, 9

	t.Run("a resource that is not linked", func(t *testing.T) {
		refused := byName["app.30"]
		assert.Equal(t, reason, refused.Status.LinkError)
		assert.Empty(t, refused.Status.Digest)
		cells := adapter.Cells(refused)
		require.Len(t, cells, len(columns))
		assert.Equal(t, notLinked, cells[worst], "nothing is known about the resource: it is not shown as clean")
		assert.Equal(t, reason, cells[reasonCell])

		got, err := storage.Get(genericapirequest.WithNamespace(t.Context(), "team-a"), "app.30", &metav1.GetOptions{})
		require.NoError(t, err)
		report, ok := got.(*scanv1alpha1.ResourceReport)
		require.True(t, ok)
		assert.Equal(t, reason, report.Status.LinkError)
	})

	t.Run("a resource with a failed task says the error of the task", func(t *testing.T) {
		scanned := byName["app.7"]
		assert.Empty(t, scanned.Status.LinkError)
		cells := adapter.Cells(scanned)
		assert.Equal(t, "CRITICAL", cells[worst])
		assert.Equal(t, "grype: scanner failed", cells[reasonCell])
	})

	t.Run("a resource nothing is wrong with has no reason", func(t *testing.T) {
		fine := byName["app.7"].DeepCopy()
		fine.Status.Tasks = nil
		assert.Nil(t, adapter.Cells(fine)[reasonCell])
	})

	t.Run("a resource that is not linked and still has open findings keeps their severity", func(t *testing.T) {
		// A link to what the tenant uploaded itself is kept when the link to the
		// artifact of the component version is refused.
		uploaded := byName["app.7"].DeepCopy()
		uploaded.Status.LinkError = reason
		cells := adapter.Cells(uploaded)
		assert.Equal(t, "CRITICAL", cells[worst])
		assert.Equal(t, reason, cells[reasonCell], "the link error comes before the error of a task")
	})
}

// TestReportsOfAClusterWithTheSameIDAreNeverShown pins what the server does when two
// clusters are configured with the same cluster id: it never shows a report of a policy
// whose origin carries the UID of another cluster, whatever the service answers, and
// goes on showing the policies whose origin carries none.
func TestReportsOfAClusterWithTheSameIDAreNeverShown(t *testing.T) {
	f := newFakeService(t)
	f.mu.Lock()
	f.reports = []fakeReport{
		{tenant: "prod/team-a", policyID: "prod.team-a.own", originCluster: "prod", originName: "own", id: 40, clusterUID: testClusterUID},
		{tenant: "prod/team-a", policyID: "prod.team-a.other", originCluster: "prod", originName: "other", id: 41, clusterUID: "another-cluster"},
		{tenant: "prod/team-a", policyID: "prod.team-a.old", originCluster: "prod", originName: "old", id: 42},
		// Put through the API directly: no origin at all.
		{tenant: "prod/team-a", policyID: "prod.team-a.manual", id: 43},
		{tenant: "prod/team-b", policyID: "prod.team-b.other", originCluster: "prod", originName: "other", id: 44, clusterUID: "another-cluster"},
	}
	f.mu.Unlock()

	storageWith := func(t *testing.T, uid string) *Storage {
		t.Helper()
		all, err := newStorage(Options{Client: f.client(t), ClusterID: testCluster, ClusterUID: uid})
		require.NoError(t, err)
		storage, ok := all[scanv1alpha1.ResourceReports].(*Storage)
		require.True(t, ok)
		return storage
	}
	get := func(t *testing.T, storage *Storage, namespace, name string) error {
		t.Helper()
		_, err := storage.Get(genericapirequest.WithNamespace(t.Context(), namespace), name, &metav1.GetOptions{})
		return err
	}

	t.Run("a server that knows the uid of its cluster", func(t *testing.T) {
		storage := storageWith(t, testClusterUID)

		listed, err := list(t, storage, "team-a", listOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a/own.40", "team-a/old.42", "team-a/manual.43"}, names(t, listed))

		listed, err = list(t, storage, "", listOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a/own.40", "team-a/old.42"}, names(t, listed),
			"all namespaces are the policies mirrored from this cluster")

		listed, err = list(t, storage, "team-b", listOptions{})
		require.NoError(t, err)
		assert.Empty(t, names(t, listed))

		require.NoError(t, get(t, storage, "team-a", "own.40"))
		require.NoError(t, get(t, storage, "team-a", "old.42"), "a policy without uid stays visible")
		err = get(t, storage, "team-a", "other.41")
		assert.True(t, apierrors.IsNotFound(err), "the service answers the report, the server does not show it: %v", err)

		listed, err = list(t, storage, "team-a", listOptions{fields: "metadata.name=other.41"})
		require.NoError(t, err)
		assert.Empty(t, names(t, listed))
	})

	t.Run("a server that does not know it tells nothing apart by it", func(t *testing.T) {
		storage := storageWith(t, "")
		listed, err := list(t, storage, "team-a", listOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a/own.40", "team-a/other.41", "team-a/old.42", "team-a/manual.43"}, names(t, listed))
	})
}

// TestClusterUID pins where the server takes the UID of its cluster from, and that it
// does not start without it when it runs in a cluster.
func TestClusterUID(t *testing.T) {
	// Not the pod of a cluster, wherever the test runs.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	replaced := Options{
		Authenticator: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) { return nil, false, nil }),
		Authorizer: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionNoOpinion, "", nil
		}),
	}

	t.Run("read from the kube-system namespace", func(t *testing.T) {
		uid, err := ClusterUID(t.Context(), fake.NewClientset(kubeSystem(testClusterUID)))
		require.NoError(t, err)
		assert.Equal(t, testClusterUID, uid)

		uid, err = clusterUID(Options{KubeClient: fake.NewClientset(kubeSystem(testClusterUID))})
		require.NoError(t, err)
		assert.Equal(t, testClusterUID, uid)
	})

	t.Run("a namespace that cannot be read", func(t *testing.T) {
		_, err := ClusterUID(t.Context(), fake.NewClientset())
		require.ErrorContains(t, err, `the server needs "get" on that namespace`)
		require.ErrorContains(t, err, metav1.NamespaceSystem)

		_, err = clusterUID(Options{KubeClient: fake.NewClientset()})
		require.ErrorContains(t, err, "cluster uid")
	})

	t.Run("a namespace without uid", func(t *testing.T) {
		_, err := ClusterUID(t.Context(), fake.NewClientset(kubeSystem("")))
		require.ErrorContains(t, err, "has no UID")
	})

	t.Run("the one that is given is not read again", func(t *testing.T) {
		uid, err := clusterUID(Options{ClusterUID: "given", KubeClient: fake.NewClientset()})
		require.NoError(t, err)
		assert.Equal(t, "given", uid)
	})

	t.Run("with the delegation replaced and no client, no cluster is asked", func(t *testing.T) {
		uid, err := clusterUID(replaced)
		require.NoError(t, err)
		assert.Empty(t, uid)
	})

	t.Run("with the delegation, the cluster of the delegation is asked", func(t *testing.T) {
		_, err := clusterUID(Options{})
		require.ErrorContains(t, err, "cluster uid", "outside a cluster there is none to ask")
	})

	t.Run("a server in a cluster does not start without it", func(t *testing.T) {
		service := newFakeService(t)
		o := replaced
		o.Client, o.ClusterID, o.KubeClient = service.client(t), testCluster, fake.NewClientset()
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		o.Listener = listener
		_, err = New(o)
		require.ErrorContains(t, err, "cluster uid")
		require.ErrorContains(t, err, `"get" on that namespace`)
	})
}
