package telemetry

// The metrics of Open Delivery Gear. Each constant is the name an instrument is created
// with on [Meter] by the package that records it; its comment gives the kind of
// instrument, the unit, the attributes and the name the metric is scraped under.
//
// The names are a contract: the alerts and the dashboard of the chart are written
// against the scrape names. The Prometheus exporter derives a scrape name from the
// instrument name (dots become underscores), the unit (unit "s" adds "_seconds") and the
// kind (a counter adds "_total"). An instrument therefore must be created with exactly
// the unit given here, and a gauge never with the unit "1", which adds "_ratio".
//
// Observable gauges that read the database share one cache of 15 s per process, so that
// a scrape costs at most one set of queries.
const (
	metricPrefix = "ocm_system.ocm_k8s_toolkit."

	// MetricScanTasks is the number of tasks in the queue.
	// Observable gauge, no unit; attributes kind, scanner, state.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_tasks.
	MetricScanTasks = metricPrefix + "scan_tasks"

	// MetricScans counts executed scans.
	// Counter, no unit; attributes scanner, kind, status.
	// Scraped as ocm_system_ocm_k8s_toolkit_scans_total.
	MetricScans = metricPrefix + "scans"

	// MetricScanDuration is how long a scan took, from the claim of its task to its
	// outcome.
	// Histogram, unit [UnitSeconds], boundaries [ScanDurationBuckets]; attributes
	// scanner, kind, status.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_duration_seconds.
	MetricScanDuration = metricPrefix + "scan_duration"

	// MetricScanTasksOldestPendingAge is the age of the oldest pending task that is due,
	// per lane.
	// Observable gauge, unit [UnitSeconds]; attributes kind, scanner. Recorded by the
	// scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_tasks_oldest_pending_age_seconds.
	MetricScanTasksOldestPendingAge = metricPrefix + "scan_tasks_oldest_pending_age"

	// MetricRematchWaveAge is how long the running re-match wave of a scanner has been
	// running, 0 without one.
	// Observable gauge, unit [UnitSeconds]; attribute scanner. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_rematch_wave_age_seconds.
	MetricRematchWaveAge = metricPrefix + "rematch_wave_age"

	// MetricRematchWaveDuration is how long a re-match wave took until it ended.
	// Histogram, unit [UnitSeconds], boundaries [RematchWaveDurationBuckets]; attributes
	// scanner, outcome ([OutcomeCompleted], [OutcomeSuperseded]). Recorded by the
	// scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_rematch_wave_duration_seconds.
	MetricRematchWaveDuration = metricPrefix + "rematch_wave_duration"

	// MetricPolicyExpansionLag is how long the policy that is due the longest has been
	// waiting for its expansion, 0 when none is due.
	// Observable gauge, unit [UnitSeconds]; no attributes. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_policy_expansion_lag_seconds.
	MetricPolicyExpansionLag = metricPrefix + "policy_expansion_lag"

	// MetricPolicyExpansions counts policy expansions.
	// Counter, no unit; attribute outcome ([OutcomeOK], [OutcomeError]). Recorded by the
	// scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_policy_expansions_total.
	MetricPolicyExpansions = metricPrefix + "policy_expansions"

	// MetricSummaryDirtyAge is how long the policy summary that is outdated the longest
	// has been outdated.
	// Observable gauge, unit [UnitSeconds]; no attributes. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_summary_dirty_age_seconds.
	MetricSummaryDirtyAge = metricPrefix + "summary_dirty_age"

	// MetricScanTasksReaped counts tasks taken back from a worker whose lease expired.
	// Counter, no unit; no attributes. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_tasks_reaped_total.
	MetricScanTasksReaped = metricPrefix + "scan_tasks_reaped"

	// MetricMaintenanceLastSuccessTimestamp is when a maintenance task last succeeded, in
	// seconds since the Unix epoch.
	// Gauge, unit [UnitSeconds]; attribute task ([MaintenanceReap],
	// [MaintenanceSweepAuth], [MaintenanceEnsurePartitions], [MaintenanceDropPartitions],
	// [MaintenanceSweepEvidence]).
	// The attribute is not named "job": Prometheus renames a scraped label of that name.
	// Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_maintenance_last_success_timestamp_seconds.
	MetricMaintenanceLastSuccessTimestamp = metricPrefix + "maintenance_last_success_timestamp"

	// MetricPartitionDefaultRows is the number of rows in the default partition of a
	// partitioned table, where no row belongs.
	// Observable gauge, no unit; attribute table. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_partition_default_rows.
	MetricPartitionDefaultRows = metricPrefix + "partition_default_rows"

	// MetricOperationsRunningAge is how long the oldest running operation of a kind has
	// been running.
	// Observable gauge, unit [UnitSeconds]; attribute kind. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_operations_running_age_seconds.
	MetricOperationsRunningAge = metricPrefix + "operations_running_age"

	// MetricRateLimitDenied counts downloads put off because the registry host had no
	// token left.
	// Counter, no unit; attribute host. Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_rate_limit_denied_total.
	MetricRateLimitDenied = metricPrefix + "rate_limit_denied"

	// MetricScanTaskReleases counts tasks given back to the queue.
	// Counter, no unit; attributes scanner, reason ([ReasonBusy], [ReasonSBOMWait],
	// [ReasonRateLimited], [ReasonError], [ReasonShutdown]). Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_task_releases_total.
	MetricScanTaskReleases = metricPrefix + "scan_task_releases"

	// MetricScannerChangeFeedLastSuccessTimestamp is when the change feed of a scanner
	// was last read successfully, in seconds since the Unix epoch.
	// Gauge, unit [UnitSeconds]; attribute scanner. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_scanner_change_feed_last_success_timestamp_seconds.
	MetricScannerChangeFeedLastSuccessTimestamp = metricPrefix + "scanner_change_feed_last_success_timestamp"

	// MetricArtifactScansStale is the number of tracked artifacts a scanner with a resync
	// interval has not read for twice that interval.
	// Observable gauge, no unit; attribute scanner. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_artifact_scans_stale.
	MetricArtifactScansStale = metricPrefix + "artifact_scans_stale"

	// MetricExternalAssessmentChanges counts changes of what a source says about a
	// finding.
	// Counter, no unit; attributes source, status, automated. Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_external_assessment_changes_total.
	MetricExternalAssessmentChanges = metricPrefix + "external_assessment_changes"

	// MetricSourceSilentChanges counts changes a resync found that the change feed of
	// the scanner had not announced.
	// Counter, no unit; attribute scanner. Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_source_silent_changes_total.
	MetricSourceSilentChanges = metricPrefix + "source_silent_changes"

	// MetricSourceWritebacks counts the triage states a scanner was asked to write to
	// its source, by what became of them.
	// Counter, no unit; attributes scanner, result ([AttrResult]: written, unchanged,
	// not_found, failed). Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_source_writebacks_total.
	MetricSourceWritebacks = metricPrefix + "source_writebacks"

	// MetricSourceWritebacksPending is the number of triage states that are still to be
	// written to the source of a scanner the triage policy in force writes decisions
	// back to.
	// Observable gauge, no unit; attribute scanner. Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_source_writebacks_pending.
	MetricSourceWritebacksPending = metricPrefix + "source_writebacks_pending"

	// MetricEvidenceDocuments counts the documents that were stored as the evidence of
	// scans: the reports of scanners whose findings differed from those of the report
	// before, and the SBOM documents they carried, as far as they were not stored
	// already.
	// Counter, no unit; attribute scanner. Recorded by the dispatcher; a report a
	// scanner pushes is committed by the API and not counted.
	// Scraped as ocm_system_ocm_k8s_toolkit_evidence_documents_total.
	MetricEvidenceDocuments = metricPrefix + "evidence_documents"

	// MetricEvidenceStored is the compressed size of the documents
	// [MetricEvidenceDocuments] counts.
	// Counter, unit [UnitBytes]; attribute scanner. Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_evidence_stored_bytes_total.
	MetricEvidenceStored = metricPrefix + "evidence_stored"

	// MetricEvidenceSize is the size of all stored evidence on disk, its indexes
	// included, whoever delivered it.
	// Observable gauge, unit [UnitBytes]; no attributes. Recorded by the scheduler.
	// Scraped as ocm_system_ocm_k8s_toolkit_evidence_size_bytes.
	MetricEvidenceSize = metricPrefix + "evidence_size"

	// MetricScanFetches counts, for scanners the configuration has fetch content
	// themselves (scan.config.ocm.software, fetch: reference), how the content of a
	// scan got to the scanner: by a reference the scanner fetched from, or handed over
	// because no reference could be given.
	// Counter, no unit; attributes scanner, fetch ([FetchReference], [FetchContent])
	// and reason ([ReasonEligible] for a reference, else why the content was handed
	// over). Recorded by the dispatcher.
	// Scraped as ocm_system_ocm_k8s_toolkit_scan_fetches_total.
	MetricScanFetches = metricPrefix + "scan_fetches"
)

// UnitSeconds is the unit of every duration, age and timestamp metric.
const UnitSeconds = "s"

// UnitBytes is the unit of every size metric.
const UnitBytes = "By"

// Attribute keys of the metrics.
const (
	AttrKind      = "kind"
	AttrScanner   = "scanner"
	AttrState     = "state"
	AttrStatus    = "status"
	AttrOutcome   = "outcome"
	AttrTask      = "task"
	AttrTable     = "table"
	AttrHost      = "host"
	AttrReason    = "reason"
	AttrSource    = "source"
	AttrAutomated = "automated"
	// AttrResult is what became of a state that was to be written to a source: the
	// outcome the scanner answered with (scan.AssessmentOutcome).
	AttrResult = "result"
	// AttrFetch is how the content of a scan got to its scanner.
	AttrFetch = "fetch"
)

// Values of [AttrFetch].
const (
	// FetchReference: the scanner was told where the content is and fetched it.
	FetchReference = "reference"
	// FetchContent: the scanner was handed the content.
	FetchContent = "content"
)

// Values of [AttrReason] of [MetricScanFetches]. Why content was handed over although
// the scanner is configured to fetch is one of the reasons of ocmaccess
// (ocmaccess.ReasonAccess and the others), [ReasonScanner] or [ReasonError].
const (
	// ReasonEligible: a reference was handed out.
	ReasonEligible = "eligible"
	// ReasonScanner: the scanner does not declare that it fetches content.
	ReasonScanner = "scanner"
)

// Values of [AttrOutcome].
const (
	OutcomeOK         = "ok"
	OutcomeError      = "error"
	OutcomeCompleted  = "completed"
	OutcomeSuperseded = "superseded"
)

// Values of [AttrTask].
const (
	MaintenanceReap             = "reap"
	MaintenanceSweepAuth        = "sweep_auth"
	MaintenanceEnsurePartitions = "ensure_partitions"
	MaintenanceDropPartitions   = "drop_partitions"
	MaintenanceSweepEvidence    = "sweep_evidence"
)

// Values of [AttrReason].
const (
	// ReasonBusy: the scanner did not take the scan (busy, not ready, unreachable).
	ReasonBusy = "busy"
	// ReasonSBOMWait: the scanner reads the SBOMs of another scanner, and that one has
	// not scanned the artifact yet. The scanner itself is not asked, so this says
	// nothing about whether it takes scans.
	ReasonSBOMWait    = "sbom_wait"
	ReasonRateLimited = "rate_limited"
	ReasonError       = "error"
	ReasonShutdown    = "shutdown"
)

// ScanDurationBuckets returns the bucket boundaries of [MetricScanDuration] in seconds.
// The default boundaries of the SDK are made for milliseconds.
func ScanDurationBuckets() []float64 {
	return []float64{1, 5, 15, 30, 60, 120, 300, 600, 900, 1800}
}

// RematchWaveDurationBuckets returns the bucket boundaries of
// [MetricRematchWaveDuration] in seconds: from a minute to twelve hours.
func RematchWaveDurationBuckets() []float64 {
	return []float64{60, 300, 900, 1800, 3600, 7200, 14400, 21600, 43200}
}
