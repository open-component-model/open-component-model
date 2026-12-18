package ocm

import (
	"bytes"
	"crypto"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"regexp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
	"ocm.software/open-component-model/bindings/go/signing"
)

var _ = Describe("ResolveReferencePath", func() {
	DescribeTable("walks a digested reference and one without a digest", func(ctx SpecContext, policy v1alpha1.VerificationPolicy, failure string) {
		newDesc := func(name string, refs ...descruntime.Reference) *descruntime.Descriptor {
			return &descruntime.Descriptor{
				Meta: descruntime.Meta{Version: "v2"},
				Component: descruntime.Component{
					ComponentMeta: descruntime.ComponentMeta{
						ObjectMeta: descruntime.ObjectMeta{Name: name, Version: "1.0.0"},
					},
					Provider:   descruntime.Provider{Name: "ocm.software"},
					References: refs,
				},
			}
		}
		ref := func(name, component string) descruntime.Reference {
			return descruntime.Reference{
				ElementMeta: descruntime.ElementMeta{ObjectMeta: descruntime.ObjectMeta{Name: name, Version: "1.0.0"}},
				Component:   component,
			}
		}

		c := newDesc("ocm.software/c")
		b := newDesc("ocm.software/b", ref("c", "ocm.software/c"))
		repo, specData := test.SetupCTFComponentVersionRepository(ctx, GinkgoT().TempDir(), []*descruntime.Descriptor{b, c})

		stored, err := repo.GetComponentVersion(ctx, "ocm.software/b", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		dig, err := signing.GenerateDigest(ctx, stored, slog.New(slog.DiscardHandler),
			signing.DefaultNormalisationAlgorithm, crypto.SHA256.String())
		Expect(err).NotTo(HaveOccurred())
		refB := ref("b", "ocm.software/b")
		refB.Digest = *dig
		a := newDesc("ocm.software/a", refB)

		repoSpec := &runtime.Raw{}
		Expect(runtime.NewScheme(runtime.WithAllowUnknown()).Decode(bytes.NewReader(specData), repoSpec)).To(Succeed())

		pm, err := setup.NewPluginManager(ctx, nil, slog.New(slog.DiscardHandler), setup.WithTempDir(GinkgoT().TempDir()))
		Expect(err).NotTo(HaveOccurred())
		logger := logr.Discard()

		desc, spec, err := ResolveReferencePath(ctx, resolution.NewResolver(&logger), a,
			[]runtime.Identity{{"name": "b"}, {"name": "c"}},
			&resolution.Options{RepositorySpec: repoSpec, PluginManager: pm}, policy)

		if failure != "" {
			Expect(err).To(MatchError(ContainSubstring(failure)))
			Expect(desc).To(BeNil())
			Expect(spec).To(BeNil())
			return
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(desc.Component.Name).To(Equal("ocm.software/c"))
		Expect(spec).To(Equal(repoSpec))
	},
		Entry("Never resolves it", v1alpha1.VerificationPolicyNever, ""),
		Entry("Always fails at the reference without a digest", v1alpha1.VerificationPolicyAlways,
			"reference path step 2: component reference c:1.0.0 has no complete digest to verify"),
		// The API server defaults an empty policy, so only a unit test can cover it.
		Entry("an empty policy counts as Always", v1alpha1.VerificationPolicy(""),
			"reference path step 2: component reference c:1.0.0 has no complete digest to verify"),
	)
})

var _ = Describe("ocm utility", func() {
	Context("get effective config", func() {
		const (
			Namespace  = "test-namespace"
			Repository = "test-repository"
			ConfigMap  = "test-configmap"
			Secret     = "test-secret"
		)
		var (
			bldr *fake.ClientBuilder
			clnt ctrl.Client
		)

		// setup scheme
		scheme := k8sruntime.NewScheme()
		utilruntime.Must(clientgoscheme.AddToScheme(scheme))

		utilruntime.Must(v1alpha1.AddToScheme(scheme))

		BeforeEach(func() {
			bldr = fake.NewClientBuilder()
			bldr.WithScheme(scheme)
		})

		AfterEach(func() {
			bldr = nil
			clnt = nil
		})

		It("no config", func(ctx SpecContext) {
			spec := &ctf.Repository{
				Type:       runtime.NewVersionedType(ctf.Type, "v1"),
				FilePath:   "dummy",
				AccessMode: ctf.AccessModeReadOnly,
			}
			specdata, err := json.Marshal(spec, runtime.JSONOptions)
			Expect(err).ToNot(HaveOccurred())

			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					RepositorySpec: &apiextensionsv1.JSON{Raw: specdata},
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(BeEmpty())
		})

		It("no config inherits propagate entries from parent", func(ctx SpecContext) {
			parent := &v1alpha1.Repository{
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       Secret,
								Namespace:  Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyPropagate,
						},
					},
				},
			}

			child := &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{},
			}

			config, err := GetEffectiveConfig(ctx, nil, child, parent)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(Equal(parent.Status.EffectiveOCMConfig))
		})

		It("no config does not inherit do-not-propagate entries from parent", func(ctx SpecContext) {
			parent := &v1alpha1.Repository{
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       Secret,
								Namespace:  Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
				},
			}

			child := &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{},
			}

			config, err := GetEffectiveConfig(ctx, nil, child, parent)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(BeEmpty())
		})

		It("no config inherits only propagate entries from parent with mixed policies", func(ctx SpecContext) {
			propagateEntry := v1alpha1.OCMConfiguration{
				NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "Secret",
					Name:       Secret,
					Namespace:  Namespace,
				},
				Policy: v1alpha1.ConfigurationPolicyPropagate,
			}
			doNotPropagateEntry := v1alpha1.OCMConfiguration{
				NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
					Name:       ConfigMap,
					Namespace:  Namespace,
				},
				Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
			}

			parent := &v1alpha1.Repository{
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: []v1alpha1.OCMConfiguration{
						propagateEntry,
						doNotPropagateEntry,
					},
				},
			}

			child := &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{},
			}

			config, err := GetEffectiveConfig(ctx, nil, child, parent)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(Equal([]v1alpha1.OCMConfiguration{propagateEntry}))
		})

		It("explicit config takes precedence over parent", func(ctx SpecContext) {
			parent := &v1alpha1.Repository{
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       "parent-secret",
								Namespace:  Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyPropagate,
						},
					},
				},
			}

			childConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: corev1.SchemeGroupVersion.String(),
						Kind:       "Secret",
						Name:       Secret,
						Namespace:  Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
				},
			}
			child := &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					OCMConfig: childConfig,
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, child, parent)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(Equal(childConfig))
		})

		It("duplicate config", func(ctx SpecContext) {
			spec := &ctf.Repository{
				Type:       runtime.NewVersionedType(ctf.Type, "v1"),
				FilePath:   "dummy",
				AccessMode: ctf.AccessModeReadOnly,
			}
			specdata, err := json.Marshal(spec, runtime.JSONOptions)
			Expect(err).ToNot(HaveOccurred())

			configMap := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: Namespace,
				},
			}

			ocmConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					RepositorySpec: &apiextensionsv1.JSON{Raw: specdata},
					OCMConfig:      ocmConfig,
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).ToNot(HaveOccurred())
			// Equal instead of consists of because the order of the
			// configuration is important
			Expect(config).To(Equal(ocmConfig))
		})

		It("api version defaulting for configmaps", func(ctx SpecContext) {
			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind:      "ConfigMap",
								Namespace: Namespace,
								Name:      ConfigMap,
							},
						},
					},
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(config[0].APIVersion).To(Equal(corev1.SchemeGroupVersion.String()))
		})

		It("api version defaulting for secrets", func(ctx SpecContext) {
			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind:      "Secret",
								Namespace: Namespace,
								Name:      Secret,
							},
						},
					},
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(config[0].APIVersion).To(Equal(corev1.SchemeGroupVersion.String()))
		})

		It("empty api version for ocm controller kinds", func(ctx SpecContext) {
			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind:      v1alpha1.KindRepository,
								Namespace: Namespace,
								Name:      Secret,
							},
						},
					},
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).To(HaveOccurred())
			Expect(config).To(BeNil())
		})

		It("unsupported api version", func(ctx SpecContext) {
			repo := v1alpha1.Repository{
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind:      "Deployment",
								Namespace: Namespace,
								Name:      Secret,
							},
						},
					},
				},
			}

			config, err := GetEffectiveConfig(ctx, nil, &repo, nil)
			Expect(err).To(HaveOccurred())
			Expect(config).To(BeNil())
		})

		It("referenced object not found", func(ctx SpecContext) {
			configMap := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: Namespace,
				},
			}

			ocmConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
				},
			}
			repo := v1alpha1.Repository{
				TypeMeta: metav1.TypeMeta{
					APIVersion: v1alpha1.GroupVersion.String(),
					Kind:       v1alpha1.KindRepository,
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: Namespace,
					Name:      Repository,
				},
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: ocmConfig,
				},
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: ocmConfig,
				},
			}
			bldr.WithObjects(&repo)

			comp := v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repo.Name,
					},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: repo.APIVersion,
								Kind:       repo.Kind,
								Name:       repo.Name,
								Namespace:  repo.Namespace,
							},
						},
					},
				},
			}
			bldr.WithObjects(&comp)

			clnt = bldr.Build()
			config, err := GetEffectiveConfig(ctx, clnt, &comp, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(BeEmpty())
		})

		It("referenced object does no propagation", func(ctx SpecContext) {
			configMap := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: Namespace,
				},
			}
			bldr.WithObjects(&configMap)

			ocmConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
				},
			}
			repo := v1alpha1.Repository{
				TypeMeta: metav1.TypeMeta{
					APIVersion: v1alpha1.GroupVersion.String(),
					Kind:       v1alpha1.KindRepository,
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: Namespace,
					Name:      Repository,
				},
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: ocmConfig,
				},
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: ocmConfig,
				},
			}
			bldr.WithObjects(&repo)

			comp := v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repo.Name,
					},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: repo.APIVersion,
								Kind:       repo.Kind,
								Name:       repo.Name,
								Namespace:  repo.Namespace,
							},
						},
					},
				},
			}
			bldr.WithObjects(&comp)

			clnt = bldr.Build()
			config, err := GetEffectiveConfig(ctx, clnt, &comp, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(config).To(BeEmpty())
		})

		It("referenced object does propagation", func(ctx SpecContext) {
			configMap := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: Namespace,
				},
			}
			bldr.WithObjects(&configMap)

			ocmConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			repo := v1alpha1.Repository{
				TypeMeta: metav1.TypeMeta{
					APIVersion: v1alpha1.GroupVersion.String(),
					Kind:       v1alpha1.KindRepository,
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: Namespace,
					Name:      Repository,
				},
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: ocmConfig,
				},
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: ocmConfig,
				},
			}
			bldr.WithObjects(&repo)

			comp := v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repo.Name,
					},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: repo.APIVersion,
								Kind:       repo.Kind,
								Name:       repo.Name,
								Namespace:  repo.Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
				},
			}
			bldr.WithObjects(&comp)

			clnt = bldr.Build()
			config, err := GetEffectiveConfig(ctx, clnt, &comp, nil)
			Expect(err).ToNot(HaveOccurred())

			// the propagation policy (here, set in repository) is not inherited
			ocmConfig[0].Policy = v1alpha1.ConfigurationPolicyDoNotPropagate
			Expect(config).To(Equal(ocmConfig))
		})

		It("mixes a direct secret with a referenced object", func(ctx SpecContext) {
			configMap := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "ConfigMap",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      ConfigMap,
					Namespace: Namespace,
				},
			}
			bldr.WithObjects(&configMap)

			repoConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: configMap.APIVersion,
						Kind:       configMap.Kind,
						Name:       configMap.Name,
						Namespace:  configMap.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			repo := v1alpha1.Repository{
				TypeMeta: metav1.TypeMeta{
					APIVersion: v1alpha1.GroupVersion.String(),
					Kind:       v1alpha1.KindRepository,
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: Namespace,
					Name:      Repository,
				},
				Spec: v1alpha1.RepositorySpec{
					OCMConfig: repoConfig,
				},
				Status: v1alpha1.RepositoryStatus{
					EffectiveOCMConfig: repoConfig,
				},
			}
			bldr.WithObjects(&repo)

			directSecret := v1alpha1.OCMConfiguration{
				NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "Secret",
					Name:       Secret,
					Namespace:  Namespace,
				},
				Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
			}
			repoRef := v1alpha1.OCMConfiguration{
				NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
					APIVersion: repo.APIVersion,
					Kind:       repo.Kind,
					Name:       repo.Name,
					Namespace:  repo.Namespace,
				},
				Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
			}
			comp := v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repo.Name,
					},
					OCMConfig: []v1alpha1.OCMConfiguration{directSecret, repoRef},
				},
			}
			bldr.WithObjects(&comp)

			clnt = bldr.Build()
			config, err := GetEffectiveConfig(ctx, clnt, &comp, nil)
			Expect(err).ToNot(HaveOccurred())

			// the direct secret is returned verbatim, followed by the repo's
			// propagated entry re-stamped with the referencing entry's policy
			propagatedFromRepo := repoConfig[0]
			propagatedFromRepo.Policy = v1alpha1.ConfigurationPolicyDoNotPropagate
			Expect(config).To(Equal([]v1alpha1.OCMConfiguration{directSecret, propagatedFromRepo}))
		})
	})

	Context("get latest valid component version and regex filter", func() {
		const (
			TestComponent = "ocm.software/test"
			Version1      = "1.0.0-rc.1"
			Version2      = "2.0.0"
			Version3      = "3.0.0"
		)

		var repo *oci.Repository

		BeforeEach(func(ctx SpecContext) {
			ctfpath := GinkgoT().TempDir()
			repo, _ = test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    TestComponent,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    TestComponent,
								Version: Version2,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    TestComponent,
								Version: Version3,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})
		})

		It("without filter", func(ctx SpecContext) {
			versions, err := repo.ListComponentVersions(ctx, TestComponent)
			Expect(err).ToNot(HaveOccurred())

			versionLatest, err := GetLatestValidVersion(ctx, versioning.Default(), versions, "<2.5.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(versionLatest).To(Equal(Version2))
		})

		It("with filter", func(ctx SpecContext) {
			versions, err := repo.ListComponentVersions(ctx, TestComponent)
			Expect(err).ToNot(HaveOccurred())

			regexpFilterFn, err := RegexpFilter(".*-rc.*")
			Expect(err).ToNot(HaveOccurred())

			versionLatest, err := GetLatestValidVersion(ctx, versioning.Default(), versions, "<2.5.0-0", regexpFilterFn)
			Expect(err).ToNot(HaveOccurred())
			Expect(versionLatest).To(Equal(Version1))
		})
		It("supports custom versioning schemes and excludes foreign-grammar versions", func(ctx SpecContext) {
			// Use a non-semver pattern (r<N>), which loose-semver rejects, so the
			// test fails if GetLatestValidVersion falls back to versioning.Default().
			release := versioning.NewRegexScheme("release", regexp.MustCompile(`^r(?P<num>\d+)$`), []string{"num"})
			semver, ok := versioning.BuiltinScheme(versioning.BuiltinLooseSemver)
			Expect(ok).To(BeTrue())
			mixed := versioning.NewRegistry(release, semver)

			versions := []string{"r10", "r42", "r100", "1.0.0", "1.2.0", "2.0.0"}

			// Custom scheme constraint must select only matching custom versions.
			gotRelease, err := GetLatestValidVersion(ctx, mixed, versions, ">=r10 <r90")
			Expect(err).ToNot(HaveOccurred())
			Expect(gotRelease).To(Equal("r42"))

			// Semver constraint must NOT pick a higher-rank custom version.
			gotSemver, err := GetLatestValidVersion(ctx, mixed, versions, ">=1.0.0 <2.0.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(gotSemver).To(Equal("1.2.0"))
		})
	})

	Context("apply downgrade policy", func() {
		// componentWith builds a Component with the given previously-reconciled
		// version and downgrade policy. An empty currentVersion models the
		// first-reconcile case.
		componentWith := func(currentVersion string, policy v1alpha1.DowngradePolicy) *v1alpha1.Component {
			return &v1alpha1.Component{
				Spec: v1alpha1.ComponentSpec{DowngradePolicy: policy},
				Status: v1alpha1.ComponentStatus{
					Component: v1alpha1.ComponentInfo{Version: currentVersion},
				},
			}
		}

		It("returns the candidate on first reconcile regardless of policy", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("", v1alpha1.DowngradePolicyDeny), "1.0.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("1.0.0"))
		})

		It("preserves the candidate's original string including build metadata", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("", ""), "1.2.3-rc.1+build.5")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("1.2.3-rc.1+build.5"))
		})

		It("accepts an equal candidate", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", v1alpha1.DowngradePolicyDeny), "1.0.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("1.0.0"))
		})

		It("accepts a greater candidate", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", v1alpha1.DowngradePolicyDeny), "2.0.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("2.0.0"))
		})

		It("denies a downgrade with policy Deny", func() {
			_, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", v1alpha1.DowngradePolicyDeny), "0.9.0")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be downgraded from version 1.0.0 to version 0.9.0"))
			Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
		})

		It("treats an empty downgrade policy as Deny", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", ""), "2.0.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("2.0.0"))

			_, err = ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", ""), "0.9.0")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be downgraded from version 1.0.0 to version 0.9.0"))
		})

		It("allows a downgrade with policy Allow", func() {
			got, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", v1alpha1.DowngradePolicyAllow), "0.9.0")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("0.9.0"))
		})

		It("rejects an unknown downgrade policy", func() {
			_, err := ApplyDowngradePolicy(versioning.Default(), componentWith("1.0.0", v1alpha1.DowngradePolicy("bogus")), "0.9.0")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unknown downgrade policy: bogus"))
		})

		It("returns a non-terminal error under Deny if the previously-reconciled version is not valid under configured schemes", func() {
			_, err := ApplyDowngradePolicy(versioning.Default(), componentWith("not-a-version", v1alpha1.DowngradePolicyDeny), "1.0.0")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to check reconciled version"))
			Expect(err.Error()).To(ContainSubstring("spec.downgradePolicy=Allow"))
			Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeFalse())
		})

		It("allows transitioning from an incompatible previous version under Allow", func() {
			calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
			Expect(ok).To(BeTrue())
			calverOnly := versioning.NewRegistry(calver)

			got, err := ApplyDowngradePolicy(calverOnly, componentWith("1.0.0", v1alpha1.DowngradePolicyAllow), "2024.03.15")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("2024.03.15"))
		})

		It("treats scheme rank order as part of upgrade and downgrade checks", func() {
			calver, ok := versioning.BuiltinScheme(versioning.BuiltinCalVerFull)
			Expect(ok).To(BeTrue())
			awsDate, ok := versioning.BuiltinScheme(versioning.BuiltinAWSDate)
			Expect(ok).To(BeTrue())

			// aws-date outranks calver: transitioning calver -> aws-date is an upgrade.
			awsDateFirst := versioning.NewRegistry(awsDate, calver)
			got, err := ApplyDowngradePolicy(awsDateFirst, componentWith("2024.03.15", v1alpha1.DowngradePolicyDeny), "2024-03-15")
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal("2024-03-15"))

			// calver outranks aws-date: transitioning calver -> aws-date is a downgrade.
			calverFirst := versioning.NewRegistry(calver, awsDate)
			_, err = ApplyDowngradePolicy(calverFirst, componentWith("2024.03.15", v1alpha1.DowngradePolicyDeny), "2024-03-15")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be downgraded"))
		})
	})
})

var _ = Describe("requireReferenceDigest", func() {
	reference := func(d descruntime.Digest) *descruntime.Reference {
		return &descruntime.Reference{
			ElementMeta: descruntime.ElementMeta{ObjectMeta: descruntime.ObjectMeta{Name: "child", Version: "1.0.0"}},
			Component:   "ocm.software/child",
			Digest:      d,
		}
	}

	It("returns a complete digest", func() {
		got, err := requireReferenceDigest(reference(descruntime.Digest{
			HashAlgorithm: "SHA-256", NormalisationAlgorithm: "jsonNormalisation/v4alpha1", Value: "abcd",
		}))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(&v2.Digest{
			HashAlgorithm: "SHA-256", NormalisationAlgorithm: "jsonNormalisation/v4alpha1", Value: "abcd",
		}))
	})

	DescribeTable("rejects an incomplete digest",
		func(d descruntime.Digest) {
			got, err := requireReferenceDigest(reference(d))
			Expect(err).To(MatchError(And(
				ContainSubstring("component reference child:1.0.0 has no complete digest to verify"),
				ContainSubstring("set verificationPolicy Never on the Resource to skip verification"),
			)))
			Expect(got).To(BeNil())
		},
		Entry("no digest", descruntime.Digest{}),
		Entry("value only", descruntime.Digest{Value: "abcd"}),
		Entry("no hash algorithm", descruntime.Digest{NormalisationAlgorithm: "jsonNormalisation/v4alpha1", Value: "abcd"}),
		Entry("no normalisation algorithm", descruntime.Digest{HashAlgorithm: "SHA-256", Value: "abcd"}),
		Entry("no value", descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "jsonNormalisation/v4alpha1"}),
	)
})
