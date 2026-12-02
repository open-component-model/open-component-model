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

	switch {
	case remote.LastError != "":
		markNotReady(policy, v1alpha1.ScanFailedReason, remote.LastError)
	case remote.LastExpandedAt == nil && policy.Spec.Suspend:
		markNotReady(policy, v1alpha1.ScanPendingReason, "the scan policy is suspended and its resources were never resolved")
	case remote.LastExpandedAt == nil:
		markNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to resolve the resources")
	case remote.Summary == nil:
		markNotReady(policy, v1alpha1.ScanPendingReason, "waiting for the service to summarise the resources")
	case summary.Pending > 0:
		markNotReady(policy, v1alpha1.ScanPendingReason,
			fmt.Sprintf("%d of %d resource(s) are waiting for a scan", summary.Pending, summary.Resources))
	case summary.Failed > 0:
		markNotReady(policy, v1alpha1.ScanFailedReason,
			fmt.Sprintf("scans of %d of %d resource(s) failed", summary.Failed, summary.Resources))
	default:
		markReady(policy, fmt.Sprintf("scanned %d of %d resource(s)", summary.Scanned, summary.Resources))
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

// markReady sets the Ready condition to true. Unlike status.MarkReady it emits no
// event: the events of a ScanPolicy are emitted where its reconciliation ends, and only
// when the reason changed (see recordTransition).
func markReady(policy *v1alpha1.ScanPolicy, message string) {
	status.RemoveCondition(policy, v1alpha1.ReconcilingCondition)
	status.RemoveCondition(policy, v1alpha1.StalledCondition)
	status.SetCondition(policy, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.SucceededReason,
		Message: truncate(message),
	})
}

// markNotReady sets the Ready condition to false, without an event (see markReady).
func markNotReady(policy *v1alpha1.ScanPolicy, reason, message string) {
	status.RemoveCondition(policy, v1alpha1.ReconcilingCondition)
	status.RemoveCondition(policy, v1alpha1.StalledCondition)
	status.SetCondition(policy, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: truncate(message),
	})
}

// truncate cuts a message to what a condition should hold, at a character boundary.
func truncate(message string) string {
	if len(message) <= maxMessageLength {
		return message
	}
	cut := maxMessageLength
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + "…"
}

// recordTransition emits the event of a reconciliation. An event is emitted only when
// the reason of the Ready condition differs from the one the object was read with: a
// policy is reconciled whenever its summary changes, and a scanner that flaps would
// otherwise write an event for every policy every time. That scans are pending is the
// normal state between a change and its result and is no event.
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
	case ready.Reason == v1alpha1.ScanPendingReason:
	default:
		recorder.AnnotatedEventf(policy, policy.GetVID(), corev1.EventTypeWarning, ready.Reason, "%s", ready.Message)
	}
}
