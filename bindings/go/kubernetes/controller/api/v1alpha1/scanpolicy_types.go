package v1alpha1

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const KindScanPolicy = "ScanPolicy"

// ScanMode says what the content scans of a ScanPolicy are given.
type ScanMode string

const (
	// ScanModeBinary scans the content of the artifact itself, every platform of it.
	ScanModeBinary ScanMode = "Binary"
	// ScanModeSBOM scans the SBOMs attached to the resource. They must cover every
	// platform: the scan fails when they do not, and content is never fetched.
	ScanModeSBOM ScanMode = "SBOM"
	// ScanModeSBOMWithBinaryFallback scans the attached SBOMs when they cover every
	// platform, and the content otherwise.
	ScanModeSBOMWithBinaryFallback ScanMode = "SBOMWithBinaryFallback"
)

// ScanPolicySpec defines what the Open Delivery Gear service scans for a ScanPolicy.
// The controller mirrors it into the service; what is found is kept there and is not
// deleted with the object.
// +kubebuilder:validation:XValidation:rule="has(self.componentRef) != has(self.resourceRef)",message="exactly one of componentRef or resourceRef must be set"
type ScanPolicySpec struct {
	// ComponentRef scans resources of the referenced Component (same namespace).
	// +optional
	ComponentRef *corev1.LocalObjectReference `json:"componentRef,omitempty"`

	// ResourceRef scans exactly the referenced Resource (same namespace).
	// +optional
	ResourceRef *corev1.LocalObjectReference `json:"resourceRef,omitempty"`

	// Versions selects component versions (componentRef only). Empty: the version the
	// Component currently resolves to.
	// +optional
	Versions *ScanVersionSelector `json:"versions,omitempty"`

	// Resources selects resources (componentRef only). Empty: all.
	// +optional
	Resources *ScanResourceSelector `json:"resources,omitempty"`

	// Recursive also covers the component versions that are referenced, transitively
	// (componentRef only).
	// +kubebuilder:default:=true
	// +optional
	Recursive *bool `json:"recursive,omitempty"`

	// Scanners are the names of the scanners to scan with. Empty: every scanner the
	// service configures for the type of a resource.
	// +optional
	Scanners []string `json:"scanners,omitempty"`

	// Mode says what content scans are given.
	// Binary (default): the content of the artifact, every platform of it.
	// SBOM: the SBOMs attached to the resource; the scan fails unless they cover every platform.
	// SBOMWithBinaryFallback: the attached SBOMs when they cover every platform, the content otherwise.
	// +kubebuilder:validation:Enum=Binary;SBOM;SBOMWithBinaryFallback
	// +kubebuilder:default:="Binary"
	// +optional
	Mode ScanMode `json:"mode,omitempty"`

	// Interval is how often every artifact is scanned again whether or not anything
	// announced a change. Empty: the service decides (when a scanner refreshes its
	// vulnerability database or announces a change).
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// ResolveInterval is how often the service looks for new versions and for changed
	// content of resources that declare no digest. Empty: the default of the service.
	// +optional
	ResolveInterval *metav1.Duration `json:"resolveInterval,omitempty"`

	// Suspend tells the service to keep everything that was found but to schedule no
	// further scans for this ScanPolicy.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ScanVersionSelector selects the component versions a ScanPolicy covers.
type ScanVersionSelector struct {
	// Constraint is a semantic version range, for example ">=1.2.0 <2.0.0".
	// +optional
	Constraint string `json:"constraint,omitempty"`

	// Latest covers only this many of the newest versions.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Latest int32 `json:"latest,omitempty"`

	// ReleasedAfter covers only versions that were created at or after this time.
	// +optional
	ReleasedAfter *metav1.Time `json:"releasedAfter,omitempty"`
}

// ScanResourceSelector selects the resources of the covered component versions. A
// resource is selected when it matches every list that is not empty.
type ScanResourceSelector struct {
	// Types are resource types, for example ociImage.
	// +optional
	Types []string `json:"types,omitempty"`

	// Names are resource names.
	// +optional
	Names []string `json:"names,omitempty"`
}

// FindingSummary counts the open findings of one finding type.
type FindingSummary struct {
	// Type is the finding type, for example finding/vulnerability.
	Type string `json:"type"`

	// Severity is the worst effective severity among the open findings, CLEAN when
	// there is none.
	Severity string `json:"severity"`

	// Open is the number of open findings whose effective severity counts, per resource.
	Open int32 `json:"open"`
}

// VersionSummary is what a ScanPolicy found for one component version.
type VersionSummary struct {
	// Component is the name of the component.
	Component string `json:"component"`

	// Version is the version of the component.
	Version string `json:"version"`

	// Resources is the number of resources of the component version that are selected.
	Resources int32 `json:"resources"`

	// Worst are their open findings, one entry per finding type.
	// +optional
	Worst []FindingSummary `json:"worst,omitempty"`
}

// ScanPolicyStatus defines the observed state of ScanPolicy: counts and worst
// severities. The findings themselves are read from the Open Delivery Gear service.
type ScanPolicyStatus struct {
	// ObservedGeneration is the last observed generation of the ScanPolicy object.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions holds the conditions for the ScanPolicy.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// PolicyID is the id of the scan policy in the Open Delivery Gear service.
	// +optional
	PolicyID string `json:"policyID,omitempty"`

	// SummaryRevision is the revision of the summary of the service the status was
	// taken from.
	// +optional
	SummaryRevision int64 `json:"summaryRevision,omitempty"`

	// Resources is the number of resources that are selected.
	// +optional
	Resources int32 `json:"resources,omitempty"`

	// Scanned is the number of resources at least one scanner scanned successfully.
	// +optional
	Scanned int32 `json:"scanned,omitempty"`

	// Pending is the number of resources a scan is queued or running for.
	// +optional
	Pending int32 `json:"pending,omitempty"`

	// Failed is the number of resources a scan failed for.
	// +optional
	Failed int32 `json:"failed,omitempty"`

	// Findings are the open findings of all resources, one entry per finding type.
	// +optional
	Findings []FindingSummary `json:"findings,omitempty"`

	// Versions is the same per component version, for at most 50 component versions.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	Versions []VersionSummary `json:"versions,omitempty"`

	// LastExpandedAt is when the service last resolved the versions and resources.
	// +optional
	LastExpandedAt *metav1.Time `json:"lastExpandedAt,omitempty"`

	// LastScanAt is when a scanner last finished a scan of one of the resources.
	// +optional
	LastScanAt *metav1.Time `json:"lastScanAt,omitempty"`

	// OldestPendingSince is when the oldest pending scan was queued. Unset when none
	// is pending.
	// +optional
	OldestPendingSince *metav1.Time `json:"oldestPendingSince,omitempty"`
}

// ScanPolicy is the Schema for the scanpolicies API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Resources",type=integer,JSONPath=`.status.resources`,description="Number of selected resources"
// +kubebuilder:printcolumn:name="Pending",type=integer,JSONPath=`.status.pending`,description="Number of resources with a queued or running scan"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Indicates if the ScanPolicy is Ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Displays the Age of the ScanPolicy"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`,description="Ready condition message"
type ScanPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ScanPolicySpec   `json:"spec"`
	Status ScanPolicyStatus `json:"status,omitempty"`
}

func (in *ScanPolicy) GetConditions() []metav1.Condition {
	return in.Status.Conditions
}

func (in *ScanPolicy) SetConditions(conditions []metav1.Condition) {
	in.Status.Conditions = conditions
}

func (in *ScanPolicy) GetVID() map[string]string {
	vid := fmt.Sprintf("%s:%s", in.GetNamespace(), in.GetName())
	metadata := make(map[string]string)
	metadata[GroupVersion.Group+"/scan_policy"] = vid

	return metadata
}

func (in *ScanPolicy) SetObservedGeneration(v int64) {
	in.Status.ObservedGeneration = v
}

func (in *ScanPolicy) GetObjectMeta() *metav1.ObjectMeta {
	return &in.ObjectMeta
}

func (in *ScanPolicy) GetKind() string {
	return KindScanPolicy
}

// +kubebuilder:object:root=true

// ScanPolicyList contains a list of ScanPolicy.
type ScanPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScanPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ScanPolicy{}, &ScanPolicyList{})
}
