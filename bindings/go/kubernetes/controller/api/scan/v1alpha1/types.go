package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResourceReport is what the Open Delivery Gear service knows about one resource a
// ScanPolicy of the namespace selects at present: the scan state of its artifact, its
// tasks and its open findings. Its name is "<ScanPolicy name>.<resource id>".
//
// The report is the view of the tenant "<cluster id>/<namespace>": severities and due
// dates are those of that tenant's triage. Who may read resourcereports in a namespace
// reads the findings of everything the scan policies of that namespace select.
//
// +kubebuilder:object:root=true
type ResourceReport struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// Status is what the service reports. A list carries the status without the
	// findings; they are read with a get of the single report.
	// +optional
	Status ResourceReportStatus `json:"status,omitempty"`
}

// ResourceReportStatus is the observed scan state of a resource.
type ResourceReportStatus struct {
	// Policy is the name of the ScanPolicy that selects the resource.
	Policy string `json:"policy,omitempty"`
	// PolicyID is the id of the scan policy in the service: "<cluster id>.<namespace>.<name>".
	PolicyID string `json:"policyID,omitempty"`
	// ResourceID is the id of the resource in the service.
	ResourceID int64 `json:"resourceID,omitempty"`
	// Component is the name of the component the resource belongs to.
	Component string `json:"component,omitempty"`
	// Version is the version of that component.
	Version string `json:"version,omitempty"`
	// Resource identifies the resource in its component version.
	// +optional
	Resource ReportedResource `json:"resource,omitempty"`
	// Digest is the digest of the artifact the resource is, as "<algorithm>:<hex>".
	// Empty while it is not known.
	Digest string `json:"digest,omitempty"`
	// LinkError says why the resource is not linked to the artifact its component
	// version names, and is therefore not scanned: the configuration of the service
	// does not allow the tenant of the namespace to read the location the resource is
	// read from. Empty when nothing forbids the link.
	LinkError string `json:"linkError,omitempty"`
	// FirstSeenAt is when the service first saw the resource.
	// +optional
	FirstSeenAt *metav1.Time `json:"firstSeenAt,omitempty"`
	// LastSeenAt is when an expansion of a scan policy last saw the resource.
	// +optional
	LastSeenAt *metav1.Time `json:"lastSeenAt,omitempty"`
	// LastScans is the scan state of the artifact, one entry per scanner.
	// +optional
	// +listType=map
	// +listMapKey=scanner
	LastScans []ArtifactScan `json:"lastScans,omitempty"`
	// Tasks are the tasks of the artifact in the scan queue, and the task that resolves
	// the digest of the resource.
	// +optional
	// +listType=map
	// +listMapKey=id
	Tasks []ReportTask `json:"tasks,omitempty"`
	// Open is the number of open findings whose effective severity asks for something
	// to be done.
	Open int64 `json:"open"`
	// WorstSeverity is the worst effective severity among them; "CLEAN" when there is
	// none.
	WorstSeverity string `json:"worstSeverity,omitempty"`
	// EarliestDueDate is the earliest day (YYYY-MM-DD) one of them is due. Empty when
	// none has a due date.
	EarliestDueDate string `json:"earliestDueDate,omitempty"`
	// Summary counts the open findings per finding type and datasource.
	// +optional
	// +listType=atomic
	Summary []FindingSummary `json:"summary,omitempty"`
	// Findings are the open findings of the resource, the most urgent first. They are
	// only set on a get of the single report, and at most 500 of them.
	// +optional
	// +listType=atomic
	Findings []ReportedFinding `json:"findings,omitempty"`
	// FindingsTruncated says that the resource has more open findings than Findings
	// holds.
	FindingsTruncated bool `json:"findingsTruncated,omitempty"`
}

// ReportedResource identifies a resource in its component version.
type ReportedResource struct {
	// Kind is the kind of artefact: "resource", "source" or "runtime".
	Kind string `json:"kind,omitempty"`
	// Name is the name of the resource.
	Name string `json:"name,omitempty"`
	// Version is the version of the resource.
	Version string `json:"version,omitempty"`
	// Type is the type of the resource, for example "ociImage".
	Type string `json:"type,omitempty"`
	// ExtraIdentity is the extra identity of the resource, without its name.
	// +optional
	ExtraIdentity map[string]string `json:"extraIdentity,omitempty"`
}

// ArtifactScan is the scan state of an artifact for one scanner.
type ArtifactScan struct {
	// Scanner is the name of the scanner.
	Scanner string `json:"scanner"`
	// Status is the outcome of its last scan: "succeeded", "failed" or "skipped".
	Status string `json:"status,omitempty"`
	// FinishedAt is when its last scan finished, whatever the outcome.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// SucceededAt is when its last successful scan finished.
	// +optional
	SucceededAt *metav1.Time `json:"succeededAt,omitempty"`
	// DBUpdatedAt is the state of its vulnerability database at the last successful
	// scan.
	// +optional
	DBUpdatedAt *metav1.Time `json:"dbUpdatedAt,omitempty"`
	// Platforms are the platforms the last successful scan covered.
	// +optional
	// +listType=atomic
	Platforms []string `json:"platforms,omitempty"`
}

// ReportTask is a task of the scan queue that concerns a reported resource.
type ReportTask struct {
	// ID is the id of the task, which is the name of its ScanTask.
	ID int64 `json:"id"`
	// Kind is "resolve", "content" or "match".
	Kind string `json:"kind,omitempty"`
	// Scanner is the scanner the task is for; empty for a resolve task.
	Scanner string `json:"scanner,omitempty"`
	// State is "pending", "running", "waiting" or "failed".
	State string `json:"state,omitempty"`
	// Attempts is how often the work was started and counted.
	Attempts int64 `json:"attempts"`
	// NotBefore is the earliest time a worker takes the task.
	// +optional
	NotBefore *metav1.Time `json:"notBefore,omitempty"`
	// LastError is the error of the last attempt.
	LastError string `json:"lastError,omitempty"`
}

// FindingSummary counts the open findings of one finding type and datasource.
type FindingSummary struct {
	// Type is the finding type, for example "finding/vulnerability".
	Type string `json:"type"`
	// Datasource is the scanner that reported the findings.
	Datasource string `json:"datasource,omitempty"`
	// Severity is the worst effective severity among them; "CLEAN" when Open is 0.
	Severity string `json:"severity,omitempty"`
	// Open is the number of open findings whose effective severity asks for something
	// to be done.
	Open int64 `json:"open"`
}

// ReportedFinding is one open finding of a reported resource.
type ReportedFinding struct {
	// ID is the id of the finding in the service.
	ID int64 `json:"id"`
	// Type is the finding type.
	Type string `json:"type,omitempty"`
	// Datasource is the scanner that reported the finding.
	Datasource string `json:"datasource,omitempty"`
	// Key identifies the finding among those of its type and datasource, for a
	// vulnerability "<package>|<version>|<id>".
	Key string `json:"key,omitempty"`
	// Platforms are the platforms the finding was reported for.
	// +optional
	// +listType=atomic
	Platforms []string `json:"platforms,omitempty"`
	// Severity is the severity as the scanner reports it.
	Severity string `json:"severity,omitempty"`
	// EffectiveSeverity is the severity that counts, after rescorings and accepted
	// external assessments.
	EffectiveSeverity string `json:"effectiveSeverity,omitempty"`
	// DiscoveredAt is the day (YYYY-MM-DD) the finding was first discovered.
	DiscoveredAt string `json:"discoveredAt,omitempty"`
	// DueDate is the day (YYYY-MM-DD) by which the finding is to be dealt with. Empty
	// when there is no deadline.
	DueDate string `json:"dueDate,omitempty"`
	// Rescored says that a rescoring decides the effective severity.
	Rescored bool `json:"rescored,omitempty"`
	// ExternalStatus is the status the source of the finding itself gives it (for
	// example a remediation status of Black Duck). Empty when it gives none.
	ExternalStatus string `json:"externalStatus,omitempty"`
}

// ResourceReportList is a list of resource reports.
//
// +kubebuilder:object:root=true
type ResourceReportList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResourceReport `json:"items"`
}

// ScanTask is one entry of the scan queue of the Open Delivery Gear service: work that
// is to be done or that failed. A task that finished is gone. Its name is its id.
//
// The queue belongs to the service as a whole, not to a namespace: a task is shown
// whatever tenant uses its artifact, and it names a resource of one of them. Access to
// scantasks is for those who operate the service.
//
// +kubebuilder:object:root=true
type ScanTask struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Status ScanTaskStatus `json:"status,omitempty"`
}

// ScanTaskStatus is the observed state of a task of the scan queue.
type ScanTaskStatus struct {
	// Kind is "resolve" (find the digest of a resource), "content" (the first scan of
	// an artifact by a scanner) or "match" (a later scan from stored SBOMs).
	Kind string `json:"kind,omitempty"`
	// Scanner is the scanner the task is for; empty for a resolve task.
	Scanner string `json:"scanner,omitempty"`
	// Digest is the digest of the artifact; empty for a resolve task.
	Digest string `json:"digest,omitempty"`
	// Resource is a usage the task concerns: the resource a resolve task resolves, or
	// one of the resources that are the artifact.
	// +optional
	Resource *TaskResource `json:"resource,omitempty"`
	// Mode is what a content scan is given: "binary", "sbom" or
	// "sbom_with_binary_fallback".
	Mode string `json:"mode,omitempty"`
	// Priority is "low", "medium", "high" or "critical".
	Priority string `json:"priority,omitempty"`
	// State is "pending", "running", "waiting" or "failed".
	State string `json:"state,omitempty"`
	// Cause is why the task was asked for last.
	Cause string `json:"cause,omitempty"`
	// Attempts is how often the work was started and counted.
	Attempts int64 `json:"attempts"`
	// Rerun says that the task was asked for again while it was running.
	Rerun bool `json:"rerun,omitempty"`
	// EnqueuedAt is since when the task has been asked for.
	// +optional
	EnqueuedAt *metav1.Time `json:"enqueuedAt,omitempty"`
	// NotBefore is the earliest time a worker takes the task.
	// +optional
	NotBefore *metav1.Time `json:"notBefore,omitempty"`
	// LeaseOwner is the worker that holds the task.
	LeaseOwner string `json:"leaseOwner,omitempty"`
	// LeaseExpiresAt is when the task is taken from that worker unless it reports
	// progress.
	// +optional
	LeaseExpiresAt *metav1.Time `json:"leaseExpiresAt,omitempty"`
	// LastError is the error of the last attempt.
	LastError string `json:"lastError,omitempty"`
}

// TaskResource is a usage a task of the scan queue concerns.
type TaskResource struct {
	// ID is the id of the resource in the service.
	ID int64 `json:"id,omitempty"`
	// Tenant is the tenant the usage belongs to, for a ScanPolicy
	// "<cluster id>/<namespace>".
	Tenant string `json:"tenant,omitempty"`
	// Component is the name of the component the resource belongs to.
	Component string `json:"component,omitempty"`
	// ComponentVersion is the version of that component.
	ComponentVersion string `json:"componentVersion,omitempty"`
	// Kind is the kind of artefact: "resource", "source" or "runtime".
	Kind string `json:"kind,omitempty"`
	// Name is the name of the resource.
	Name string `json:"name,omitempty"`
	// Version is the version of the resource.
	Version string `json:"version,omitempty"`
	// Type is the type of the resource.
	Type string `json:"type,omitempty"`
	// ExtraIdentity is the extra identity of the resource, without its name.
	// +optional
	ExtraIdentity map[string]string `json:"extraIdentity,omitempty"`
}

// ScanTaskList is a list of tasks of the scan queue.
//
// +kubebuilder:object:root=true
type ScanTaskList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScanTask `json:"items"`
}

// Scanner is a scanner the Open Delivery Gear service is configured with, with what it
// declared when it was last asked and the size of its lane of the scan queue. Its name
// is the name of the scanner.
//
// Scanners belong to the service as a whole: the counts cover the whole queue. Access
// to scanners is for those who operate the service.
//
// +kubebuilder:object:root=true
type Scanner struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Status ScannerStatus `json:"status,omitempty"`
}

// ScannerStatus is the observed state of a scanner.
type ScannerStatus struct {
	// Endpoint is the base URL of the scanner service.
	Endpoint string `json:"endpoint,omitempty"`
	// Healthy says that the scanner answered when it was last asked for its
	// capabilities.
	Healthy bool `json:"healthy"`
	// LastError is why it did not.
	LastError string `json:"lastError,omitempty"`
	// Version is the version the scanner declared last.
	Version string `json:"version,omitempty"`
	// CheckedAt is when the scanner was last asked for its capabilities.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`
	// SucceededAt is when it last answered.
	// +optional
	SucceededAt *metav1.Time `json:"succeededAt,omitempty"`
	// DBUpdatedAt is the state of its vulnerability database.
	// +optional
	DBUpdatedAt *metav1.Time `json:"dbUpdatedAt,omitempty"`
	// FindingTypes are the finding types the scanner reports.
	// +optional
	// +listType=atomic
	FindingTypes []string `json:"findingTypes,omitempty"`
	// ResourceTypes are the resource types the scanner scans; empty means any.
	// +optional
	// +listType=atomic
	ResourceTypes []string `json:"resourceTypes,omitempty"`
	// TargetKinds are the kinds of input the scanner accepts; empty means any.
	// +optional
	// +listType=atomic
	TargetKinds []string `json:"targetKinds,omitempty"`
	// SBOMFrom is the scanner whose stored SBOMs this scanner is given instead of
	// content.
	SBOMFrom string `json:"sbomFrom,omitempty"`
	// ChangeFeed says that the scanner announces changes of findings itself.
	ChangeFeed bool `json:"changeFeed,omitempty"`
	// ChangeFeedCheckedAt is when its change feed was last read.
	// +optional
	ChangeFeedCheckedAt *metav1.Time `json:"changeFeedCheckedAt,omitempty"`
	// Pending is the number of tasks for the scanner that wait for a worker.
	Pending int64 `json:"pending"`
	// Running is the number of tasks for the scanner a worker holds.
	Running int64 `json:"running"`
	// Waiting is the number of tasks the scanner has accepted and reports on later.
	Waiting int64 `json:"waiting"`
	// Failed is the number of tasks for the scanner that failed for good.
	Failed int64 `json:"failed"`
}

// ScannerList is a list of scanners.
//
// +kubebuilder:object:root=true
type ScannerList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Scanner `json:"items"`
}

// Operation is long-running work of the Open Delivery Gear service with its progress:
// the activation of a triage policy, the import of legacy data, or the re-match of every
// tracked artifact after a scanner refreshed its vulnerability database. Operations are
// kept as history. The name of an operation is its id.
//
// Operations belong to the service as a whole. Access to operations is for those who
// operate the service.
//
// +kubebuilder:object:root=true
type Operation struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Status OperationStatus `json:"status,omitempty"`
}

// OperationStatus is the observed state of an operation.
type OperationStatus struct {
	// Kind is "triage_policy_activation", "legacy_import" or "rematch_wave".
	Kind string `json:"kind,omitempty"`
	// Subject is what the operation works on: the hash of the triage policy, a
	// fingerprint of the legacy database, or the name of the scanner.
	Subject string `json:"subject,omitempty"`
	// State is "pending", "running", "succeeded", "failed" or "superseded" (a re-match
	// wave that had not finished when the next one began).
	State string `json:"state,omitempty"`
	// Processed is how much is done, in the unit of Total.
	Processed int64 `json:"processed"`
	// Total is how much there is to do. Absent when that is not known.
	// +optional
	Total *int64 `json:"total,omitempty"`
	// Actor is who asked for the operation: the id of a user, or "system".
	Actor string `json:"actor,omitempty"`
	// StartedAt is when the work began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// FinishedAt is when it ended.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// Error is why the operation failed.
	Error string `json:"error,omitempty"`
}

// OperationList is a list of operations.
//
// +kubebuilder:object:root=true
type OperationList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Operation `json:"items"`
}
