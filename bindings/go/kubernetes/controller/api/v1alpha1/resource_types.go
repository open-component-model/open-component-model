package v1alpha1

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const KindResource = "Resource"

type VerificationPolicy string

const (
	// VerificationPolicyAlways verifies the component versions on the reference path and the
	// resource. Each component version on the path is checked against the digest its parent records
	// for it; a reference without a complete digest fails.
	// The resource is checked against the digest its component version records for it. Content is
	// checked against what it is addressed by where possible (an OCI manifest, the digest a local
	// blob is stored under, a Helm repository index, a checksum a wget server advertises) and
	// downloaded otherwise, e.g. for git, gitHub and s3 accesses on every reconcile. A resource fails if it records no digest or an invalid one, if its digest
	// keeps it out of the signature ("NO-DIGEST"/"EXCLUDE-FROM-SIGNATURE"), or if no digest
	// processor supports its access type.
	VerificationPolicyAlways VerificationPolicy = "Always"
	// VerificationPolicyNever skips the verification of the reference path and of the resource
	// unconditionally and emits a warning event instead. Signature verification is not affected.
	VerificationPolicyNever VerificationPolicy = "Never"
)

// ResourceSpec defines the desired state of Resource.
type ResourceSpec struct {
	// ComponentRef is a reference to a Component.
	// +required
	ComponentRef corev1.LocalObjectReference `json:"componentRef"`

	// Resource identifies the ocm resource to be fetched.
	// +required
	Resource ResourceID `json:"resource"`

	// OCMConfig defines references to secrets, config maps or ocm api
	// objects providing configuration data including credentials.
	// The service account in ServiceAccountName, or the default service account of the namespace if that is empty,
	// must be allowed to get every referenced object in another namespace.
	// +optional
	OCMConfig []OCMConfiguration `json:"ocmConfig,omitempty"`

	// ServiceAccountName is the name of the service account in the same namespace that must be allowed to get every
	// Secret, ConfigMap and OCM object in another namespace the effective OCM configuration references, including the
	// configuration propagated from the Component. Configuration in the same namespace is not reviewed.
	// If empty, the default service account of the namespace is reviewed.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// VerificationPolicy controls whether the digests of the resource and of the component references on the
	// referencePath to it are verified. It does not affect signature verification.
	// Always (default): verify each component version on the referencePath against the digest its parent records for
	// it, and the resource against the digest the component version records for it, downloading the content only if
	// it cannot be checked against what it is addressed by; a component reference without a complete digest, and a
	// resource that records no digest or an invalid one, or that cannot be verified, fails.
	// Never: skip both verifications unconditionally and emit a warning event.
	// +kubebuilder:validation:Enum:="Always";"Never"
	// +kubebuilder:default:="Always"
	// +optional
	VerificationPolicy VerificationPolicy `json:"verificationPolicy,omitempty"`

	// Suspend tells the controller to suspend the reconciliation of this
	// Resource.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// AdditionalStatusFields are additional fields that can be used to
	// extend the status of the Resource with custom expressions.
	// Values can be either CEL expression strings or nested objects
	// containing CEL expression strings.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:validation:XPreserveUnknownFields
	// +optional
	AdditionalStatusFields *apiextensionsv1.JSON `json:"additionalStatusFields,omitempty"`
}

// ResourceStatus defines the observed state of Resource.
type ResourceStatus struct {
	// ObservedGeneration is the last observed generation of the Resource
	// object.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions holds the conditions for the Resource.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	Resource *ResourceInfo `json:"resource,omitempty"`

	// +optional
	Component *ComponentInfo `json:"component,omitempty"`

	// EffectiveOCMConfig specifies the entirety of config maps and secrets
	// whose configuration data was applied to the Resource reconciliation,
	// in the order the configuration data was applied.
	// +optional
	EffectiveOCMConfig []OCMConfiguration `json:"effectiveOCMConfig,omitempty"`

	// +kubebuilder:validation:Type=object
	// +kubebuilder:validation:XPreserveUnknownFields
	// +optional
	Additional *apiextensionsv1.JSON `json:"additional,omitempty"`
}

// Resource is the Schema for the resources API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Component Ref",type=string,JSONPath=`.spec.componentRef.name`,description="Referenced Component"
// +kubebuilder:printcolumn:name="Resource",type=string,JSONPath=`.status.resource.name`,description="Name of the OCM resource"
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.resource.version`,description="Version of the OCM resource"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Indicates if the Resource is Ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Displays the Age of the Resource"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,description="Ready condition message"
type Resource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ResourceSpec   `json:"spec"`
	Status ResourceStatus `json:"status,omitempty"`
}

func (in *Resource) GetConditions() []metav1.Condition {
	return in.Status.Conditions
}

func (in *Resource) SetConditions(conditions []metav1.Condition) {
	in.Status.Conditions = conditions
}

func (in *Resource) GetVID() map[string]string {
	vid := fmt.Sprintf("%s:%s", in.GetNamespace(), in.GetName())
	metadata := make(map[string]string)
	metadata[GroupVersion.Group+"/resource_version"] = vid

	return metadata
}

func (in *Resource) SetObservedGeneration(v int64) {
	in.Status.ObservedGeneration = v
}

func (in *Resource) GetObjectMeta() *metav1.ObjectMeta {
	return &in.ObjectMeta
}

func (in *Resource) GetKind() string {
	return KindResource
}

func (in *Resource) GetSpecifiedOCMConfig() []OCMConfiguration {
	return in.Spec.OCMConfig
}

func (in *Resource) GetEffectiveOCMConfig() []OCMConfiguration {
	return in.Status.EffectiveOCMConfig
}

// GetServiceAccountName returns the service account named by the Resource, or empty if it names none.
func (in *Resource) GetServiceAccountName() string {
	return in.Spec.ServiceAccountName
}

// +kubebuilder:object:root=true

// ResourceList contains a list of Resource.
type ResourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Resource `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Resource{}, &ResourceList{})
}
