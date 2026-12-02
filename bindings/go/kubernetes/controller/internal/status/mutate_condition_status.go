package status

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kuberecorder "k8s.io/client-go/tools/record"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/event"
)

// SetNotReady sets the condition status of an Object to `Not Ready` and emits no
// event. A retryable failure is no longer terminal, so any prior Stalled
// condition is cleared.
func SetNotReady(obj ConditionObject, reason, msg string) {
	RemoveCondition(obj, v1alpha1.ReconcilingCondition)
	RemoveCondition(obj, v1alpha1.StalledCondition)
	SetCondition(obj, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: msg,
	})
}

// SetStalled sets the condition status of an Object to `Stalled` and emits no
// event.
func SetStalled(obj ConditionObject, reason, msg string) {
	RemoveCondition(obj, v1alpha1.ReconcilingCondition)
	SetCondition(obj, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: msg,
	})
	SetCondition(obj, metav1.Condition{
		Type:    v1alpha1.StalledCondition,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: msg,
	})
}

// SetReady sets the condition status of an Object to `Ready` and emits no
// event. Success clears any prior Stalled condition so a recovered object no
// longer reports as terminal.
func SetReady(obj ConditionObject, msg string) {
	RemoveCondition(obj, v1alpha1.ReconcilingCondition)
	RemoveCondition(obj, v1alpha1.StalledCondition)
	SetCondition(obj, metav1.Condition{
		Type:    v1alpha1.ReadyCondition,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.SucceededReason,
		Message: msg,
	})
}

// MarkNotReady sets the condition status of an Object to `Not Ready` (see
// SetNotReady) and emits an event with the message.
func MarkNotReady(recorder kuberecorder.EventRecorder, obj IdentifiableClientObject, reason, msg string) {
	SetNotReady(obj, reason, msg)
	event.New(recorder, obj, nil, v1alpha1.EventSeverityError, "%s", msg)
}

// MarkAsStalled sets the condition status of an Object to `Stalled` (see
// SetStalled) and emits an event with the message.
func MarkAsStalled(recorder kuberecorder.EventRecorder, obj IdentifiableClientObject, reason, msg string) {
	SetStalled(obj, reason, msg)
	event.New(recorder, obj, nil, v1alpha1.EventSeverityError, "%s", msg)
}

// MarkReady sets the condition status of an Object to `Ready` (see SetReady)
// and emits an event with the message.
func MarkReady(recorder kuberecorder.EventRecorder, obj IdentifiableClientObject, msg string, messageArgs ...any) {
	SetReady(obj, fmt.Sprintf(msg, messageArgs...))
	event.New(recorder, obj, nil, v1alpha1.EventSeverityInfo, msg, messageArgs...)
}
