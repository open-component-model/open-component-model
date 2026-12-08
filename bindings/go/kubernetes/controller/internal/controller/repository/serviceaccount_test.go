package repository

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/serviceaccount/serviceaccounttest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

var _ = Describe("Repository service account", func() {
	const reader = "ocm-reader"

	var (
		namespace, other string
		specData         []byte
		local, foreign   *corev1.Secret
	)

	BeforeEach(func(ctx SpecContext) {
		namespace = test.SanitizeNameForK8s("sa-" + ctx.SpecReport().LeafNodeText)
		other = test.SanitizeNameForK8s("sa-other-" + ctx.SpecReport().LeafNodeText)
		for _, name := range []string{namespace, other} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}
		serviceaccounttest.CreateServiceAccount(ctx, k8sClient, namespace, reader)

		_, specData = test.SetupCTFComponentVersionRepository(ctx, GinkgoT().TempDir(), nil)
		local = serviceaccounttest.CreateConfigSecret(ctx, k8sClient, namespace)
		foreign = serviceaccounttest.CreateConfigSecret(ctx, k8sClient, other)
	})

	newRepository := func(ctx SpecContext, mutate func(*v1alpha1.Repository)) *v1alpha1.Repository {
		GinkgoHelper()

		repository := newTestRepository(namespace, "repository", &specData)
		mutate(repository)
		Expect(k8sClient.Create(ctx, repository)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			test.DeleteObject(ctx, k8sClient, repository)
		})

		return repository
	}

	It("reads a Secret in another namespace without a service account", func(ctx SpecContext) {
		repository := newRepository(ctx, func(r *v1alpha1.Repository) {
			r.Spec.OCMConfig = []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(foreign)}
		})

		test.WaitForReadyObject(ctx, k8sClient, repository, map[string]any{})
	})

	It("denies a Secret in another namespace until its service account may get it", func(ctx SpecContext) {
		repository := newRepository(ctx, func(r *v1alpha1.Repository) {
			r.Spec.ServiceAccountName = reader
			r.Spec.OCMConfig = []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(foreign)}
		})

		test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, repository, v1alpha1.GetConfigurationFailedReason,
			`secrets "creds" is forbidden`)

		serviceaccounttest.GrantOCMConfigReads(ctx, k8sClient, other, namespace, reader)
		test.WaitForReadyObject(ctx, k8sClient, repository, map[string]any{})
	})

	It("reads a Secret in its own namespace its service account was not granted", func(ctx SpecContext) {
		repository := newRepository(ctx, func(r *v1alpha1.Repository) {
			r.Spec.ServiceAccountName = reader
			r.Spec.OCMConfig = []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(local)}
		})

		test.WaitForReadyObject(ctx, k8sClient, repository, map[string]any{})
	})
})

// Strict mode is set per controller, so these specs run their own control plane and manager next to the suite's.
var _ = Describe("Repository service account in strict mode", Ordered, func() {
	var strictClient client.Client

	BeforeAll(func() {
		strictEnv := test.NewEnvTest()
		strictCfg, err := strictEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(strictEnv.Stop()).To(Succeed())
		})
		strictClient, err = client.New(strictCfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		mgrDone := startManager(ctx, strictCfg, &record.FakeRecorder{}, serviceaccount.WithDefaultFallback(true))
		// Runs before the control plane stops, as cleanups run in reverse order.
		DeferCleanup(func() {
			cancel()
			<-mgrDone
		})
	})

	It("denies a Secret in another namespace until the default service account may get it", func(ctx SpecContext) {
		const namespace, other = "strict", "strict-other"
		for _, name := range []string{namespace, other} {
			Expect(strictClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}
		// envtest runs no controller that would create it.
		serviceaccounttest.CreateServiceAccount(ctx, strictClient, namespace, serviceaccount.DefaultName)
		foreign := serviceaccounttest.CreateConfigSecret(ctx, strictClient, other)

		_, specData := test.SetupCTFComponentVersionRepository(ctx, GinkgoT().TempDir(), nil)
		repository := newTestRepository(namespace, "repository", &specData)
		repository.Spec.OCMConfig = []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(foreign)}
		Expect(strictClient.Create(ctx, repository)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			test.DeleteObject(ctx, strictClient, repository)
		})

		test.WaitForNotReadyObjectWithMessage(ctx, strictClient, repository, v1alpha1.GetConfigurationFailedReason,
			`secrets "creds" is forbidden: service account strict/default may not get it in namespace strict-other`)

		serviceaccounttest.GrantOCMConfigReads(ctx, strictClient, other, namespace, serviceaccount.DefaultName)
		test.WaitForReadyObject(ctx, strictClient, repository, map[string]any{})
	})
})
