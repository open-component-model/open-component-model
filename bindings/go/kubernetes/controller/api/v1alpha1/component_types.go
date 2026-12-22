package v1alpha1

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ociTagRegexp matches the OCI Distribution Spec v1.1.0 tag grammar.
var ociTagRegexp = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

type DowngradePolicy string

var (
	DowngradePolicyAllow DowngradePolicy = "Allow"
	DowngradePolicyDeny  DowngradePolicy = "Deny"
)

const KindComponent = "Component"

// VersionSelector selects a component version from the repository.
// +kubebuilder:validation:XValidation:rule="(has(self.constraint) && self.constraint.size() > 0 ? 1 : 0) + (has(self.alias) && self.alias.size() > 0 ? 1 : 0) == 1",message="exactly one of constraint or alias must be specified"
// +kubebuilder:validation:XValidation:rule="!has(self.filter) || self.filter.size() == 0 || (has(self.constraint) && self.constraint.size() > 0)",message="filter can only be set together with constraint"
type VersionSelector struct {
	// Constraint selects the newest version matching this expression in the
	// configured versioning scheme's grammar (e.g. ">=1.2.0" or ">=2024.03.15").
	// Mutually exclusive with Alias.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Constraint string `json:"constraint,omitempty"`

	// Filter is a regular expression applied to candidate versions before
	// Constraint evaluation. Only valid together with Constraint.
	// +optional
	Filter string `json:"filter,omitempty"`

	// Alias selects the component version referenced by a mutable OCI tag
	// (e.g. "dev" or "prod"). Mutually exclusive with Constraint and Filter.
	// Must be a valid OCI tag and must not be a valid version under the
	// configured versioning schemes.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$"
	Alias string `json:"alias,omitempty"`
}

// ComponentSpec defines the desired state of Component.
// +kubebuilder:validation:XValidation:rule="(has(self.semver) && self.semver.size() > 0 ? 1 : 0) + (has(self.version) ? 1 : 0) == 1",message="exactly one of semver or version must be specified"
// +kubebuilder:validation:XValidation:rule="!has(self.semverFilter) || self.semverFilter.size() == 0 || (has(self.semver) && self.semver.size() > 0)",message="semverFilter can only be set together with semver"
type ComponentSpec struct {
	// RepositoryRef is a reference to a Repository.
	// +required
	RepositoryRef corev1.LocalObjectReference `json:"repositoryRef"`

	// Component is the name of the ocm component.
	// +required
	Component string `json:"component"`

	// DowngradePolicy specifies whether the component may be downgraded.
	// `Deny` (default) means never allow downgrades (thus, never fetch components with a
	// version lower than the version currently deployed).
	// `Allow` means always allow downgrades.
	// +kubebuilder:validation:Enum:=Allow;Deny
	// +kubebuilder:default:=Deny
	// +optional
	DowngradePolicy DowngradePolicy `json:"downgradePolicy,omitempty"`

	// Version selects which component version to reconcile.
	// Mutually exclusive with the deprecated Semver and SemverFilter fields.
	// +optional
	Version *VersionSelector `json:"version,omitempty"`

	// Semver defines the constraint of the fetched version. '>=v0.1'.
	//
	// Deprecated: Use Version.Constraint instead.
	// +optional
	Semver string `json:"semver,omitempty"`

	// SemverFilter is a regex pattern to filter the versions within the Semver
	// range.
	//
	// Deprecated: Use Version.Filter instead.
	// +optional
	SemverFilter string `json:"semverFilter,omitempty"`

	// OCMConfig defines references to secrets, config maps or ocm api
	// objects providing configuration data including credentials.
	// The service account in ServiceAccountName, or the default service account of the namespace if that is empty,
	// must be allowed to get every referenced object in another namespace.
	// +optional
	OCMConfig []OCMConfiguration `json:"ocmConfig,omitempty"`

	// ServiceAccountName is the name of the service account in the same namespace that must be allowed to get every
	// Secret, ConfigMap and OCM object in another namespace the effective OCM configuration references, including the
	// configuration propagated from the Repository. Configuration in the same namespace is not reviewed.
	// If empty, the default service account of the namespace is reviewed.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Interval at which the repository will be checked for new component
	// versions.
	// +required
	Interval metav1.Duration `json:"interval"`

	// Suspend tells the controller to suspend the reconciliation of this
	// Component.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// EffectiveVersion validates and returns the effective VersionSelector,
// translating the deprecated Semver and SemverFilter fields when Version is not set.
func (s ComponentSpec) EffectiveVersion() (VersionSelector, error) {
	hasSemver := s.Semver != ""
	hasFilter := s.SemverFilter != ""
	hasVersion := s.Version != nil

	switch {
	case hasVersion && hasSemver:
		return VersionSelector{}, errors.New("spec.version and deprecated spec.semver are mutually exclusive")
	case hasVersion:
		if hasFilter {
			return VersionSelector{}, errors.New("deprecated spec.semverFilter cannot be used with spec.version; use spec.version.filter")
		}
		hasConstraint := s.Version.Constraint != ""
		hasAlias := s.Version.Alias != ""
		switch {
		case hasConstraint && hasAlias:
			return VersionSelector{}, errors.New("spec.version.constraint and spec.version.alias are mutually exclusive")
		case !hasConstraint && !hasAlias:
			return VersionSelector{}, errors.New("exactly one of spec.version.constraint or spec.version.alias must be specified")
		case hasAlias:
			if s.Version.Filter != "" {
				return VersionSelector{}, errors.New("spec.version.filter can only be set together with spec.version.constraint")
			}
			if !ociTagRegexp.MatchString(s.Version.Alias) {
				return VersionSelector{}, fmt.Errorf("spec.version.alias %q is not a valid OCI tag", s.Version.Alias)
			}
		}
		return *s.Version, nil
	case hasSemver:
		return VersionSelector{
			Constraint: s.Semver,
			Filter:     s.SemverFilter,
		}, nil
	default:
		return VersionSelector{}, errors.New("exactly one of spec.version or spec.semver must be specified")
	}
}

// ComponentStatus defines the observed state of Component.
type ComponentStatus struct {
	// ObservedGeneration is the last observed generation of the ComponentStatus
	// object.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions holds the conditions for the Component.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Component specifies the concrete version of the component that was
	// fetched based on the version selector during the last successful
	// reconciliation.
	// +optional
	Component ComponentInfo `json:"component,omitempty"`

	// EffectiveOCMConfig specifies the entirety of config maps and secrets
	// whose configuration data was applied to the Component reconciliation,
	// in the order the configuration data was applied.
	// +optional
	EffectiveOCMConfig []OCMConfiguration `json:"effectiveOCMConfig,omitempty"`
}

// Component is the Schema for the components API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Component",type=string,JSONPath=`.spec.component`,description="Name of the OCM component"
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.component.version`,description="Resolved component version"
// +kubebuilder:printcolumn:name="Alias",type=string,JSONPath=`.status.component.alias`,priority=1,description="Alias from which the component version was resolved"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Indicates if the Component is Ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Displays the Age of the Component"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,description="Ready condition message"
type Component struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ComponentSpec   `json:"spec"`
	Status ComponentStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the Component.
func (in *Component) GetConditions() []metav1.Condition {
	return in.Status.Conditions
}

// SetConditions sets the conditions of the Component.
func (in *Component) SetConditions(conditions []metav1.Condition) {
	in.Status.Conditions = conditions
}

// GetVID unique identifier of the object.
func (in *Component) GetVID() map[string]string {
	vid := fmt.Sprintf("%s:%s", in.Status.Component.Component, in.Status.Component.Version)
	metadata := make(map[string]string)
	metadata[GroupVersion.Group+"/component_version"] = vid

	return metadata
}

func (in *Component) SetObservedGeneration(v int64) {
	in.Status.ObservedGeneration = v
}

func (in *Component) GetObjectMeta() *metav1.ObjectMeta {
	return &in.ObjectMeta
}

func (in *Component) GetKind() string {
	return "Component"
}

// GetRequeueAfter returns the duration after which the ComponentVersion must be
// reconciled again.
func (in *Component) GetRequeueAfter() time.Duration {
	if in == nil {
		return 0
	}
	return in.Spec.Interval.Duration
}

func (in *Component) GetSpecifiedOCMConfig() []OCMConfiguration {
	return in.Spec.OCMConfig
}

func (in *Component) GetEffectiveOCMConfig() []OCMConfiguration {
	return in.Status.EffectiveOCMConfig
}

// GetServiceAccountName returns the service account named by the Component, or empty if it names none.
func (in *Component) GetServiceAccountName() string {
	return in.Spec.ServiceAccountName
}

// +kubebuilder:object:root=true

// ComponentList contains a list of Component.
type ComponentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Component `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Component{}, &ComponentList{})
}
