package applyset

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// testParent is a minimal implementation of the parent interface for testing.
type testParent struct {
	metav1.ObjectMeta
	gvk schema.GroupVersionKind
}

func (p *testParent) GroupVersionKind() schema.GroupVersionKind {
	return p.gvk
}

func (p *testParent) SetGroupVersionKind(gvk schema.GroupVersionKind) {
	p.gvk = gvk
}

func newTestParent(gvk schema.GroupVersionKind) *testParent {
	return &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       types.UID("test-parent-uid"),
		},
		gvk: gvk,
	}
}

func newTestRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "", Version: "v1"},
		{Group: "apps", Version: "v1"},
	})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	return mapper
}

func newConfigMap(name, namespace string) *unstructured.Unstructured {
	cm := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}
	cm.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"})
	return cm
}

func newSecret(name, namespace string) *unstructured.Unstructured {
	secret := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
			"stringData": map[string]interface{}{
				"password": "secret",
			},
		},
	}
	secret.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"})
	return secret
}

func newNamespace(name string) *unstructured.Unstructured {
	ns := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]interface{}{
				"name": name,
			},
		},
	}
	ns.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"})
	return ns
}

// newFakeClient creates a controller-runtime fake client with the given objects.
// The fake client automatically handles Server-Side Apply (SSA).
func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	builder := withNameIndex(fake.NewClientBuilder().WithScheme(scheme))
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return builder.Build()
}

// withNameIndex lets the fake client serve the metadata.name field selector conflict detection reads with, which
// the API server supports for every kind.
func withNameIndex(builder *fake.ClientBuilder) *fake.ClientBuilder {
	name := func(obj client.Object) []string { return []string{obj.GetName()} }
	for _, obj := range []client.Object{&corev1.ConfigMap{}, &corev1.Secret{}, &corev1.Namespace{}} {
		builder = builder.WithIndex(obj, "metadata.name", name)
	}

	return builder
}

func TestApply_BasicSSA(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()
	parent := newTestParent(schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	})

	tests := map[string]struct {
		resources    []Resource
		wantApplied  int
		wantNoErrors bool
	}{
		"single resource": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			},
			wantApplied:  1,
			wantNoErrors: true,
		},
		"multiple resources": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
				{ID: "cm2", Object: newConfigMap("cm2", "default")},
			},
			wantApplied:  2,
			wantNoErrors: true,
		},
		"skip apply resource excluded": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
				{ID: "cm2", Object: newConfigMap("cm2", "default"), SkipApply: true},
			},
			wantApplied:  1,
			wantNoErrors: true,
		},
		"all skip apply": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default"), SkipApply: true},
			},
			wantApplied:  0,
			wantNoErrors: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := newFakeClient()

			applier := New(Config{
				Client:          fakeClient,
				Reader:          fakeClient,
				RESTMapper:      mapper,
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)

			result, err := applier.Apply(ctx, tt.resources, ApplyMode{})
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}

			if len(result.Applied) != tt.wantApplied {
				t.Errorf("Apply() applied %d resources, want %d", len(result.Applied), tt.wantApplied)
			}

			if tt.wantNoErrors && result.Errors() != nil {
				t.Errorf("Apply() had errors: %v", result.Errors())
			}
		})
	}
}

func TestApply_MembershipLabels(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()
	parent := newTestParent(schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	})
	fakeClient := newFakeClient()

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
	}

	result, err := applier.Apply(ctx, resources, ApplyMode{})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	if len(result.Applied) != 1 {
		t.Fatalf("Apply() applied %d resources, want 1", len(result.Applied))
	}

	item := result.Applied[0]
	if item.Error != nil {
		t.Fatalf("Apply() item error = %v", item.Error)
	}

	if item.Observed == nil {
		t.Fatal("Apply() returned nil Observed")
	}

	// Check that the applied object has the membership label
	labels := item.Observed.GetLabels()
	expectedID := ID(parent)
	if got := labels[ApplysetPartOfLabel]; got != expectedID {
		t.Errorf("Applied object label %s = %q, want %q", ApplysetPartOfLabel, got, expectedID)
	}
}

func TestApply_ChangeDetection(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()
	parent := newTestParent(schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	})

	tests := map[string]struct {
		currentRevision string
		wantChanged     bool
	}{
		"no current revision - always changed": {
			currentRevision: "",
			wantChanged:     true,
		},
		"different revision - changed": {
			currentRevision: "old-rv",
			wantChanged:     true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := newFakeClient()

			applier := New(Config{
				Client:          fakeClient,
				Reader:          fakeClient,
				RESTMapper:      mapper,
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)

			resources := []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default"), CurrentRevision: tt.currentRevision},
			}

			result, err := applier.Apply(ctx, resources, ApplyMode{})
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}

			if len(result.Applied) != 1 {
				t.Fatalf("Apply() applied %d resources, want 1", len(result.Applied))
			}

			if result.Applied[0].Changed != tt.wantChanged {
				t.Errorf("Apply().Applied[0].Changed = %v, want %v", result.Applied[0].Changed, tt.wantChanged)
			}
		})
	}
}

func TestPrune(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()

	// Create parent with annotations (required for prune scope)
	parent := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       types.UID("test-parent-uid"),
			Annotations: map[string]string{
				ApplySetGKsAnnotation:                  "ConfigMap",
				ApplySetAdditionalNamespacesAnnotation: "default",
			},
		},
		gvk: schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"},
	}
	applySetID := ID(parent)

	// Create an orphan ConfigMap with the applyset label
	orphan := newConfigMap("orphan-cm", "default")
	orphan.SetLabels(map[string]string{
		ApplysetPartOfLabel: applySetID,
	})
	orphan.SetUID(types.UID("orphan-uid"))

	tests := map[string]struct {
		existingObjs []client.Object
		resources    []Resource
		callPrune    bool
		wantPruned   int
	}{
		"orphan gets pruned": {
			existingObjs: []client.Object{orphan},
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			},
			callPrune:  true,
			wantPruned: 1,
		},
		"prune not called": {
			existingObjs: []client.Object{orphan},
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			},
			callPrune:  false,
			wantPruned: 0,
		},
		"no orphans": {
			existingObjs: []client.Object{},
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			},
			callPrune:  true,
			wantPruned: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := newFakeClient(tt.existingObjs...)

			applier := New(Config{
				Client:          fakeClient,
				Reader:          fakeClient,
				RESTMapper:      mapper,
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)

			result, err := applier.Apply(ctx, tt.resources, ApplyMode{})
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}

			if !tt.callPrune {
				return
			}

			projectMeta, err := applier.Project(tt.resources)
			if err != nil {
				t.Fatalf("Project() error = %v", err)
			}
			pruneResult, err := applier.Prune(ctx, PruneOptions{
				KeepUIDs: result.ObservedUIDs(),
				Scope:    projectMeta.PruneScope(),
			})
			if err != nil {
				t.Fatalf("Prune() error = %v", err)
			}

			if len(pruneResult.Pruned) != tt.wantPruned {
				t.Errorf("Prune() pruned %d resources, want %d", len(pruneResult.Pruned), tt.wantPruned)
			}
		})
	}
}

func TestProject(t *testing.T) {
	mapper := newTestRESTMapper()
	parent := newTestParent(schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	})
	fakeClient := newFakeClient()

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	tests := map[string]struct {
		resources   []Resource
		wantGKCount int
		wantNSCount int // AdditionalNamespaces excludes parent namespace
		wantHasGK   schema.GroupKind
		wantHasNS   string // empty means no additional namespaces expected
	}{
		"single configmap in parent namespace": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			},
			wantGKCount: 1,
			wantNSCount: 0, // parent ns excluded
			wantHasGK:   schema.GroupKind{Group: "", Kind: "ConfigMap"},
			wantHasNS:   "",
		},
		"multiple types in parent namespace": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
				{ID: "secret1", Object: newSecret("secret1", "default")},
			},
			wantGKCount: 2,
			wantNSCount: 0, // parent ns excluded
			wantHasGK:   schema.GroupKind{Group: "", Kind: "Secret"},
			wantHasNS:   "",
		},
		"resources in additional namespace": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
				{ID: "cm2", Object: newConfigMap("cm2", "other-ns")},
			},
			wantGKCount: 1,
			wantNSCount: 1, // only other-ns, parent excluded
			wantHasGK:   schema.GroupKind{Group: "", Kind: "ConfigMap"},
			wantHasNS:   "other-ns",
		},
		"skip apply excluded": {
			resources: []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
				{ID: "cm2", Object: newConfigMap("cm2", "other-ns"), SkipApply: true},
			},
			wantGKCount: 1,
			wantNSCount: 0, // skipped resource ns not counted, parent ns excluded
			wantHasGK:   schema.GroupKind{Group: "", Kind: "ConfigMap"},
			wantHasNS:   "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			metadata, err := applier.Project(tt.resources)
			if err != nil {
				t.Fatalf("Project() error = %v", err)
			}

			if metadata.GroupKinds.Len() != tt.wantGKCount {
				t.Errorf("Project().GroupKinds has %d items, want %d", metadata.GroupKinds.Len(), tt.wantGKCount)
			}

			if !metadata.GroupKinds.Has(tt.wantHasGK) {
				t.Errorf("Project().GroupKinds missing %v", tt.wantHasGK)
			}

			if metadata.AdditionalNamespaces.Len() != tt.wantNSCount {
				t.Errorf("Project().AdditionalNamespaces has %d items, want %d", metadata.AdditionalNamespaces.Len(), tt.wantNSCount)
			}

			if tt.wantHasNS != "" && !metadata.AdditionalNamespaces.Has(tt.wantHasNS) {
				t.Errorf("Project().AdditionalNamespaces missing %q", tt.wantHasNS)
			}

			expectedID := ID(parent)
			if metadata.ID != expectedID {
				t.Errorf("Project().ID = %q, want %q", metadata.ID, expectedID)
			}
		})
	}
}

func TestPrune_ParentAnnotationsContributeToPruneScope(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()

	// Create parent with existing annotations from a previous reconcile
	parent := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       types.UID("test-parent-uid"),
			Annotations: map[string]string{
				ApplySetGKsAnnotation:                  "ConfigMap,Secret",
				ApplySetAdditionalNamespacesAnnotation: "default,old-ns",
			},
		},
		gvk: schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"},
	}
	applySetID := ID(parent)

	// Create an orphan Secret in old-ns
	orphanSecret := newSecret("orphan-secret", "old-ns")
	orphanSecret.SetLabels(map[string]string{
		ApplysetPartOfLabel: applySetID,
	})
	orphanSecret.SetUID(types.UID("orphan-secret-uid"))

	fakeClient := newFakeClient(orphanSecret)

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	// Current reconcile only has ConfigMap in default namespace
	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
	}

	// Apply first to get UIDs
	result, err := applier.Apply(ctx, resources, ApplyMode{})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	// Prune with scope from Project()
	projectMeta, err := applier.Project(resources)
	if err != nil {
		t.Fatalf("Project() error = %v", err)
	}
	pruneResult, err := applier.Prune(ctx, PruneOptions{
		KeepUIDs: result.ObservedUIDs(),
		Scope:    projectMeta.PruneScope(),
	})
	if err != nil {
		t.Fatalf("Prune() error = %v", err)
	}

	// The orphan Secret should be pruned
	if len(pruneResult.Pruned) != 1 {
		t.Errorf("Prune() pruned %d resources, want 1", len(pruneResult.Pruned))
	}
}

func TestProject_ReturnsUnionMetadata(t *testing.T) {
	mapper := newTestRESTMapper()

	// Parent with existing annotations (memory from previous reconcile that had Secret)
	parent := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       types.UID("test-parent-uid"),
			Annotations: map[string]string{
				ApplySetGKsAnnotation:                  "ConfigMap,Secret",
				ApplySetAdditionalNamespacesAnnotation: "default,old-ns",
			},
		},
		gvk: schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"},
	}

	fakeClient := newFakeClient()

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	// Current batch only has ConfigMap
	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
	}

	// Project() returns union of batch + parent memory
	unionMeta, err := applier.Project(resources)
	if err != nil {
		t.Fatalf("Project() error = %v", err)
	}
	if unionMeta.GroupKinds.Len() != 2 {
		t.Errorf("Project() unionMeta.GroupKinds has %d items, want 2 (ConfigMap from batch + Secret from parent)", unionMeta.GroupKinds.Len())
	}
	if !unionMeta.GroupKinds.Has(schema.GroupKind{Kind: "ConfigMap"}) {
		t.Error("unionMeta.GroupKinds should have ConfigMap (from current batch)")
	}
	if !unionMeta.GroupKinds.Has(schema.GroupKind{Kind: "Secret"}) {
		t.Error("unionMeta.GroupKinds should have Secret (from parent memory)")
	}

	// PruneScope includes both GKs so prune can find orphaned Secrets
	scope := unionMeta.PruneScope()
	if !scope.GroupKinds.Has(schema.GroupKind{Kind: "Secret"}) {
		t.Error("PruneScope should include Secret from parent memory to find orphans")
	}

	// PruneScope includes namespaces from parent annotation so prune searches old-ns
	if !scope.Namespaces.Has("old-ns") {
		t.Errorf("PruneScope.Namespaces should include old-ns from parent memory, got %v", scope.Namespaces.UnsortedList())
	}
}

func TestPrune_ClusterScopedResource(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()
	parent := newTestParent(schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	})
	applySetID := ID(parent)

	orphanNS := newNamespace("orphan-ns")
	orphanNS.SetLabels(map[string]string{
		ApplysetPartOfLabel: applySetID,
	})
	orphanNS.SetUID("orphan-ns-uid")

	fakeClient := newFakeClient(orphanNS)

	parentWithAnnotations := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       types.UID("test-parent-uid"),
			Annotations: map[string]string{
				ApplySetGKsAnnotation:                  "ConfigMap,Namespace",
				ApplySetAdditionalNamespacesAnnotation: "default",
			},
		},
		gvk: schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"},
	}

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parentWithAnnotations)

	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
	}

	result, err := applier.Apply(ctx, resources, ApplyMode{})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	projectMeta, err := applier.Project(resources)
	if err != nil {
		t.Fatalf("Project() error = %v", err)
	}
	pruneResult, err := applier.Prune(ctx, PruneOptions{
		KeepUIDs: result.ObservedUIDs(),
		Scope:    projectMeta.PruneScope(),
	})
	if err != nil {
		t.Fatalf("Prune() error = %v", err)
	}

	if len(pruneResult.Pruned) != 1 {
		t.Errorf("Prune() pruned %d resources, want 1", len(pruneResult.Pruned))
	}
}

// mockParent implements metav1.Object and schema.ObjectKind for testing ID().
type mockParent struct {
	name      string
	namespace string
	gvk       schema.GroupVersionKind
}

func (m *mockParent) GetName() string                           { return m.name }
func (m *mockParent) GetNamespace() string                      { return m.namespace }
func (m *mockParent) GroupVersionKind() schema.GroupVersionKind { return m.gvk }
func (m *mockParent) SetGroupVersionKind(gvk schema.GroupVersionKind) {
	m.gvk = gvk
}

// Implement remaining metav1.Object methods
func (m *mockParent) GetGenerateName() string                       { return "" }
func (m *mockParent) SetGenerateName(name string)                   {}
func (m *mockParent) GetUID() types.UID                             { return "" }
func (m *mockParent) SetUID(uid types.UID)                          {}
func (m *mockParent) GetResourceVersion() string                    { return "" }
func (m *mockParent) SetResourceVersion(version string)             {}
func (m *mockParent) GetGeneration() int64                          { return 0 }
func (m *mockParent) SetGeneration(generation int64)                {}
func (m *mockParent) GetSelfLink() string                           { return "" }
func (m *mockParent) SetSelfLink(selfLink string)                   {}
func (m *mockParent) GetCreationTimestamp() metav1.Time             { return metav1.Time{} }
func (m *mockParent) SetCreationTimestamp(timestamp metav1.Time)    {}
func (m *mockParent) GetDeletionTimestamp() *metav1.Time            { return nil }
func (m *mockParent) SetDeletionTimestamp(timestamp *metav1.Time)   {}
func (m *mockParent) GetDeletionGracePeriodSeconds() *int64         { return nil }
func (m *mockParent) SetDeletionGracePeriodSeconds(s *int64)        {}
func (m *mockParent) GetLabels() map[string]string                  { return nil }
func (m *mockParent) SetLabels(labels map[string]string)            {}
func (m *mockParent) GetAnnotations() map[string]string             { return nil }
func (m *mockParent) SetAnnotations(annotations map[string]string)  {}
func (m *mockParent) GetFinalizers() []string                       { return nil }
func (m *mockParent) SetFinalizers(finalizers []string)             {}
func (m *mockParent) GetOwnerReferences() []metav1.OwnerReference   { return nil }
func (m *mockParent) SetOwnerReferences(r []metav1.OwnerReference)  {}
func (m *mockParent) GetManagedFields() []metav1.ManagedFieldsEntry { return nil }
func (m *mockParent) SetManagedFields(m2 []metav1.ManagedFieldsEntry) {
}
func (m *mockParent) SetName(name string)           { m.name = name }
func (m *mockParent) SetNamespace(namespace string) { m.namespace = namespace }

var applySetIDPattern = regexp.MustCompile(`^applyset-[A-Za-z0-9_-]+-v1$`)

func TestID(t *testing.T) {
	tests := map[string]struct {
		name      string
		namespace string
		kind      string
		group     string
	}{
		"basic namespaced resource": {
			name:      "myapp",
			namespace: "default",
			kind:      "MyKind",
			group:     "delivery.ocm.software",
		},
		"cluster-scoped resource": {
			name:      "myapp",
			namespace: "",
			kind:      "MyKind",
			group:     "delivery.ocm.software",
		},
		"core group": {
			name:      "myapp",
			namespace: "default",
			kind:      "ConfigMap",
			group:     "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			parent := &mockParent{
				name:      tt.name,
				namespace: tt.namespace,
				gvk:       schema.GroupVersionKind{Group: tt.group, Version: "v1", Kind: tt.kind},
			}

			got := ID(parent)

			if !applySetIDPattern.MatchString(got) {
				t.Errorf("ID() = %q does not match pattern %q", got, applySetIDPattern.String())
			}
		})
	}
}

func TestID_Deterministic(t *testing.T) {
	parent := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}

	id1 := ID(parent)
	id2 := ID(parent)

	if id1 != id2 {
		t.Errorf("ID() not deterministic: got %q and %q for same input", id1, id2)
	}
}

func TestID_DifferentNames(t *testing.T) {
	parent1 := &mockParent{
		name:      "app1",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}
	parent2 := &mockParent{
		name:      "app2",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}

	id1 := ID(parent1)
	id2 := ID(parent2)

	if id1 == id2 {
		t.Errorf("Different names should produce different IDs: both got %q", id1)
	}
}

func TestID_DifferentNamespaces(t *testing.T) {
	parent1 := &mockParent{
		name:      "myapp",
		namespace: "ns1",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}
	parent2 := &mockParent{
		name:      "myapp",
		namespace: "ns2",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}

	id1 := ID(parent1)
	id2 := ID(parent2)

	if id1 == id2 {
		t.Errorf("Different namespaces should produce different IDs: both got %q", id1)
	}
}

func TestID_DifferentKinds(t *testing.T) {
	parent1 := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "Kind1"},
	}
	parent2 := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "Kind2"},
	}

	id1 := ID(parent1)
	id2 := ID(parent2)

	if id1 == id2 {
		t.Errorf("Different kinds should produce different IDs: both got %q", id1)
	}
}

func TestID_DifferentGroups(t *testing.T) {
	parent1 := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "group1.io", Version: "v1", Kind: "MyKind"},
	}
	parent2 := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "group2.io", Version: "v1", Kind: "MyKind"},
	}

	id1 := ID(parent1)
	id2 := ID(parent2)

	if id1 == id2 {
		t.Errorf("Different groups should produce different IDs: both got %q", id1)
	}
}

func TestID_ClusterVsNamespacedDiffer(t *testing.T) {
	clustered := &mockParent{
		name:      "myapp",
		namespace: "",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}
	namespaced := &mockParent{
		name:      "myapp",
		namespace: "default",
		gvk:       schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1", Kind: "MyKind"},
	}

	idCluster := ID(clustered)
	idNamespaced := ID(namespaced)

	if idCluster == idNamespaced {
		t.Errorf("Cluster-scoped and namespaced resources should have different IDs: both got %q", idCluster)
	}
}

func TestMetadata_GroupKindsString(t *testing.T) {
	tests := map[string]struct {
		gks  sets.Set[schema.GroupKind]
		want string
	}{
		"single core resource": {
			gks:  sets.New(schema.GroupKind{Group: "", Kind: "ConfigMap"}),
			want: "ConfigMap",
		},
		"single apps resource": {
			gks:  sets.New(schema.GroupKind{Group: "apps", Kind: "Deployment"}),
			want: "Deployment.apps",
		},
		"multiple sorted": {
			gks: sets.New(
				schema.GroupKind{Group: "", Kind: "Secret"},
				schema.GroupKind{Group: "apps", Kind: "Deployment"},
				schema.GroupKind{Group: "", Kind: "ConfigMap"},
			),
			want: "ConfigMap,Deployment.apps,Secret",
		},
		"empty set": {
			gks:  sets.New[schema.GroupKind](),
			want: "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m := Metadata{GroupKinds: tt.gks}
			got := m.GroupKindsString()
			if got != tt.want {
				t.Errorf("GroupKindsString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMetadata_NamespacesString(t *testing.T) {
	tests := map[string]struct {
		namespaces sets.Set[string]
		want       string
	}{
		"single namespace": {
			namespaces: sets.New("default"),
			want:       "default",
		},
		"multiple sorted": {
			namespaces: sets.New("kube-system", "default", "ns1"),
			want:       "default,kube-system,ns1",
		},
		"empty set": {
			namespaces: sets.New[string](),
			want:       "",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m := Metadata{AdditionalNamespaces: tt.namespaces}
			got := m.NamespacesString()
			if got != tt.want {
				t.Errorf("NamespacesString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMetadata_Labels(t *testing.T) {
	m := Metadata{ID: "applyset-abc123-v1"}
	labels := m.Labels()

	if len(labels) != 1 {
		t.Errorf("Labels() returned %d labels, want 1", len(labels))
	}

	if got := labels[ApplySetParentIDLabel]; got != "applyset-abc123-v1" {
		t.Errorf("Labels()[%s] = %q, want %q", ApplySetParentIDLabel, got, "applyset-abc123-v1")
	}
}

func TestMetadata_Annotations(t *testing.T) {
	m := Metadata{
		ID:                   "applyset-abc123-v1",
		Tooling:              "delivery.ocm.software/v1.0.0",
		GroupKinds:           sets.New(schema.GroupKind{Kind: "ConfigMap"}),
		AdditionalNamespaces: sets.New("default"),
	}

	annotations := m.Annotations()

	if len(annotations) != 3 {
		t.Errorf("Annotations() returned %d annotations, want 3", len(annotations))
	}

	if got := annotations[ApplySetToolingAnnotation]; got != "delivery.ocm.software/v1.0.0" {
		t.Errorf("Annotations()[%s] = %q, want %q", ApplySetToolingAnnotation, got, "delivery.ocm.software/v1.0.0")
	}

	if got := annotations[ApplySetGKsAnnotation]; got != "ConfigMap" {
		t.Errorf("Annotations()[%s] = %q, want %q", ApplySetGKsAnnotation, got, "ConfigMap")
	}

	if got := annotations[ApplySetAdditionalNamespacesAnnotation]; got != "default" {
		t.Errorf("Annotations()[%s] = %q, want %q", ApplySetAdditionalNamespacesAnnotation, got, "default")
	}
}

func TestApply_ConflictDetection(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()

	parentGVK := schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	}

	parentA := newTestParent(parentGVK)
	applySetIDA := ID(parentA)

	parentB := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-instance",
			Namespace: "default",
			UID:       types.UID("other-parent-uid"),
		},
		gvk: parentGVK,
	}
	applySetIDB := ID(parentB)

	tests := map[string]struct {
		existingObjs []client.Object
		wantConflict bool
	}{
		"conflict: live object owned by different applyset": {
			existingObjs: func() []client.Object {
				cm := newConfigMap("cm1", "default")
				cm.SetLabels(map[string]string{ApplysetPartOfLabel: applySetIDB})
				cm.SetUID(types.UID("existing-uid"))
				return []client.Object{cm}
			}(),
			wantConflict: true,
		},
		"no conflict: live object owned by same applyset": {
			existingObjs: func() []client.Object {
				cm := newConfigMap("cm1", "default")
				cm.SetLabels(map[string]string{ApplysetPartOfLabel: applySetIDA})
				cm.SetUID(types.UID("existing-uid"))
				return []client.Object{cm}
			}(),
			wantConflict: false,
		},
		"no conflict: object does not exist yet": {
			existingObjs: nil,
			wantConflict: false,
		},
		"no conflict: live object has no part-of label": {
			existingObjs: func() []client.Object {
				cm := newConfigMap("cm1", "default")
				cm.SetUID(types.UID("existing-uid"))
				return []client.Object{cm}
			}(),
			wantConflict: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := newFakeClient(tt.existingObjs...)

			applier := New(Config{
				Client:          fakeClient,
				Reader:          fakeClient,
				RESTMapper:      mapper,
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parentA)

			resources := []Resource{
				{ID: "cm1", Object: newConfigMap("cm1", "default")},
			}

			result, err := applier.Apply(ctx, resources, ApplyMode{})
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}

			if len(result.Applied) != 1 {
				t.Fatalf("Apply() applied %d resources, want 1", len(result.Applied))
			}

			item := result.Applied[0]

			if tt.wantConflict {
				if item.Error == nil {
					t.Fatal("Apply() expected conflict error, got nil")
				}
				if !errors.Is(item.Error, ErrApplySetConflict) {
					t.Errorf("Apply() error = %v, want ErrApplySetConflict", item.Error)
				}
				var conflictErr *ApplySetConflictError
				if !errors.As(item.Error, &conflictErr) {
					t.Fatalf("Apply() error is not *ApplySetConflictError: %T", item.Error)
				}
				if conflictErr.CurrentApplySetID != applySetIDB {
					t.Errorf("CurrentApplySetID = %q, want %q", conflictErr.CurrentApplySetID, applySetIDB)
				}
				if conflictErr.DesiredApplySetID != applySetIDA {
					t.Errorf("DesiredApplySetID = %q, want %q", conflictErr.DesiredApplySetID, applySetIDA)
				}

				// Verify the live object was not mutated - the early return
				// should have prevented SSA from overwriting the label.
				liveObj := &unstructured.Unstructured{}
				liveObj.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
				err := fakeClient.Get(ctx, client.ObjectKey{Name: "cm1", Namespace: "default"}, liveObj)
				if err != nil {
					t.Fatalf("failed to get live object after conflict: %v", err)
				}
				if got := liveObj.GetLabels()[ApplysetPartOfLabel]; got != applySetIDB {
					t.Errorf("live object label was mutated: got %q, want %q (original owner)", got, applySetIDB)
				}
			} else {
				if item.Error != nil {
					t.Errorf("Apply() unexpected error: %v", item.Error)
				}
			}
		})
	}
}

// TestApply_ConflictDetection_ListFailure verifies that a LIST error during
// batch conflict detection (e.g. network failure, RBAC denial) is surfaced
// as a top-level Apply error instead of silently skipping the conflict check.
func TestApply_ConflictDetection_ListFailure(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()

	parentGVK := schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	}
	parent := newTestParent(parentGVK)

	listErr := fmt.Errorf("simulated API server error")

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				return listErr
			},
		}).
		Build()

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
	}

	_, err := applier.Apply(ctx, resources, ApplyMode{})
	if err == nil {
		t.Fatal("Apply() expected error from failed LIST, got nil")
	}
	if !errors.Is(err, listErr) {
		t.Errorf("Apply() error = %v, want wrapped %v", err, listErr)
	}
}

// TestApply_ConflictDetection_MultiGVK verifies that batch conflict detection
// works across multiple GVKs: a ConfigMap owned by another ApplySet should
// conflict, while a Secret with no prior owner should apply successfully.
func TestApply_ConflictDetection_MultiGVK(t *testing.T) {
	ctx := context.Background()
	mapper := newTestRESTMapper()

	parentGVK := schema.GroupVersionKind{
		Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind",
	}

	parentA := newTestParent(parentGVK)
	applySetIDA := ID(parentA)

	parentB := &testParent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-instance",
			Namespace: "default",
			UID:       types.UID("other-parent-uid"),
		},
		gvk: parentGVK,
	}
	applySetIDB := ID(parentB)

	// Existing ConfigMap owned by a different ApplySet (should conflict)
	existingCM := newConfigMap("cm1", "default")
	existingCM.SetLabels(map[string]string{ApplysetPartOfLabel: applySetIDB})
	existingCM.SetUID(types.UID("existing-cm-uid"))

	// No existing Secret (should apply without conflict)
	fakeClient := newFakeClient(existingCM)

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      mapper,
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parentA)

	resources := []Resource{
		{ID: "cm1", Object: newConfigMap("cm1", "default")},
		{ID: "secret1", Object: newSecret("secret1", "default")},
	}

	result, err := applier.Apply(ctx, resources, ApplyMode{})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	if len(result.Applied) != 2 {
		t.Fatalf("Apply() applied %d resources, want 2", len(result.Applied))
	}

	byID := result.ByID()

	// ConfigMap should have a conflict error
	cmItem := byID["cm1"]
	if cmItem.Error == nil {
		t.Fatal("expected conflict error for cm1, got nil")
	}
	var conflictErr *ApplySetConflictError
	if !errors.As(cmItem.Error, &conflictErr) {
		t.Fatalf("cm1 error is not *ApplySetConflictError: %T", cmItem.Error)
	}
	if conflictErr.CurrentApplySetID != applySetIDB {
		t.Errorf("CurrentApplySetID = %q, want %q", conflictErr.CurrentApplySetID, applySetIDB)
	}
	if conflictErr.DesiredApplySetID != applySetIDA {
		t.Errorf("DesiredApplySetID = %q, want %q", conflictErr.DesiredApplySetID, applySetIDA)
	}

	// Secret should have succeeded (no conflict, no error)
	secretItem := byID["secret1"]
	if secretItem.Error != nil {
		t.Errorf("unexpected error for secret1: %v", secretItem.Error)
	}
}

func TestPrune_PropagationPolicy(t *testing.T) {
	foreground := metav1.DeletePropagationForeground
	tests := map[string]struct {
		policy *metav1.DeletionPropagation
		want   *metav1.DeletionPropagation
	}{
		"server default": {},
		"foreground":     {policy: &foreground, want: &foreground},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			parent := newTestParent(schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"})
			orphan := newConfigMap("orphan-cm", "default")
			orphan.SetLabels(map[string]string{ApplysetPartOfLabel: ID(parent)})

			var got []*metav1.DeletionPropagation
			scheme := runtime.NewScheme()
			r.NoError(corev1.AddToScheme(scheme))
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(orphan).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleteOpts := &client.DeleteOptions{}
						deleteOpts.ApplyOptions(opts)
						got = append(got, deleteOpts.PropagationPolicy)
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()

			applier := New(Config{
				Client:          fakeClient,
				Reader:          fakeClient,
				RESTMapper:      newTestRESTMapper(),
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)
			result, err := applier.Prune(t.Context(), PruneOptions{
				Scope:             &PruneScope{GroupKinds: sets.New(schema.GroupKind{Kind: "ConfigMap"})},
				PropagationPolicy: tt.policy,
			})
			r.NoError(err)
			r.Len(result.Pruned, 1)
			r.Equal([]*metav1.DeletionPropagation{tt.want}, got)
		})
	}
}

func TestPrune_TerminatingObjectIsPendingWithoutDelete(t *testing.T) {
	r := require.New(t)
	parent := newTestParent(schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"})
	terminating := newConfigMap("terminating-cm", "default")
	terminating.SetLabels(map[string]string{ApplysetPartOfLabel: ID(parent)})
	terminating.SetFinalizers([]string{metav1.FinalizerDeleteDependents})
	now := metav1.Now()
	terminating.SetDeletionTimestamp(&now)

	deletes := 0
	scheme := runtime.NewScheme()
	r.NoError(corev1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(terminating).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	applier := New(Config{
		Client:          fakeClient,
		Reader:          fakeClient,
		RESTMapper:      newTestRESTMapper(),
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)
	result, err := applier.Prune(t.Context(), PruneOptions{
		Scope: &PruneScope{GroupKinds: sets.New(schema.GroupKind{Kind: "ConfigMap"})},
	})
	r.NoError(err)
	r.True(result.HasPruned(), "a terminating object keeps the prune pending")
	r.Zero(deletes)
}

// TestApply_ConflictDetection_DoesNotTransferObjectContents covers the OOM when many deployers share a namespace
// (ocm-project#1412): the check reads only the metadata of the applied objects, never the other members.
func TestApply_ConflictDetection_DoesNotTransferObjectContents(t *testing.T) {
	r := require.New(t)

	const (
		members     = 50
		payloadSize = 64 << 10
	)

	parent := newTestParent(schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"})

	// Objects of another deployer's ApplySet, as every deployer labels what it applies.
	payload := strings.Repeat("x", payloadSize)
	stored := make([]corev1.ConfigMap, 0, members)
	for i := range members {
		stored = append(stored, corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("other-%d", i),
				Namespace: "default",
				Labels:    map[string]string{ApplysetPartOfLabel: "applyset-other-v1"},
			},
			Data: map[string]string{"payload": payload},
		})
	}

	var (
		mu             sync.Mutex
		listAccept     []string
		fieldSelectors []string
		listBytes      int
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var (
			body []byte
			err  error
		)
		switch request.Method {
		case http.MethodGet:
			accept := request.Header.Get("Accept")
			selector := request.URL.Query().Get("fieldSelector")
			body, err = configMapListResponse(accept, byFieldSelector(stored, selector))
			mu.Lock()
			listAccept = append(listAccept, accept)
			fieldSelectors = append(fieldSelectors, selector)
			listBytes += len(body)
			mu.Unlock()
		case http.MethodPatch:
			body, err = json.Marshal(&corev1.ConfigMap{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				ObjectMeta: metav1.ObjectMeta{Name: "cm1", Namespace: "default", ResourceVersion: "1"},
			}, ocmruntime.JSONOptions)
		default:
			http.Error(writer, "unexpected request "+request.Method+" "+request.URL.Path, http.StatusNotImplemented)

			return
		}
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)

			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(body)
	}))
	t.Cleanup(server.Close)

	scheme := runtime.NewScheme()
	r.NoError(corev1.AddToScheme(scheme))
	apiClient, err := client.New(&rest.Config{Host: server.URL}, client.Options{Scheme: scheme, Mapper: newTestRESTMapper()})
	r.NoError(err)

	applier := New(Config{
		Client:          apiClient,
		Reader:          apiClient,
		RESTMapper:      newTestRESTMapper(),
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	result, err := applier.Apply(t.Context(), []Resource{{ID: "cm1", Object: newConfigMap("cm1", "default")}}, ApplyMode{})
	r.NoError(err)
	r.Len(result.Applied, 1)
	r.NoError(result.Applied[0].Error)

	t.Logf("conflict detection read %d bytes for %d members of %d bytes each", listBytes, members, payloadSize)

	r.Len(listAccept, 1)
	r.Contains(listAccept[0], "as=PartialObjectMetadataList", "conflict detection must request metadata only")
	r.Equal([]string{"metadata.name=cm1"}, fieldSelectors, "conflict detection must read the applied object alone")
	r.Less(listBytes, payloadSize, "conflict detection must not read the members' contents")
}

// byFieldSelector filters items by a metadata.name field selector, as the API server does.
func byFieldSelector(items []corev1.ConfigMap, selector string) []corev1.ConfigMap {
	name, ok := strings.CutPrefix(selector, "metadata.name=")
	if !ok {
		return items
	}

	return slices.DeleteFunc(slices.Clone(items), func(item corev1.ConfigMap) bool { return item.Name != name })
}

// configMapListResponse answers a LIST with metadata only when the client asks for it, as the API server does.
func configMapListResponse(accept string, items []corev1.ConfigMap) ([]byte, error) {
	if !strings.Contains(accept, "as=PartialObjectMetadataList") {
		return json.Marshal(&corev1.ConfigMapList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMapList"},
			Items:    items,
		}, ocmruntime.JSONOptions)
	}

	list := &metav1.PartialObjectMetadataList{
		TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"},
		Items:    make([]metav1.PartialObjectMetadata, 0, len(items)),
	}
	for _, item := range items {
		list.Items = append(list.Items, metav1.PartialObjectMetadata{
			TypeMeta:   metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadata"},
			ObjectMeta: item.ObjectMeta,
		})
	}

	return json.Marshal(list, ocmruntime.JSONOptions)
}

// TestApply_ConflictDetection_UsesReader covers conflict detection reading the members through Config.Reader.
func TestApply_ConflictDetection_UsesReader(t *testing.T) {
	r := require.New(t)

	parentGVK := schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"}
	parent := newTestParent(parentGVK)
	owner := &testParent{
		ObjectMeta: metav1.ObjectMeta{Name: "other-instance", Namespace: "default", UID: types.UID("other-parent-uid")},
		gvk:        parentGVK,
	}

	existing := newConfigMap("cm1", "default")
	existing.SetLabels(map[string]string{ApplysetPartOfLabel: ID(owner)})
	existing.SetUID(types.UID("existing-uid"))

	applier := New(Config{
		Client:          newFakeClient(),
		Reader:          newFakeClient(existing),
		RESTMapper:      newTestRESTMapper(),
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, parent)

	result, err := applier.Apply(t.Context(), []Resource{{ID: "cm1", Object: newConfigMap("cm1", "default")}}, ApplyMode{})
	r.NoError(err)
	r.Len(result.Applied, 1)

	var conflictErr *ApplySetConflictError
	r.ErrorAs(result.Applied[0].Error, &conflictErr)
	r.Equal(ID(owner), conflictErr.CurrentApplySetID)
}

// TestApply_RequiresReader covers Apply refusing to fall back to the possibly cached Client for conflict detection.
func TestApply_RequiresReader(t *testing.T) {
	r := require.New(t)

	applier := New(Config{
		Client:          newFakeClient(),
		RESTMapper:      newTestRESTMapper(),
		Log:             logr.Discard(),
		ParentNamespace: "default",
	}, newTestParent(schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"}))

	_, err := applier.Apply(t.Context(), []Resource{{ID: "cm1", Object: newConfigMap("cm1", "default")}}, ApplyMode{})
	r.ErrorContains(err, "needs a reader")
}

// TestApply_ConflictDetection_MemberCache covers conflict detection answered from Config.Members: the cache only
// spares the read of objects it shows as this ApplySet's own, and Reader decides everything else.
func TestApply_ConflictDetection_MemberCache(t *testing.T) {
	parentGVK := schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"}
	parent := newTestParent(parentGVK)
	other := &testParent{
		ObjectMeta: metav1.ObjectMeta{Name: "other-instance", Namespace: "default", UID: types.UID("other-parent-uid")},
		gvk:        parentGVK,
	}
	member := func(owner string) *unstructured.Unstructured {
		cm := newConfigMap("cm1", "default")
		cm.SetLabels(map[string]string{ApplysetPartOfLabel: owner})
		cm.SetUID(types.UID("existing-uid"))
		return cm
	}

	tests := map[string]struct {
		members     fakeMembers
		live        []client.Object
		liveErr     error
		wantOwner   string
		wantErr     string
		wantByNames int
	}{
		"reads the applied object by name while the cache has not synced the kind": {
			live:        []client.Object{member(ID(other))},
			wantOwner:   ID(other),
			wantByNames: 1,
		},
		"reads the applied object by name when the cache fails": {
			members:     fakeMembers{synced: true, err: errors.New("cache failed")},
			live:        []client.Object{member(ID(other))},
			wantOwner:   ID(other),
			wantByNames: 1,
		},
		"reads nothing for an object the cache shows as its own": {
			members: fakeMembers{synced: true, objects: []client.Object{member(ID(parent))}},
			live:    []client.Object{member(ID(parent))},
			liveErr: errors.New("must not read"),
		},
		"confirms a conflict the cache reports": {
			members:     fakeMembers{synced: true, objects: []client.Object{member(ID(other))}},
			live:        []client.Object{member(ID(other))},
			wantOwner:   ID(other),
			wantByNames: 1,
		},
		"drops a cached conflict the object no longer has": {
			members:     fakeMembers{synced: true, objects: []client.Object{member(ID(other))}},
			live:        []client.Object{member(ID(parent))},
			wantByNames: 1,
		},
		"drops a cached conflict with a deleted object": {
			members:     fakeMembers{synced: true, objects: []client.Object{member(ID(other))}},
			wantByNames: 1,
		},
		"finds a member another ApplySet created after the cache last saw the kind": {
			members:     fakeMembers{synced: true},
			live:        []client.Object{member(ID(other))},
			wantOwner:   ID(other),
			wantByNames: 1,
		},
		"fails when Reader cannot read an object the cache does not show as its own": {
			members: fakeMembers{synced: true, objects: []client.Object{member(ID(other))}},
			liveErr: errors.New("forbidden"),
			wantErr: "forbidden",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)

			var mu sync.Mutex
			lists, byNames := 0, 0
			scheme := runtime.NewScheme()
			r.NoError(corev1.AddToScheme(scheme))
			reader := withNameIndex(fake.NewClientBuilder().WithScheme(scheme)).WithObjects(tt.live...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						listOpts := &client.ListOptions{}
						listOpts.ApplyOptions(opts)
						mu.Lock()
						if listOpts.FieldSelector != nil {
							byNames++
						} else {
							lists++
						}
						mu.Unlock()
						if tt.liveErr != nil {
							return tt.liveErr
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()

			applier := New(Config{
				Client:          newFakeClient(tt.live...),
				Reader:          reader,
				Members:         tt.members,
				RESTMapper:      newTestRESTMapper(),
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)

			result, err := applier.Apply(t.Context(), []Resource{{ID: "cm1", Object: newConfigMap("cm1", "default")}}, ApplyMode{})
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				return
			}
			r.NoError(err)
			r.Len(result.Applied, 1)
			if tt.wantOwner != "" {
				var conflictErr *ApplySetConflictError
				r.ErrorAs(result.Applied[0].Error, &conflictErr)
				r.Equal(tt.wantOwner, conflictErr.CurrentApplySetID)
			} else {
				r.NoError(result.Applied[0].Error)
			}
			r.Zero(lists, "conflict detection must never list every member of the kind")
			r.Equal(tt.wantByNames, byNames, "live reads by name")
		})
	}
}

// TestApply_CachedUID covers the apply of an object the member cache vouched for: it carries the UID the cache saw,
// and when the API server rejects that UID the object is read live and handled like one the cache did not know. The
// fake client ignores UIDs, so the interceptor answers as the API server does.
func TestApply_CachedUID(t *testing.T) {
	parentGVK := schema.GroupVersionKind{Group: "delivery.ocm.software", Version: "v1alpha1", Kind: "TestKind"}
	parent := newTestParent(parentGVK)
	other := &testParent{
		ObjectMeta: metav1.ObjectMeta{Name: "other-instance", Namespace: "default", UID: types.UID("other-parent-uid")},
		gvk:        parentGVK,
	}
	const cachedUID = types.UID("cached-uid")
	cached := newConfigMap("cm1", "default")
	cached.SetLabels(map[string]string{ApplysetPartOfLabel: ID(parent)})
	cached.SetUID(cachedUID)
	recreated := newConfigMap("cm1", "default")
	recreated.SetLabels(map[string]string{ApplysetPartOfLabel: ID(other)})
	cmResource := schema.GroupResource{Resource: "configmaps"}

	tests := map[string]struct {
		rejectUID   error
		live        []client.Object
		wantOwner   string
		wantErr     string
		wantApplies []types.UID
		wantByNames int
	}{
		"applies with the UID the cache saw": {
			wantApplies: []types.UID{cachedUID},
		},
		"applies without it after the object was deleted": {
			rejectUID:   apierrors.NewConflict(cmResource, "cm1", errors.New("uid mismatch")),
			wantApplies: []types.UID{cachedUID, ""},
			wantByNames: 1,
		},
		"reports a conflict with an object another ApplySet recreated": {
			rejectUID: apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "cm1", field.ErrorList{
				field.Invalid(field.NewPath("metadata", "uid"), cachedUID, "field is immutable"),
			}),
			live:        []client.Object{recreated},
			wantOwner:   ID(other),
			wantApplies: []types.UID{cachedUID},
			wantByNames: 1,
		},
		"keeps an error unrelated to the UID": {
			rejectUID: apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "cm1", field.ErrorList{
				field.Invalid(field.NewPath("data"), "x", "bad"),
			}),
			wantErr:     "data: Invalid value",
			wantApplies: []types.UID{cachedUID},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)

			resource := newConfigMap("cm1", "default")
			var applies []types.UID
			byNames := 0
			scheme := runtime.NewScheme()
			r.NoError(corev1.AddToScheme(scheme))
			applyClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cached.DeepCopy()).
				WithInterceptorFuncs(interceptor.Funcs{
					Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
						applies = append(applies, resource.GetUID())
						if resource.GetUID() != "" && tt.rejectUID != nil {
							return tt.rejectUID
						}
						return c.Apply(ctx, obj, opts...)
					},
				}).
				Build()
			reader := withNameIndex(fake.NewClientBuilder().WithScheme(scheme)).WithObjects(tt.live...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						byNames++
						return c.List(ctx, list, opts...)
					},
				}).
				Build()

			applier := New(Config{
				Client:          applyClient,
				Reader:          reader,
				Members:         fakeMembers{synced: true, objects: []client.Object{cached}},
				RESTMapper:      newTestRESTMapper(),
				Log:             logr.Discard(),
				ParentNamespace: "default",
			}, parent)

			result, err := applier.Apply(t.Context(), []Resource{{ID: "cm1", Object: resource}}, ApplyMode{})
			r.NoError(err)
			r.Len(result.Applied, 1)
			switch {
			case tt.wantOwner != "":
				var conflictErr *ApplySetConflictError
				r.ErrorAs(result.Applied[0].Error, &conflictErr)
				r.Equal(tt.wantOwner, conflictErr.CurrentApplySetID)
			case tt.wantErr != "":
				r.ErrorContains(result.Applied[0].Error, tt.wantErr)
			default:
				r.NoError(result.Applied[0].Error)
			}
			r.Equal(tt.wantApplies, applies, "UIDs the applies carried")
			r.Equal(tt.wantByNames, byNames, "live reads by name")
		})
	}
}

// fakeMembers stands in for a member cache that has or has not synced.
type fakeMembers struct {
	synced  bool
	err     error
	objects []client.Object
}

func (f fakeMembers) ListSynced(ctx context.Context, list *metav1.PartialObjectMetadataList, opts ...client.ListOption) (bool, error) {
	if f.err != nil || !f.synced {
		return false, f.err
	}

	return true, newFakeClient(f.objects...).List(ctx, list, opts...)
}
