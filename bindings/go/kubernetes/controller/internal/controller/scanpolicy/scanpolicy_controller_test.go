package scanpolicy

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	conditions "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

const (
	// The repository as a Repository object usually spells it, with the legacy type the
	// service does not accept, and as the controller is to send it.
	legacyRepository  = `{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/ocm"}`
	currentRepository = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`

	componentName = "example.org/app"
)

// polls is the number of polls a test waits to see that nothing happens.
const polls = 6

var _ = Describe("ScanPolicy Controller", func() {
	var namespace *corev1.Namespace

	BeforeEach(func(ctx SpecContext) {
		namespace = test.NamespaceForTest(ctx)
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
	})

	// component creates a Ready Component that resolved the given version.
	component := func(ctx context.Context, name, version string) *v1alpha1.Component {
		GinkgoHelper()
		return test.MockComponent(ctx, name, namespace.Name, &test.MockComponentOptions{
			Client:   k8sClient,
			Recorder: events,
			Info: v1alpha1.ComponentInfo{
				RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(legacyRepository)},
				Component:      componentName,
				Version:        version,
			},
			Repository: "repository",
		})
	}

	// policyFor creates a ScanPolicy that references the Component with the given name.
	policyFor := func(ctx context.Context, name, componentRef string, mutate func(spec *v1alpha1.ScanPolicySpec)) *v1alpha1.ScanPolicy {
		GinkgoHelper()
		policy := &v1alpha1.ScanPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name},
			Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: componentRef}},
		}
		if mutate != nil {
			mutate(&policy.Spec)
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		return policy
	}

	// put waits until the policy was put n times and returns the last put.
	put := func(ctx context.Context, id string, n int) putCall {
		GinkgoHelper()
		var calls []putCall
		Eventually(func() int {
			calls = service.putsOf(id)
			return len(calls)
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", n))
		return calls[len(calls)-1]
	}

	// notReady waits until the policy is not ready for the given reason.
	notReady := func(ctx context.Context, policy *v1alpha1.ScanPolicy, reason, message string) {
		GinkgoHelper()
		test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, policy, reason, message)
	}

	// settle waits for a number of polls of the service, so that anything a change
	// could have caused has happened.
	settle := func(ctx context.Context) {
		GinkgoHelper()
		before := len(service.listed())
		Eventually(func() int { return len(service.listed()) }).
			WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", before+polls))
	}

	clean := odgv2.PolicySummary{
		Resources: 2, Artifacts: 2, Scanned: 2,
		Findings: []odgv2.FindingSummary{{Type: "finding/vulnerability", Severity: "CLEAN", Open: 0}},
	}

	It("mirrors a componentRef policy and copies its summary into the status", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := PolicyID(testCluster, namespace.Name, "app-scan")

		By("putting the policy with the id, tenant and origin of the object")
		call := put(ctx, id, 1)
		Expect(id).To(Equal("envtest." + namespace.Name + ".app-scan"))
		Expect(call.Request.Tenant).To(Equal("envtest/" + namespace.Name))
		Expect(call.Request.Origin).To(Equal(odgv2.Origin{Cluster: testCluster, Namespace: namespace.Name, Name: "app-scan"}))
		Expect(string(call.Request.Spec.Repository)).To(MatchJSON(currentRepository))
		call.Request.Spec.Repository = nil
		Expect(call.Request.Spec).To(Equal(odgv2.ScanPolicySpec{
			Component: componentName,
			Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
			Mode:      odgv2.ScanModeBinary,
			Recursive: new(true),
		}))

		By("defaulting the mode to Binary and holding the object with a finalizer")
		Eventually(komega.Object(policy)).WithTimeout(waitBound).WithContext(ctx).
			Should(HaveField("ObjectMeta.Finalizers", ContainElement(v1alpha1.ScanPolicyFinalizer)))
		Expect(policy.Spec.Mode).To(Equal(v1alpha1.ScanModeBinary))
		Expect(policy.Spec.Recursive).To(HaveValue(BeTrue()))

		By("being pending until the service resolved the resources")
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
		Expect(policy.Status.PolicyID).To(Equal(id))
		Expect(policy.Status.LastExpandedAt).To(BeNil())

		By("being pending while scans are queued")
		queuedAt := time.Now().Add(-time.Minute)
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Pending: 2, OldestPendingAt: &queuedAt}))
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "2 of 2 resource(s) are waiting for a scan")
		Expect(policy.Status.Resources).To(Equal(int32(2)))
		Expect(policy.Status.Pending).To(Equal(int32(2)))
		Expect(policy.Status.LastExpandedAt).NotTo(BeNil())
		Expect(policy.Status.OldestPendingSince).NotTo(BeNil())
		Expect(policy.Status.OldestPendingSince.Time).To(BeTemporally("~", queuedAt, time.Second))
		Expect(policy.Status.ObservedGeneration).To(BeZero(), "nothing was observed to completion yet")

		By("failing when a scan failed")
		scannedAt := time.Now()
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 1, Failed: 1, LastScanAt: &scannedAt}))
		notReady(ctx, policy, v1alpha1.ScanFailedReason, "scans of 1 of 2 resource(s) failed")
		Expect(policy.Status.OldestPendingSince).To(BeNil())

		By("being ready with the counts and worst severities of the service")
		revision := service.change(id, expanded(odgv2.PolicySummary{
			Resources: 2, Artifacts: 2, Scanned: 2, LastScanAt: &scannedAt,
			Findings: []odgv2.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 3}},
			Versions: []odgv2.VersionSummary{{
				Component: componentName, Version: "1.2.3", Resources: 2,
				Worst: []odgv2.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 3}},
			}},
		}))
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{
			"Status.SummaryRevision": revision,
			"Status.Resources":       int32(2),
			"Status.Scanned":         int32(2),
			"Status.Pending":         int32(0),
			"Status.Failed":          int32(0),
			"Status.Findings":        []v1alpha1.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 3}},
			"Status.Versions": []v1alpha1.VersionSummary{{
				Component: componentName, Version: "1.2.3", Resources: 2,
				Worst: []v1alpha1.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 3}},
			}},
		})
		Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
		Expect(policy.Status.LastScanAt).NotTo(BeNil())
		Expect(policy.Status.LastScanAt.Time).To(BeTemporally("~", scannedAt, time.Second))
		Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Message).To(Equal("scanned 2 of 2 resource(s)"))

		By("failing when the service could not resolve the resources")
		service.change(id, func(stored *odgv2.ScanPolicy) { stored.LastError = "component example.org/app not found" })
		notReady(ctx, policy, v1alpha1.ScanFailedReason, "component example.org/app not found")

		By("putting the spec again when the object changes")
		before := len(service.putsOf(id))
		Eventually(func(ctx context.Context) error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
				return err
			}
			policy.Spec.Versions = &v1alpha1.ScanVersionSelector{Constraint: ">=1.0.0", Latest: 2}
			policy.Spec.Resources = &v1alpha1.ScanResourceSelector{Types: []string{"ociImage"}}
			policy.Spec.Scanners = []string{"trivy"}
			policy.Spec.Mode = v1alpha1.ScanModeSBOMWithBinaryFallback
			policy.Spec.Interval = &metav1.Duration{Duration: 24 * time.Hour}
			policy.Spec.Suspend = true
			return k8sClient.Update(ctx, policy)
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		call = put(ctx, id, before+1)
		call.Request.Spec.Repository = nil
		Expect(call.Request.Spec).To(Equal(odgv2.ScanPolicySpec{
			Component:      componentName,
			Versions:       odgv2.VersionSelector{Constraint: ">=1.0.0", Latest: new(2)},
			Resources:      odgv2.ResourceSelector{Types: []string{"ociImage"}},
			Scanners:       []string{"trivy"},
			Mode:           odgv2.ScanModeSbomWithBinaryFallback,
			RescanInterval: "24h0m0s",
			Recursive:      new(true),
			Suspend:        new(true),
		}))
		stored, _ := service.stored(id)
		Expect(stored.Generation).To(Equal(int64(2)), "one change of the spec, however often it was put")
	})

	It("follows the version its Component resolves to", func(ctx SpecContext) {
		referenced := component(ctx, "app", "1.0.0")
		policyFor(ctx, "app-scan", "app", nil)
		id := PolicyID(testCluster, namespace.Name, "app-scan")
		Expect(put(ctx, id, 1).Request.Spec.Versions.Exact).To(Equal([]string{"1.0.0"}))

		before := len(service.putsOf(id))
		old := referenced.DeepCopy()
		referenced.Status.Component.Version = "1.1.0"
		Expect(k8sClient.Status().Patch(ctx, referenced, client.MergeFrom(old))).To(Succeed())

		Expect(put(ctx, id, before+1).Request.Spec.Versions.Exact).To(Equal([]string{"1.1.0"}))
	})

	It("waits for a Component that is not there and puts once it is ready", func(ctx SpecContext) {
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := PolicyID(testCluster, namespace.Name, "app-scan")

		notReady(ctx, policy, v1alpha1.ResourceIsNotAvailable, "failed to get ready component")
		Expect(service.putsOf(id)).To(BeEmpty())
		Expect(events.of(policy, v1alpha1.ResourceIsNotAvailable)).To(HaveLen(1), "one event however often it was retried")

		component(ctx, "app", "1.2.3")
		put(ctx, id, 1)
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
	})

	It("mirrors a resourceRef policy as exactly that resource", func(ctx SpecContext) {
		test.MockResource(ctx, "web", namespace.Name, &test.MockResourceOptions{
			ComponentRef: corev1.LocalObjectReference{Name: "app"},
			ComponentInfo: &v1alpha1.ComponentInfo{
				RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(legacyRepository)},
				Component:      "example.org/app/frontend",
				Version:        "2.0.0",
			},
			ResourceInfo: &v1alpha1.ResourceInfo{
				Name:          "web",
				Type:          "ociImage",
				Version:       "2.0.1",
				ExtraIdentity: map[string]string{"architecture": "arm64"},
				Access:        apiextensionsv1.JSON{Raw: []byte(`{"type":"ociArtifact","imageReference":"ghcr.io/acme/web:2.0.1"}`)},
			},
			Clnt:     k8sClient,
			Recorder: events,
		})

		policy := &v1alpha1.ScanPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "web-scan"},
			Spec: v1alpha1.ScanPolicySpec{
				ResourceRef: &corev1.LocalObjectReference{Name: "web"},
				Scanners:    []string{"trivy"},
				Mode:        v1alpha1.ScanModeSBOM,
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		id := PolicyID(testCluster, namespace.Name, "web-scan")

		call := put(ctx, id, 1)
		Expect(call.Request.Tenant).To(Equal(Tenant(testCluster, namespace.Name)))
		Expect(call.Request.Origin).To(Equal(odgv2.Origin{Cluster: testCluster, Namespace: namespace.Name, Name: "web-scan"}))
		Expect(string(call.Request.Spec.Repository)).To(MatchJSON(currentRepository))
		call.Request.Spec.Repository = nil
		Expect(call.Request.Spec).To(Equal(odgv2.ScanPolicySpec{
			Component: "example.org/app/frontend",
			Versions:  odgv2.VersionSelector{Exact: []string{"2.0.0"}},
			Resources: odgv2.ResourceSelector{Identities: []map[string]string{{"name": "web", "version": "2.0.1", "architecture": "arm64"}}},
			Scanners:  []string{"trivy"},
			Mode:      odgv2.ScanModeSbom,
			Recursive: new(false),
		}))

		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.Resources": int32(2)})
	})

	It("reports a failing service and retries with backoff", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := PolicyID(testCluster, namespace.Name, "app-scan")
		service.fail(id, odgv2.ErrorCodePermissionDenied, "the tenant is not yours")
		policy := policyFor(ctx, "app-scan", "app", nil)

		notReady(ctx, policy, v1alpha1.ScanServiceFailedReason, "the service answered 403 permission_denied: the tenant is not yours")

		By("retrying without anything changing in the cluster, at growing intervals")
		calls := service.putsOf(id)
		Eventually(func() int {
			calls = service.putsOf(id)
			return len(calls)
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", 8))
		Expect(calls[7].At.Sub(calls[6].At)).To(BeNumerically(">", calls[1].At.Sub(calls[0].At)))
		Expect(events.of(policy, v1alpha1.ScanServiceFailedReason)).To(HaveLen(1), "one event however often it was retried")

		By("recovering when the service answers again")
		service.heal(id)
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
	})

	It("writes the status only when the summary changed and emits one event per transition", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := PolicyID(testCluster, namespace.Name, "app-scan")
		put(ctx, id, 1)

		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(1))

		By("polling without a change: no reconciliation and no write")
		version, puts := policy.ResourceVersion, len(service.putsOf(id))
		settle(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.ResourceVersion).To(Equal(version), "the object was written although nothing changed")
		Expect(service.putsOf(id)).To(HaveLen(puts), "the object was reconciled although nothing changed")

		By("many revisions between two polls: one reconciliation")
		var revision int64
		service.mu.Lock()
		for range 20 {
			service.revision++
			revision = service.revision
		}
		service.policies[id].SummaryRevision = revision
		service.policies[id].Summary.Scanned = 1
		service.mu.Unlock()
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.SummaryRevision": revision, "Status.Scanned": int32(1)})
		settle(ctx)
		Expect(service.putsOf(id)).To(HaveLen(puts + 1))

		By("a new revision with the same summary: reconciled, one write for the revision, no event")
		for range 3 {
			revision = service.change(id, func(*odgv2.ScanPolicy) {})
			test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.SummaryRevision": revision})
		}
		settle(ctx)
		Expect(service.putsOf(id)).To(HaveLen(puts + 4))
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(1), "ready all along is one event")

		By("failing and succeeding again: one event each")
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 1, Failed: 1}))
		notReady(ctx, policy, v1alpha1.ScanFailedReason, "")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		Expect(events.of(policy, v1alpha1.ScanFailedReason)).To(HaveLen(1))
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(2))
		Expect(events.of(policy, v1alpha1.ScanPendingReason)).To(BeEmpty(), "pending is no event")
	})

	It("deletes the policy in the service before the object goes", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := PolicyID(testCluster, namespace.Name, "app-scan")

		By("keeping the object while the service refuses")
		policy := policyFor(ctx, "app-scan", "app", nil)
		put(ctx, id, 1)
		service.fail(id, odgv2.ErrorCodeInternal, "the database is away")
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		notReady(ctx, policy, v1alpha1.DeletionFailedReason, "the service answered 500 internal: the database is away")
		Expect(controllerutil.ContainsFinalizer(policy, v1alpha1.ScanPolicyFinalizer)).To(BeTrue())

		By("letting it go once the service deleted the policy, which keeps everything else")
		service.heal(id)
		test.DeleteObject(ctx, k8sClient, policy)
		stored, known := service.stored(id)
		Expect(known).To(BeTrue(), "a deleted policy is kept by the service")
		Expect(stored.DeletedAt).NotTo(BeNil())
		Expect(service.deletesOf(id)).To(BeNumerically(">=", 2))

		By("bringing the policy back when the object is created again")
		policy = policyFor(ctx, "app-scan", "app", nil)
		Eventually(func() bool {
			stored, _ := service.stored(id)
			return stored.DeletedAt == nil
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())

		By("letting the object go when the service does not know the policy")
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
		Expect(controllerutil.ContainsFinalizer(policy, v1alpha1.ScanPolicyFinalizer)).To(BeTrue())
		service.forget(id)
		deletes := service.deletesOf(id)
		test.DeleteObject(ctx, k8sClient, policy)
		Expect(service.deletesOf(id)).To(Equal(deletes+1), "the service answered 404 and was not asked again")
		_, known = service.stored(id)
		Expect(known).To(BeFalse())
	})

	It("refuses an object that references both or neither", func(ctx SpecContext) {
		for name, spec := range map[string]v1alpha1.ScanPolicySpec{
			"neither": {},
			"both": {
				ComponentRef: &corev1.LocalObjectReference{Name: "app"},
				ResourceRef:  &corev1.LocalObjectReference{Name: "web"},
			},
		} {
			err := k8sClient.Create(ctx, &v1alpha1.ScanPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name},
				Spec:       spec,
			})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", name, err)
			Expect(err).To(MatchError(ContainSubstring("exactly one of componentRef or resourceRef must be set")))
		}

		err := k8sClient.Create(ctx, &v1alpha1.ScanPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "mode"},
			Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}, Mode: "Fast"},
		})
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
	})
})
