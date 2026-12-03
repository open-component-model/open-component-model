package scanpolicy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
	// The repository as a Repository object usually spells it, with a legacy name of
	// its type. The controller sends it as it is: the service knows the names.
	legacyRepository = `{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/ocm"}`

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

	// resolve makes a Component resolve another version, as its controller does.
	resolve := func(ctx context.Context, referenced *v1alpha1.Component, version string) {
		GinkgoHelper()
		old := referenced.DeepCopy()
		referenced.Status.Component.Version = version
		Expect(k8sClient.Status().Patch(ctx, referenced, client.MergeFrom(old))).To(Succeed())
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

	// edit changes the spec of a ScanPolicy.
	edit := func(ctx context.Context, policy *v1alpha1.ScanPolicy, mutate func(spec *v1alpha1.ScanPolicySpec)) {
		GinkgoHelper()
		Eventually(func(ctx context.Context) error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
				return err
			}
			mutate(&policy.Spec)
			return k8sClient.Update(ctx, policy)
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
	}

	// settle waits for a number of polls of the service, so that anything a change
	// could have caused has happened.
	settle := func(ctx context.Context) {
		GinkgoHelper()
		before := len(service.listed())
		Eventually(func() int { return len(service.listed()) }).
			WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", before+polls))
	}

	// put waits until the policy was put n times and returns the last put. It then lets
	// the polls pass that were under way when the policy was put: what such a poll
	// lists of the policy may be older than the put, so that the controller puts again
	// rather than trust it, and a test that counts puts is to see none of those.
	put := func(ctx context.Context, id string, n int) putCall {
		GinkgoHelper()
		var calls []putCall
		Eventually(func() int {
			calls = service.putsOf(id)
			return len(calls)
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", n))
		settle(ctx)
		return calls[len(calls)-1]
	}

	// notReady waits until the policy is not ready for the given reason.
	notReady := func(ctx context.Context, policy *v1alpha1.ScanPolicy, reason, message string) {
		GinkgoHelper()
		test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, policy, reason, message)
	}

	// origin is the origin the controller puts the policy of an object with.
	origin := func(name string) odgv2.Origin {
		return odgv2.Origin{Cluster: testCluster, ClusterUID: clusterUID, Namespace: namespace.Name, Name: name}
	}

	clean := odgv2.PolicySummary{
		Resources: 2, Artifacts: 2, Scanned: 2,
		Findings: []odgv2.FindingSummary{{Type: "finding/vulnerability", Severity: "CLEAN", Open: 0}},
	}

	It("mirrors a componentRef policy and copies its summary into the status", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")

		By("putting the policy with the id, tenant and origin of the object")
		call := put(ctx, id, 1)
		Expect(id).To(Equal("envtest." + namespace.Name + ".app-scan"))
		Expect(call.Request.Tenant).To(Equal("envtest/" + namespace.Name))
		Expect(call.Request.Origin).To(Equal(origin("app-scan")), "the origin carries the UID of the cluster")
		Expect(string(call.Request.Spec.Repository)).To(MatchJSON(legacyRepository), "the specification is passed on as the Repository spells it")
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
		Expect(policy.Spec.Recursive).To(BeNil(), "a default that is not stored is not shown where it does not apply")

		By("being pending until the service resolved the resources")
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
		Expect(policy.Status.PolicyID).To(Equal(id))
		Expect(policy.Status.LastExpandedAt).To(BeNil())
		Expect(policy.Status.ObservedGeneration).To(BeZero(), "the service has not resolved this generation yet")

		By("being pending while scans are queued")
		queuedAt := time.Now().Add(-time.Minute)
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Pending: 2, OldestPendingAt: &queuedAt}))
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "2 of 2 resource(s) are waiting for a scan")
		Expect(policy.Status.Resources).To(Equal(int32(2)))
		Expect(policy.Status.Pending).To(Equal(int32(2)))
		Expect(policy.Status.LastExpandedAt).NotTo(BeNil())
		Expect(policy.Status.OldestPendingSince).NotTo(BeNil())
		Expect(policy.Status.OldestPendingSince.Time).To(BeTemporally("~", queuedAt, time.Second))
		Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation), "the status describes this generation")

		By("failing when a scan failed")
		scannedAt := time.Now()
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 1, Failed: 1, LastScanAt: &scannedAt}))
		notReady(ctx, policy, v1alpha1.ScanFailedReason, "1 of 2 resource(s) failed: a scan of the resource failed, or the resource cannot be scanned")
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
		Expect(service.putsOf(id)).To(HaveLen(1), "the status followed the service without the policy being put again")

		By("putting the spec again when the object changes")
		edit(ctx, policy, func(spec *v1alpha1.ScanPolicySpec) {
			spec.Versions = &v1alpha1.ScanVersionSelector{Constraint: ">=1.0.0", Latest: 2}
			spec.Resources = &v1alpha1.ScanResourceSelector{Types: []string{"ociImage"}}
			spec.Scanners = []string{"trivy"}
			spec.Mode = v1alpha1.ScanModeSBOMWithBinaryFallback
			spec.Interval = &metav1.Duration{Duration: 2 * time.Hour}
			spec.RescanInterval = &metav1.Duration{Duration: 24 * time.Hour}
		})
		call = put(ctx, id, 2)
		call.Request.Spec.Repository = nil
		Expect(call.Request.Spec).To(Equal(odgv2.ScanPolicySpec{
			Component:      componentName,
			Versions:       odgv2.VersionSelector{Constraint: ">=1.0.0", Latest: new(2)},
			Resources:      odgv2.ResourceSelector{Types: []string{"ociImage"}},
			Scanners:       []string{"trivy"},
			Mode:           odgv2.ScanModeSbomWithBinaryFallback,
			Interval:       "2h0m0s",
			RescanInterval: "24h0m0s",
			Recursive:      new(true),
		}))
		settle(ctx)
		stored, _ := service.stored(id)
		Expect(stored.Generation).To(Equal(int64(2)), "one change of the spec, however often it was put")
	})

	It("is pending after a change until the service resolved what the object says now", func(ctx SpecContext) {
		referenced := component(ctx, "app", "1.0.0")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		Expect(put(ctx, id, 1).Request.Spec.Versions.Exact).To(Equal([]string{"1.0.0"}))
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		Expect(policy.Status.ObservedGeneration).To(Equal(int64(1)))

		By("editing the spec: the summary the service returns is that of the spec before")
		edit(ctx, policy, func(spec *v1alpha1.ScanPolicySpec) {
			spec.Resources = &v1alpha1.ScanResourceSelector{Names: []string{"web"}}
		})
		Expect(put(ctx, id, 2).Request.Spec.Resources.Names).To(Equal([]string{"web"}))
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources of the changed scan policy")
		Expect(policy.Generation).To(Equal(int64(2)))
		Expect(policy.Status.ObservedGeneration).To(Equal(int64(1)), "the status still describes the generation before")
		Expect(policy.Status.Resources).To(Equal(int32(2)), "the counts are those the service has")

		By("a summary of the spec before changes nothing about that")
		revision := service.change(id, func(stored *odgv2.ScanPolicy) { stored.Summary.Scanned = 1 })
		Eventually(komega.Object(policy)).WithTimeout(waitBound).WithContext(ctx).
			Should(HaveField("Status.SummaryRevision", revision))
		Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Reason).To(Equal(v1alpha1.ScanPendingReason))
		Expect(policy.Status.ObservedGeneration).To(Equal(int64(1)))

		By("being ready once the service resolved the new spec")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.ObservedGeneration": int64(2)})
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(2), "ready, pending, ready again")

		By("following the version its Component resolves to, which changes no generation")
		before := len(service.putsOf(id))
		resolve(ctx, referenced, "1.1.0")
		Expect(put(ctx, id, before+1).Request.Spec.Versions.Exact).To(Equal([]string{"1.1.0"}))
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources of the changed scan policy")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
	})

	It("shows that it is suspended", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", func(spec *v1alpha1.ScanPolicySpec) { spec.Suspend = true })
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")

		Expect(put(ctx, id, 1).Request.Spec.Suspend).To(HaveValue(BeTrue()))
		notReady(ctx, policy, v1alpha1.SuspendedReason, "the scan policy is suspended")
		Expect(policy.Status.ObservedGeneration).To(BeZero(), "nothing is resolved for a suspended policy")

		By("staying suspended whatever the service says about earlier scans")
		revision := service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Pending: 2}))
		Eventually(komega.Object(policy)).WithTimeout(waitBound).WithContext(ctx).
			Should(HaveField("Status.SummaryRevision", revision))
		Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Reason).To(Equal(v1alpha1.SuspendedReason))
		Expect(policy.Status.Pending).To(Equal(int32(2)))
		Expect(events.of(policy, v1alpha1.SuspendedReason)).To(BeEmpty(), "suspended is what the spec asks for and no event")

		By("resuming")
		edit(ctx, policy, func(spec *v1alpha1.ScanPolicySpec) { spec.Suspend = false })
		Expect(put(ctx, id, 2).Request.Spec.Suspend).To(BeNil())
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
	})

	It("waits for a Component that is not there and puts once it is ready", func(ctx SpecContext) {
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")

		notReady(ctx, policy, v1alpha1.ResourceIsNotAvailable, "failed to get ready component")
		Expect(service.putsOf(id)).To(BeEmpty())
		Expect(events.of(policy, v1alpha1.ResourceIsNotAvailable)).To(HaveLen(1), "one event however often it was retried")

		component(ctx, "app", "1.2.3")
		put(ctx, id, 1)
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
	})

	It("mirrors a resourceRef policy as exactly that resource", func(ctx SpecContext) {
		resource := test.MockResource(ctx, "web", namespace.Name, &test.MockResourceOptions{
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
		id := odgv2.PolicyID(testCluster, namespace.Name, "web-scan")

		call := put(ctx, id, 1)
		Expect(call.Request.Tenant).To(Equal(odgv2.Tenant(testCluster, namespace.Name)))
		Expect(call.Request.Origin).To(Equal(origin("web-scan")))
		Expect(string(call.Request.Spec.Repository)).To(MatchJSON(legacyRepository))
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

		By("following the resource the Resource resolves to")
		old := resource.DeepCopy()
		resource.Status.Resource.Version = "2.0.2"
		Expect(k8sClient.Status().Patch(ctx, resource, client.MergeFrom(old))).To(Succeed())
		Expect(put(ctx, id, 2).Request.Spec.Resources.Identities).To(Equal([]map[string]string{{"name": "web", "version": "2.0.2", "architecture": "arm64"}}))
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "changed scan policy")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)

		By("not being ready when the Resource is deleted, while the service keeps what was put")
		Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		notReady(ctx, policy, v1alpha1.ResourceIsNotAvailable, "failed to get ready resource")
		stored, known := service.stored(id)
		Expect(known).To(BeTrue())
		Expect(stored.DeletedAt).To(BeNil(), "the policy stays as it was put last")
		Expect(service.deletesOf(id)).To(BeZero())
		Expect(service.putsOf(id)).To(HaveLen(2))
	})

	It("reports a failing service and retries with backoff", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		service.fail(id, odgv2.ErrorCodePermissionDenied, "the tenant is not yours")
		policy := policyFor(ctx, "app-scan", "app", nil)

		notReady(ctx, policy, v1alpha1.ScanServiceFailedReason, "the service answered 403 permission_denied: the tenant is not yours")
		Expect(conditions.IsStalled(policy)).To(BeFalse(), "who asks may change without the object changing: the request is repeated")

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

	DescribeTable("stalls when the service refuses the policy for what it says, and tries again when something changes",
		func(ctx SpecContext, status int, code odgv2.ErrorCode, message, want string) {
			referenced := component(ctx, "app", "1.2.3")
			id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
			service.failWith(id, status, code, message)
			policy := policyFor(ctx, "app-scan", "app", nil)

			notReady(ctx, policy, v1alpha1.ScanPolicyRejectedReason, want)
			stalled := conditions.FindCondition(policy, v1alpha1.StalledCondition)
			Expect(stalled).NotTo(BeNil(), "the object is stalled: the same request would be refused again")
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
			Expect(stalled.Reason).To(Equal(v1alpha1.ScanPolicyRejectedReason))
			Expect(stalled.Message).To(ContainSubstring(want))

			By("not asking again by itself")
			settle(ctx)
			Expect(service.putsOf(id)).To(HaveLen(1))
			Expect(events.of(policy, v1alpha1.ScanPolicyRejectedReason)).To(HaveLen(1))

			By("asking again when the object changes")
			edit(ctx, policy, func(spec *v1alpha1.ScanPolicySpec) { spec.Scanners = []string{"trivy"} })
			Expect(put(ctx, id, 2).Request.Spec.Scanners).To(Equal([]string{"trivy"}))

			By("asking again when what it references changes")
			resolve(ctx, referenced, "1.2.4")
			Expect(put(ctx, id, 3).Request.Spec.Versions.Exact).To(Equal([]string{"1.2.4"}))
			settle(ctx)
			Expect(service.putsOf(id)).To(HaveLen(3))
			Expect(events.of(policy, v1alpha1.ScanPolicyRejectedReason)).To(HaveLen(1), "refused all along is one event")

			By("going on once the service accepts the policy")
			service.heal(id)
			resolve(ctx, referenced, "1.2.5")
			put(ctx, id, 4)
			notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
			Expect(conditions.IsStalled(policy)).To(BeFalse())
			service.change(id, expanded(clean))
			test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		},
		Entry("an invalid spec", http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, "spec.versions.constraint is no range",
			"the service answered 400 invalid_argument: spec.versions.constraint is no range"),
		Entry("an id that is taken", http.StatusConflict, odgv2.ErrorCodeConflict, "the scan policy belongs to another tenant",
			"the service answered 409 conflict: the scan policy belongs to another tenant"),
		Entry("a spec the service cannot process", http.StatusUnprocessableEntity, odgv2.ErrorCodeInvalidArgument, "the repository cannot be read",
			"the service answered 422 invalid_argument: the repository cannot be read"),
		Entry("a repository the tenant may not read", http.StatusUnprocessableEntity, odgv2.ErrorCodeRepositoryNotAllowed,
			`tenant "envtest/team" may not read repository ghcr.io/acme/ocm: the location is not in the allow-list of the tenant`,
			"the service answered 422 repository_not_allowed: tenant"),
		Entry("a repository of a type the service does not read", http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument,
			`spec.repository: unknown repository type "S3Repository/v1"`,
			`the service answered 400 invalid_argument: spec.repository: unknown repository type "S3Repository/v1"`),
	)

	It("waits for the summary of an expanded spec before it is ready", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		put(ctx, id, 1)
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)

		By("expanding a changed spec: the summary is still that of the selection before")
		edit(ctx, policy, func(spec *v1alpha1.ScanPolicySpec) { spec.Scanners = []string{"trivy"} })
		put(ctx, id, 2)
		service.change(id, resolved())
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to summarise the resources of the changed scan policy")
		settle(ctx)
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "waiting for the service to summarise the resources of the changed scan policy")

		By("summarising it: the same counts, for the new generation, under a new revision")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
	})

	It("writes the status only when the summary changed and emits one event per transition", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		policy := policyFor(ctx, "app-scan", "app", nil)
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		put(ctx, id, 1)

		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(1))

		By("polling without a change: no reconciliation and no write")
		version := policy.ResourceVersion
		settle(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.ResourceVersion).To(Equal(version), "the object was written although nothing changed")

		By("many revisions between two polls: one write")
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
		version = policy.ResourceVersion
		settle(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.ResourceVersion).To(Equal(version))

		By("a new revision with the same summary: one write for the revision, no event")
		for range 3 {
			revision = service.change(id, func(*odgv2.ScanPolicy) {})
			test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.SummaryRevision": revision})
		}
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(1), "ready all along is one event")

		By("failing and succeeding again: one event each")
		service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 1, Failed: 1}))
		notReady(ctx, policy, v1alpha1.ScanFailedReason, "")
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		Expect(events.of(policy, v1alpha1.ScanFailedReason)).To(HaveLen(1))
		Expect(events.of(policy, v1alpha1.ScanSucceededReason)).To(HaveLen(2))
		Expect(events.of(policy, v1alpha1.ScanPendingReason)).To(BeEmpty(), "pending is no event")

		By("all of it without putting the policy again: what the poller listed was enough")
		settle(ctx)
		Expect(service.putsOf(id)).To(HaveLen(1))
	})

	It("deletes the policy in the service before the object goes", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")

		By("keeping the object while the service refuses")
		policy := policyFor(ctx, "app-scan", "app", nil)
		put(ctx, id, 1)
		notReady(ctx, policy, v1alpha1.ScanPendingReason, "")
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
		Expect(service.getsOf(id)).To(BeZero(), "the status recorded the id: the policy was the object's own")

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

	It("deletes the policy its status records under another id too", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		// The policy the object was mirrored as while the controller ran with another
		// cluster id.
		previous := mirrored("renamed", namespace.Name, "app-scan")
		service.add(previous)

		policy := policyFor(ctx, "app-scan", "app", nil)
		put(ctx, id, 1)
		service.change(id, expanded(clean))
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.PolicyID": id})

		By("recording the old id, as the status of an object has it after the cluster id changed")
		record := func(recorded string) {
			GinkgoHelper()
			Eventually(func(ctx context.Context) error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
					return err
				}
				old := policy.DeepCopy()
				policy.Status.PolicyID = recorded
				return k8sClient.Status().Patch(ctx, policy, client.MergeFrom(old))
			}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		}
		record(previous.ID)

		By("keeping the old id in the status while the old policy cannot be deleted")
		service.fail(previous.ID, odgv2.ErrorCodeInternal, "the database is away")
		service.change(id, func(*odgv2.ScanPolicy) {})
		notReady(ctx, policy, v1alpha1.ScanServiceFailedReason, "failed to delete scan policy "+previous.ID)
		Expect(policy.Status.PolicyID).To(Equal(previous.ID))

		By("deleting the old policy after the new one is stored, and recording the new id")
		service.heal(previous.ID)
		test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.PolicyID": id})
		old, _ := service.stored(previous.ID)
		Expect(old.DeletedAt).NotTo(BeNil())
		current, _ := service.stored(id)
		Expect(current.DeletedAt).To(BeNil())

		By("deleting both when the object is deleted with the old id in its status")
		service.add(previous)
		record(previous.ID)
		test.DeleteObject(ctx, k8sClient, policy)
		old, _ = service.stored(previous.ID)
		Expect(old.DeletedAt).NotTo(BeNil(), "the policy the status records")
		current, _ = service.stored(id)
		Expect(current.DeletedAt).NotTo(BeNil(), "the policy with the id of the object, whose origin is the object")
	})

	It("leaves the policy of another cluster with the same cluster id alone", func(ctx SpecContext) {
		component(ctx, "app", "1.2.3")
		id := odgv2.PolicyID(testCluster, namespace.Name, "app-scan")
		foreign := mirrored(testCluster, namespace.Name, "app-scan")
		foreign.Origin.ClusterUID = "the-uid-of-another-cluster"
		service.add(foreign)

		By("being refused the id: two clusters are configured with one cluster id")
		policy := policyFor(ctx, "app-scan", "app", nil)
		notReady(ctx, policy, v1alpha1.ScanPolicyRejectedReason, "the service answered 409 conflict")
		Expect(conditions.IsStalled(policy)).To(BeTrue())
		Expect(policy.Status.PolicyID).To(BeEmpty(), "the policy never was the object's")

		By("not being woken by what happens to the other cluster's policy")
		puts := len(service.putsOf(id))
		service.change(id, expanded(clean))
		settle(ctx)
		Expect(service.putsOf(id)).To(HaveLen(puts))

		By("letting the object go without deleting the other cluster's policy")
		test.DeleteObject(ctx, k8sClient, policy)
		Expect(service.getsOf(id)).To(BeNumerically(">=", 1), "the origin of the stored policy was looked at")
		Expect(service.deletesOf(id)).To(BeZero())
		stored, _ := service.stored(id)
		Expect(stored.DeletedAt).To(BeNil())
		Expect(stored.Origin.ClusterUID).To(Equal("the-uid-of-another-cluster"))
	})

	// The text of a spec names its namespace: no punctuation, and no more than a
	// namespace has room for.
	It("puts nothing when a controller starts and deletes orphans", func(ctx SpecContext) {
		const objects = 12
		component(ctx, "app", "1.2.3")

		By("objects that are mirrored and ready")
		policies := make([]*v1alpha1.ScanPolicy, 0, objects)
		for i := range objects {
			policies = append(policies, policyFor(ctx, fmt.Sprintf("scan-%02d", i), "app", nil))
		}
		versions := map[string]string{}
		for _, policy := range policies {
			id := odgv2.PolicyID(testCluster, namespace.Name, policy.Name)
			put(ctx, id, 1)
			service.change(id, expanded(clean))
		}
		for _, policy := range policies {
			test.WaitForReadyObject(ctx, k8sClient, policy, nil)
		}
		settle(ctx)
		for _, policy := range policies {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			versions[policy.Name] = policy.ResourceVersion
			Expect(service.putsOf(odgv2.PolicyID(testCluster, namespace.Name, policy.Name))).To(HaveLen(1))
		}

		By("policies without object: this cluster's own, one without a cluster UID and one of another cluster")
		own := mirrored(testCluster, namespace.Name, "gone")
		own.Origin.ClusterUID = clusterUID
		unmarked := mirrored(testCluster, namespace.Name, "unmarked")
		foreign := mirrored(testCluster, namespace.Name, "foreign")
		foreign.Origin.ClusterUID = "the-uid-of-another-cluster"
		for _, policy := range []odgv2.ScanPolicy{own, unmarked, foreign} {
			service.add(policy)
		}
		settle(ctx)
		Expect(service.deletesOf(own.ID)).To(BeZero(), "a running controller does not look for orphans again")

		By("another controller starts, as after a restart or a change of the leader")
		_, stop := startManager(&eventLog{})
		DeferCleanup(stop)

		Eventually(func() bool {
			stored, _ := service.stored(own.ID)
			return stored.DeletedAt != nil
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue(), "the policy of an object that is gone is deleted")
		settle(ctx)
		settle(ctx)

		for _, policy := range policies {
			id := odgv2.PolicyID(testCluster, namespace.Name, policy.Name)
			Expect(service.putsOf(id)).To(HaveLen(1), "%s was put again although the service stores it as the object wants it", id)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			Expect(policy.ResourceVersion).To(Equal(versions[policy.Name]), "%s was written although nothing changed", id)
		}
		for _, kept := range []odgv2.ScanPolicy{unmarked, foreign} {
			stored, _ := service.stored(kept.ID)
			Expect(stored.DeletedAt).To(BeNil(), "%s is not known to be this cluster's", kept.ID)
			Expect(service.deletesOf(kept.ID)).To(BeZero())
		}
		Expect(service.deletesOf(own.ID)).To(Equal(1))

		By("the controller that started follows a change like the one that was running")
		id := odgv2.PolicyID(testCluster, namespace.Name, policies[0].Name)
		revision := service.change(id, expanded(odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 1, Failed: 1}))
		notReady(ctx, policies[0], v1alpha1.ScanFailedReason, "1 of 2 resource(s) failed")
		Expect(policies[0].Status.SummaryRevision).To(Equal(revision))
		settle(ctx)
		Expect(service.putsOf(id)).To(HaveLen(1))
	})

	It("refuses objects that could not be mirrored", func(ctx SpecContext) {
		componentRef := &corev1.LocalObjectReference{Name: "app"}
		resourceRef := &corev1.LocalObjectReference{Name: "web"}
		duration := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

		for name, tc := range map[string]struct {
			name string
			spec v1alpha1.ScanPolicySpec
			want string
		}{
			"neither reference": {
				spec: v1alpha1.ScanPolicySpec{},
				want: "exactly one of componentRef or resourceRef must be set",
			},
			"both references": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, ResourceRef: resourceRef},
				want: "exactly one of componentRef or resourceRef must be set",
			},
			"a component reference without name": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{}},
				want: "componentRef.name must be set",
			},
			"a resource reference without name": {
				spec: v1alpha1.ScanPolicySpec{ResourceRef: &corev1.LocalObjectReference{}},
				want: "resourceRef.name must be set",
			},
			"a name the id has no room for": {
				name: strings.Repeat("a", 64),
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef},
				want: "metadata.name must be at most 63 characters long",
			},
			"an unknown mode": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Mode: "Fast"},
				want: "spec.mode",
			},
			"versions with resourceRef": {
				spec: v1alpha1.ScanPolicySpec{ResourceRef: resourceRef, Versions: &v1alpha1.ScanVersionSelector{Latest: 2}},
				want: "versions, resources and recursive cannot be set with resourceRef",
			},
			"resources with resourceRef": {
				spec: v1alpha1.ScanPolicySpec{ResourceRef: resourceRef, Resources: &v1alpha1.ScanResourceSelector{Names: []string{"web"}}},
				want: "versions, resources and recursive cannot be set with resourceRef",
			},
			"recursive with resourceRef": {
				spec: v1alpha1.ScanPolicySpec{ResourceRef: resourceRef, Recursive: new(false)},
				want: "versions, resources and recursive cannot be set with resourceRef",
			},
			"an empty scanner name": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Scanners: []string{"trivy", ""}},
				want: "spec.scanners[1]",
			},
			"a scanner twice": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Scanners: []string{"trivy", "trivy"}},
				want: "Duplicate value",
			},
			"an empty resource type": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Resources: &v1alpha1.ScanResourceSelector{Types: []string{""}}},
				want: "spec.resources.types[0]",
			},
			"a resource type twice": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Resources: &v1alpha1.ScanResourceSelector{Types: []string{"ociImage", "ociImage"}}},
				want: "Duplicate value",
			},
			"an empty resource name": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Resources: &v1alpha1.ScanResourceSelector{Names: []string{""}}},
				want: "spec.resources.names[0]",
			},
			"a resource name twice": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Resources: &v1alpha1.ScanResourceSelector{Names: []string{"web", "web"}}},
				want: "Duplicate value",
			},
			"an interval below a minute": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Interval: duration(time.Second)},
				want: "interval must be at least 1m",
			},
			"an interval of zero": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Interval: duration(0)},
				want: "interval must be at least 1m",
			},
			"a negative interval": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Interval: duration(-time.Hour)},
				want: "interval must be at least 1m",
			},
			"a rescan interval below an hour": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, RescanInterval: duration(59 * time.Minute)},
				want: "rescanInterval must be at least 1h",
			},
			"a negative rescan interval": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, RescanInterval: duration(-24 * time.Hour)},
				want: "rescanInterval must be at least 1h",
			},
			"releasedAfter alone": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Versions: &v1alpha1.ScanVersionSelector{ReleasedAfter: new(metav1.Now())}},
				want: "releasedAfter narrows the versions that constraint or latest select and cannot be set alone",
			},
			"latest of zero versions": {
				spec: v1alpha1.ScanPolicySpec{ComponentRef: componentRef, Versions: &v1alpha1.ScanVersionSelector{Latest: -1}},
				want: "spec.versions.latest",
			},
		} {
			objectName := tc.name
			if objectName == "" {
				objectName = "refused"
			}
			err := k8sClient.Create(ctx, &v1alpha1.ScanPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: objectName},
				Spec:       tc.spec,
			})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", name, err)
			Expect(err).To(MatchError(ContainSubstring(tc.want)), name)
		}

		By("accepting what is at the limits")
		for name, spec := range map[string]v1alpha1.ScanPolicySpec{
			strings.Repeat("a", 63): {ComponentRef: componentRef},
			"intervals": {
				ComponentRef: componentRef, Interval: duration(time.Minute), RescanInterval: duration(time.Hour),
			},
			"released-after-latest": {
				ComponentRef: componentRef, Versions: &v1alpha1.ScanVersionSelector{Latest: 1, ReleasedAfter: new(metav1.Now())},
			},
			"released-after-constraint": {
				ComponentRef: componentRef, Versions: &v1alpha1.ScanVersionSelector{Constraint: ">=1.0.0", ReleasedAfter: new(metav1.Now())},
			},
			"not-recursive": {
				ComponentRef: componentRef, Recursive: new(false),
				Resources: &v1alpha1.ScanResourceSelector{Types: []string{"ociImage", "blob"}, Names: []string{"web", "worker"}},
				Scanners:  []string{"trivy", "grype"},
			},
			"resource": {ResourceRef: resourceRef, Scanners: []string{"trivy"}, Mode: v1alpha1.ScanModeSBOM},
		} {
			created := &v1alpha1.ScanPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name}, Spec: spec}
			Expect(k8sClient.Create(ctx, created)).To(Succeed(), name)
			if spec.ResourceRef != nil {
				Expect(created.Spec.Recursive).To(BeNil(), "no default is shown where it does not apply")
			}
			// The object references nothing that exists: it is not left to be retried.
			test.DeleteObject(ctx, k8sClient, created)
		}
	})
})
