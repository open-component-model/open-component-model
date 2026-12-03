package scanpolicy

import (
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	conditions "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
)

func TestApplyPolicyConditions(t *testing.T) {
	expandedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	summary := func(pending, failed int) *odgv2.PolicySummary {
		return &odgv2.PolicySummary{Resources: 4, Scanned: 3, Pending: pending, Failed: failed}
	}

	tests := []struct {
		name        string
		suspend     bool
		remote      odgv2.ScanPolicy
		wantReady   bool
		wantReason  string
		wantMessage string
		// wantObserved says that the status describes the generation of the object.
		wantObserved bool
	}{
		{
			name:        "never expanded",
			remote:      odgv2.ScanPolicy{Generation: 1},
			wantReason:  v1alpha1.ScanPendingReason,
			wantMessage: "waiting for the service to resolve the resources",
		},
		{
			name:        "suspended, whatever else the service says",
			suspend:     true,
			remote:      odgv2.ScanPolicy{Generation: 2, ExpandedGeneration: 2, LastExpandedAt: &expandedAt, Summary: summary(0, 0)},
			wantReason:  v1alpha1.SuspendedReason,
			wantMessage: "the scan policy is suspended: the service resolves and scans nothing until it is resumed",
		},
		{
			name:        "never expanded and suspended",
			suspend:     true,
			remote:      odgv2.ScanPolicy{Generation: 1},
			wantReason:  v1alpha1.SuspendedReason,
			wantMessage: "the scan policy is suspended: the service resolves and scans nothing until it is resumed",
		},
		{
			name:        "changed and not expanded again: what the service says is about the spec before",
			remote:      odgv2.ScanPolicy{Generation: 3, ExpandedGeneration: 2, LastExpandedAt: &expandedAt, Summary: summary(0, 0)},
			wantReason:  v1alpha1.ScanPendingReason,
			wantMessage: "waiting for the service to resolve the resources of the changed scan policy",
		},
		{
			name:        "changed and not expanded again: the error is that of the spec before",
			remote:      odgv2.ScanPolicy{Generation: 3, ExpandedGeneration: 2, LastError: "no such component"},
			wantReason:  v1alpha1.ScanPendingReason,
			wantMessage: "waiting for the service to resolve the resources of the changed scan policy",
		},
		{
			name:         "the expansion failed, whatever the summary says",
			remote:       odgv2.ScanPolicy{Generation: 2, ExpandedGeneration: 2, LastError: "no such component", LastExpandedAt: &expandedAt, Summary: summary(0, 0)},
			wantReason:   v1alpha1.ScanFailedReason,
			wantMessage:  "no such component",
			wantObserved: true,
		},
		{
			name:         "expanded, not summarised yet",
			remote:       odgv2.ScanPolicy{Generation: 1, ExpandedGeneration: 1, LastExpandedAt: &expandedAt},
			wantReason:   v1alpha1.ScanPendingReason,
			wantMessage:  "waiting for the service to summarise the resources",
			wantObserved: true,
		},
		{
			name:         "expanded and summarised before: the counts are those of the spec before",
			remote:       odgv2.ScanPolicy{Generation: 2, ExpandedGeneration: 2, SummaryGeneration: 1, LastExpandedAt: &expandedAt, Summary: summary(0, 0)},
			wantReason:   v1alpha1.ScanPendingReason,
			wantMessage:  "waiting for the service to summarise the resources of the changed scan policy",
			wantObserved: true,
		},
		{
			name:         "pending comes before failed: a result is still to come",
			remote:       odgv2.ScanPolicy{Generation: 1, ExpandedGeneration: 1, SummaryGeneration: 1, LastExpandedAt: &expandedAt, Summary: summary(2, 1)},
			wantReason:   v1alpha1.ScanPendingReason,
			wantMessage:  "2 of 4 resource(s) are waiting for a scan",
			wantObserved: true,
		},
		{
			name:       "failed: the count, what it counts and where the reason is, with no further request",
			remote:     odgv2.ScanPolicy{Generation: 1, ExpandedGeneration: 1, SummaryGeneration: 1, LastExpandedAt: &expandedAt, Summary: summary(0, 1)},
			wantReason: v1alpha1.ScanFailedReason,
			wantMessage: "1 of 4 resource(s) failed: a scan of the resource failed, or the resource cannot be scanned " +
				"(for example because the service may not read where its content is for this namespace); " +
				"the reports of the resources hold the reason, in the results with \"result: error\" " +
				"(\"kubectl get reports -n team-a\")",
			wantObserved: true,
		},
		{
			name:         "ready",
			remote:       odgv2.ScanPolicy{Generation: 4, ExpandedGeneration: 4, SummaryGeneration: 4, LastExpandedAt: &expandedAt, Summary: summary(0, 0)},
			wantReady:    true,
			wantReason:   v1alpha1.SucceededReason,
			wantMessage:  "scanned 3 of 4 resource(s)",
			wantObserved: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			policy := &v1alpha1.ScanPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Generation: 7},
				Spec:       v1alpha1.ScanPolicySpec{Suspend: tc.suspend},
				Status:     v1alpha1.ScanPolicyStatus{ObservedGeneration: 6},
			}
			// What an earlier state left behind does not survive.
			conditions.SetCondition(policy, metav1.Condition{Type: v1alpha1.StalledCondition, Status: metav1.ConditionTrue, Reason: "Old"})

			applyPolicy(policy, &tc.remote)

			r.Equal(tc.wantReady, conditions.IsReady(policy))
			ready := conditions.FindCondition(policy, v1alpha1.ReadyCondition)
			r.NotNil(ready)
			r.Equal(tc.wantReason, ready.Reason)
			r.Equal(tc.wantMessage, ready.Message)
			r.False(conditions.IsStalled(policy))
			if tc.wantObserved {
				r.Equal(int64(7), policy.Status.ObservedGeneration, "the service expanded the spec of this generation")
			} else {
				r.Equal(int64(6), policy.Status.ObservedGeneration, "the status does not describe this generation yet")
			}
		})
	}
}

func TestApplyPolicyStatus(t *testing.T) {
	r := require.New(t)
	expandedAt := time.Date(2026, 3, 4, 5, 6, 7, 999, time.UTC)
	scannedAt := expandedAt.Add(time.Minute)
	pendingSince := expandedAt.Add(2 * time.Minute)

	versions := make([]odgv2.VersionSummary, 0, maxVersions+5)
	for range maxVersions + 5 {
		versions = append(versions, odgv2.VersionSummary{
			Component: "example.org/app", Version: "1.0.0", Resources: 2,
			Worst: []odgv2.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 1}},
		})
	}
	remote := &odgv2.ScanPolicy{
		ID:              "kind.default.app",
		SummaryRevision: 42,
		LastExpandedAt:  &expandedAt,
		Summary: &odgv2.PolicySummary{
			Resources: 7, Artifacts: 5, Scanned: 6, Pending: 1, Failed: math.MaxInt,
			Findings: []odgv2.FindingSummary{
				{Type: "finding/license", Severity: "CLEAN", Open: 0},
				{Type: "finding/vulnerability", Severity: "CRITICAL", Open: 12},
			},
			Versions:        versions,
			LastScanAt:      &scannedAt,
			OldestPendingAt: &pendingSince,
		},
	}

	policy := &v1alpha1.ScanPolicy{}
	applyPolicy(policy, remote)

	st := policy.Status
	r.Equal("kind.default.app", st.PolicyID)
	r.Equal(int64(42), st.SummaryRevision)
	r.Equal(int32(7), st.Resources)
	r.Equal(int32(6), st.Scanned)
	r.Equal(int32(1), st.Pending)
	r.Equal(int32(math.MaxInt32), st.Failed, "a count beyond the width of the status is its largest value")
	r.Equal([]v1alpha1.FindingSummary{
		{Type: "finding/license", Severity: "CLEAN", Open: 0},
		{Type: "finding/vulnerability", Severity: "CRITICAL", Open: 12},
	}, st.Findings)
	r.Len(st.Versions, maxVersions)
	r.Equal(v1alpha1.VersionSummary{
		Component: "example.org/app", Version: "1.0.0", Resources: 2,
		Worst: []v1alpha1.FindingSummary{{Type: "finding/vulnerability", Severity: "HIGH", Open: 1}},
	}, st.Versions[0])
	r.True(st.LastExpandedAt.Time.Equal(expandedAt.Truncate(time.Second)))
	r.True(st.LastScanAt.Time.Equal(scannedAt.Truncate(time.Second)))
	r.True(st.OldestPendingSince.Time.Equal(pendingSince.Truncate(time.Second)))

	// The same answer again changes nothing, also after the status went through the cluster,
	// which keeps whole seconds.
	before := policy.DeepCopy()
	applyPolicy(policy, remote)
	r.True(equality.Semantic.DeepEqual(before.Status, policy.Status))

	// An answer without a summary takes the counts away: they are those of the service.
	applyPolicy(policy, &odgv2.ScanPolicy{ID: "kind.default.app", SummaryRevision: 43})
	st = policy.Status
	r.Equal(int64(43), st.SummaryRevision)
	r.Zero(st.Resources)
	r.Zero(st.Failed)
	r.Empty(st.Findings)
	r.Empty(st.Versions)
	r.Nil(st.LastExpandedAt)
	r.Nil(st.LastScanAt)
	r.Nil(st.OldestPendingSince)
}

func TestCount(t *testing.T) {
	require.Equal(t, int32(0), count(-1))
	require.Equal(t, int32(5), count(5))
	require.Equal(t, int32(math.MaxInt32), count(math.MaxInt))
}

func TestTruncate(t *testing.T) {
	r := require.New(t)
	r.Equal("short", truncate("short"))

	long := strings.Repeat("ä", maxMessageLength)
	got := truncate(long)
	r.True(utf8.ValidString(got), "a message is cut at a character")
	r.LessOrEqual(len(got), maxMessageLength+len("…"))
	r.True(strings.HasSuffix(got, "…"))
}

func TestRecordTransition(t *testing.T) {
	ready := func(message string) *v1alpha1.ScanPolicy {
		policy := &v1alpha1.ScanPolicy{}
		setReady(policy, message)
		return policy
	}
	notReady := func(reason, message string) *v1alpha1.ScanPolicy {
		policy := &v1alpha1.ScanPolicy{}
		setNotReady(policy, reason, message)
		return policy
	}
	stalled := func(reason, message string) *v1alpha1.ScanPolicy {
		policy := &v1alpha1.ScanPolicy{}
		setStalled(policy, reason, message)
		return policy
	}

	tests := []struct {
		name string
		old  *v1alpha1.ScanPolicy
		now  *v1alpha1.ScanPolicy
		want string
	}{
		{name: "no condition, no event", old: &v1alpha1.ScanPolicy{}, now: &v1alpha1.ScanPolicy{}},
		{name: "first time ready", old: &v1alpha1.ScanPolicy{}, now: ready("scanned 1 of 1 resource(s)"), want: "Normal ScanSucceeded scanned 1 of 1 resource(s)"},
		{name: "ready again with another message", old: ready("scanned 1 of 1 resource(s)"), now: ready("scanned 2 of 2 resource(s)")},
		{name: "pending is no event", old: ready("done"), now: notReady(v1alpha1.ScanPendingReason, "1 of 1 resource(s) are waiting for a scan")},
		{name: "pending to ready", old: notReady(v1alpha1.ScanPendingReason, "waiting"), now: ready("done"), want: "Normal ScanSucceeded done"},
		{name: "ready to failed", old: ready("done"), now: notReady(v1alpha1.ScanFailedReason, "scans of 1 of 2 resource(s) failed"), want: "Warning ScanFailed scans of 1 of 2 resource(s) failed"},
		{name: "failed with another message", old: notReady(v1alpha1.ScanFailedReason, "one"), now: notReady(v1alpha1.ScanFailedReason, "two")},
		{name: "the service is away", old: ready("done"), now: notReady(v1alpha1.ScanServiceFailedReason, "connection refused"), want: "Warning ScanServiceFailed connection refused"},
		{name: "the referenced object is away", old: &v1alpha1.ScanPolicy{}, now: notReady(v1alpha1.ResourceIsNotAvailable, "object is not ready"), want: "Warning ResourceIsNotAvailable object is not ready"},
		{name: "suspended is no event", old: ready("done"), now: notReady(v1alpha1.SuspendedReason, "the scan policy is suspended")},
		{name: "resumed and ready", old: notReady(v1alpha1.SuspendedReason, "the scan policy is suspended"), now: ready("done"), want: "Normal ScanSucceeded done"},
		{name: "refused by the service", old: notReady(v1alpha1.ScanPendingReason, "waiting"), now: stalled(v1alpha1.ScanPolicyRejectedReason, "the service answered 409"), want: "Warning ScanPolicyRejected the service answered 409"},
		{name: "refused again", old: stalled(v1alpha1.ScanPolicyRejectedReason, "the service answered 409"), now: stalled(v1alpha1.ScanPolicyRejectedReason, "the service answered 400")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(4)
			recordTransition(recorder, tc.now, tc.old)
			close(recorder.Events)
			var events []string
			for e := range recorder.Events {
				events = append(events, e)
			}
			if tc.want == "" {
				require.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			// The recorder appends the annotations of the event, which name the object.
			require.True(t, strings.HasPrefix(events[0], tc.want+" map["), "got %q", events[0])
		})
	}
}
