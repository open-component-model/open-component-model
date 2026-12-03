package v1alpha1

// Condition types.
const (
	// ReadyCondition indicates the resource is ready.
	ReadyCondition = "Ready"
	// ReconcilingCondition indicates the resource is being reconciled.
	ReconcilingCondition = "Reconciling"
	// StalledCondition indicates the resource has stalled and will not be retried.
	StalledCondition = "Stalled"
	// TransferInProgressCondition indicates a Replication transfer is in flight.
	TransferInProgressCondition = "TransferInProgress"
	// ReportsPublishedCondition indicates whether the findings of a ScanPolicy are published in the
	// cluster as OpenReports objects (openreports.io). It says nothing about the scans themselves:
	// Ready does, and is not affected by it.
	ReportsPublishedCondition = "ReportsPublished"
)

// Generic condition reasons.
const (
	// SucceededReason indicates reconciliation succeeded.
	SucceededReason = "Succeeded"
	// ProgressingWithRetryReason indicates reconciliation is retrying after a failure.
	ProgressingWithRetryReason = "ProgressingWithRetry"
)

// Event severity constants.
const (
	// EventSeverityInfo represents an informational event.
	EventSeverityInfo = "info"
	// EventSeverityError represents an error event.
	EventSeverityError = "error"
)

const (
	// GetConfigurationFailedReason is used when the controller failed to get the OCM configuration.
	GetConfigurationFailedReason = "GetConfigurationFailed"

	// CheckVersionFailedReason is used when the controller failed to check for new versions.
	CheckVersionFailedReason = "CheckVersionFailed"

	// ResourceIsNotAvailable is used when the referenced resource is not available.
	ResourceIsNotAvailable = "ResourceIsNotAvailable"

	// ReplicationFailedReason is used when the referenced component is not Ready yet.
	ReplicationFailedReason = "ReplicationFailed"

	// GetRepositoryFailedReason is used when the OCM repository cannot be fetched.
	GetRepositoryFailedReason = "GetRepositoryFailed"

	// GetComponentVersionFailedReason is used when the component cannot be fetched.
	GetComponentVersionFailedReason = "GetComponentVersionFailed"

	// GetOCMResourceFailedReason is used when the OCM resource cannot be fetched.
	GetOCMResourceFailedReason = "GetOCMResourceFailed"

	// MarshalFailedReason is used when we fail to marshal a struct.
	MarshalFailedReason = "MarshalFailed"

	// ApplyFailed is used when we fail to create or update a resource.
	ApplyFailed = "ApplyFailed"

	// GetReferenceFailedReason is used when we fail to get a reference.
	GetReferenceFailedReason = "GetReferenceFailed"

	// GetResourceFailedReason is used when we fail to get the resource.
	GetResourceFailedReason = "GetResourceFailed"

	// StatusSetFailedReason is used when we fail to set the component status.
	StatusSetFailedReason = "StatusSetFailed"

	// DeletionFailedReason is used when we fail to delete the resource.
	DeletionFailedReason = "DeletionFailed"

	// ResourceNotSynced is used when the referenced resource is not yet synced.
	ResourceNotSynced = "ResourceNotSynced"

	// ComponentDriftResolutionInProgress the component and the deployer are catching up.
	ComponentDriftResolutionInProgress = "ComponentDriftResolutionInProgress"

	// TransferInProgressReason is used when a Replication transfer is in flight.
	TransferInProgressReason = "TransferInProgress"

	// TransferCompleteReason is used when no Replication transfer is done.
	TransferCompleteReason = "TransferComplete"
)

// Discovery condition reasons.
const (
	// SelectorFailedReason is used when a Discovery selector fails to compile or evaluate.
	SelectorFailedReason = "SelectorFailed"

	// ExtractFailedReason is used when Discovery extraction fails to compile, evaluate, or produce a list of objects.
	ExtractFailedReason = "ExtractFailed"

	// ResolutionFailedReason is used when the transitive component graph of a Discovery cannot be fully resolved.
	ResolutionFailedReason = "ResolutionFailed"

	// PayloadTooLargeReason is used when the Discovery status payload exceeds the API server size limit.
	PayloadTooLargeReason = "PayloadTooLarge"
)

// ScanPolicy condition reasons.
const (
	// ScanPendingReason is used while scans of a ScanPolicy are queued or running, or the service has not
	// resolved its resources, or what it selects since it was changed, yet.
	ScanPendingReason = "ScanPending"

	// ScanFailedReason is used when resolving the resources of a ScanPolicy or scanning one of them failed.
	ScanFailedReason = "ScanFailed"

	// ScanServiceFailedReason is used when the Open Delivery Gear service cannot be reached or does not
	// let the controller in. The request is repeated.
	ScanServiceFailedReason = "ScanServiceFailed"

	// ScanPolicyRejectedReason is used when the Open Delivery Gear service refuses the scan policy for
	// what it says: it is invalid, or its id belongs to another tenant or to another cluster. The
	// ScanPolicy is stalled; it is tried again when it, or what it references, changes.
	ScanPolicyRejectedReason = "ScanPolicyRejected"

	// SuspendedReason is used while a ScanPolicy is suspended: the service keeps what was found and
	// resolves and scans nothing.
	SuspendedReason = "Suspended"

	// ScanSucceededReason is the reason of the event a ScanPolicy emits when it becomes Ready.
	ScanSucceededReason = "ScanSucceeded"
)

// Reasons of the ReportsPublished condition of a ScanPolicy.
const (
	// PublishedReason is used when the reports in the cluster show what the service found, as of the
	// summary revision the status records (status.reportsRevision).
	PublishedReason = "Published"

	// OpenReportsNotInstalledReason is used while the cluster does not serve the OpenReports API
	// (openreports.io/v1alpha1): neither its custom resource definitions nor an aggregated server such
	// as reports-server is installed. The scan policy is mirrored as it is otherwise; the reports are
	// published when the API appears.
	OpenReportsNotInstalledReason = "OpenReportsNotInstalled"

	// PublishFailedReason is used when reading what the service found, or writing the reports, failed.
	// It is retried.
	PublishFailedReason = "PublishFailed"

	// ReportsUnverifiedReason is used, with the status Unknown, while it is not known whether the
	// reports in the cluster are still the ones that were published: they are found missing or
	// changed and are being written again, or they are to be compared after the controller started,
	// the cluster answered for the OpenReports API again or its reports changed their store, and
	// could not be compared yet.
	ReportsUnverifiedReason = "Unverified"
)
