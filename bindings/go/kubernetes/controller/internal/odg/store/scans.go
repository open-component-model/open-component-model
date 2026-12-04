package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// ScanKind says how a scan came about.
type ScanKind string

// Kinds of scan.
const (
	// ScanKindContent is a scan of the content of an artifact (a content task).
	ScanKindContent ScanKind = "content"
	// ScanKindMatch is a scan of stored SBOMs (a match task).
	ScanKindMatch ScanKind = "match"
	// ScanKindPush is a report a scanner sent without being asked.
	ScanKindPush ScanKind = "push"
	// ScanKindUpload is scan information that was uploaded through the legacy API or
	// imported.
	ScanKindUpload ScanKind = "upload"
)

// TaskLease names a task and the worker that holds it.
type TaskLease struct {
	ID    int64
	Owner string
}

// CommitScanParams is a scan report to commit.
type CommitScanParams struct {
	// ArtifactID is the artifact that was scanned.
	ArtifactID int64
	// Scanner is the name of the scanner. It is the datasource of the findings.
	Scanner string
	// ScannerVersion is the version the scanner declares at present (its capabilities),
	// empty when it declares none. It is recorded as the version of the scan when the
	// report names none itself, and, for a report of the kind ScanKindContent, as the
	// version that scanned the content of the artifact (ArtifactScan.ContentVersion):
	// there it is what the scanner declares that counts, whatever the report names,
	// because that is what the state is compared with later.
	ScannerVersion string
	// Kind is ScanKindContent or ScanKindMatch for the report of a task (the kind of the
	// task), ScanKindPush for a report the scanner sent on its own.
	Kind ScanKind
	// Cause is the cause of the task that ran the scan; empty for a pushed report.
	Cause string
	// Report is what the scanner found.
	Report *scan.Report
	// FindingTypes are the finding types the scanner reports (its capabilities): an open
	// finding of one of them that the report does not contain is resolved. Empty stands
	// for every finding of the datasource.
	FindingTypes []scan.FindingType
	// Partial says that a pushed report holds only some of the findings of the artifact:
	// findings it does not contain are left as they are.
	Partial bool
	// Task is the task the report belongs to, held by the worker that commits it. The
	// commit ends the task (FinishTask). Nil for a pushed report.
	Task *TaskLease
	// Actor is the actor of the events; empty is "scanner/<Scanner>".
	Actor string
	// Evidence is what the scanner delivered, to be kept as the evidence of the scan:
	// ReportEvidence(Report) for a report in the form of the scanner contract. It is
	// stored when the report says something else than the one before it; a scan whose
	// report says the same references the evidence of the scan that last changed
	// something. Nil commits the report without evidence.
	Evidence *Evidence
	// Readers are the tasks of the scanners that are given the SBOMs of this scanner
	// instead of content: a match task each, for this artifact. They are asked for, in
	// the transaction of the commit, when the report brings an inventory that is not
	// the one that was stored (an SBOM that is the first of the scanner for its
	// platform, or another document than the one that was there): what such a scanner
	// found, it found in what was there before. Of the tasks only those are asked for
	// whose scanner has read an inventory of the artifact or may have: it has a scan
	// state for the artifact, or, when the commit replaced an inventory, a task that a
	// worker has. A task that is running or waiting runs once more
	// (NewTask.RerunIfRunning, whatever the task says). Empty asks for nothing.
	Readers []NewTask
}

// ExternalChange is a change of what the source of a finding says about it.
type ExternalChange struct {
	FindingID int64
	Status    string
	Automated bool
}

// CommitScanResult says what committing a report did.
type CommitScanResult struct {
	// ScanID is the row of the scan history.
	ScanID int64
	// Unchanged says that the report is the one that was committed last for the
	// artifact and the scanner: nothing but the scan history and the scan state of the
	// artifact was written.
	Unchanged bool
	// Observations is the number of findings in the report, merged over platforms.
	Observations int
	// Skipped is the number of findings that were left out because no policy can ever
	// categorise them (triage.Observations).
	Skipped int
	// Opened, Changed, Reopened and Resolved count the findings that were written; a
	// finding that was reopened with other data counts twice.
	Opened   int
	Changed  int
	Reopened int
	Resolved int
	// ExternalChanges are the findings whose source changed its own assessment.
	ExternalChanges []ExternalChange
	// Assessed is what assessing the touched findings did.
	Assessed AssessResult
	// EvidenceDigest is the digest of the evidence the scan references, as
	// "sha256:<hex>": that of its own report when the report was kept as evidence, and
	// for an unchanged report that of the scan that last changed something. Empty when
	// there is none.
	EvidenceDigest string
	// EvidenceStored is the number of documents the commit stored as evidence that were
	// not stored before (the report, and each SBOM document it carries), and
	// EvidenceBytes their compressed size. Both are zero for an unchanged report.
	EvidenceStored int
	EvidenceBytes  int64
	// SBOMsStored is the number of SBOMs of the report that were stored: each is the
	// first of the scanner for its platform, or another document than the one that was
	// there. An SBOM that is stored already is not written again and not counted.
	SBOMsStored int
	// ReadersAsked are the scanners of the Readers that were asked for: the scanners
	// that read the SBOMs of the scanner and have read an inventory of the artifact, or
	// may have, before the commit stored another one.
	ReadersAsked []string
}

// CommitScan commits the report of a succeeded scan in one transaction.
//
// It always adds a row to the scan history, updates the scan state of the artifact with
// that scanner, stores the SBOMs of the report, ends the task and marks the summaries of
// the policies that select a usage of the artifact as out of date (they count scans and
// tasks). When the report says what the report before it said (equal triage.ReportHash)
// that is all: no finding is touched, nothing is assessed, no event is written.
//
// Otherwise the findings of the artifact from this scanner are brought in line with the
// report (triage.Observations): a new finding is opened, one whose data or platforms
// differ is changed (the event keeps the previous values), one that was resolved is
// reopened, and an open one the report no longer contains is resolved with the cause
// "source_absent", unless the report is partial. Nothing is deleted. The assessment a
// source reports for a finding is stored when it differs from the stored one. Then the
// touched findings are assessed in every usage of the artifact (Reassess). What the
// report says about a vulnerability itself is stored as an advisory that the findings
// of every artifact with that advisory share (see the package documentation); a
// report that names advisories which are stored writes none.
//
// An SBOM of the report replaces the one the scanner had stored for the platform; one
// that is the document that is stored is not written again. A report of a scan of
// content (ScanKindContent) records the version the scanner declares as the one that
// has been asked about the content (ArtifactScan.ContentVersion). When the report
// brings another inventory than the one that was there, the tasks of the scanners that
// read it are asked for (Readers). All of that is whatever the report says about
// findings.
//
// With Evidence, what the scanner delivered is kept: when the report says something
// else than the one before it, its evidence is stored (a document that is stored
// already is not stored again) and the scan references it, which the history records
// with a scan.evidence event. A scan whose report says the same references the evidence
// of the scan that last changed something, and writes nothing more for that.
//
// The artifact is locked first, before anything of it is read or written, and the task
// is ended last of what is written for the report (see the package documentation on
// locks): whoever else writes scan state, findings or assessments of the artifact, or
// enqueues a task for it after assessing, is waited for or waits, and never the two for
// each other. Only the tasks of readers whose scanner sorts after the scanner of the
// report follow it, in the order of the queue.
//
// ErrNotFound when the artifact does not exist; ErrLeaseLost when the task is not
// running for Task.Owner any more, in which case nothing is committed, also when the
// lease is lost while the report is being written: a caller's transaction stays usable
// and holds nothing of the report.
//
// A report that cannot be committed because of what it says is refused before anything
// is written, with a *ReportError (errors.As) that matches its cause: ErrFindingNotKeyed
// for a finding without type, with data that is no object, or with data its key and
// subjects cannot be worked out from. A report that is given as evidence and does not
// keep the scanner contract, so that it has no canonical form, is refused the same way
// when the evidence is needed, and what was written until then is taken back.
// Committing the same report again fails the same way; the task of such a report is to
// be failed, not released.
func (q Queries) CommitScan(ctx context.Context, p CommitScanParams) (CommitScanResult, error) {
	switch {
	case p.Report == nil:
		return CommitScanResult{}, errors.New("committing a scan: no report")
	case p.Scanner == "":
		return CommitScanResult{}, errors.New("committing a scan: no scanner")
	case p.Kind != ScanKindContent && p.Kind != ScanKindMatch && p.Kind != ScanKindPush:
		return CommitScanResult{}, fmt.Errorf("committing a scan: a report cannot be of kind %q", p.Kind)
	case p.Partial && p.Kind != ScanKindPush:
		return CommitScanResult{}, errors.New("committing a scan: only a pushed report can be partial")
	case p.Task != nil && p.Kind == ScanKindPush:
		return CommitScanResult{}, errors.New("committing a scan: a pushed report belongs to no task")
	}
	for i := range p.Readers {
		reader := &p.Readers[i]
		if reader.Kind != TaskMatch || reader.Scanner == "" || reader.Scanner == p.Scanner || reader.ArtifactID != p.ArtifactID {
			return CommitScanResult{}, fmt.Errorf("committing a scan: the task of a scanner that reads the sboms of %s is a match task of another scanner "+
				"for artifact %d, got a %s task of %q for artifact %d", p.Scanner, p.ArtifactID, reader.Kind, reader.Scanner, reader.ArtifactID)
		}
	}
	observations, skipped, err := triage.Observations(p.Report)
	if err != nil {
		return CommitScanResult{}, fmt.Errorf("committing a scan of artifact %d by %s: %w", p.ArtifactID, p.Scanner,
			&ReportError{Err: fmt.Errorf("%w: %w", ErrFindingNotKeyed, err)})
	}
	input := make([]findingInput, len(observations))
	for i := range observations {
		if input[i], err = newFindingInput(p.ArtifactID, p.Scanner, &observations[i]); err != nil {
			return CommitScanResult{}, fmt.Errorf("committing a scan of artifact %d by %s: %w", p.ArtifactID, p.Scanner, &ReportError{Err: err})
		}
	}
	result := CommitScanResult{Observations: len(observations), Skipped: skipped}
	actor := p.Actor
	if actor == "" {
		actor = "scanner/" + p.Scanner
	}

	// On the store the commit is a transaction of its own, which ends with its task.
	own := !q.tx
	err = q.undoable(ctx, func(q Queries) error {
		// The function runs again when the transaction was the victim of a deadlock.
		result = CommitScanResult{Observations: len(observations), Skipped: skipped}
		recorded, err := q.recordReport(ctx, &p, observations)
		if err != nil {
			return err
		}
		unchanged := recorded.unchanged
		result.ScanID, result.Unchanged = recorded.id, unchanged
		switch {
		case unchanged:
			if recorded.evidence != nil {
				result.EvidenceDigest = formatDigest(recorded.evidence)
			}
		case p.Evidence != nil:
			kept, err := q.keepEvidence(ctx, &p, actor, recorded.id, recorded.finishedAt)
			if err != nil {
				return err
			}
			result.EvidenceDigest, result.EvidenceStored, result.EvidenceBytes = formatDigest(kept.digest), kept.documents, kept.bytes
		}
		replaced := false
		for i := range p.Report.Results {
			if sbom := p.Report.Results[i].SBOM; sbom != nil {
				stored, over, err := q.putSBOM(ctx, p.ArtifactID, p.Scanner, p.Report.Results[i].Platform, *sbom)
				if err != nil {
					return err
				}
				if stored {
					result.SBOMsStored++
				}
				replaced = replaced || over
			}
		}
		if !unchanged {
			if err := q.commitFindings(ctx, &p, observations, input, actor, &result); err != nil {
				return err
			}
		}
		// Whatever the findings: the scan state of the artifact is part of the summaries.
		q.stale.artifact(p.ArtifactID)
		// The tasks of the scanners that read the inventory the commit replaced are
		// taken in the order of the queue, by scanner, with the task of the commit
		// among them: those before it, then the task itself, then those after it.
		var readers []NewTask
		if result.SBOMsStored > 0 {
			if readers, err = q.readers(ctx, &p, replaced); err != nil {
				return err
			}
		}
		split := 0
		for split < len(readers) && readers[split].Scanner < p.Scanner {
			split++
		}
		for _, reader := range readers[:split] {
			if _, err := q.Enqueue(ctx, reader); err != nil {
				return err
			}
		}
		if p.Task != nil {
			// The lease is checked on the row, which is locked from here to the commit.
			if err := q.finishHeldTask(ctx, p.Task.ID, p.Task.Owner, TaskKind(p.Kind), own && split == len(readers)); err != nil {
				return err
			}
		}
		for _, reader := range readers[split:] {
			if _, err := q.Enqueue(ctx, reader); err != nil {
				return err
			}
		}
		for _, reader := range readers {
			result.ReadersAsked = append(result.ReadersAsked, reader.Scanner)
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return CommitScanResult{}, ErrNotFound
	case errors.Is(err, ErrLeaseLost):
		return CommitScanResult{}, ErrLeaseLost
	case err != nil:
		return CommitScanResult{}, fmt.Errorf("committing a scan of artifact %d by %s: %w", p.ArtifactID, p.Scanner, err)
	}
	return result, nil
}

// recordedScan is what recordReport wrote.
type recordedScan struct {
	id         int64
	finishedAt time.Time
	// unchanged says that the report equals the one before it; evidence is then the
	// digest of the evidence the scan references, nil when there is none.
	unchanged bool
	evidence  []byte
}

// recordReport locks the artifact, writes the scan state of the artifact and the row of
// the scan history, and reports whether the report equals the one before it.
//
// A scan whose report equals the one before it references the evidence of the scan
// that last changed something, which the scan state names: the state is therefore
// written first, and the id and the times of the scan are fixed before both. The row
// of a scan whose report says something else is written without evidence: whether the
// evidence is needed is only known here, so it is built and referenced afterwards
// (keepEvidence).
//
// The lock on the artifact is the first lock of a commit; everything that writes what
// belongs to the artifact takes it first. Two commits for the same artifact therefore
// run one after the other, and the second compares with the hash the first stored.
//
// The lease of the task is looked at without locking the task: a commit for a task
// that is lost stops before it writes. The check that counts is made when the task is
// ended, as the last thing the commit does.
func (q Queries) recordReport(ctx context.Context, p *CommitScanParams, observations []triage.Observation) (recordedScan, error) {
	report := p.Report
	var hash []byte
	if !p.Partial {
		// A partial report says nothing about the findings it leaves out: no later
		// report equals it.
		sum := triage.ReportHash(observations)
		hash = sum[:]
	}
	platforms := []string{}
	for i := range report.Results {
		if platform := report.Results[i].Platform; platform != "" && !slices.Contains(platforms, platform) {
			platforms = append(platforms, platform)
		}
	}
	slices.Sort(platforms)
	details := report.Details
	if details == nil {
		details = map[string]string{}
	}
	detailsJSON, err := json.Marshal(details, ocmruntime.JSONOptions)
	if err != nil {
		return recordedScan{}, err
	}
	version := report.ScannerVersion
	if version == "" {
		version = p.ScannerVersion
	}
	var taskID *int64
	owner := ""
	if p.Task != nil {
		taskID, owner = &p.Task.ID, p.Task.Owner
	}

	var (
		artifactExists bool
		leaseHeld      bool
		recorded       *int64
		finishedAt     *time.Time
		lastChanged    *int64
		evidence       []byte
	)
	err = q.db.QueryRow(ctx, `
WITH art AS MATERIALIZED (
	SELECT a.id FROM artifacts a WHERE a.id = $1 FOR NO KEY UPDATE
), new AS MATERIALIZED (
	-- A scan did not finish in the future, whatever the clock of its scanner says, and
	-- one without times is stamped with the present (LEAST leaves out what is NULL).
	SELECT nextval(pg_get_serial_sequence('scans', 'id')) AS id,
	       LEAST($9::timestamptz, $10::timestamptz, now()) AS started_at, LEAST($10::timestamptz, now()) AS finished_at
	FROM art
	WHERE $13::bigint IS NULL OR EXISTS (
		SELECT 1 FROM scan_tasks t WHERE t.id = $13::bigint AND t.state = 'running' AND t.lease_owner = $14)
), state AS (
	INSERT INTO artifact_scans AS s (artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_db_updated_at,
		last_succeeded_at, last_platforms, last_report_hash, last_changed_scan_id, last_scanner_version, last_content_version)
	SELECT $1, $2, new.id, 'succeeded', new.finished_at, $6, new.finished_at, $7, $12, new.id, COALESCE($5, ''), $16 FROM new
	ON CONFLICT (artifact_id, scanner) DO UPDATE SET
		last_scan_id = EXCLUDED.last_scan_id,
		last_status = EXCLUDED.last_status,
		last_finished_at = EXCLUDED.last_finished_at,
		last_succeeded_at = EXCLUDED.last_succeeded_at,
		last_db_updated_at = EXCLUDED.last_db_updated_at,
		last_platforms = CASE WHEN $15 THEN s.last_platforms ELSE EXCLUDED.last_platforms END,
		last_report_hash = EXCLUDED.last_report_hash,
		last_scanner_version = EXCLUDED.last_scanner_version,
		last_content_version = COALESCE(EXCLUDED.last_content_version, s.last_content_version),
		last_changed_scan_id = CASE
			WHEN s.last_status = 'succeeded' AND s.last_report_hash = EXCLUDED.last_report_hash THEN s.last_changed_scan_id
			ELSE EXCLUDED.last_scan_id END,
		-- The evidence of a report that says something else is named once it is stored.
		last_evidence_digest = CASE
			WHEN s.last_status = 'succeeded' AND s.last_report_hash = EXCLUDED.last_report_hash THEN s.last_evidence_digest END
	RETURNING last_scan_id, last_changed_scan_id, last_evidence_digest
), scan AS (
	-- The id is the one the scan state was written with.
	INSERT INTO scans (id, artifact_id, scanner, kind, status, target, scanner_version, db_updated_at, platforms, cause,
		started_at, finished_at, details, evidence_digest, evidence_scan_id)
	OVERRIDING SYSTEM VALUE
	SELECT new.id, $1, $2, $3, 'succeeded', NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8, new.started_at, new.finished_at, $11,
	       state.last_evidence_digest, CASE WHEN state.last_evidence_digest IS NOT NULL THEN state.last_changed_scan_id END
	FROM new, state
	RETURNING id, finished_at, evidence_digest
)
SELECT EXISTS (SELECT 1 FROM art),
       EXISTS (SELECT 1 FROM scan_tasks t WHERE t.id = $13::bigint AND t.state = 'running' AND t.lease_owner = $14),
       (SELECT id FROM scan), (SELECT finished_at FROM scan), (SELECT last_changed_scan_id FROM state),
       (SELECT evidence_digest FROM scan)`,
		p.ArtifactID, p.Scanner, p.Kind, string(report.Target), version, timeOrNil(report.DBUpdatedAt), platforms, p.Cause,
		timeOrNil(report.StartedAt), timeOrNil(report.FinishedAt), detailsJSON, hash, taskID, owner, p.Partial, contentVersion(p.Kind, p.ScannerVersion),
	).Scan(&artifactExists, &leaseHeld, &recorded, &finishedAt, &lastChanged, &evidence)
	switch {
	case err != nil:
		return recordedScan{}, err
	case !artifactExists:
		return recordedScan{}, ErrNotFound
	case p.Task != nil && !leaseHeld:
		return recordedScan{}, ErrLeaseLost
	case recorded == nil || finishedAt == nil:
		return recordedScan{}, errors.New("the scan was not recorded")
	}
	return recordedScan{
		id: *recorded, finishedAt: *finishedAt, unchanged: lastChanged == nil || *lastChanged != *recorded, evidence: evidence,
	}, nil
}

// timeOrNil turns the zero time into NULL.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// contentVersion returns what a scan of the given kind records as the version of the
// scanner that was asked about the content of the artifact (ArtifactScan.ContentVersion):
// the version the scanner declares for a scan of content, and nothing for any other
// scan, which leaves what is recorded as it is.
func contentVersion(kind ScanKind, declared string) *string {
	if kind != ScanKindContent {
		return nil
	}
	return &declared
}

// commitFindings brings the findings of the artifact in line with the report and
// assesses what changed. input is what is stored of the observations, in their order.
func (q Queries) commitFindings(
	ctx context.Context, p *CommitScanParams, observations []triage.Observation, input []findingInput, actor string, result *CommitScanResult,
) error {
	var types []string
	for _, t := range p.FindingTypes {
		types = append(types, string(t))
	}
	merged, err := q.mergeFindings(ctx, input, mergeOptions{
		actor: actor, scanID: &result.ScanID,
		scoped: true, artifactID: p.ArtifactID, datasource: p.Scanner, resolve: !p.Partial, types: types,
	})
	if err != nil {
		return err
	}
	result.Opened, result.Changed, result.Reopened, result.Resolved = merged.opened, merged.changed, merged.reopened, merged.resolved

	if result.ExternalChanges, err = q.putExternalAssessments(ctx, p.ArtifactID, p.Scanner, actor, result.ScanID, observations); err != nil {
		return err
	}
	touched := merged.ids
	for _, change := range result.ExternalChanges {
		if !slices.Contains(touched, change.FindingID) {
			touched = append(touched, change.FindingID)
		}
	}
	if len(touched) > 0 {
		if result.Assessed, _, err = q.reassess(ctx, AssessScope{FindingIDs: touched, Cause: AssessScan, Actor: actor}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ScanRecord is a scan to record that has no report to commit: one that failed or was
// skipped, or scan information that was uploaded.
type ScanRecord struct {
	ArtifactID     int64
	Scanner        string
	ScannerVersion string
	Kind           ScanKind
	// Status is ScanFailed, ScanSkipped or, for uploaded scan information, ScanSucceeded.
	Status string
	// Cause is the cause of the task that ran the scan.
	Cause string
	// Target is the kind of target that was scanned, when one was.
	Target      string
	Platforms   []string
	DBUpdatedAt time.Time
	// StartedAt and FinishedAt default to now.
	StartedAt  time.Time
	FinishedAt time.Time
	// Details is a JSON object; empty stands for "{}".
	Details jsontext.Value
	// Error says why the scan failed or was skipped.
	Error string
}

// RecordScan adds a scan without report to the scan history and makes it the scan state
// of the artifact with that scanner. What the last succeeded scan said (its platforms,
// its report hash, when it was) stays, unless the record is itself a succeeded one. It
// neither touches findings nor ends a task: the caller releases, fails or finishes the
// task afterwards, in the same transaction. The summaries of the policies that select a
// usage of the artifact become stale.
//
// A scan of content that was skipped records the version of the scanner as the one
// that was asked about the content (ArtifactScan.ContentVersion), as a report of such a
// scan does: that version has nothing to say about the content, and is not asked again
// for the sake of an inventory without components. A scan that failed records none:
// its task is tried again.
//
// Like everything that writes the scan state of an artifact it locks the artifact
// first.
//
// ErrNotFound when the artifact does not exist.
func (q Queries) RecordScan(ctx context.Context, r ScanRecord) (scanID int64, err error) {
	switch r.Status {
	case ScanFailed, ScanSkipped, ScanSucceeded:
	default:
		return 0, fmt.Errorf("recording a scan: unknown status %q", r.Status)
	}
	if r.Scanner == "" || r.Kind == "" {
		return 0, errors.New("recording a scan: scanner and kind are required")
	}
	platforms := r.Platforms
	if platforms == nil {
		platforms = []string{}
	}
	var recorded *int64
	var content *string
	if r.Status == ScanSkipped {
		content = contentVersion(r.Kind, r.ScannerVersion)
	}
	err = q.atomic(ctx, func(q Queries) error {
		err := q.db.QueryRow(ctx, `
WITH art AS MATERIALIZED (
	SELECT a.id FROM artifacts a WHERE a.id = $1 FOR NO KEY UPDATE
), scan AS (
	INSERT INTO scans (artifact_id, scanner, kind, status, target, scanner_version, db_updated_at, platforms, cause,
		started_at, finished_at, details, error)
	SELECT art.id, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), $7, $8, $9,
	       LEAST($10::timestamptz, $11::timestamptz, now()), LEAST($11::timestamptz, now()), $12, NULLIF($13, '')
	FROM art
	RETURNING id, finished_at
), state AS (
	INSERT INTO artifact_scans AS s (artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_db_updated_at,
		last_platforms, last_succeeded_at, last_scanner_version, last_content_version)
	SELECT $1, $2, scan.id, $4, scan.finished_at, $7, $8, CASE WHEN $4 = 'succeeded' THEN scan.finished_at END, COALESCE($6, ''), $14 FROM scan
	ON CONFLICT (artifact_id, scanner) DO UPDATE SET
		last_scan_id = EXCLUDED.last_scan_id,
		last_status = EXCLUDED.last_status,
		last_finished_at = EXCLUDED.last_finished_at,
		last_scanner_version = EXCLUDED.last_scanner_version,
		last_content_version = COALESCE(EXCLUDED.last_content_version, s.last_content_version),
		last_succeeded_at = COALESCE(EXCLUDED.last_succeeded_at, s.last_succeeded_at),
		last_db_updated_at = CASE WHEN $4 = 'succeeded' THEN EXCLUDED.last_db_updated_at ELSE s.last_db_updated_at END,
		last_platforms = CASE WHEN $4 = 'succeeded' THEN EXCLUDED.last_platforms ELSE s.last_platforms END
)
SELECT id FROM scan`,
			r.ArtifactID, r.Scanner, r.Kind, r.Status, r.Target, r.ScannerVersion, timeOrNil(r.DBUpdatedAt), platforms, r.Cause,
			timeOrNil(r.StartedAt), timeOrNil(r.FinishedAt), jsonOr(r.Details, "{}"), r.Error, content,
		).Scan(&recorded)
		if err != nil {
			return err
		}
		q.stale.artifact(r.ArtifactID)
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("recording a %s scan of artifact %d by %s: %w", r.Status, r.ArtifactID, r.Scanner, err)
	}
	return *recorded, nil
}

// Scan is one row of the scan history.
type Scan struct {
	ID         int64
	ArtifactID int64
	// Digest is the digest of the artifact.
	Digest  string
	Scanner string
	Kind    ScanKind
	// Status is ScanSucceeded, ScanFailed or ScanSkipped.
	Status         string
	Target         string
	ScannerVersion string
	DBUpdatedAt    *time.Time
	// Platforms are the platforms the scan covered.
	Platforms  []string
	Cause      string
	StartedAt  time.Time
	FinishedAt time.Time
	Details    jsontext.Value
	Error      string
	// EvidenceDigest is the digest of the evidence of the scan, what the scanner
	// delivered, as "sha256:<hex>"; empty for a scan without evidence
	// (Queries.ScanEvidence reads the document).
	EvidenceDigest string
	// EvidenceScanID is the scan the evidence was delivered for: the scan itself when
	// its report said something else than the one before it, otherwise the last scan
	// before it whose report did. Nil without evidence.
	EvidenceScanID *int64
}

// ScanFilter selects scans. An empty field does not restrict.
type ScanFilter struct {
	// Visible restricts the list to scans of artifacts that a visible resource is; the
	// zero value sees nothing.
	Visible Tenants
	Digest  string
	Scanner string
	// From and To bound when the scans finished: From inclusive, To exclusive.
	From time.Time
	To   time.Time
}

const pageScans = "scans"

// ListScans returns one page of the scan history matching the filter, newest first: in
// the order of when each scan finished as its row says, the later one first, and of
// scans that finished at the same instant the one with the higher id first. That time
// is the one the scanner or an upload gave, and the clock of the database for a scan
// without one, never a later one. It is not the order the scans were recorded in: an
// upload or an import records scans of the past, and a clock that is set back stamps a
// scan with an earlier time than the scan recorded before it.
func (q Queries) ListScans(ctx context.Context, f ScanFilter, page Page) ([]Scan, string, error) {
	var c conditions
	visible := c.arg(f.Visible.arg())
	c.sql = append(c.sql, "("+visible+"::text[] IS NULL OR "+usageVisible("s.artifact_id", visible)+")")
	if f.Digest != "" {
		c.add("s.artifact_id = (SELECT id FROM artifacts WHERE digest = ?)", f.Digest)
	}
	if f.Scanner != "" {
		c.add("s.scanner = ?", f.Scanner)
	}
	if !f.From.IsZero() {
		c.add("s.finished_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		c.add("s.finished_at < ?", f.To)
	}
	if token, err := parsePageToken(pageScans, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		before, err := parseTokenTime(token[0])
		if err != nil {
			return nil, "", err
		}
		beforeID, err := parseTokenInt(token[1])
		if err != nil {
			return nil, "", err
		}
		at := c.arg(before)
		c.sql = append(c.sql, "(s.finished_at, s.id) < ("+at+", "+c.arg(beforeID)+")")
	}
	limit := page.limit()
	rows, err := q.db.Query(ctx, `
		SELECT s.id, s.artifact_id, a.digest, s.scanner, s.kind, s.status, COALESCE(s.target, ''), COALESCE(s.scanner_version, ''),
		       s.db_updated_at, s.platforms, s.cause, s.started_at, s.finished_at, s.details, COALESCE(s.error, ''),
		       s.evidence_digest, s.evidence_scan_id
		FROM scans s JOIN artifacts a ON a.id = s.artifact_id`+c.where()+`
		ORDER BY s.finished_at DESC, s.id DESC LIMIT `+strconv.Itoa(limit+1), c.args...)
	scans, err := collect(rows, err, func(row pgx.Row) (Scan, error) {
		var s Scan
		var evidence []byte
		err := row.Scan(&s.ID, &s.ArtifactID, &s.Digest, &s.Scanner, &s.Kind, &s.Status, &s.Target, &s.ScannerVersion,
			&s.DBUpdatedAt, &s.Platforms, &s.Cause, &s.StartedAt, &s.FinishedAt, (*[]byte)(&s.Details), &s.Error,
			&evidence, &s.EvidenceScanID)
		if evidence != nil {
			s.EvidenceDigest = formatDigest(evidence)
		}
		return s, err
	})
	if err != nil {
		return nil, "", fmt.Errorf("listing scans: %w", err)
	}
	next := ""
	if len(scans) > limit {
		scans = scans[:limit]
		last := scans[limit-1]
		next = pageToken(pageScans, formatTokenTime(last.FinishedAt), strconv.FormatInt(last.ID, 10))
	}
	return scans, next, nil
}
