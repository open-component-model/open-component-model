package ocm_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
)

var _ = Describe("ComponentInfoChangedPredicate", func() {
	var predicate ocm.ComponentInfoChangedPredicate

	BeforeEach(func() {
		predicate = ocm.ComponentInfoChangedPredicate{}
	})

	Describe("Create / Delete / Generic", func() {
		It("always allows Create events", func() {
			Expect(predicate.Create(event.CreateEvent{})).To(BeTrue())
		})
		It("always allows Delete events", func() {
			Expect(predicate.Delete(event.DeleteEvent{})).To(BeTrue())
		})
		It("always allows Generic events", func() {
			Expect(predicate.Generic(event.GenericEvent{})).To(BeTrue())
		})
	})

	Describe("Update", func() {
		var oldComponent, newComponent *v1alpha1.Component

		BeforeEach(func() {
			oldComponent = &v1alpha1.Component{}
			newComponent = &v1alpha1.Component{}
		})

		It("allows the event when ObjectOld is nil", func() {
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: nil,
				ObjectNew: newComponent,
			})).To(BeTrue())
		})

		It("allows the event when ObjectNew is nil", func() {
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: nil,
			})).To(BeTrue())
		})

		It("rejects the event when objects are not Components", func() {
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: &v1alpha1.Resource{},
				ObjectNew: &v1alpha1.Resource{},
			})).To(BeFalse())
		})

		It("filters the event when nothing relevant changed", func() {
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeFalse())
		})

		It("allows the event when Status.Component changed", func() {
			newComponent.Status.Component.Component = "changed-component"
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeTrue())
		})

		It("allows the event when Status.EffectiveOCMConfig changed", func() {
			newComponent.Status.EffectiveOCMConfig = []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						Name:      "my-config",
						Namespace: "default",
						Kind:      "ConfigMap",
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeTrue())
		})

		It("filters the event when EffectiveOCMConfig is equal on both sides", func() {
			cfg := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						Name:      "my-config",
						Namespace: "default",
						Kind:      "ConfigMap",
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			oldComponent.Status.EffectiveOCMConfig = cfg
			newComponent.Status.EffectiveOCMConfig = cfg
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeFalse())
		})

		It("allows the event when readiness transitions from not-ready to ready", func() {
			newComponent.Status.Conditions = []metav1.Condition{
				{
					Type:               v1alpha1.ReadyCondition,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             "Ready",
				},
			}
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeTrue())
		})

		It("allows the event when the component starts terminating", func() {
			now := metav1.Now()
			newComponent.SetDeletionTimestamp(&now)
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeTrue())
		})

		It("filters the event when only a non-readiness condition changed", func() {
			readyCond := metav1.Condition{
				Type:               v1alpha1.ReadyCondition,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             "Ready",
			}
			oldComponent.Status.Conditions = []metav1.Condition{readyCond}
			newComponent.Status.Conditions = []metav1.Condition{
				readyCond,
				{
					Type:               "SomeOtherCondition",
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             "Reason",
				},
			}
			Expect(predicate.Update(event.UpdateEvent{
				ObjectOld: oldComponent,
				ObjectNew: newComponent,
			})).To(BeFalse())
		})
	})
})

var _ = Describe("ResourceInfoChangedPredicate", func() {
	var (
		predicate                ocm.ResourceInfoChangedPredicate
		oldResource, newResource *v1alpha1.Resource
	)

	BeforeEach(func() {
		predicate = ocm.ResourceInfoChangedPredicate{}
		oldResource = &v1alpha1.Resource{}
		newResource = &v1alpha1.Resource{}
	})

	It("always allows Create, Delete and Generic events", func() {
		Expect(predicate.Create(event.CreateEvent{})).To(BeTrue())
		Expect(predicate.Delete(event.DeleteEvent{})).To(BeTrue())
		Expect(predicate.Generic(event.GenericEvent{})).To(BeTrue())
	})

	It("allows the event when an object is nil", func() {
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: nil, ObjectNew: newResource})).To(BeTrue())
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: nil})).To(BeTrue())
	})

	It("rejects the event when objects are not Resources", func() {
		Expect(predicate.Update(event.UpdateEvent{
			ObjectOld: &v1alpha1.Component{},
			ObjectNew: &v1alpha1.Component{},
		})).To(BeFalse())
	})

	It("filters the event when nothing relevant changed", func() {
		ready := metav1.Condition{Type: v1alpha1.ReadyCondition, Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now(), Reason: "Ready"}
		oldResource.Status.Conditions = []metav1.Condition{ready}
		newResource.Status.Conditions = []metav1.Condition{
			ready,
			{Type: "SomeOtherCondition", Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now(), Reason: "Reason"},
		}
		newResource.Status.ObservedGeneration = 2
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: newResource})).To(BeFalse())
	})

	It("allows the event when Status.Component changed", func() {
		oldResource.Status.Component = &v1alpha1.ComponentInfo{Component: "example.org/app", Version: "1.0.0"}
		newResource.Status.Component = &v1alpha1.ComponentInfo{Component: "example.org/app", Version: "1.1.0"}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: newResource})).To(BeTrue())
	})

	It("allows the event when Status.Resource changed", func() {
		oldResource.Status.Resource = &v1alpha1.ResourceInfo{Name: "web", Version: "1.0.0"}
		newResource.Status.Resource = &v1alpha1.ResourceInfo{Name: "web", Version: "1.0.1"}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: newResource})).To(BeTrue())
	})

	It("allows the event when readiness changes", func() {
		newResource.Status.Conditions = []metav1.Condition{
			{Type: v1alpha1.ReadyCondition, Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now(), Reason: "Ready"},
		}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: newResource})).To(BeTrue())
	})

	It("allows the event when the resource starts terminating", func() {
		now := metav1.Now()
		newResource.SetDeletionTimestamp(&now)
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldResource, ObjectNew: newResource})).To(BeTrue())
	})
})
