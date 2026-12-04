package v1alpha1

import (
	"encoding/json/v2"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const KindDiscovery = "Discovery"

// Extract projects the filtered Discovery result into free-form records.
// Exactly one extraction mode must be specified.
// +kubebuilder:validation:XValidation:rule="(has(self.byResources) ? 1 : 0) + (has(self.byComponents) ? 1 : 0) + (has(self.expression) ? 1 : 0) == 1",message="exactly one of byResources, byComponents, or expression must be specified"
type Extract struct {
	// ByResources evaluates each map value as a CEL expression once per
	// surviving (component, resource) pair with the bindings component and
	// resource. An explicitly empty map emits one empty record per pair.
	// +optional
	ByResources map[string]string `json:"byResources,omitzero"`

	// ByComponents evaluates each map value as a CEL expression once per
	// surviving component with the binding component. An explicitly empty map
	// emits one empty record per component.
	// +optional
	ByComponents map[string]string `json:"byComponents,omitzero"`

	// Expression is a single CEL expression evaluated once over the complete
	// filtered descriptor list with the binding components. It must evaluate
	// to a list of objects.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Expression string `json:"expression,omitempty"`
}

// DiscoverySpec defines the desired state of Discovery.
type DiscoverySpec struct {
	// ComponentRef is a reference to a Component in the same namespace whose
	// transitive component graph is discovered.
	// +required
	// +kubebuilder:validation:XValidation:rule="self.name.size() > 0",message="name must not be empty"
	ComponentRef corev1.LocalObjectReference `json:"componentRef"`

	// ReferenceSelector filters the references of all resolved descriptors.
	// Only reference targets with at least one matching incoming reference are
	// kept. If unset, all references (and the root component) are kept.
	// +optional
	ReferenceSelector *Selector `json:"referenceSelector,omitempty"`

	// ComponentSelector filters the components of the filtered graph.
	// If unset, all components are kept.
	// +optional
	ComponentSelector *Selector `json:"componentSelector,omitempty"`

	// ResourceSelector filters the resources of each surviving component.
	// A component with no surviving resource is dropped, so selecting by
	// resource selects the components carrying such a resource. If unset, all
	// components and resources are kept.
	// +optional
	ResourceSelector *Selector `json:"resourceSelector,omitempty"`

	// Extract projects the filtered components into free-form records
	// published in status.extracted. If unset, the filtered raw v2 descriptors
	// are published in status.components instead.
	// +optional
	Extract *Extract `json:"extract,omitempty"`

	// OCMConfig defines references to secrets, config maps or ocm api
	// objects providing configuration data including credentials.
	// +optional
	OCMConfig []OCMConfiguration `json:"ocmConfig,omitempty"`

	// ServiceAccountName is the name of the service account in the same namespace that must be allowed to get
	// every Secret, ConfigMap and OCM object in another namespace the effective OCM configuration references, including the configuration
	// propagated from the Component. Configuration in the same
	// namespace is only reviewed if the controller is started with --review-same-namespace-config.
	// If empty, the configuration is read with the controller's own permissions and is not reviewed. Leaving it
	// empty is deprecated: a future release reviews the default service account of the namespace instead, as the
	// controller already does if started with --strict-config-access.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Suspend tells the controller to suspend the reconciliation of this
	// Discovery.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ExtractedRecord is one free-form extraction result. It is an opaque CRD
// object for CEL while exposing each projected field as arbitrary JSON to Go
// clients.
// +kubebuilder:validation:Type=object
// +kubebuilder:pruning:PreserveUnknownFields
type ExtractedRecord map[string]apiextensionsv1.JSON

// MarshalJSON and UnmarshalJSON forward to the default map (de)serialization
// and are semantically identical to the built-in behavior of a named map type.
// They are NOT dead code: controller-gen treats a type implementing a custom
// JSON marshaler as opaque and honors the Type=object +
// PreserveUnknownFields markers verbatim. Without them, controller-gen
// introspects the underlying map[string]JSON and emits an additionalProperties
// schema on status.extracted, which turns the status subschema non-structural
// and breaks the status-level CEL rule (self.extracted becomes undefined at CRD
// install). Keep both methods so the generated CRD stays structural.
//
// controller-gen matches these by method name, so they stay on the
// encoding/json v1 signature instead of MarshalJSONTo/UnmarshalJSONFrom.
// encoding/json/v2 honors them all the same.
func (in ExtractedRecord) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]apiextensionsv1.JSON(in), runtime.JSONOptions)
}

func (in *ExtractedRecord) UnmarshalJSON(data []byte) error {
	var record map[string]apiextensionsv1.JSON
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	*in = record
	return nil
}

// DiscoveryStatus defines the observed state of Discovery.
// +kubebuilder:validation:XValidation:rule="!(has(self.components) && has(self.extracted))",message="components and extracted cannot be set at the same time"
type DiscoveryStatus struct {
	// ObservedGeneration is the last observed generation of the Discovery
	// object.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions holds the conditions for the Discovery.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Components contains the filtered raw v2 descriptors of the discovered
	// graph, sorted lexicographically by (component.name, component.version).
	// It is only set when spec.extract is unset. A selected but empty result
	// is an empty list; an uncomputed result is absent.
	// +optional
	// +kubebuilder:validation:items:Type=object
	// +kubebuilder:validation:items:XPreserveUnknownFields
	Components []apiextensionsv1.JSON `json:"components,omitzero"`

	// Extracted contains the records projected from the filtered components
	// by spec.extract. It is only set when spec.extract is set. A selected but
	// empty result is an empty list; an uncomputed result is absent.
	// +optional
	Extracted []ExtractedRecord `json:"extracted,omitzero"`

	// ObservedComponentDigest is the digest of the root Component
	// It is recorded only when every reference in the discovered graph has a
	// digest. An empty value forces a full re-discovery.
	//
	// This value is used to determine if a full re-discovery is required or not.
	// If the root component version's digest didn't change, there is no need
	// to re-walk the entire component version. Everything should be still the same.
	// Force-pushing over a version is not supported.
	// +optional
	ObservedComponentDigest string `json:"observedComponentDigest,omitempty"`

	// EffectiveOCMConfig specifies the entirety of config maps and secrets
	// whose configuration data was applied to the Discovery reconciliation,
	// in the order the configuration data was applied.
	// +optional
	EffectiveOCMConfig []OCMConfiguration `json:"effectiveOCMConfig,omitempty"`
}

// Discovery is the Schema for the discoveries API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Component Ref",type=string,JSONPath=`.spec.componentRef.name`,description="Referenced Component"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Indicates if the Discovery is Ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Displays the Age of the Discovery"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,description="Ready condition message"
type Discovery struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DiscoverySpec   `json:"spec"`
	Status DiscoveryStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the Discovery.
func (in *Discovery) GetConditions() []metav1.Condition {
	return in.Status.Conditions
}

// SetConditions sets the conditions of the Discovery.
func (in *Discovery) SetConditions(conditions []metav1.Condition) {
	in.Status.Conditions = conditions
}

// GetVID unique identifier of the object.
func (in *Discovery) GetVID() map[string]string {
	vid := fmt.Sprintf("%s:%s", in.GetNamespace(), in.GetName())
	metadata := make(map[string]string)
	metadata[GroupVersion.Group+"/discovery_version"] = vid

	return metadata
}

func (in *Discovery) SetObservedGeneration(v int64) {
	in.Status.ObservedGeneration = v
}

func (in *Discovery) GetObjectMeta() *metav1.ObjectMeta {
	return &in.ObjectMeta
}

func (in *Discovery) GetKind() string {
	return KindDiscovery
}

func (in *Discovery) GetSpecifiedOCMConfig() []OCMConfiguration {
	return in.Spec.OCMConfig
}

func (in *Discovery) GetEffectiveOCMConfig() []OCMConfiguration {
	return in.Status.EffectiveOCMConfig
}

// GetServiceAccountName returns the service account named by the Discovery, or empty if it names none.
func (in *Discovery) GetServiceAccountName() string {
	return in.Spec.ServiceAccountName
}

// +kubebuilder:object:root=true

// DiscoveryList contains a list of Discovery.
type DiscoveryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Discovery `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Discovery{}, &DiscoveryList{})
}
