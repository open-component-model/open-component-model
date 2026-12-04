package integration_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/applyset"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/controller/deployer/dynamic"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

const (
	// applyTimeout is how long a single Apply may take. Conflict detection must never wait for an informer.
	applyTimeout = 2 * time.Second

	managedByLabel = "app.kubernetes.io/managed-by"
	// managedBy selects what the drift cache holds, as the deployer reconcilers select their own objects.
	managedBy = "applyset-integration"
)

var configMapGVK = corev1.SchemeGroupVersion.WithKind("ConfigMap")

// Test_Integration_ApplySetConflictDetection covers conflict detection against a real API server with the drift
// detection cache as Config.Members. The cache may lag behind the API server or be unable to watch a kind. Neither
// may let an ApplySet take over another ApplySet's object, keep it from an object that was given up, or block an
// apply.
func Test_Integration_ApplySetConflictDetection(t *testing.T) {
	env := startAPIServer(t)

	t.Run("reads nothing for its own objects once the drift cache holds them", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-steady")
		drift := env.startDriftCache(t, env.cfg)

		result, reads := env.apply(t, deployer, drift, ns, "cm")
		r.NoError(result.Applied[0].Error)
		r.Equal(1, reads, "an object the cache does not hold yet is read live")

		env.watch(t, drift, deployer, ns)
		require.Eventually(t, func() bool {
			_, ok := drift.Lookup(t.Context(), configMapGVK, client.ObjectKey{Namespace: ns, Name: "cm"})
			return ok
		}, waitTimeout, 100*time.Millisecond)

		result, reads = env.apply(t, deployer, drift, ns, "cm")
		r.NoError(result.Applied[0].Error)
		r.Zero(reads, "an object the cache shows as the deployer's own needs no read")
	})

	t.Run("never takes over an object another ApplySet created after the cache last saw the kind", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-race")
		drift := env.startDriftCache(t, env.cfg)
		env.watch(t, drift, deployer, ns)

		other := applyset.ID(newParent(ns, "other"))
		for i := range 10 {
			name := fmt.Sprintf("cm-%d", i)
			env.createMember(t, ns, name, other)

			for _, view := range []applyset.MemberLookup{frozenMembers{}, drift} {
				result, _ := env.apply(t, deployer, view, ns, name)
				r.ErrorIs(result.Applied[0].Error, applyset.ErrApplySetConflict, name)
				r.Equal(other, env.owner(t, ns, name), name)
			}
		}
	})

	t.Run("applies an object as soon as its former ApplySet has deleted it", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-released")
		drift := env.startDriftCache(t, env.cfg)
		env.watch(t, drift, deployer, ns)
		env.createMember(t, ns, "cm", applyset.ID(newParent(ns, "other")))
		lagging := freeze(t, drift, ns, "cm")

		r.NoError(env.admin.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns}}))
		result, _ := env.apply(t, deployer, lagging, ns, "cm")
		r.NoError(result.Applied[0].Error)
		r.Equal(applyset.ID(deployer), env.owner(t, ns, "cm"))
	})

	t.Run("does not wait for a kind the drift cache may not watch", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-unwatchable")
		cfg := rest.CopyConfig(env.cfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: "drift-cache-without-rbac"}
		drift := env.startDriftCache(t, cfg)
		r.NoError(drift.Register(t.Context(), deployer, configMapChild(ns)))
		other := applyset.ID(newParent(ns, "other"))
		env.createMember(t, ns, "taken", other)

		deadline := time.Now().Add(2 * time.Second)
		for i := 0; time.Now().Before(deadline); i++ {
			result, _ := env.apply(t, deployer, drift, ns, "taken", fmt.Sprintf("free-%d", i))
			r.ErrorIs(itemError(result, "taken"), applyset.ErrApplySetConflict)
			r.NoError(itemError(result, fmt.Sprintf("free-%d", i)))
			time.Sleep(250 * time.Millisecond)
		}
		r.Equal(other, env.owner(t, ns, "taken"))
	})

	t.Run("detects conflicts after the drift watch for the kind stopped", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-stopped")
		drift := env.startDriftCache(t, env.cfg)
		env.watch(t, drift, deployer, ns)
		other := applyset.ID(newParent(ns, "other"))
		env.createMember(t, ns, "taken", other)
		freeze(t, drift, ns, "taken")

		r.NoError(drift.Unregister(t.Context(), deployer, configMapChild(ns)))
		_, ok := drift.Lookup(t.Context(), configMapGVK, client.ObjectKey{Namespace: ns, Name: "taken"})
		r.False(ok, "a stopped watch must not answer")

		result, _ := env.apply(t, deployer, drift, ns, "taken")
		r.ErrorIs(result.Applied[0].Error, applyset.ErrApplySetConflict)
	})

	t.Run("never takes over an object recreated after the cache last saw it as its own", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-recreated")
		result, _ := env.apply(t, deployer, nil, ns, "cm")
		r.NoError(result.Applied[0].Error)
		lagging := ownedBy(t, env, deployer, ns, "cm")

		r.NoError(env.admin.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns}}))
		other := applyset.ID(newParent(ns, "other"))
		env.createMember(t, ns, "cm", other)

		result, _ = env.apply(t, deployer, lagging, ns, "cm")
		r.ErrorIs(result.Applied[0].Error, applyset.ErrApplySetConflict)
		r.Equal(other, env.owner(t, ns, "cm"))
	})

	t.Run("recreates its own object deleted after the cache last saw it", func(t *testing.T) {
		r := require.New(t)
		ns, deployer := env.namespace(t, "as-deleted")
		result, _ := env.apply(t, deployer, nil, ns, "cm")
		r.NoError(result.Applied[0].Error)
		lagging := ownedBy(t, env, deployer, ns, "cm")

		r.NoError(env.admin.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: ns}}))

		// A cache that never catches up must not keep the deployer from recreating its object.
		for range 2 {
			result, _ := env.apply(t, deployer, lagging, ns, "cm")
			r.NoError(result.Applied[0].Error)
			r.Equal(applyset.ID(deployer), env.owner(t, ns, "cm"))
		}
	})
}

type apiServer struct {
	cfg    *rest.Config
	admin  client.Client
	scheme *k8sruntime.Scheme
	mapper meta.RESTMapper
}

func startAPIServer(t *testing.T) *apiServer {
	t.Helper()
	r := require.New(t)

	testEnv := test.NewEnvTest()
	cfg, err := testEnv.Start()
	r.NoError(err)
	t.Cleanup(func() { assert.NoError(t, testEnv.Stop()) })

	scheme := k8sruntime.NewScheme()
	r.NoError(clientgoscheme.AddToScheme(scheme))
	r.NoError(v1alpha1.AddToScheme(scheme))
	httpClient, err := rest.HTTPClientFor(cfg)
	r.NoError(err)
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	r.NoError(err)
	admin, err := client.New(cfg, client.Options{Scheme: scheme, Mapper: mapper})
	r.NoError(err)

	return &apiServer{cfg: cfg, admin: admin, scheme: scheme, mapper: mapper}
}

// namespace creates a namespace and a NamespacedDeployer whose service account may list, create and patch
// ConfigMaps there and nothing else.
func (s *apiServer) namespace(t *testing.T, name string) (string, *v1alpha1.NamespacedDeployer) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()

	r.NoError(s.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	const sa = "deployer"
	r.NoError(s.admin.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: name}}))
	r.NoError(s.admin.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: name},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"list", "create", "patch"}}},
	}))
	r.NoError(s.admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: sa},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa, Namespace: name}},
	}))

	deployer := newParent(name, "deployer")
	deployer.Spec.ServiceAccountName = sa

	return name, deployer
}

// startDriftCache runs a drift detection informer manager reading as cfg until the test ends, set up as the deployer
// reconcilers set up theirs. It builds its HTTP client from cfg, so that cfg.Impersonate applies.
func (s *apiServer) startDriftCache(t *testing.T, cfg *rest.Config) *dynamic.InformerManager {
	t.Helper()
	drift, _ := s.startDriftWatch(t, cfg)

	return drift
}

// startDriftWatch starts a drift detection informer manager as startDriftCache does and returns the queue its handler
// enqueues the changed objects to.
func (s *apiServer) startDriftWatch(t *testing.T, cfg *rest.Config) (*dynamic.InformerManager, workqueue.TypedRateLimitingInterface[ctrl.Request]) {
	t.Helper()
	r := require.New(t)

	selector, err := labels.Parse(managedByLabel + "=" + managedBy)
	r.NoError(err)
	httpClient, err := rest.HTTPClientFor(cfg)
	r.NoError(err)
	drift, err := dynamic.NewInformerManager(&dynamic.Options{
		Config:               cfg,
		HTTPClient:           httpClient,
		RESTMapper:           s.mapper,
		Handler:              &handler.EnqueueRequestForObject{},
		DefaultLabelSelector: selector,
		MetricsLabel:         "applyset-integration",
	})
	r.NoError(err)
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	r.NoError(drift.SetQueue(queue))

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- drift.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})

	return drift, queue
}

// watch starts the drift watch on ConfigMaps for deployer, as a reconcile does after its first apply, and waits for
// it to sync.
func (s *apiServer) watch(t *testing.T, drift *dynamic.InformerManager, deployer *v1alpha1.NamespacedDeployer, ns string) {
	t.Helper()
	require.NoError(t, drift.Register(t.Context(), deployer, configMapChild(ns)))
	require.Eventually(t, func() bool {
		return drift.JoinIfActive(deployer, configMapChild(ns))
	}, waitTimeout, 100*time.Millisecond, "the drift watch must sync ConfigMaps")
}

// apply applies ConfigMaps as the deployer's service account, the way a NamespacedDeployer does, and fails the test
// if conflict detection takes longer than applyTimeout. It returns how often conflict detection read live.
func (s *apiServer) apply(t *testing.T, deployer *v1alpha1.NamespacedDeployer, members applyset.MemberLookup, ns string, names ...string) (*applyset.ApplyResult, int) {
	t.Helper()
	r := require.New(t)

	cfg := rest.CopyConfig(s.cfg)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", ns, deployer.Spec.ServiceAccountName),
	}
	impersonated, err := client.New(cfg, client.Options{Scheme: s.scheme, Mapper: s.mapper})
	r.NoError(err)
	reader := &countingReader{Reader: impersonated}

	resources := make([]applyset.Resource, 0, len(names))
	for _, name := range names {
		resources = append(resources, applyset.Resource{ID: name, Object: &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"labels":    map[string]any{managedByLabel: managedBy},
			},
		}}})
	}

	set := applyset.New(applyset.Config{
		Client:          impersonated,
		Reader:          reader,
		Members:         members,
		RESTMapper:      s.mapper,
		Log:             zap.New(zap.WriteTo(t.Output())),
		ParentNamespace: ns,
	}, deployer)

	ctx, cancel := context.WithTimeout(t.Context(), applyTimeout)
	defer cancel()
	start := time.Now()
	result, err := set.Apply(ctx, resources, applyset.ApplyMode{})
	r.NoError(err)
	r.Less(time.Since(start), applyTimeout)
	r.Len(result.Applied, len(names))

	return result, int(reader.lists.Load())
}

// createMember creates a ConfigMap as a member of another deployer's ApplySet.
func (s *apiServer) createMember(t *testing.T, ns, name, owner string) {
	t.Helper()
	require.NoError(t, s.admin.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: ns,
		Labels:    map[string]string{applyset.ApplysetPartOfLabel: owner, managedByLabel: managedBy},
	}}))
}

func (s *apiServer) owner(t *testing.T, ns, name string) string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	require.NoError(t, s.admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, cm))

	return cm.GetLabels()[applyset.ApplysetPartOfLabel]
}

func newParent(ns, name string) *v1alpha1.NamespacedDeployer {
	parent := &v1alpha1.NamespacedDeployer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	parent.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind(v1alpha1.KindNamespacedDeployer))

	return parent
}

// configMapChild stands for the ConfigMaps a deployer applies in ns, as the drift watch registers them by kind.
func configMapChild(ns string) client.Object {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(configMapGVK)
	obj.SetNamespace(ns)
	obj.SetName("child")

	return obj
}

// frozenMembers answers with what a cache held at one moment, as a cache whose watch lags behind the API server
// does. A real watch delivers too fast to test that lag reliably.
type frozenMembers map[client.ObjectKey]metav1.PartialObjectMetadata

// freeze waits for the drift cache to hold the object and returns what it holds then.
func freeze(t *testing.T, drift *dynamic.InformerManager, ns, name string) frozenMembers {
	t.Helper()
	key := client.ObjectKey{Namespace: ns, Name: name}
	var held metav1.Object
	require.Eventually(t, func() bool {
		var ok bool
		held, ok = drift.Lookup(t.Context(), configMapGVK, key)
		return ok
	}, waitTimeout, 100*time.Millisecond, "the drift cache must hold %s", key)

	return frozenMembers{key: *held.(*metav1.PartialObjectMetadata).DeepCopy()} //nolint:forcetypeassert // Lookup returns PartialObjectMetadata
}

// ownedBy returns a cache view that holds the live object as a member of deployer's ApplySet, as the cache did
// before the object changed.
func ownedBy(t *testing.T, env *apiServer, deployer *v1alpha1.NamespacedDeployer, ns, name string) frozenMembers {
	t.Helper()
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(configMapGVK)
	require.NoError(t, env.admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, live))
	require.Equal(t, applyset.ID(deployer), live.GetLabels()[applyset.ApplysetPartOfLabel])

	return frozenMembers{client.ObjectKeyFromObject(live): *live}
}

func (f frozenMembers) Lookup(_ context.Context, gvk schema.GroupVersionKind, key client.ObjectKey) (metav1.Object, bool) {
	held, ok := f[key]
	if !ok || gvk != configMapGVK {
		return nil, false
	}

	return held.DeepCopy(), true
}

// countingReader counts the reads conflict detection makes.
type countingReader struct {
	client.Reader
	lists atomic.Int32
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists.Add(1)

	return c.Reader.List(ctx, list, opts...)
}

func itemError(result *applyset.ApplyResult, id string) error {
	for _, item := range result.Applied {
		if item.ID == id {
			return item.Error
		}
	}

	return fmt.Errorf("no result for %s", id)
}
