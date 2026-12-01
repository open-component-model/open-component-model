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
// of the last scan.
type ArtifactScan struct {
	ArtifactID int64
	Scanner    string
	// ScanID is the row of the scan history the state comes from.
	ScanID int64
	// Status is ScanSucceeded, ScanFailed or ScanSkipped.
	Status     string
	FinishedAt time.Time
	// DBUpdatedAt is the vulnerability database the scan used, nil when the scanner has none.
	DBUpdatedAt *time.Time
	// Platforms are the platforms the last succeeded scan covered.
	Platforms []string
	// ReportHash is the hash of the report of the last succeeded scan, nil when there is none.
	ReportHash []byte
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

// ArtifactScans returns the scan state of the given artifacts with every scanner that
// has scanned them, ordered by artifact and scanner.
func (q Queries) ArtifactScans(ctx context.Context, artifactIDs []int64) ([]ArtifactScan, error) {
	rows, err := q.db.Query(ctx, `
		SELECT artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_db_updated_at, last_platforms, last_report_hash
		FROM artifact_scans WHERE artifact_id = ANY($1) ORDER BY artifact_id, scanner`, artifactIDs)
	scans, err := collect(rows, err, func(row pgx.Row) (ArtifactScan, error) {
		var s ArtifactScan
		err := row.Scan(&s.ArtifactID, &s.Scanner, &s.ScanID, &s.Status, &s.FinishedAt, &s.DBUpdatedAt, &s.Platforms, &s.ReportHash)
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

// StaleScans returns how many tracked artifacts the scanner scanned last longer ago than
// olderThan.
func (q Queries) StaleScans(ctx context.Context, scanner string, olderThan time.Duration) (int64, error) {
	var stale int64
	err := q.db.QueryRow(ctx, `
		SELECT count(*) FROM artifact_scans s
		WHERE s.scanner = $1 AND s.last_finished_at < now() - $2::interval AND `+tracked("s.artifact_id"),
		scanner, olderThan).Scan(&stale)
	if err != nil {
		return 0, fmt.Errorf("counting the stale scans of scanner %q: %w", scanner, err)
	}
	return stale, nil
}
