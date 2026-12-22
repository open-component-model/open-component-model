package component

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

func newComponentReconciler(fakeClient client.Client, scheme *runtime.Scheme) *Reconciler {
	return &Reconciler{
		BaseReconciler: &ocm.BaseReconciler{
			Client:        fakeClient,
			Scheme:        scheme,
			EventRecorder: &record.FakeRecorder{Events: make(chan string, 100)},
			// These tests never actually call manager, so a static one is good enough.
			NewPluginManager: test.StaticPluginManager(manager.NewPluginManager(context.Background())),
		},
		Authorizer: test.PermissiveAuthorizer(),
	}
}

func TestReconcile_RepositoryNotReady_RequeuesWithBackoff(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	repo := &v1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
		},
		Spec: v1alpha1.RepositorySpec{
			Interval: metav1.Duration{Duration: time.Minute},
		},
	}

	component := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-component",
			Namespace:  "default",
			Finalizers: []string{v1alpha1.ComponentFinalizer},
		},
		Spec: v1alpha1.ComponentSpec{
			RepositoryRef: corev1.LocalObjectReference{Name: "test-repo"},
			Component:     "ocm.software/test",
			Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
			Interval:      metav1.Duration{Duration: time.Minute},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(repo, component).
		WithStatusSubresource(&v1alpha1.Component{}, &v1alpha1.Repository{}).
		Build()

	result, err := newComponentReconciler(fakeClient, scheme).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-component", Namespace: "default"},
	})

	// The repository not being ready is surfaced as an error so controller-runtime
	// requeues the Component with exponential backoff rather than Forgetting it.
	g.Expect(err).To(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

func TestReconcile_RepositoryBeingDeleted_RequeuesWithBackoff(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	now := metav1.Now()
	repo := &v1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-repo",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"prevent-deletion"},
		},
		Spec: v1alpha1.RepositorySpec{
			Interval: metav1.Duration{Duration: time.Minute},
		},
	}
	apimeta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.SucceededReason,
		Message: "ready",
	})

	component := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-component",
			Namespace:  "default",
			Finalizers: []string{v1alpha1.ComponentFinalizer},
		},
		Spec: v1alpha1.ComponentSpec{
			RepositoryRef: corev1.LocalObjectReference{Name: "test-repo"},
			Component:     "ocm.software/test",
			Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
			Interval:      metav1.Duration{Duration: time.Minute},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(repo, component).
		WithStatusSubresource(&v1alpha1.Component{}, &v1alpha1.Repository{}).
		Build()

	result, err := newComponentReconciler(fakeClient, scheme).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-component", Namespace: "default"},
	})

	// The repository being deleted is surfaced as an error so controller-runtime
	// requeues the Component with exponential backoff rather than Forgetting it.
	g.Expect(err).To(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

func TestReconcile_RepositoryNotFound_ReturnsError(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	component := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-component",
			Namespace:  "default",
			Finalizers: []string{v1alpha1.ComponentFinalizer},
		},
		Spec: v1alpha1.ComponentSpec{
			RepositoryRef: corev1.LocalObjectReference{Name: "nonexistent-repo"},
			Component:     "ocm.software/test",
			Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
			Interval:      metav1.Duration{Duration: time.Minute},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(component).
		WithStatusSubresource(&v1alpha1.Component{}).
		Build()

	_, err := newComponentReconciler(fakeClient, scheme).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-component", Namespace: "default"},
	})

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to get ready repository"))
}

func TestReconcile_ComponentNotFound_ReturnsNoError(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	result, err := newComponentReconciler(fakeClient, scheme).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "nonexistent", Namespace: "default"},
	})

	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

func TestReconcile_RepositoryNotReady_ComponentMarkedNotReady(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	repo := &v1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
		},
		Spec: v1alpha1.RepositorySpec{
			Interval: metav1.Duration{Duration: time.Minute},
		},
	}

	component := &v1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-component",
			Namespace:  "default",
			Finalizers: []string{v1alpha1.ComponentFinalizer},
		},
		Spec: v1alpha1.ComponentSpec{
			RepositoryRef: corev1.LocalObjectReference{Name: "test-repo"},
			Component:     "ocm.software/test",
			Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
			Interval:      metav1.Duration{Duration: time.Minute},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(repo, component).
		WithStatusSubresource(&v1alpha1.Component{}, &v1alpha1.Repository{}).
		Build()

	_, err := newComponentReconciler(fakeClient, scheme).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-component", Namespace: "default"},
	})
	// The repository not being ready is surfaced as an error so controller-runtime
	// requeues the Component with exponential backoff rather than Forgetting it.
	g.Expect(err).To(HaveOccurred())

	updated := &v1alpha1.Component{}
	g.Expect(fakeClient.Get(ctx, types.NamespacedName{Name: "test-component", Namespace: "default"}, updated)).To(Succeed())
	g.Expect(apimeta.IsStatusConditionTrue(updated.GetConditions(), v1alpha1.ReadyCondition)).To(BeFalse())
}

type stubComponentVersionRepo struct {
	repository.ComponentVersionRepository
	versions []string
	listed   bool
}

func (s *stubComponentVersionRepo) ListComponentVersions(_ context.Context, _ string) ([]string, error) {
	s.listed = true
	return s.versions, nil
}

func TestDetermineEffectiveVersionFromRepo_VersionRangeCharsGuard(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// Unanchored pattern matches substrings inside range constraints such as ">=5".
	// The versionRangeChars guard must prevent the literal fast path from returning ">=5".
	registry := versioning.NewRegistry(
		versioning.NewRegexScheme("unanchored-num", regexp.MustCompile(`(?P<n>\d+)`), []string{"n"}),
	)
	r := &Reconciler{}

	repo := &stubComponentVersionRepo{versions: []string{"3", "7", "9"}}
	component := &v1alpha1.Component{
		Spec: v1alpha1.ComponentSpec{
			Component: "ocm.software/test",
			Version:   &v1alpha1.VersionSelector{Constraint: ">=5"},
		},
	}

	version, err := r.DetermineEffectiveVersionFromRepo(ctx, component, repo, registry)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(version).To(Equal("9"))
	g.Expect(repo.listed).To(BeTrue())
}

func TestDetermineEffectiveVersionFromRepo_NoMatchingVersionIsNonTerminal(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
	g.Expect(ok).To(BeTrue())
	registry := versioning.NewRegistry(calver)
	r := &Reconciler{}

	repo := &stubComponentVersionRepo{versions: []string{"1.0.0", "1.2.0"}}
	component := &v1alpha1.Component{
		Spec: v1alpha1.ComponentSpec{
			Component: "ocm.software/test",
			Version:   &v1alpha1.VersionSelector{Constraint: ">=1.0.0"},
		},
	}

	_, err := r.DetermineEffectiveVersionFromRepo(ctx, component, repo, registry)
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
}

func TestDetermineEffectiveVersionFromRepo_ExactVersionChecksFilter(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
	g.Expect(ok).To(BeTrue())
	registry := versioning.NewRegistry(calver)
	r := &Reconciler{}

	// Non-matching filter must reject the exact version without listing.
	repo := &stubComponentVersionRepo{versions: []string{"2024.03.15"}}
	component := &v1alpha1.Component{
		Spec: v1alpha1.ComponentSpec{
			Component: "ocm.software/test",
			Version: &v1alpha1.VersionSelector{
				Constraint: "2024.03.15",
				Filter:     `^2025\.`,
			},
		},
	}
	_, err := r.DetermineEffectiveVersionFromRepo(ctx, component, repo, registry)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("does not match filter"))
	g.Expect(repo.listed).To(BeFalse())

	// Matching filter takes the fast path without listing.
	component.Spec.Version.Filter = `^2024\.`
	got, err := r.DetermineEffectiveVersionFromRepo(ctx, component, repo, registry)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal("2024.03.15"))
	g.Expect(repo.listed).To(BeFalse())
}

func TestDetermineEffectiveVersionFromRepo_RejectsAliasWithoutListing(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	r := &Reconciler{}
	repo := &stubComponentVersionRepo{versions: []string{"1.0.0"}}
	component := &v1alpha1.Component{
		Spec: v1alpha1.ComponentSpec{
			Component: "ocm.software/test",
			Version:   &v1alpha1.VersionSelector{Alias: "prod"},
		},
	}

	_, err := r.DetermineEffectiveVersionFromRepo(ctx, component, repo, versioning.Default())
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
	g.Expect(repo.listed).To(BeFalse())
}

func TestValidateAliasAgainstRegistry(t *testing.T) {
	calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
	NewWithT(t).Expect(ok).To(BeTrue())
	calverAndSemver := versioning.NewRegistry(calver, versioning.NewLooseSemverScheme())

	tests := []struct {
		name     string
		registry *versioning.Registry
		alias    string
		wantErr  string
	}{
		{
			name:  "non-version alias accepted under default registry",
			alias: "prod",
		},
		{
			name:    "semver alias rejected as non-terminal under default registry",
			alias:   "1.2.3",
			wantErr: "valid version under the configured versioning schemes",
		},
		{
			name:     "calver alias rejected as non-terminal under calver registry",
			registry: calverAndSemver,
			alias:    "2024.03.15",
			wantErr:  "valid version under the configured versioning schemes",
		},
		{
			name:     "non-version alias accepted under calver registry",
			registry: calverAndSemver,
			alias:    "staging",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := validateAliasAgainstRegistry(tt.registry, tt.alias)
			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.wantErr))
			g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
		})
	}
}

func TestValidateResolvedDescriptor(t *testing.T) {
	tests := []struct {
		name     string
		desc     *descriptor.Descriptor
		expected string
		wantErr  string
	}{
		{
			name:     "matching component and non-empty version",
			desc:     &descriptor.Descriptor{Component: descriptor.Component{ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/app", Version: "1.0.0"}}}},
			expected: "ocm.software/app",
		},
		{
			name:     "nil descriptor rejected",
			expected: "ocm.software/app",
			wantErr:  "descriptor is nil",
		},
		{
			name:     "mismatched component name rejected",
			desc:     &descriptor.Descriptor{Component: descriptor.Component{ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/other", Version: "1.0.0"}}}},
			expected: "ocm.software/app",
			wantErr:  "expected \"ocm.software/app\"",
		},
		{
			name:     "empty version rejected",
			desc:     &descriptor.Descriptor{Component: descriptor.Component{ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/app"}}}},
			expected: "ocm.software/app",
			wantErr:  "empty version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := validateResolvedDescriptor(tt.desc, tt.expected)
			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.wantErr))
		})
	}
}

func TestCheckResolvedAliasVersion(t *testing.T) {
	calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
	NewWithT(t).Expect(ok).To(BeTrue())
	calverOnly := versioning.NewRegistry(calver)

	tests := []struct {
		name            string
		registry        *versioning.Registry
		currentVersion  string
		downgradePolicy v1alpha1.DowngradePolicy
		resolvedVersion string
		want            string
		wantErr         string
	}{
		{
			name:            "first reconcile accepts valid version",
			resolvedVersion: "1.0.0",
			want:            "1.0.0",
		},
		{
			name:            "forward move allowed under Deny",
			currentVersion:  "1.0.0",
			downgradePolicy: v1alpha1.DowngradePolicyDeny,
			resolvedVersion: "2.0.0",
			want:            "2.0.0",
		},
		{
			name:            "backward move rejected under Deny as non-terminal",
			currentVersion:  "2.0.0",
			downgradePolicy: v1alpha1.DowngradePolicyDeny,
			resolvedVersion: "1.0.0",
			wantErr:         "cannot be downgraded",
		},
		{
			name:            "backward move allowed under Allow",
			currentVersion:  "2.0.0",
			downgradePolicy: v1alpha1.DowngradePolicyAllow,
			resolvedVersion: "1.0.0",
			want:            "1.0.0",
		},
		{
			name:            "resolved version invalid under active scheme rejected under Deny",
			registry:        calverOnly,
			downgradePolicy: v1alpha1.DowngradePolicyDeny,
			resolvedVersion: "1.0.0",
			wantErr:         "not valid under the configured versioning schemes",
		},
		{
			name:            "resolved version invalid under active scheme rejected even under Allow",
			registry:        calverOnly,
			downgradePolicy: v1alpha1.DowngradePolicyAllow,
			resolvedVersion: "1.0.0",
			wantErr:         "not valid under the configured versioning schemes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			component := &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					Component:       "ocm.software/test",
					DowngradePolicy: tt.downgradePolicy,
					Version:         &v1alpha1.VersionSelector{Alias: "prod"},
				},
				Status: v1alpha1.ComponentStatus{
					Component: v1alpha1.ComponentInfo{Version: tt.currentVersion},
				},
			}

			got, err := checkResolvedAliasVersion(tt.registry, component, "prod", tt.resolvedVersion)
			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(got).To(Equal(tt.want))
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tt.wantErr))
			g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
		})
	}
}
