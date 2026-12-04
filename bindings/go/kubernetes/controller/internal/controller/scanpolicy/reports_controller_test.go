package scanpolicy

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	conditions "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

// resourceBlock is the first of the block of resource ids that was handed out last to a
// spec that needs resources of its own (see nextResources).
var resourceBlock int64 = 1000

// nextResources returns the first of a hundred resource ids no other spec uses.
func nextResources() int64 {
	resourceBlock += 100
	return resourceBlock
}

var _ = Describe("ScanPolicy reports", func() {
	var (
		namespace *corev1.Namespace
		tenant    string
	)

	BeforeEach(func(ctx SpecContext) {
		// The names of these specs are sentences with commas: no names of a namespace.
		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "reports-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		tenant = odgv2.Tenant(testCluster, namespace.Name)
	})

	// scanned is the summary of a policy whose resources were all scanned. What it
	// counts is of no concern here: a report follows the revision of the summary.
	scanned := odgv2.PolicySummary{Resources: 1, Artifacts: 1, Scanned: 1}

	// mockComponent creates the Ready Component the ScanPolicy objects refer to.
	mockComponent := func(ctx context.Context) {
		GinkgoHelper()
		test.MockComponent(ctx, "app", namespace.Name, &test.MockComponentOptions{
			Client:   k8sClient,
			Recorder: events,
			Info: v1alpha1.ComponentInfo{
				RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(legacyRepository)},
				Component:      componentName,
				Version:        "1.2.3",
			},
			Repository: "repository",
		})
	}

	// newPolicy creates a Ready Component and a ScanPolicy that refers to it, and waits
	// until the policy is mirrored and its reports are published for the first time:
	// none, because the fake reports no resources yet. It returns the id of the policy.
	newPolicy := func(ctx context.Context, name string) (*v1alpha1.ScanPolicy, string) {
		GinkgoHelper()
		mockComponent(ctx)
		policy := &v1alpha1.ScanPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name},
			Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		id := odgv2.PolicyID(testCluster, namespace.Name, name)
		Eventually(func() int { return len(service.putsOf(id)) }).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", 1))
		return policy, id
	}

	// condition returns the ReportsPublished condition of the policy as it is in the
	// cluster now.
	condition := func(ctx context.Context, policy *v1alpha1.ScanPolicy) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		return conditions.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
	}

	// publishedAt waits until the reports of the policy are published for the revision.
	publishedAt := func(ctx context.Context, policy *v1alpha1.ScanPolicy, revision int64, message string) {
		GinkgoHelper()
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			published := conditions.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
			g.Expect(published).NotTo(BeNil())
			g.Expect(published.Reason).To(Equal(v1alpha1.PublishedReason), published.Message)
			g.Expect(published.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(policy.Status.ReportsRevision).To(Equal(revision))
			g.Expect(published.Message).To(Equal(message))
			g.Expect(published.ObservedGeneration).To(Equal(policy.Generation))
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
	}

	// notPublished waits until the policy says that its reports are not published, and
	// why.
	notPublished := func(ctx context.Context, policy *v1alpha1.ScanPolicy, reason, message string) {
		GinkgoHelper()
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			published := conditions.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
			g.Expect(published).NotTo(BeNil())
			g.Expect(published.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(published.Reason).To(Equal(reason), published.Message)
			g.Expect(published.Message).To(ContainSubstring(message))
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
	}

	// reportsOf returns the reports of the policy that are in the cluster, by name.
	reportsOf := func(ctx context.Context, policy *v1alpha1.ScanPolicy) map[string]openreportsv1alpha1.Report {
		GinkgoHelper()
		list := &openreportsv1alpha1.ReportList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(policy.Namespace), client.MatchingLabels{labelPolicy: policy.Name})).To(Succeed())
		reports := make(map[string]openreportsv1alpha1.Report, len(list.Items))
		for _, report := range list.Items {
			reports[report.Name] = report
		}
		return reports
	}

	// settle waits for a number of polls, so that whatever a change could have caused
	// has happened.
	settle := func(ctx context.Context) {
		GinkgoHelper()
		before := len(service.listed())
		Eventually(func() int { return len(service.listed()) }).
			WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", before+polls))
	}

	// digests returns the digest of every report: what it says.
	digests := func(reports map[string]openreportsv1alpha1.Report) map[string]string {
		out := make(map[string]string, len(reports))
		for name, report := range reports {
			out[name] = report.Annotations[annotationDigest]
		}
		return out
	}

	It("publishes the findings of a resource, owned by the ScanPolicy, and reads nothing while nothing changes", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "app-scan")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")
		Expect(reportsOf(ctx, policy)).To(BeEmpty())
		Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Reason).To(Equal(v1alpha1.ScanPendingReason),
			"that there is nothing to report yet is published; whether the scans are done is another matter")

		By("writing one report with a result per open finding once the resource was scanned")
		critical := vulnerability(tenant, 1, "CRITICAL", 8)
		critical.Platforms = []string{"linux/amd64", "linux/arm64"}
		accepted := vulnerability(tenant, 2, "HIGH", 4)
		triaged(&accepted)
		licence := finding(tenant, 3, "finding/license", "license", "zlib|1.3|GPL-3.0-only", "BLOCKER", 16,
			map[string]any{"package_name": "zlib", "package_version": "1.3", "license": map[string]any{"name": "GPL-3.0-only"}})
		service.setReports(id, resourceReport(tenant, 7, "image", "grype", "license", "trivy"))
		service.setFindings(7, critical, accepted, licence)
		revision := service.change(id, expanded(scanned))
		publishedAt(ctx, policy, revision, "3 result(s) of 1 resource(s) in 1 report(s)")
		Expect(conditions.IsReady(policy)).To(BeTrue())

		reports := reportsOf(ctx, policy)
		Expect(reports).To(HaveKey("app-scan-7-0"))
		Expect(reports).To(HaveLen(1))
		report := reports["app-scan-7-0"]
		Expect(report.OwnerReferences).To(Equal([]metav1.OwnerReference{{
			APIVersion: "delivery.ocm.software/v1alpha1", Kind: "ScanPolicy", Name: "app-scan", UID: policy.UID,
			Controller: new(true), BlockOwnerDeletion: new(true),
		}}), "what the garbage collector deletes the report with its ScanPolicy by")
		Expect(report.Labels).To(Equal(map[string]string{
			labelManagedBy: managedBy, labelPolicy: "app-scan", labelResourceID: "7", labelChunk: "0",
		}))
		Expect(report.Annotations).To(HaveKeyWithValue(annotationComponent, componentName))
		Expect(report.Annotations).To(HaveKeyWithValue(annotationResource, "image"))
		Expect(report.Annotations).To(HaveKey(annotationDigest))
		Expect(report.Source).To(Equal("odg"))
		component := &v1alpha1.Component{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: "app"}, component)).To(Succeed())
		Expect(component.UID).NotTo(BeEmpty())
		Expect(report.Scope).To(Equal(&corev1.ObjectReference{
			APIVersion: "delivery.ocm.software/v1alpha1", Kind: "Component", Namespace: namespace.Name, Name: "app", UID: component.UID,
		}), "the scope is the Component the ScanPolicy refers to, the object itself")
		Expect(report.Annotations).To(HaveKeyWithValue(annotationScope, string(component.UID)))
		Expect(report.Configuration.Limits.MaxResults).To(Equal(testMaxResults))
		// grype scanned and has nothing open. trivy and the licence scanner each have a
		// finding that fails.
		Expect(report.Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 2, Skip: 1}))
		wanted := []openreportsv1alpha1.ReportResult{findingResult(&licence), findingResult(&critical), findingResult(&accepted)}
		identify(policy, 7, wanted)
		Expect(report.Results).To(Equal(wanted), "what fails first, worst first, then what was triaged away")
		Expect(report.Results[1]).To(Equal(openreportsv1alpha1.ReportResult{
			Source: "trivy", Policy: "CVE-2026-0001", Rule: "lib1@1.0.0", Category: "finding/vulnerability",
			Severity: "critical", Result: "fail", Scored: true, Description: "an overflow in lib1",
			Timestamp: metav1.Timestamp{Seconds: day(2).Unix()},
			Properties: map[string]string{
				"id": "1", "severity": "CRITICAL", "effective_severity": "CRITICAL", "due_date": "2026-12-03",
				"digest": testDigest, "platforms": "linux/amd64,linux/arm64", "triage_policy": testTriagePolicy, "tenant": tenant,
				"resultID": wanted[1].Properties[propertyResultID],
			},
		}))
		ids := map[string]struct{}{}
		for _, result := range report.Results {
			Expect(result.Properties[propertyResultID]).To(MatchRegexp(`^[0-9a-f]{32}$`))
			ids[result.Properties[propertyResultID]] = struct{}{}
		}
		Expect(ids).To(HaveLen(3), "every result has an id of its own")

		By("reading and writing nothing while the summary has the revision the reports were published for")
		readBefore, clusterBefore, version := service.reads(), cluster.now(), policy.ResourceVersion
		settle(ctx)
		Expect(service.reads()).To(Equal(readBefore))
		Expect(cluster.since(clusterBefore)).To(Equal(calls{}))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.ResourceVersion).To(Equal(version))

		By("reading no finding and writing nothing when the summary changed and the resource did not")
		Expect(report.Annotations).To(HaveKeyWithValue(annotationRevision, service.revisionOf(7)),
			"the report is marked with the revision of its resource, which the summary of the policy does not move")
		Expect(report.Annotations).To(HaveKeyWithValue(annotationResults, "3"))
		revision = service.change(id, func(*odgv2.ScanPolicy) {})
		publishedAt(ctx, policy, revision, "3 result(s) of 1 resource(s) in 1 report(s)")
		Expect(cluster.since(clusterBefore)).To(Equal(calls{Lists: 1}),
			"the reports are listed without their results, and neither read nor written nor marked")
		Expect(service.reads()).To(Equal(reads{ReportPages: readBefore.ReportPages + 1, FindingPages: readBefore.FindingPages}),
			"the service is asked what the policy reports about its resources, and for no finding")
		again := reportsOf(ctx, policy)
		Expect(digests(again)).To(Equal(digests(reports)))
		Expect(again["app-scan-7-0"].Results).To(Equal(report.Results))
		Expect(again["app-scan-7-0"].UID).To(Equal(report.UID))
		Expect(again["app-scan-7-0"].ResourceVersion).To(Equal(report.ResourceVersion))
	})

	It("writes the reports for the Component that is there, when it was created anew under its name", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "scoped")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")
		service.setReports(id, resourceReport(tenant, 7, "image", "trivy"))
		service.setFindings(7, vulnerability(tenant, 1, "HIGH", 4))
		revision := service.change(id, expanded(scanned))
		publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")

		key := client.ObjectKey{Namespace: namespace.Name, Name: "app"}
		first := &v1alpha1.Component{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())
		before := reportsOf(ctx, policy)["scoped-7-0"]
		Expect(before.Scope.UID).To(Equal(first.UID))

		By("deleting the Component and creating one of its name: no resource changed, and the summary has the revision it had")
		Expect(k8sClient.Delete(ctx, first)).To(Succeed())
		Eventually(func(ctx context.Context) bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &v1alpha1.Component{}))
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
		mockComponent(ctx)
		second := &v1alpha1.Component{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.UID).NotTo(Equal(first.UID))

		Eventually(func(g Gomega, ctx context.Context) {
			report := reportsOf(ctx, policy)["scoped-7-0"]
			g.Expect(report.Scope).NotTo(BeNil())
			g.Expect(report.Scope.UID).To(Equal(second.UID), "the scope is the object that is there now")
			g.Expect(report.Annotations).To(HaveKeyWithValue(annotationScope, string(second.UID)))
			g.Expect(report.Results).To(Equal(before.Results), "what it says about the resource is what it said, with the ids it had")
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")
	})

	It("keeps a resource with more results than a report holds in chunks, and writes the one chunk that changed", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "big")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")

		const total = 1200
		severities := []struct {
			id    string
			value int
		}{{"CRITICAL", 8}, {"HIGH", 4}, {"MEDIUM", 2}, {"LOW", 1}}
		findings := make([]odgv2.Finding, 0, total+1)
		for i := 1; i <= total; i++ {
			severity := severities[i%len(severities)]
			findings = append(findings, vulnerability(tenant, int64(i), severity.id, severity.value))
		}
		service.setReports(id, resourceReport(tenant, 7, "image", "grype", "trivy"))
		service.setFindings(7, findings...)

		// measure runs a change of the service, waits until the reports follow it and
		// returns what that cost: requests to the service and requests to the cluster.
		measure := func(message string, change func()) (reads, calls) {
			GinkgoHelper()
			readBefore, clusterBefore := service.reads(), cluster.now()
			change()
			publishedAt(ctx, policy, service.change(id, expanded(scanned)), message)
			after := service.reads()
			return reads{ReportPages: after.ReportPages - readBefore.ReportPages, FindingPages: after.FindingPages - readBefore.FindingPages},
				cluster.since(clusterBefore)
		}
		// chunkOf returns the name of the report that holds the result of a finding.
		chunkOf := func(reports map[string]openreportsv1alpha1.Report, findingID int64) string {
			GinkgoHelper()
			for name, report := range reports {
				for _, result := range report.Results {
					if result.Properties[propertyID] == strconv.FormatInt(findingID, 10) {
						return name
					}
				}
			}
			Fail(fmt.Sprintf("no report holds finding %d", findingID))
			return ""
		}
		// sizes returns the number of results of every report.
		sizes := func(reports map[string]openreportsv1alpha1.Report) map[string]int {
			out := make(map[string]int, len(reports))
			for name, report := range reports {
				out[name] = len(report.Results)
			}
			return out
		}
		// rewritten returns the names of the reports that say something else than before.
		rewritten := func(before, after map[string]openreportsv1alpha1.Report) []string {
			var names []string
			for name, report := range after {
				if was, ok := before[name]; !ok || was.Annotations[annotationDigest] != report.Annotations[annotationDigest] {
					names = append(names, name)
				}
			}
			return names
		}

		By("publishing 1200 findings as three reports: 500, 500 and 200 results")
		read, wrote := measure("1200 result(s) of 1 resource(s) in 3 report(s)", func() {})
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}), "the findings are read in pages of 500")
		Expect(wrote).To(Equal(calls{Lists: 1, Creates: 3}))
		first := reportsOf(ctx, policy)
		Expect(sizes(first)).To(Equal(map[string]int{"big-7-0": 500, "big-7-1": 500, "big-7-2": 200}))
		Expect(first["big-7-0"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 500}),
			"chunk 0 counts the scanner that has nothing open; beyond that every chunk counts its own results")
		Expect(first["big-7-1"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Fail: 500}))
		Expect(first["big-7-2"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Fail: 200}))
		Expect(first["big-7-2"].Labels).To(HaveKeyWithValue(labelChunk, "2"))
		Expect(first["big-7-0"].Results[0].Severity).To(Equal(severityCritical), "the worst come first")

		By("writing exactly one chunk for one new finding")
		read, wrote = measure("1201 result(s) of 1 resource(s) in 3 report(s)", func() {
			service.setFindings(7, append(findings, vulnerability(tenant, total+1, "CRITICAL", 8))...)
		})
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 3, Updates: 1, Marks: 1}),
			"the three chunks are read for what is in which, the one with room is written, and chunk 0 marked with the revision")
		second := reportsOf(ctx, policy)
		Expect(rewritten(first, second)).To(ConsistOf("big-7-2"))
		Expect(sizes(second)).To(Equal(map[string]int{"big-7-0": 500, "big-7-1": 500, "big-7-2": 201}))
		Expect(chunkOf(second, total+1)).To(Equal("big-7-2"), "although it is among the worst: no result moves for another one")

		By("writing exactly one chunk for one finding that is gone")
		var gone int64
		for i := range findings {
			if chunkOf(second, findings[i].ID) == "big-7-1" {
				gone = findings[i].ID
				break
			}
		}
		Expect(gone).NotTo(BeZero())
		remaining := make([]odgv2.Finding, 0, total)
		for i := range findings {
			if findings[i].ID != gone {
				remaining = append(remaining, findings[i])
			}
		}
		remaining = append(remaining, vulnerability(tenant, total+1, "CRITICAL", 8))
		read, wrote = measure("1200 result(s) of 1 resource(s) in 3 report(s)", func() { service.setFindings(7, remaining...) })
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 3, Updates: 1, Marks: 1}))
		third := reportsOf(ctx, policy)
		Expect(rewritten(second, third)).To(ConsistOf("big-7-1"))
		Expect(sizes(third)).To(Equal(map[string]int{"big-7-0": 500, "big-7-1": 499, "big-7-2": 201}))

		By("writing exactly one chunk for one finding that was triaged")
		var accepted int64
		for i := range remaining {
			if chunkOf(third, remaining[i].ID) == "big-7-0" {
				accepted = remaining[i].ID
				break
			}
		}
		Expect(accepted).NotTo(BeZero())
		read, wrote = measure("1200 result(s) of 1 resource(s) in 3 report(s)", func() { service.changeFinding(7, accepted, triaged) })
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 3, Updates: 1}), "chunk 0 is written, and marked with that write")
		fourth := reportsOf(ctx, policy)
		Expect(rewritten(third, fourth)).To(ConsistOf("big-7-0"))
		Expect(fourth["big-7-0"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 499, Skip: 1}))
		last := fourth["big-7-0"].Results[499]
		Expect(last.Properties[propertyID]).To(Equal(strconv.FormatInt(accepted, 10)), "what was triaged away comes last")
		Expect(last.Result).To(Equal(resultSkip))
		Expect(last.Severity).To(Equal(severityInfo))
		Expect(last.Properties).To(HaveKeyWithValue("rescoring_id", testRescoring))

		By("filling the gap a finding left before the last chunk grows")
		read, wrote = measure("1201 result(s) of 1 resource(s) in 3 report(s)", func() {
			service.setFindings(7, append(remaining, vulnerability(tenant, total+2, "LOW", 1))...)
			service.changeFinding(7, accepted, triaged)
		})
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 3, Updates: 1, Marks: 1}))
		fifth := reportsOf(ctx, policy)
		Expect(rewritten(fourth, fifth)).To(ConsistOf("big-7-1"))
		Expect(chunkOf(fifth, total+2)).To(Equal("big-7-1"))

		By("reading no finding and no report when the summary changed and the resource did not")
		read, wrote = measure("1201 result(s) of 1 resource(s) in 3 report(s)", func() {})
		Expect(read).To(Equal(reads{ReportPages: 1}))
		Expect(wrote).To(Equal(calls{Lists: 1}))
		Expect(rewritten(fifth, reportsOf(ctx, policy))).To(BeEmpty())

		By("marking the reports of a resource that has a new revision and says the same")
		read, wrote = measure("1201 result(s) of 1 resource(s) in 3 report(s)", func() { service.touch(7) })
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 3}))
		Expect(wrote).To(Equal(calls{Lists: 1, Marks: 1}), "the digests of the reports add up: none is read, chunk 0 is marked")
		Expect(rewritten(fifth, reportsOf(ctx, policy))).To(BeEmpty())
	})

	It("reads the findings of the resources that changed, and of no others, however many the policy selects", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "many")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")

		// Twenty resources: nineteen with three findings each and one with 600, which
		// are two pages of findings and two reports.
		const (
			resources     = 20
			small         = 3
			large         = int64(105)
			largeFindings = 600
			other         = int64(110)
		)
		reported := make([]odgv2.ResourceReport, 0, resources)
		findingID := int64(0)
		for n := range resources {
			resourceID := int64(101 + n)
			count := small
			if resourceID == large {
				count = largeFindings
			}
			findings := make([]odgv2.Finding, 0, count)
			for range count {
				findingID++
				findings = append(findings, vulnerability(tenant, findingID, "HIGH", 4))
			}
			report := resourceReport(tenant, resourceID, fmt.Sprintf("image-%d", n), "trivy")
			report.Open = count
			reported = append(reported, report)
			service.setFindings(resourceID, findings...)
		}
		service.setReports(id, reported...)
		const results = "657 result(s) of 20 resource(s) in 21 report(s)"

		// measure runs a change of the service, gives the summary of the policy a new
		// revision as the service does with it, waits until the reports follow and
		// returns what that cost: requests to the service and requests to the cluster.
		measure := func(change func()) (reads, calls) {
			GinkgoHelper()
			readBefore, clusterBefore := service.reads(), cluster.now()
			change()
			publishedAt(ctx, policy, service.change(id, expanded(odgv2.PolicySummary{Resources: resources, Artifacts: 1, Scanned: resources})), results)
			after := service.reads()
			return reads{ReportPages: after.ReportPages - readBefore.ReportPages, FindingPages: after.FindingPages - readBefore.FindingPages},
				cluster.since(clusterBefore)
		}
		// queried returns the resources findings were asked for since it was called last.
		seen := len(service.queriedResources())
		queried := func() [][]int64 {
			all := service.queriedResources()
			defer func() { seen = len(all) }()
			return all[seen:]
		}
		// holder returns the id of a finding the given report holds the result of.
		holder := func(name string) int64 {
			GinkgoHelper()
			held := reportsOf(ctx, policy)[name].Results
			Expect(held).NotTo(BeEmpty())
			findingID, err := strconv.ParseInt(held[0].Properties[propertyID], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			return findingID
		}

		By("publishing every resource the first time")
		read, wrote := measure(func() {})
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 2}), "one query for the findings of the twenty resources, two pages")
		Expect(wrote).To(Equal(calls{Lists: 1, Creates: resources + 1}))
		Expect(queried()).To(HaveLen(1))
		first := reportsOf(ctx, policy)
		Expect(first).To(HaveLen(resources + 1))

		By("reading only the findings of the one resource that changed, and writing only its report")
		read, wrote = measure(func() { service.changeFinding(other, holder("many-110-0"), triaged) })
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 1}))
		Expect(queried()).To(Equal([][]int64{{other}}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 1, Updates: 1}), "the mark comes with the write of chunk 0")

		By("reading the findings of the large resource alone when it changed, and writing the one chunk")
		read, wrote = measure(func() { service.changeFinding(large, holder("many-105-1"), triaged) })
		Expect(read).To(Equal(reads{ReportPages: 1, FindingPages: 2}), "600 findings are two pages")
		Expect(queried()).To(Equal([][]int64{{large}}))
		Expect(wrote).To(Equal(calls{Lists: 1, Gets: 2, Updates: 1, Marks: 1}),
			"its two chunks are read for what is in which, chunk 1 is written and chunk 0 marked with the revision")

		By("reading no finding when the summary of the policy changed and no resource did")
		read, wrote = measure(func() {})
		Expect(read).To(Equal(reads{ReportPages: 1}))
		Expect(queried()).To(BeEmpty())
		Expect(wrote).To(Equal(calls{Lists: 1}))

		// Whatever was written, the other resources were left alone throughout.
		last := reportsOf(ctx, policy)
		for name, report := range first {
			if name == "many-110-0" || name == "many-105-0" || name == "many-105-1" {
				continue
			}
			Expect(last[name].ResourceVersion).To(Equal(report.ResourceVersion), name)
		}
	})

	It("reports what could not be found out, and deletes the reports of a resource that is no longer selected", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "states")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")

		failed := resourceReport(tenant, 21, "image", "grype", "trivy")
		failed.Resource.LastScans[1].Status = odgv2.ScanStatusFailed
		failed.Resource.LastScans[1].SucceededAt = nil
		failed.Tasks = []odgv2.ReportTask{{
			ID: 5, Kind: odgv2.TaskKindContent, Scanner: "trivy", State: odgv2.TaskStateFailed,
			LastError: "trivy: the image has no layers", NotBefore: day(1).Time,
		}}
		refused := resourceReport(tenant, 22, "chart")
		refused.Resource.LinkError = "the tenant may not read registry.example.org/charts"
		refused.Resource.Resource.Digest = ""
		clean := resourceReport(tenant, 23, "sidecar", "trivy")
		service.setReports(id, failed, refused, clean)
		service.setFindings(21, vulnerability(tenant, 1, "HIGH", 4))
		// The finding of grype: so that the scanner that failed has no results at all.
		service.changeFinding(21, 1, func(finding *odgv2.Finding) { finding.Datasource = "grype" })
		revision := service.change(id, expanded(odgv2.PolicySummary{Resources: 3, Artifacts: 2, Scanned: 2, Failed: 2}))
		publishedAt(ctx, policy, revision, "3 result(s) of 3 resource(s) in 3 report(s)")
		Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Reason).To(Equal(v1alpha1.ScanFailedReason))

		reports := reportsOf(ctx, policy)
		Expect(reports).To(HaveLen(3))
		Expect(reports["states-21-0"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Fail: 1, Error: 1}))
		errored := []openreportsv1alpha1.ReportResult{{
			Source: "trivy", Policy: "scan", Category: "scan", Severity: "high", Result: "error", Scored: true,
			Description: "trivy: the image has no layers", Timestamp: metav1.Timestamp{Seconds: day(1).Unix()},
			Properties: map[string]string{"id": "scan:trivy", "digest": testDigest, "tenant": tenant},
		}}
		identify(policy, 21, errored)
		Expect(errored[0].Properties).To(HaveKey(propertyResultID))
		Expect(reports["states-21-0"].Results[0]).To(Equal(errored[0]), "the scan that failed comes first, with the reason of its task")
		Expect(reports["states-22-0"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Error: 1}))
		Expect(reports["states-22-0"].Results[0].Source).To(Equal("odg"))
		Expect(reports["states-22-0"].Results[0].Description).To(Equal("the tenant may not read registry.example.org/charts"))
		Expect(reports["states-23-0"].Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 1}),
			"a resource that was scanned and has no finding has a report without results")
		Expect(reports["states-23-0"].Results).To(BeEmpty())

		By("deleting the reports of the resources the policy no longer selects")
		before := cluster.now()
		service.setReports(id, clean)
		revision = service.change(id, expanded(scanned))
		publishedAt(ctx, policy, revision, "0 result(s) of 1 resource(s) in 1 report(s)")
		Expect(cluster.since(before)).To(Equal(calls{Lists: 1, Deletes: 2}),
			"the report of the resource that stays is left alone: its resource has the revision it is marked with")
		Expect(reportsOf(ctx, policy)).To(And(HaveLen(1), HaveKey("states-23-0")))

		By("deleting the reports with the ScanPolicy, which they name as their owner")
		owned := reportsOf(ctx, policy)["states-23-0"]
		Expect(owned.OwnerReferences).To(HaveLen(1))
		Expect(owned.OwnerReferences[0].UID).To(Equal(policy.UID))
		Expect(owned.OwnerReferences[0].Controller).To(HaveValue(BeTrue()))
		Expect(owned.OwnerReferences[0].BlockOwnerDeletion).To(HaveValue(BeTrue()))
		before = cluster.now()
		namespaceName, policyName := policy.Namespace, policy.Name
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		Eventually(func(ctx context.Context) bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy))
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
		// The test environment runs no garbage collector, and the garbage collector of a
		// cluster need not know of an aggregated server that stores the reports: the
		// controller deleted the report itself before it let the object go.
		Expect(cluster.since(before).Deletes).To(Equal(1))
		left := &openreportsv1alpha1.ReportList{}
		Expect(k8sClient.List(ctx, left, client.InNamespace(namespaceName), client.MatchingLabels{labelPolicy: policyName})).To(Succeed())
		Expect(left.Items).To(BeEmpty())
	})

	It("says that the reports could not be published, stays Ready and tries again", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "flaky")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")

		service.failFindings(true)
		DeferCleanup(func() { service.failFindings(false) })
		service.setReports(id, resourceReport(tenant, 31, "image", "trivy"))
		service.setFindings(31, vulnerability(tenant, 1, "HIGH", 4))
		revision := service.change(id, expanded(scanned))
		notPublished(ctx, policy, v1alpha1.PublishFailedReason,
			"failed to read the findings of 1 resource(s): the service answered 500 internal: the database is away")
		Expect(conditions.IsReady(policy)).To(BeTrue(), "Ready says how the scans went, not whether the reports are written")
		Expect(policy.Status.SummaryRevision).To(Equal(revision), "the summary is copied although the reports are not written")
		Expect(policy.Status.ReportsRevision).To(BeZero())
		Expect(reportsOf(ctx, policy)).To(BeEmpty())

		By("trying again with backoff, and publishing once the findings can be read")
		tries := service.reads().FindingPages
		Eventually(func() int { return service.reads().FindingPages }).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", tries+2))
		service.failFindings(false)
		publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")
		Expect(reportsOf(ctx, policy)).To(HaveKey("flaky-31-0"))
	})

	It("says that the reports could not be published while the cluster does not answer for them, and keeps a ScanPolicy that is being deleted until it does", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "held")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")
		service.setReports(id, resourceReport(tenant, 51, "image", "trivy"))
		service.setFindings(51, vulnerability(tenant, 1, "HIGH", 4))
		revision := service.change(id, expanded(scanned))
		publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")

		By("saying so, staying Ready and leaving the reports as they are")
		// What a kube-apiserver answers for an API whose server it cannot reach.
		cluster.fail(apierrors.NewServiceUnavailable("the server is currently unable to handle the request"))
		DeferCleanup(func() { cluster.fail(nil) })
		service.setFindings(51, vulnerability(tenant, 1, "HIGH", 4), vulnerability(tenant, 2, "LOW", 1))
		changed := service.change(id, expanded(scanned))
		notPublished(ctx, policy, v1alpha1.PublishFailedReason,
			"failed to list the reports of the scan policy: the server is currently unable to handle the request")
		Expect(conditions.IsReady(policy)).To(BeTrue(), "Ready says how the scans went, not whether the reports are written")
		Expect(policy.Status.SummaryRevision).To(Equal(changed))
		Expect(policy.Status.ReportsRevision).To(Equal(revision), "the reports are those of the revision before")

		By("keeping the object that is being deleted, with its scan policy deleted in the service")
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			ready := conditions.FindCondition(policy, v1alpha1.ReadyCondition)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Reason).To(Equal(v1alpha1.DeletionFailedReason), ready.Message)
			g.Expect(ready.Message).To(ContainSubstring("failed to delete the reports of scan policy " + id))
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		stored, ok := service.stored(id)
		Expect(ok).To(BeTrue())
		Expect(stored.DeletedAt).NotTo(BeNil(), "the service no longer schedules the policy, whatever becomes of the reports")
		settle(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed(), "the object is kept")
		Expect(reportsOf(ctx, policy)).To(HaveKey("held-51-0"))

		By("deleting the reports and letting the object go when the cluster answers again")
		namespaceName, policyName := policy.Namespace, policy.Name
		cluster.fail(nil)
		Eventually(func(ctx context.Context) bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy))
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
		left := &openreportsv1alpha1.ReportList{}
		Expect(k8sClient.List(ctx, left, client.InNamespace(namespaceName), client.MatchingLabels{labelPolicy: policyName})).To(Succeed())
		Expect(left.Items).To(BeEmpty())
	})

	It("publishes the reports again when the cluster serves others or lost them, and deletes those of a ScanPolicy that is gone", func(ctx SpecContext) {
		policy, id := newPolicy(ctx, "moved")
		publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")
		service.setReports(id, resourceReport(tenant, 61, "image", "trivy"))
		service.setFindings(61, vulnerability(tenant, 1, "HIGH", 4))
		revision := service.change(id, expanded(scanned))
		publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")
		before := reportsOf(ctx, policy)["moved-61-0"]

		// What a ScanPolicy leaves behind that was deleted while the cluster did not
		// serve its reports: a report of the controller whose ScanPolicy is not there.
		orphan := &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace.Name, Name: "ghost-1-0",
			Labels: map[string]string{labelManagedBy: managedBy, labelPolicy: "ghost", labelResourceID: "1", labelChunk: "0"},
		}}
		Expect(k8sClient.Create(ctx, orphan)).To(Succeed())

		By("losing the reports of the cluster, as when another store serves them: the object still says that they are published")
		Expect(k8sClient.Delete(ctx, &before)).To(Succeed())
		scanners := &openreportsv1alpha1.ClusterReport{ObjectMeta: metav1.ObjectMeta{Name: scannersReport}}
		Expect(k8sClient.Delete(ctx, scanners)).To(Succeed())

		Eventually(func(g Gomega, ctx context.Context) {
			after, ok := reportsOf(ctx, policy)["moved-61-0"]
			g.Expect(ok).To(BeTrue(), "the report is written again, although the summary has the revision it was published for")
			g.Expect(after.Annotations[annotationDigest]).To(Equal(before.Annotations[annotationDigest]))
			g.Expect(after.UID).NotTo(Equal(before.UID))
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), &openreportsv1alpha1.Report{}))).To(BeTrue(),
				"the report of the ScanPolicy that is gone is deleted")
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: scannersReport}, &openreportsv1alpha1.ClusterReport{})).To(Succeed())
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.Status.ReportsRevision).To(Equal(revision))

		// Every ScanPolicy of the suite is compared with its reports once. The specs
		// after this one start when that is over: when nothing is read any more.
		Eventually(func() bool { return suiteReports.isDoubted(client.ObjectKeyFromObject(policy)) }).
			WithTimeout(waitBound).WithContext(ctx).Should(BeFalse())
		Eventually(func(ctx context.Context) bool {
			reading := service.reads()
			settle(ctx)
			return service.reads() == reading
		}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
	})

	// What became of the reports is not what the ScanPolicy says: its note that they
	// are published outlives them. These specs lose reports in every way a cluster
	// does, and count what it costs the policy of twenty resources to find that out
	// and to mend it.
	Context("when reports are gone that the ScanPolicy says are published", func() {
		// Twenty resources: nineteen with three findings each and the fifth with 600,
		// which are two pages of findings and two reports.
		const (
			resources = 20
			results   = "657 result(s) of 20 resource(s) in 21 report(s)"
		)
		var (
			policy   *v1alpha1.ScanPolicy
			id       string
			ids      []int64
			revision int64
			key      client.ObjectKey
		)
		// The condition as the specs name it.
		const (
			saysPublished  = "True Published"
			saysUnverified = "Unknown Unverified"
		)

		BeforeEach(func(ctx SpecContext) {
			policy, id = newPolicy(ctx, "kept")
			key = client.ObjectKeyFromObject(policy)
			publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")

			first := nextResources()
			ids = make([]int64, 0, resources)
			reported := make([]odgv2.ResourceReport, 0, resources)
			for n := range int64(resources) {
				resourceID := first + n
				count := 3
				if n == 4 {
					count = 600
				}
				findings := make([]odgv2.Finding, 0, count)
				for i := range count {
					findings = append(findings, vulnerability(tenant, resourceID*1000+int64(i), "HIGH", 4))
				}
				report := resourceReport(tenant, resourceID, fmt.Sprintf("image-%d", n), "trivy")
				report.Open = count
				reported = append(reported, report)
				service.setFindings(resourceID, findings...)
				ids = append(ids, resourceID)
			}
			service.setReports(id, reported...)
			revision = service.change(id, expanded(odgv2.PolicySummary{Resources: resources, Artifacts: 1, Scanned: resources}))
			publishedAt(ctx, policy, revision, results)
			Expect(reportsOf(ctx, policy)).To(HaveLen(resources + 1))
		})

		// spent is what something cost for the one policy.
		type spent struct {
			// Service are the pages of resource reports and of findings read for it.
			Service reads
			// Puts are the puts of the policy.
			Puts int
			// Cluster are the requests for the reports of its namespace.
			Cluster calls
			// All are the lists of the reports of all namespaces: the inspections.
			All int
		}
		// meter returns what tells how much was spent since it was called.
		meter := func() func() spent {
			readBefore, putsBefore := service.readsOf(id, ids...), len(service.putsOf(id))
			inBefore, allBefore := cluster.in(namespace.Name), cluster.in("")
			return func() spent {
				read := service.readsOf(id, ids...)
				return spent{
					Service: reads{ReportPages: read.ReportPages - readBefore.ReportPages, FindingPages: read.FindingPages - readBefore.FindingPages},
					Puts:    len(service.putsOf(id)) - putsBefore,
					Cluster: cluster.in(namespace.Name).minus(inBefore),
					All:     cluster.in("").minus(allBefore).Lists,
				}
			}
		}
		// said returns what tells what the condition ReportsPublished of the policy
		// said from now on: its status and reason, every time they changed.
		said := func(ctx context.Context) func() []string {
			GinkgoHelper()
			watching, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			changes, err := watching.Watch(ctx, &v1alpha1.ScanPolicyList{},
				client.InNamespace(policy.Namespace), client.MatchingFields{"metadata.name": policy.Name})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(changes.Stop)
			var (
				mu  sync.Mutex
				log []string
			)
			go func() {
				for change := range changes.ResultChan() {
					object, ok := change.Object.(*v1alpha1.ScanPolicy)
					if !ok {
						continue
					}
					published := conditions.FindCondition(object, v1alpha1.ReportsPublishedCondition)
					if published == nil {
						continue
					}
					says := string(published.Status) + " " + published.Reason
					mu.Lock()
					if len(log) == 0 || log[len(log)-1] != says {
						log = append(log, says)
					}
					mu.Unlock()
				}
			}()
			return func() []string {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(log)
			}
		}
		// lose deletes reports of the policy behind the back of the controller.
		lose := func(ctx context.Context, names ...string) {
			GinkgoHelper()
			for _, name := range names {
				Expect(k8sClient.Delete(ctx, &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{Namespace: policy.Namespace, Name: name}})).To(Succeed())
			}
		}
		// empty leaves the cluster without reports, as a store does that lost them: those
		// of the policy and the one about the scanners.
		empty := func(ctx context.Context) {
			GinkgoHelper()
			lose(ctx, slices.Collect(func(yield func(string) bool) {
				for name := range reportsOf(ctx, policy) {
					if !yield(name) {
						return
					}
				}
			})...)
			scanners := &openreportsv1alpha1.ClusterReport{ObjectMeta: metav1.ObjectMeta{Name: scannersReport}}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scanners))).To(Succeed())
			Expect(condition(ctx, policy).Reason).To(Equal(v1alpha1.PublishedReason), "the object says so, about reports that are gone")
		}
		// back waits until the reports of the policy are those of before again, and the
		// object says so for the same revision.
		back := func(ctx context.Context, before map[string]openreportsv1alpha1.Report) {
			GinkgoHelper()
			Eventually(func(g Gomega, ctx context.Context) {
				g.Expect(digests(reportsOf(ctx, policy))).To(Equal(digests(before)),
					"the reports are written again, although the summary has the revision they were published for")
			}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
			publishedAt(ctx, policy, revision, results)
			Eventually(func() bool { return suiteReports.isCompared(key) }).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
		}
		// untouched expects the reports to be the objects of before, never written.
		untouched := func(ctx context.Context, before map[string]openreportsv1alpha1.Report) {
			GinkgoHelper()
			after := reportsOf(ctx, policy)
			Expect(after).To(HaveLen(len(before)))
			for name, report := range before {
				Expect(after[name].UID).To(Equal(report.UID), name)
				Expect(after[name].ResourceVersion).To(Equal(report.ResourceVersion), name)
			}
		}
		// away makes the cluster not answer for the reports, as a kube-apiserver does
		// that cannot reach their server, and waits until a poll found that out.
		away := func(ctx context.Context) {
			GinkgoHelper()
			cluster.fail(errAway)
			Eventually(func() bool {
				suiteReports.mu.Lock()
				defer suiteReports.mu.Unlock()
				return suiteReports.away
			}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
		}

		It("compares them when the controller starts, and writes nothing while they are in place", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			version := policy.ResourceVersion
			log := said(ctx)
			var cost func() spent
			restartManager(func() { cost = meter() })

			Eventually(func() bool { return suiteReports.isCompared(key) }).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
			quiet(ctx)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1}, Cluster: calls{Lists: 1}, All: 1}),
				"one page of resource reports and one list of the metadata of the reports of the policy; no finding, no put, no write. "+
					"The list of the reports of all namespaces is the inspection of the start, one for all policies")
			untouched(ctx, before)
			Expect(k8sClient.Get(ctx, key, policy)).To(Succeed())
			Expect(policy.ResourceVersion).To(Equal(version), "the object is not written either")
			Expect(log()).To(Equal([]string{saysPublished}))
		})

		It("publishes them again when the controller starts on a store that came back empty", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			log := said(ctx)
			var cost func() spent
			// What a node that is stopped and started again does to a cluster whose
			// server for the reports keeps them nowhere that lasts: the store comes back
			// empty, and the manager as a process that never read or wrote a report.
			restartManager(func() {
				empty(ctx)
				cost = meter()
			})

			back(ctx, before)
			quiet(ctx)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1, FindingPages: 2}, Cluster: calls{Lists: 1, Creates: resources + 1}, All: 1}))
			Eventually(log).WithTimeout(waitBound).WithContext(ctx).Should(Equal([]string{saysPublished, saysUnverified, saysPublished}),
				"the object stops saying Published when its reports are found to be gone, before the first is written again")
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: scannersReport}, &openreportsv1alpha1.ClusterReport{})).To(Succeed())
		})

		It("publishes them again when the store comes back empty under a controller that runs", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			log, cost := said(ctx), meter()
			empty(ctx)

			back(ctx, before)
			quiet(ctx)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1, FindingPages: 2}, Puts: 1, Cluster: calls{Lists: 1, Creates: resources + 1}, All: 1}),
				"the report about the scanners is gone: every result is compared, and the reports of objects that are gone are looked for. "+
					"The object is woken without a poll that listed its policy, which is put for that")
			Eventually(log).WithTimeout(waitBound).WithContext(ctx).Should(Equal([]string{saysPublished, saysUnverified, saysPublished}))
		})

		It("publishes a report again that somebody deleted, with the inspection after it", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			log, cost := said(ctx), meter()

			By("missing the only report of a resource")
			lose(ctx, reportName(policy.Name, ids[9], 0))
			settle(ctx)
			Expect(reportsOf(ctx, policy)).To(HaveLen(resources), "no poll looks for it: the inspection does, every reportsCheckInterval")
			Expect(cost()).To(Equal(spent{}))
			Expect(condition(ctx, policy).Reason).To(Equal(v1alpha1.PublishedReason))
			suiteReports.inspectNow()
			back(ctx, before)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1, FindingPages: 1}, Puts: 1, Cluster: calls{Lists: 1, Creates: 1}, All: 1}),
				"the inspection is one list for all policies; the policy that lost a report is reconciled, "+
					"and reads the findings of the one resource whose report is gone")

			By("missing a report beyond chunk 0")
			cost = meter()
			lose(ctx, reportName(policy.Name, ids[4], 1))
			suiteReports.inspectNow()
			back(ctx, before)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1, FindingPages: 2}, Puts: 1, Cluster: calls{Lists: 1, Gets: 1, Creates: 1}, All: 1}),
				"chunk 0 names two reports and one is there: the 600 findings of the resource are read, chunk 0 for what it holds, and chunk 1 is written")

			By("missing nothing while every report is in place")
			cost = meter()
			suiteReports.inspectNow()
			Eventually(func() int { return cost().All }).WithTimeout(waitBound).WithContext(ctx).Should(Equal(1))
			settle(ctx)
			Expect(cost()).To(Equal(spent{All: 1}))
			Eventually(log).WithTimeout(waitBound).WithContext(ctx).Should(Equal(
				[]string{saysPublished, saysUnverified, saysPublished, saysUnverified, saysPublished}))
		})

		It("compares them when the cluster answers for them again, and publishes those that did not come back", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			version := policy.ResourceVersion
			log := said(ctx)
			DeferCleanup(func() { cluster.fail(nil) })

			By("finding every report in place after the server of the reports was away")
			away(ctx)
			cost := meter()
			cluster.fail(nil)
			Eventually(func() int { return cost().Cluster.Lists }).WithTimeout(waitBound).WithContext(ctx).Should(Equal(1),
				"what the object says is not believed across an outage: the reports are listed")
			Eventually(func() bool { return suiteReports.isCompared(key) }).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
			quiet(ctx)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1}, Puts: 1, Cluster: calls{Lists: 1}}))
			untouched(ctx, before)
			Expect(k8sClient.Get(ctx, key, policy)).To(Succeed())
			Expect(policy.ResourceVersion).To(Equal(version), "the object is not written either")
			Expect(log()).To(Equal([]string{saysPublished}))

			By("publishing the report again that the server came back without")
			away(ctx)
			lose(ctx, reportName(policy.Name, ids[0], 0))
			cost = meter()
			cluster.fail(nil)
			back(ctx, before)
			quiet(ctx)
			Expect(cost()).To(Equal(spent{Service: reads{ReportPages: 1, FindingPages: 1}, Puts: 1, Cluster: calls{Lists: 1, Creates: 1}}))
			Eventually(log).WithTimeout(waitBound).WithContext(ctx).Should(Equal([]string{saysPublished, saysUnverified, saysPublished}))
		})

		It("says that it is not known while they are due to be compared and the service cannot be asked", func(ctx SpecContext) {
			before := reportsOf(ctx, policy)
			log := said(ctx)
			// The service lists nothing and stores nothing: the controller that starts
			// learns nothing about the policy.
			service.setUnavailable(true)
			service.fail(id, odgv2.ErrorCodeInternal, "the database is away")
			DeferCleanup(func() {
				service.setUnavailable(false)
				service.heal(id)
			})
			var cost func() spent
			restartManager(func() { cost = meter() })

			Eventually(func(g Gomega, ctx context.Context) {
				g.Expect(k8sClient.Get(ctx, key, policy)).To(Succeed())
				published := conditions.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
				g.Expect(published).NotTo(BeNil())
				g.Expect(published.Status).To(Equal(metav1.ConditionUnknown), published.Message)
				g.Expect(published.Reason).To(Equal(v1alpha1.ReportsUnverifiedReason))
				g.Expect(published.Message).To(ContainSubstring(
					fmt.Sprintf("it is not known whether the reports in the cluster are still the ones that were published for summary revision %d", revision)))
				g.Expect(published.ObservedGeneration).To(Equal(policy.Generation))
			}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
			Expect(conditions.FindCondition(policy, v1alpha1.ReadyCondition).Reason).To(Equal(v1alpha1.ScanServiceFailedReason))
			Expect(policy.Status.ReportsRevision).To(Equal(revision), "what the reports were published for is kept: that is what is compared")
			version := policy.ResourceVersion
			settle(ctx)
			Expect(k8sClient.Get(ctx, key, policy)).To(Succeed())
			Expect(policy.ResourceVersion).To(Equal(version), "said once, not with every attempt")
			Expect(cost().Cluster).To(Equal(calls{}), "no report is asked for before the service says which there are to be")

			By("comparing them once the service answers, by their marks, and saying Published again")
			service.setUnavailable(false)
			service.heal(id)
			publishedAt(ctx, policy, revision, results)
			Eventually(func() bool { return suiteReports.isCompared(key) }).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
			quiet(ctx)
			total := cost()
			Expect(total.Service).To(Equal(reads{ReportPages: 1}))
			Expect(total.Cluster).To(Equal(calls{Lists: 1}))
			untouched(ctx, before)
			Eventually(log).WithTimeout(waitBound).WithContext(ctx).Should(Equal([]string{saysPublished, saysUnverified, saysPublished}))
		})
	})

	It("keeps a ClusterReport about the scanners, written when one of them changes", func(ctx SpecContext) {
		refreshed := day(3).Time
		service.setScanners(
			odgv2.Scanner{Name: "trivy", Healthy: true, Version: "0.76.2", DBUpdatedAt: &refreshed, FindingTypes: []string{"finding/vulnerability"}},
			odgv2.Scanner{Name: "grype", LastError: "connection refused", FindingTypes: []string{}},
		)
		DeferCleanup(func() { service.setScanners() })

		report := &openreportsv1alpha1.ClusterReport{}
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "odg-scanners"}, report)).To(Succeed())
			g.Expect(report.Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 1}))
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		Expect(report.Labels).To(HaveKeyWithValue(labelManagedBy, managedBy))
		Expect(report.Source).To(Equal("odg"))
		Expect(report.Results).To(HaveLen(2))
		Expect(report.Results[0].Rule).To(Equal("grype"))
		Expect(report.Results[0].Result).To(Equal(resultFail))
		Expect(report.Results[0].Description).To(Equal("connection refused"))
		trivy := report.Results[1]
		trivy.Timestamp = metav1.Timestamp{}
		Expect(trivy).To(Equal(openreportsv1alpha1.ReportResult{
			Source: "odg", Policy: "scanner", Rule: "trivy", Category: "scanner", Result: "pass", Scored: true,
			Description: "the scanner answers the service",
			Properties:  map[string]string{"version": "0.76.2", "db_updated_at": "2026-11-04T00:00:00Z", "finding_types": "finding/vulnerability"},
		}))

		By("not writing it while the scanners say the same")
		version := report.ResourceVersion
		settle(ctx)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "odg-scanners"}, report)).To(Succeed())
		Expect(report.ResourceVersion).To(Equal(version))

		By("writing it when a scanner answers again")
		since := report.Results[1].Timestamp
		service.setScanners(
			odgv2.Scanner{Name: "trivy", Healthy: true, Version: "0.76.2", DBUpdatedAt: &refreshed, FindingTypes: []string{"finding/vulnerability"}},
			odgv2.Scanner{Name: "grype", Healthy: true, Version: "0.122.1", FindingTypes: []string{"finding/vulnerability"}},
			// A scanner that pushes its reports, as the service lists it.
			odgv2.Scanner{Name: "sast", Healthy: true, PushOnly: true, FindingTypes: []string{}},
		)
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "odg-scanners"}, report)).To(Succeed())
			g.Expect(report.Summary).To(Equal(openreportsv1alpha1.ReportSummary{Pass: 2, Skip: 1}),
				"a scanner that is never asked is neither healthy nor not: it is skipped")
		}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		Expect(report.Results).To(HaveLen(3))
		Expect(report.Results[1].Rule).To(Equal("sast"))
		Expect(report.Results[1].Result).To(Equal(resultSkip))
		Expect(report.Results[1].Properties).To(HaveKeyWithValue("push_only", "true"))
		Expect(report.Results[2].Rule).To(Equal("trivy"))
		Expect(report.Results[2].Timestamp).To(Equal(since), "the scanner that did not change says so since the same time")
	})

	Context("in a cluster that does not serve the OpenReports API", Ordered, func() {
		var (
			policy   *v1alpha1.ScanPolicy
			id       string
			revision int64
		)
		installed := envtest.CRDInstallOptions{}

		// served reports whether the kube-apiserver serves reports.
		served := func(ctx context.Context) bool {
			err := k8sClient.List(ctx, &openreportsv1alpha1.ReportList{}, client.InNamespace("default"))
			if err == nil {
				return true
			}
			Expect(meta.IsNoMatchError(err) || apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
			return false
		}

		BeforeAll(func() {
			installed.Paths = []string{openReportsCRDs}
			// Whatever a spec leaves behind, the specs after it find the API.
			DeferCleanup(func(ctx SpecContext) {
				_, err := envtest.InstallCRDs(restConfig, installed)
				Expect(err).NotTo(HaveOccurred())
				Eventually(served).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
			})
		})

		It("says so on the ScanPolicy, mirrors it all the same and retries nothing", func(ctx SpecContext) {
			policy, id = newPolicy(ctx, "later")
			publishedAt(ctx, policy, 0, "0 result(s) of 0 resource(s) in 0 report(s)")
			// A second ScanPolicy for the same Component, with a report in the cluster.
			leaving := &v1alpha1.ScanPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "leaving"},
				Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}},
			}
			Expect(k8sClient.Create(ctx, leaving)).To(Succeed())
			leavingID := odgv2.PolicyID(testCluster, namespace.Name, leaving.Name)
			Eventually(func() int { return len(service.putsOf(leavingID)) }).WithTimeout(waitBound).WithContext(ctx).Should(BeNumerically(">=", 1))
			service.setReports(leavingID, resourceReport(tenant, 42, "image", "trivy"))
			publishedAt(ctx, leaving, service.change(leavingID, expanded(scanned)), "0 result(s) of 1 resource(s) in 1 report(s)")

			By("removing the custom resource definitions")
			Expect(envtest.UninstallCRDs(restConfig, installed)).To(Succeed())
			Eventually(served).WithTimeout(waitBound).WithContext(ctx).Should(BeFalse())

			service.setReports(id, resourceReport(tenant, 41, "image", "trivy"))
			service.setFindings(41, vulnerability(tenant, 1, "HIGH", 4))
			revision = service.change(id, expanded(scanned))
			notPublished(ctx, policy, v1alpha1.OpenReportsNotInstalledReason,
				"the cluster does not serve openreports.io/v1alpha1: install the OpenReports custom resource definitions")
			test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.SummaryRevision": revision})
			Expect(policy.Status.ReportsRevision).To(BeZero())

			By("neither asking the service nor writing the object again while the API is not there")
			readBefore, puts, version := service.reads(), len(service.putsOf(id)), policy.ResourceVersion
			settle(ctx)
			Expect(service.reads()).To(Equal(readBefore), "nothing is read for reports that cannot be written")
			Expect(service.putsOf(id)).To(HaveLen(puts), "the object is not reconciled in a loop")
			Expect(condition(ctx, policy).Reason).To(Equal(v1alpha1.OpenReportsNotInstalledReason))
			Expect(policy.ResourceVersion).To(Equal(version))

			By("following the summary all the same")
			revision = service.change(id, expanded(scanned))
			test.WaitForReadyObject(ctx, k8sClient, policy, map[string]any{"Status.SummaryRevision": revision})
			Expect(condition(ctx, policy).Reason).To(Equal(v1alpha1.OpenReportsNotInstalledReason))

			By("letting a ScanPolicy go that is deleted: a cluster without the API has no reports to delete")
			Expect(k8sClient.Delete(ctx, leaving)).To(Succeed())
			Eventually(func(ctx context.Context) bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaving), leaving))
			}).WithTimeout(waitBound).WithContext(ctx).Should(BeTrue())
			stored, ok := service.stored(leavingID)
			Expect(ok).To(BeTrue())
			Expect(stored.DeletedAt).NotTo(BeNil())
		})

		It("publishes the reports when the API appears, without a restart", func(ctx SpecContext) {
			_, err := envtest.InstallCRDs(restConfig, installed)
			Expect(err).NotTo(HaveOccurred())

			publishedAt(ctx, policy, revision, "1 result(s) of 1 resource(s) in 1 report(s)")
			Expect(reportsOf(ctx, policy)).To(HaveKey("later-41-0"))

			By("writing the report about the scanners again as well")
			Eventually(func(ctx context.Context) error {
				return k8sClient.Get(ctx, client.ObjectKey{Name: "odg-scanners"}, &openreportsv1alpha1.ClusterReport{})
			}).WithTimeout(waitBound).WithContext(ctx).Should(Succeed())
		})
	})
})
