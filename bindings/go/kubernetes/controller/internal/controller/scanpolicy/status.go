package scanpolicy

import (
	"fmt"
	"math"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
)

const (
	// maxVersions is the number of component versions a status holds at most. The
	// service sends no more; the bound is kept here as well because the size of an
	// object in the cluster depends on it.
	maxVersions = 50
	// maxMessageLength bounds the message of a condition, which may be an error text of
	// the service of any length.
	maxMessageLength = 1024
)

// applyPolicy copies what the service says about a scan policy into the status of the
// ScanPolicy object: counts and worst severities, never findings.
//
// The policy is the one the service stores for the spec of the object as it is now. The
// service expands a changed spec some time after it was put; until then the error, the
// time of the last expansion and the counts it returns are those of the spec before,
// and the object is pending whatever they say. After the expansion the counts are still
// those of the selection before until the service has summarised the new one
// (summary_generation), and the object stays pending for that time too: it is never
// Ready with the counts of an older spec. The observed generation follows only when the
// service has expanded the spec of this generation: it says which generation the
// status describes. It stays behind while the object is suspended, because nothing is
// resolved for a suspended policy.
func applyPolicy(policy *v1alpha1.ScanPolicy, remote *odgv2.ScanPolicy) {
	var summary odgv2.PolicySummary
	if remote.Summary != nil {
		summary = *remote.Summary
	}

	st := &policy.Status
	st.PolicyID = remote.ID
	st.SummaryRevision = remote.SummaryRevision
	st.Resources = count(summary.Resources)
	st.Scanned = count(summary.Scanned)
	st.Pending = count(summary.Pending)
	st.Failed = count(summary.Failed)
	st.Findings = findingSummaries(summary.Findings)
	st.Versions = nil
	for i, version := range summary.Versions {
		if i == maxVersions {
			break
		}
		st.Versions = append(st.Versions, v1alpha1.VersionSummary{
			Component: version.Component,
			Version:   version.Version,
			Resources: count(version.Resources),
			Worst:     findingSummaries(version.Worst),
		})
	}
	st.LastExpandedAt = timeOf(remote.LastExpandedAt)
	st.LastScanAt = timeOf(summary.LastScanAt)
	st.OldestPendingSince = timeOf(summary.OldestPendingAt)

	expanded := remote.ExpandedGeneration >= remote.Generation
	switch {
	case policy.Spec.Suspend:
		setNotReady(policy, v1alpha1.SuspendedReason, "the scan policy is suspended: the service resolves and scans nothing until it is resumed")
		return
	case !expanded && remote.ExpandedGeneration == 0:
		setNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
	case !expanded:
		setNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources of the changed scan policy")
	case remote.LastError != "":
		setNotReady(policy, v1alpha1.ScanFailedReason, remote.LastError)
	case remote.LastExpandedAt == nil:
		setNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
	case remote.Summary == nil:
		setNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to summarise the resources")
	case remote.SummaryGeneration < remote.Generation:
		setNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to summarise the resources of the changed scan policy")
	case summary.Pending > 0:
		setNotReady(policy, v1alpha1.ScanPendingReason,
			fmt.Sprintf("%d of %d resource(s) are waiting for a scan", summary.Pending, summary.Resources))
	case summary.Failed > 0:
		// The summary counts and does not say why, and nothing more is asked of the
		// service per reconciliation: the reports of the resources hold the reasons.
		setNotReady(policy, v1alpha1.ScanFailedReason, fmt.Sprintf(
			"%d of %d resource(s) failed: a scan of the resource failed, or the resource cannot be scanned "+
				"(for example because the service may not read where its content is for this namespace); "+
				"the reports of the resources hold the reason, in the results with \"result: error\" "+
				"(\"kubectl get reports -n %s\")",
			summary.Failed, summary.Resources, policy.GetNamespace()))
	default:
		setReady(policy, fmt.Sprintf("scanned %d of %d resource(s)", summary.Scanned, summary.Resources))
	}
	if expanded {
		policy.SetObservedGeneration(policy.GetGeneration())
	}
}

func findingSummaries(in []odgv2.FindingSummary) []v1alpha1.FindingSummary {
	if len(in) == 0 {
		return nil
	}
	out := make([]v1alpha1.FindingSummary, 0, len(in))
	for _, finding := range in {
		out = append(out, v1alpha1.FindingSummary{Type: finding.Type, Severity: finding.Severity, Open: count(finding.Open)})
	}
	return out
}

// count converts a count of the service to the width a status holds.
func count(n int) int32 {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// The conditions of a ScanPolicy are set with the setters of the status package that
// emit no event: the events of a ScanPolicy are emitted where its reconciliation ends,
// and only when the reason changed (see recordTransition). Messages are cut to what a
// condition should hold.

func setReady(policy *v1alpha1.ScanPolicy, message string) {
	status.SetReady(policy, truncate(message))
}

func setNotReady(policy *v1alpha1.ScanPolicy, reason, message string) {
	status.SetNotReady(policy, reason, truncate(message))
}

func setStalled(policy *v1alpha1.ScanPolicy, reason, message string) {
	status.SetStalled(policy, reason, truncate(message))
}

// truncate cuts a message to what a condition should hold, at a character boundary.
func truncate(message string) string {
	if len(message) <= maxMessageLength {
		return message
	}
	return prefix(message, maxMessageLength) + ellipsis
}

// ellipsis ends a text that was cut.
const ellipsis = "…"

// prefix returns the longest prefix of text of at most limit bytes that ends at a
// character boundary. The text is longer than limit.
func prefix(text string, limit int) string {
	cut := max(limit, 0)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// recordTransition emits the event of a reconciliation. An event is emitted only when
// the reason of the Ready condition differs from the one the object was read with: a
// policy is reconciled whenever its summary changes, and a scanner that flaps would
// otherwise write an event for every policy every time. That scans are pending is the
// normal state between a change and its result, and that a policy is suspended is what
// its spec asks for: neither is an event.
func recordTransition(recorder record.EventRecorder, policy, old *v1alpha1.ScanPolicy) {
	ready := status.FindCondition(policy, v1alpha1.ReadyCondition)
	if ready == nil {
		return
	}
	if before := status.FindCondition(old, v1alpha1.ReadyCondition); before != nil && before.Status == ready.Status && before.Reason == ready.Reason {
		return
	}
	switch {
	case ready.Status == metav1.ConditionTrue:
		recorder.AnnotatedEventf(policy, policy.GetVID(), corev1.EventTypeNormal, v1alpha1.ScanSucceededReason, "%s", ready.Message)
	case ready.Reason == v1alpha1.ScanPendingReason, ready.Reason == v1alpha1.SuspendedReason:
	default:
		recorder.AnnotatedEventf(policy, policy.GetVID(), corev1.EventTypeWarning, ready.Reason, "%s", ready.Message)
	}
}
