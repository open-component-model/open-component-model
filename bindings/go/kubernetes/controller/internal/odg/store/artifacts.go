package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Artifact is content identified by its digest: the unit that is scanned.
type Artifact struct {
	ID int64
	// Digest is "<algorithm>:<hex>", or "upload:<hex>" for an artifact that stands for a
	// legacy upload or import without a digest.
	Digest    string
	MediaType string
	CreatedAt time.Time
}

// Scan statuses of an artifact.
const (
	ScanSucceeded = "succeeded"
	ScanFailed    = "failed"
	ScanSkipped   = "skipped"
)

// ArtifactScan is the current scan state of an artifact with one scanner: the outcome
// of the last scan, and when the scanner last succeeded.
//
// What decides about further work is the last success, not the last outcome. An artifact
// needs a content task of a scanner while SucceededAt is nil, that is until the scanner
// has scanned it successfully once: a scan state that only records a failed or skipped
// scan is no reason to leave it out. Once SucceededAt is set the stored SBOMs are
// matched again with every wave and every resync, whatever the scans in between came to
// (EnqueueMatchForScanner, StaleScans).
//
// One success is no basis for that: a scan of content that looked at nothing. It stores
// an inventory without components (StoredSBOM.Components), and matching that again
// finds nothing for ever. Whether such an inventory is what the artifact holds is
// taken from ContentVersion: once the version of the scanner that is asked has scanned
// the content, it is; before that the content is scanned once more.
type ArtifactScan struct {
	ArtifactID int64
	Scanner    string
	// ScanID is the row of the scan history the state comes from.
	ScanID int64
	// Status is the outcome of the last scan: ScanSucceeded, ScanFailed or ScanSkipped.
	Status string
	// FinishedAt is when the last scan finished, whatever it came to.
	FinishedAt time.Time
	// ScannerVersion is the version the scanner reported with the last scan, whatever it
	// came to; empty when it gave none. A scanner of another version may come to
	// another result for an artifact this one skipped or failed on.
	ScannerVersion string
	// DBUpdatedAt is the vulnerability database the last succeeded scan used, nil when
	// the scanner has none.
	DBUpdatedAt *time.Time
	// Platforms are the platforms the last succeeded scan covered.
	Platforms []string
	// ReportHash is the hash of the report of the last succeeded scan. It is nil when
	// there is none, and when the findings were changed since by something else than a
	// report of the scanner.
	ReportHash []byte
	// SucceededAt is when the last succeeded scan finished, nil as long as the scanner
	// never scanned the artifact successfully. An open finding of the scanner was seen
	// then. See the type for what follows from it.
	SucceededAt *time.Time
	// ChangedScanID is the last succeeded scan whose report differed from the one before
	// it, nil before the first report: the findings of the scanner are unchanged since.
	ChangedScanID *int64
	// ContentVersion is the version the scanner declared when a content task of it for
	// the artifact last ended with a report or as skipped: that version was asked about
	// the content, whatever it made of it. It is nil before that, and empty for a
	// scanner that declared no version.
	ContentVersion *string
}

func scanArtifact(row pgx.Row) (Artifact, error) {
	var a Artifact
	err := row.Scan(&a.ID, &a.Digest, &a.MediaType, &a.CreatedAt)
	return a, err
}

// GetArtifact returns the artifact with the given digest.
func (q Queries) GetArtifact(ctx context.Context, digest string) (*Artifact, error) {
	return found(one(q.db.QueryRow(ctx,
		`SELECT id, digest, media_type, created_at FROM artifacts WHERE digest = $1`, digest), scanArtifact))
}

// GetArtifactByID returns an artifact by id.
func (q Queries) GetArtifactByID(ctx context.Context, id int64) (*Artifact, error) {
	return found(one(q.db.QueryRow(ctx,
		`SELECT id, digest, media_type, created_at FROM artifacts WHERE id = $1`, id), scanArtifact))
}

// GetArtifacts returns the artifacts with the given ids, ordered by id. Ids that do not
// exist are left out.
func (q Queries) GetArtifacts(ctx context.Context, ids []int64) ([]Artifact, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx,
		`SELECT id, digest, media_type, created_at FROM artifacts WHERE id = ANY($1::bigint[]) ORDER BY id`, ids)
	artifacts, err := collect(rows, err, scanArtifact)
	if err != nil {
		return nil, fmt.Errorf("reading artifacts: %w", err)
	}
	return artifacts, nil
}

// ArtifactScans returns the scan state of the given artifacts with every scanner that
// has scanned them, ordered by artifact and scanner.
func (q Queries) ArtifactScans(ctx context.Context, artifactIDs []int64) ([]ArtifactScan, error) {
	rows, err := q.db.Query(ctx, `
		SELECT artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_succeeded_at, last_changed_scan_id,
		       last_db_updated_at, last_platforms, last_report_hash, last_scanner_version, last_content_version
		FROM artifact_scans WHERE artifact_id = ANY($1) ORDER BY artifact_id, scanner`, artifactIDs)
	scans, err := collect(rows, err, func(row pgx.Row) (ArtifactScan, error) {
		var s ArtifactScan
		err := row.Scan(&s.ArtifactID, &s.Scanner, &s.ScanID, &s.Status, &s.FinishedAt, &s.SucceededAt, &s.ChangedScanID,
			&s.DBUpdatedAt, &s.Platforms, &s.ReportHash, &s.ScannerVersion, &s.ContentVersion)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the scan state of artifacts: %w", err)
	}
	return scans, nil
}

// tracked is the condition that a scan policy selects a resource that is the artifact
// of the given id column.
func tracked(artifactID string) string {
	return `EXISTS (
		SELECT 1 FROM resources tr JOIN policy_resources tpr ON tpr.resource_id = tr.id AND tpr.ended_at IS NULL
		WHERE tr.artifact_id = ` + artifactID + `)`
}

// TrackedDigests returns the ids of the artifacts among the digests that the scanner
// has scanned and that are tracked: a scan policy selects a resource that is the
// artifact. It is how the digests a change feed announces become work; digests ODG does
// not know or no longer follows drop out.
func (q Queries) TrackedDigests(ctx context.Context, scanner string, digests []string) ([]int64, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT a.id FROM artifacts a JOIN artifact_scans s ON s.artifact_id = a.id AND s.scanner = $1
		WHERE a.digest = ANY($2::text[]) AND `+tracked("a.id")+`
		ORDER BY a.id`, scanner, digests)
	if err != nil {
		return nil, fmt.Errorf("selecting the tracked artifacts of scanner %q: %w", scanner, err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// StaleScans returns how many tracked artifacts with a scan state of the scanner it did
// not scan successfully within olderThan: its last success is longer ago, or it never
// had one. A scan that failed does not make an artifact fresh: a scanner that fails
// every resync is counted stale, however recently it tried.
func (q Queries) StaleScans(ctx context.Context, scanner string, olderThan time.Duration) (int64, error) {
	var stale int64
	// COALESCE(last_succeeded_at, '-infinity') < now() - olderThan, written as the two
	// ranges of the index on (scanner, last_succeeded_at).
	err := q.db.QueryRow(ctx, `
		SELECT count(*) FROM artifact_scans s
		WHERE s.scanner = $1 AND (s.last_succeeded_at < now() - $2::interval OR s.last_succeeded_at IS NULL)
		  AND `+tracked("s.artifact_id"),
		scanner, olderThan).Scan(&stale)
	if err != nil {
		return 0, fmt.Errorf("counting the stale scans of scanner %q: %w", scanner, err)
	}
	return stale, nil
}
