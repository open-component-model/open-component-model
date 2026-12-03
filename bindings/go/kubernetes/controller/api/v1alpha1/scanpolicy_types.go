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
//
// A ScanPolicy that references a Resource scans exactly that resource: versions,
// resources and recursive select among the resources of a Component and are refused
// with resourceRef.
// +kubebuilder:validation:XValidation:rule="has(self.componentRef) != has(self.resourceRef)",message="exactly one of componentRef or resourceRef must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.resourceRef) || (!has(self.versions) && !has(self.resources) && !has(self.recursive))",message="versions, resources and recursive cannot be set with resourceRef: a referenced Resource is scanned as exactly that resource"
type ScanPolicySpec struct {
	// ComponentRef scans resources of the referenced Component (same namespace).
	//
	// When the Component is deleted or stops being ready, the ScanPolicy is not ready
	// (ResourceIsNotAvailable) and the service keeps scanning what the Component
	// resolved to last, until the ScanPolicy is changed, suspended or deleted.
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="componentRef.name must be set"
	// +optional
	ComponentRef *corev1.LocalObjectReference `json:"componentRef,omitempty"`

	// ResourceRef scans exactly the referenced Resource (same namespace).
	//
	// When the Resource is deleted or stops being ready, the ScanPolicy is not ready
	// (ResourceIsNotAvailable) and the service keeps scanning what the Resource
	// resolved to last, until the ScanPolicy is changed, suspended or deleted.
	// +kubebuilder:validation:XValidation:rule="self.name != ''",message="resourceRef.name must be set"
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
	// (componentRef only). Default: true.
	// +optional
	Recursive *bool `json:"recursive,omitempty"`

	// Scanners are the names of the scanners to scan with. Empty: every scanner the
	// service configures for the type of a resource.
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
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

	// Interval is how often the service resolves the ScanPolicy again: it looks for new
	// versions, and for changed content of resources that declare no digest. At least
	// 1m. Empty: the default of the service.
	//
	// It is what interval means on a Component: how often the repository is asked. How
	// often artifacts are scanned again is rescanInterval.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m')",message="interval must be at least 1m"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// RescanInterval is how often every artifact is scanned again whether or not
	// anything announced a change. At least 1h. Empty: the service decides (the
	// interval it configures for a scanner, and otherwise when a scanner refreshes its
	// vulnerability database or announces a change).
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h')",message="rescanInterval must be at least 1h"
	// +optional
	RescanInterval *metav1.Duration `json:"rescanInterval,omitempty"`

	// Suspend tells the service to keep everything that was found but to resolve
	// nothing and to schedule no further scans for this ScanPolicy. A suspended
	// ScanPolicy is not ready, with the reason Suspended, and its status keeps the
	// counts the service had when it was suspended.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ScanVersionSelector selects the component versions a ScanPolicy covers. Without
// constraint and latest it is the version the Component currently resolves to.
// +kubebuilder:validation:XValidation:rule="!has(self.releasedAfter) || (has(self.constraint) && self.constraint.size() > 0) || has(self.latest)",message="releasedAfter narrows the versions that constraint or latest select and cannot be set alone"
type ScanVersionSelector struct {
	// Constraint is a semantic version range, for example ">=1.2.0 <2.0.0".
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Constraint string `json:"constraint,omitempty"`

	// Latest covers only this many of the newest versions.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Latest int32 `json:"latest,omitempty"`

	// ReleasedAfter covers only versions that were created at or after this time. It
	// narrows what constraint or latest select and is refused without one of them: the
	// one version a Component resolves to would either pass it or leave the ScanPolicy
	// with nothing to scan.
	// +optional
	ReleasedAfter *metav1.Time `json:"releasedAfter,omitempty"`
}

// ScanResourceSelector selects the resources of the covered component versions. A
// resource is selected when it matches every list that is not empty.
type ScanResourceSelector struct {
	// Types are resource types, for example ociImage.
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +optional
	Types []string `json:"types,omitempty"`

	// Names are resource names.
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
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
	// ObservedGeneration is the generation of the ScanPolicy object the status
	// describes: the last one whose spec the service has resolved. After a change of
	// the object it stays behind, and the object is not ready (ScanPending), until the
	// service has resolved the changed spec; it also stays behind while the object is
	// suspended.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions holds the conditions for the ScanPolicy. Ready is true when the
	// service has resolved the spec and scanned every selected resource; its reason
	// says why not otherwise (ScanPending, ScanFailed, Suspended,
	// ResourceIsNotAvailable, ScanServiceFailed, ScanPolicyRejected, DeletionFailed).
	// Stalled is true when the service refuses the scan policy for what it says: the
	// object is tried again when it, or what it references, changes.
	// ReportsPublished says whether the findings are published in the cluster as
	// OpenReports objects (reasons Published, OpenReportsNotInstalled, PublishFailed,
	// and Unverified with the status Unknown while reports that may be gone are compared);
	// it is absent when the controller is configured not to publish them, and Ready
	// does not depend on it.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// PolicyID is the id of the scan policy in the Open Delivery Gear service. It is
	// the policy that is deleted when the object is.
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

	// ReportsRevision is the revision of the summary the reports in the cluster were
	// last published for (condition ReportsPublished). The reports are written again
	// when the summary has another revision.
	// +optional
	ReportsRevision int64 `json:"reportsRevision,omitempty"`
}

// ScanPolicy is the Schema for the scanpolicies API.
//
// A ScanPolicy makes the Open Delivery Gear service scan the resources of a Component,
// or one Resource, of its namespace. The controller mirrors the object into the service
// as the scan policy <clusterID>.<namespace>.<name> of the tenant
// <clusterID>/<namespace> and copies counts and worst severities back into the status.
// The findings themselves are published as OpenReports objects (openreports.io Report)
// in the namespace of the ScanPolicy, owned by it, when the cluster serves that API;
// they can always be read from the service. The name is at most 63 characters long,
// so that the id is one the service accepts.
//
// Trust boundary: the service resolves component versions and downloads the content of
// their resources with its own credentials, not with those of the namespace. Whoever
// may create a ScanPolicy can therefore have the service read whatever a descriptor of
// that namespace's Component names, and read the package inventory and the findings of
// it afterwards. For that reason the permission to create ScanPolicy objects is not
// part of the aggregated admin and edit roles; it is granted on purpose, with the
// scanpolicy-editor-role. What a tenant may have the service read is restricted in the
// service: the tenants list of odg.config.ocm.software names, per tenant, the
// repositories and registries the tenant's policies may be resolved and downloaded
// from.
//
// Deletion: the object carries the finalizer finalizers.ocm.software/scanpolicy until
// the service has ended the scan policy (everything that was found is kept) and the
// reports of the object are deleted. While the service cannot be reached, while what
// serves the reports cannot be reached, or while the controller runs without a client
// configuration of the service, the finalizer therefore holds the object and the
// deletion of its namespace. The way out is to remove the finalizer by hand; the scan
// policy then stays in the service and keeps being scanned until the controller, when
// it starts the next time, finds that its object is gone and deletes it.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="metadata.name must be at most 63 characters long"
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
