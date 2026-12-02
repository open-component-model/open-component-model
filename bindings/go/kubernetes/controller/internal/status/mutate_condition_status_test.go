package status_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
)

// stalled builds an object already in a terminal Stalled state.
func stalled() *v1alpha1.Discovery {
	obj := &v1alpha1.Discovery{}
	status.SetCondition(obj, metav1.Condition{
		Type:   v1alpha1.ReadyCondition,
		Status: metav1.ConditionFalse,
		Reason: v1alpha1.SelectorFailedReason,
	})
	status.SetCondition(obj, metav1.Condition{
		Type:   v1alpha1.StalledCondition,
		Status: metav1.ConditionTrue,
		Reason: v1alpha1.SelectorFailedReason,
	})
	return obj
}

func TestMarkReadyClearsStalled(t *testing.T) {
	r := require.New(t)
	obj := stalled()

	status.MarkReady(record.NewFakeRecorder(4), obj, "recovered")

	r.False(status.IsStalled(obj), "recovery must clear the terminal Stalled condition")
	ready := status.FindCondition(obj, v1alpha1.ReadyCondition)
	r.NotNil(ready)
	r.Equal(metav1.ConditionTrue, ready.Status)
}

func TestMarkNotReadyClearsStalled(t *testing.T) {
	r := require.New(t)
	obj := stalled()

	status.MarkNotReady(record.NewFakeRecorder(4), obj, v1alpha1.ResourceIsNotAvailable, "retrying")

	r.False(status.IsStalled(obj), "a retryable failure is no longer terminal")
	ready := status.FindCondition(obj, v1alpha1.ReadyCondition)
	r.NotNil(ready)
	r.Equal(metav1.ConditionFalse, ready.Status)
	r.Equal(v1alpha1.ResourceIsNotAvailable, ready.Reason)
}

// The setters are what the Mark functions do to the conditions, without their event.
func TestSettersEmitNoEvent(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		r := require.New(t)
		obj := stalled()

		status.SetReady(obj, "recovered")

		r.True(status.IsReady(obj))
		r.False(status.IsStalled(obj), "recovery must clear the terminal Stalled condition")
		ready := status.FindCondition(obj, v1alpha1.ReadyCondition)
		r.Equal(v1alpha1.SucceededReason, ready.Reason)
		r.Equal("recovered", ready.Message)
	})

	t.Run("not ready", func(t *testing.T) {
		r := require.New(t)
		obj := stalled()
		status.SetCondition(obj, metav1.Condition{Type: v1alpha1.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: "Progressing"})

		status.SetNotReady(obj, v1alpha1.ResourceIsNotAvailable, "retrying")

		r.False(status.IsReady(obj))
		r.False(status.IsStalled(obj), "a retryable failure is no longer terminal")
		r.False(status.IsReconciling(obj))
		ready := status.FindCondition(obj, v1alpha1.ReadyCondition)
		r.Equal(v1alpha1.ResourceIsNotAvailable, ready.Reason)
		r.Equal("retrying", ready.Message)
	})

	t.Run("stalled", func(t *testing.T) {
		r := require.New(t)
		obj := &v1alpha1.Discovery{}
		status.SetReady(obj, "fine")

		status.SetStalled(obj, v1alpha1.SelectorFailedReason, "it cannot work")

		r.False(status.IsReady(obj))
		r.True(status.IsStalled(obj))
		for _, kind := range []string{v1alpha1.ReadyCondition, v1alpha1.StalledCondition} {
			condition := status.FindCondition(obj, kind)
			r.NotNil(condition)
			r.Equal(v1alpha1.SelectorFailedReason, condition.Reason)
			r.Equal("it cannot work", condition.Message)
		}
	})
}

// The Mark functions set what the setters set and say so with one event each.
func TestMarkFunctionsEmitOneEvent(t *testing.T) {
	r := require.New(t)
	recorder := record.NewFakeRecorder(4)

	obj := &v1alpha1.Discovery{}
	status.MarkReady(recorder, obj, "applied %d object(s)", 2)
	r.Equal("applied 2 object(s)", status.FindCondition(obj, v1alpha1.ReadyCondition).Message)
	status.MarkNotReady(recorder, obj, v1alpha1.ResourceIsNotAvailable, "retrying")
	r.Equal(v1alpha1.ResourceIsNotAvailable, status.FindCondition(obj, v1alpha1.ReadyCondition).Reason)
	status.MarkAsStalled(recorder, obj, v1alpha1.SelectorFailedReason, "it cannot work")
	r.True(status.IsStalled(obj))

	r.Len(recorder.Events, 3)
}
