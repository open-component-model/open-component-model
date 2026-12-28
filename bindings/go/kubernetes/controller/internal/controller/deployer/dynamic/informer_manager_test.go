package dynamic

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	configMapGVK = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	secretGVK    = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
)

func TestInformerManagerSharesInformersAcrossParents(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	fake := &fakeCache{informers: map[schema.GroupVersionKind]*fakeInformer{}}
	mgr := &InformerManager{cache: fake, tasks: map[schema.GroupVersionKind]*watchTask{}}

	first, second := parent("a", "deployer"), parent("b", "deployer")
	r.False(mgr.JoinIfActive(first, child(configMapGVK, "a")), "nothing to join before the first register")
	r.NoError(mgr.Register(ctx, first, child(configMapGVK, "a")))
	r.True(mgr.JoinIfActive(second, child(configMapGVK, "b")), "a running informer is joined without a register round trip")
	r.Equal(1, fake.gets[configMapGVK], "the cache runs one informer per GVK, whatever the namespace")

	r.NoError(mgr.Unregister(ctx, first, child(configMapGVK, "a")))
	r.Empty(mgr.ActiveForParent(first))
	r.True(mgr.IsStopped(first, child(configMapGVK, "a")))
	r.False(mgr.IsStopped(second, child(configMapGVK, "b")))
	r.True(mgr.JoinIfActive(second, child(configMapGVK, "b")), "another parent's unregister must not stop a shared informer")
	r.Zero(fake.removes[configMapGVK])

	r.NoError(mgr.Unregister(ctx, second, child(configMapGVK, "b")))
	r.Equal(1, fake.removes[configMapGVK], "the last parent stops the informer")
	r.Empty(mgr.tasks)
}

func TestInformerManagerActiveForParentIsPerInstance(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	mgr := &InformerManager{
		cache: &fakeCache{informers: map[schema.GroupVersionKind]*fakeInformer{}},
		tasks: map[schema.GroupVersionKind]*watchTask{},
	}

	first, second := parent("ns", "first"), parent("ns", "second")
	r.NoError(mgr.Register(ctx, first, child(configMapGVK, "ns")))
	r.NoError(mgr.Register(ctx, second, child(secretGVK, "ns")))

	active := mgr.ActiveForParent(first)
	r.Len(active, 1, "a parent must only see its own watches, not those of every parent of its kind")
	r.Equal(configMapGVK, active[0].GetObjectKind().GroupVersionKind())
}

func parent(namespace, name string) client.Object {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func child(gvk schema.GroupVersionKind, namespace string) client.Object {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(namespace)
	obj.SetName("child")

	return obj
}

func TestInformerManagerLookup(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	held := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ns", Name: "child", UID: "uid", Labels: map[string]string{"part-of": "owner"},
	}}
	key := client.ObjectKeyFromObject(held)
	informer := &fakeInformer{unsynced: true, objects: map[client.ObjectKey]*metav1.PartialObjectMetadata{key: held}}
	fake := &fakeCache{informers: map[schema.GroupVersionKind]*fakeInformer{}}
	mgr := &InformerManager{cache: fake, tasks: map[schema.GroupVersionKind]*watchTask{}}
	deployer := parent("ns", "deployer")

	_, ok := mgr.Lookup(ctx, configMapGVK, key)
	r.False(ok, "no answer without an informer for the kind")

	fake.informers[configMapGVK] = informer
	r.NoError(mgr.Register(ctx, deployer, child(configMapGVK, "ns")))
	_, ok = mgr.Lookup(ctx, configMapGVK, key)
	r.False(ok, "no answer while the informer syncs")
	r.Zero(informer.reads, "a lookup must not read from an informer that has not synced")

	informer.unsynced = false
	obj, ok := mgr.Lookup(ctx, configMapGVK, key)
	r.True(ok)
	r.Equal(types.UID("uid"), obj.GetUID())
	r.Equal("owner", obj.GetLabels()["part-of"])

	_, ok = mgr.Lookup(ctx, configMapGVK, client.ObjectKey{Namespace: "ns", Name: "missing"})
	r.False(ok, "no answer for an object the informer does not hold")

	r.NoError(mgr.Unregister(ctx, deployer, child(configMapGVK, "ns")))
	_, ok = mgr.Lookup(ctx, configMapGVK, key)
	r.False(ok, "no answer once the informer is stopped")
}

// fakeCache keeps one informer per GVK and, like the real cache, serves reads only for the object type the informer
// was started for.
type fakeCache struct {
	cache.Cache
	informers map[schema.GroupVersionKind]*fakeInformer
	types     map[schema.GroupVersionKind]reflect.Type
	gets      map[schema.GroupVersionKind]int
	removes   map[schema.GroupVersionKind]int
	getErr    error
}

func (c *fakeCache) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	gvk := obj.GetObjectKind().GroupVersionKind()
	if c.gets == nil {
		c.gets = map[schema.GroupVersionKind]int{}
		c.types = map[schema.GroupVersionKind]reflect.Type{}
	}
	c.gets[gvk]++
	c.types[gvk] = reflect.TypeOf(obj)
	if _, ok := c.informers[gvk]; !ok {
		c.informers[gvk] = &fakeInformer{}
	}

	return c.informers[gvk], nil
}

func (c *fakeCache) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gvk := obj.GetObjectKind().GroupVersionKind()
	informer, ok := c.informers[gvk]
	if !ok || c.types[gvk] != reflect.TypeOf(obj) {
		return &cache.ErrResourceNotCached{}
	}
	informer.reads++
	held, ok := informer.objects[key]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: gvk.Kind}, key.Name)
	}
	out, ok := obj.(*metav1.PartialObjectMetadata)
	if !ok {
		return fmt.Errorf("unexpected object type %T", obj)
	}
	held.DeepCopyInto(out)

	return nil
}

func (c *fakeCache) RemoveInformer(_ context.Context, obj client.Object) error {
	if c.removes == nil {
		c.removes = map[schema.GroupVersionKind]int{}
	}
	c.removes[obj.GetObjectKind().GroupVersionKind()]++

	return nil
}

type fakeInformer struct {
	cache.Informer
	unsynced bool
	objects  map[client.ObjectKey]*metav1.PartialObjectMetadata
	reads    int
}

func (*fakeInformer) AddEventHandlerWithOptions(toolscache.ResourceEventHandler, toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	return fakeRegistration{}, nil
}

func (*fakeInformer) RemoveEventHandler(toolscache.ResourceEventHandlerRegistration) error {
	return nil
}

func (i *fakeInformer) HasSynced() bool { return !i.unsynced }

type fakeRegistration struct {
	toolscache.ResourceEventHandlerRegistration
}

func (fakeRegistration) HasSynced() bool { return true }

// A deployed object can be a Secret: a failed register must log its GVK and key,
// never its content.
func TestInformerManagerRegisterFailureDoesNotLogTheObject(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"

	logs := make(chan string, 1)
	logger := funcr.New(func(prefix, args string) { logs <- args }, funcr.Options{})
	ctx, cancel := context.WithCancel(logr.NewContext(t.Context(), logger))
	t.Cleanup(cancel)

	mgr := &InformerManager{
		cache:    &fakeCache{informers: map[schema.GroupVersionKind]*fakeInformer{}, getErr: errors.New("informer unavailable")},
		tasks:    map[schema.GroupVersionKind]*watchTask{},
		register: make(chan Event, 1),
	}
	go func() { _ = mgr.work(ctx) }()

	deployed := child(secretGVK, "ns")
	r.NoError(unstructured.SetNestedField(deployed.(*unstructured.Unstructured).Object, secret, "stringData", "password"))
	mgr.register <- Event{Parent: parent("ns", "deployer"), Child: deployed}

	var line string
	select {
	case line = <-logs:
	case <-time.After(10 * time.Second):
		t.Fatal("no log line for the failed register")
	}
	r.Contains(line, "register failed")
	r.Contains(line, `"childGVK"`)
	r.Contains(line, `"name"="child"`)
	r.NotContains(line, secret)
}
