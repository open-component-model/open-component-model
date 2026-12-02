package ocm

import (
	"reflect"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// ComponentInfoChangedPredicate filters Component Update events to only
// those where Status.Component (ComponentInfo), Status.EffectiveOCMConfig,
// the readiness condition, or the termination state changed. This prevents
// condition-only patches that don't affect readiness (e.g. MarkReady when
// already ready) from triggering spurious dependent reconciles.
// Create, Delete, and Generic events always pass through.
type ComponentInfoChangedPredicate struct {
	predicate.Funcs
}

func (ComponentInfoChangedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return true
	}

	oldComponent, ok := e.ObjectOld.(*v1alpha1.Component)
	if !ok {
		return false
	}

	newComponent, ok := e.ObjectNew.(*v1alpha1.Component)
	if !ok {
		return false
	}

	if !reflect.DeepEqual(oldComponent.Status.Component, newComponent.Status.Component) {
		return true
	}

	if !reflect.DeepEqual(oldComponent.Status.EffectiveOCMConfig, newComponent.Status.EffectiveOCMConfig) {
		return true
	}

	if apimeta.IsStatusConditionTrue(oldComponent.GetConditions(), v1alpha1.ReadyCondition) != apimeta.IsStatusConditionTrue(newComponent.GetConditions(), v1alpha1.ReadyCondition) {
		return true
	}

	if oldComponent.GetDeletionTimestamp().IsZero() != newComponent.GetDeletionTimestamp().IsZero() {
		return true
	}

	return false
}

// ResourceInfoChangedPredicate filters Resource Update events to only those
// where Status.Component (ComponentInfo), Status.Resource (ResourceInfo), the
// readiness condition, or the termination state changed: what a dependent
// that follows the resource a Resource resolved to is built from.
// Create, Delete, and Generic events always pass through.
type ResourceInfoChangedPredicate struct {
	predicate.Funcs
}

func (ResourceInfoChangedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return true
	}

	oldResource, ok := e.ObjectOld.(*v1alpha1.Resource)
	if !ok {
		return false
	}

	newResource, ok := e.ObjectNew.(*v1alpha1.Resource)
	if !ok {
		return false
	}

	if !reflect.DeepEqual(oldResource.Status.Component, newResource.Status.Component) {
		return true
	}

	if !reflect.DeepEqual(oldResource.Status.Resource, newResource.Status.Resource) {
		return true
	}

	if apimeta.IsStatusConditionTrue(oldResource.GetConditions(), v1alpha1.ReadyCondition) != apimeta.IsStatusConditionTrue(newResource.GetConditions(), v1alpha1.ReadyCondition) {
		return true
	}

	if oldResource.GetDeletionTimestamp().IsZero() != newResource.GetDeletionTimestamp().IsZero() {
		return true
	}

	return false
}
