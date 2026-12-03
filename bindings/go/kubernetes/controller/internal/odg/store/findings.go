package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Finding is a fact a source reported about an artifact. Findings are never deleted: one
// that is gone is resolved.
type Finding struct {
	ID         int64
	ArtifactID int64
	Type       scan.FindingType
	// Datasource is the scanner, or the uploader, that reported the finding.
	Datasource string
	// Key identifies the finding among those of its type and datasource for the artifact
	// (triage.ObservationKey).
	Key string
	// Data is the finding in the shape odg-core stores for its type, including the
	// severity where the type has one: everything its source reported, as one JSON
	// object, whether a member is stored with the finding or as the advisory the finding
	// references. The order of the members says nothing.
	Data jsontext.Value
	// Platforms are the platforms the finding was reported for; empty when the source
	// attributes none.
	Platforms   []string
	FirstSeenAt time.Time
	// LastSeenAt is when the finding was last reported: for an open finding the end of
	// the last succeeded scan of its datasource, which need not have written the row.
	LastSeenAt time.Time
	// ResolvedAt is when the finding was resolved, nil while it is open.
	ResolvedAt *time.Time
}

// findingColumns need the tables f (findings) and fs (the scan state of the artifact
// with the datasource, left joined). They are scanned into findingTargets, and the data
// is put together afterwards (assembleFindingData).
const findingColumns = findingColumnsBefore + findingDataColumns + findingColumnsAfter

// listedFindingColumns are findingColumns for a statement that reads a page of
// findings: instead of the data of the advisory of each finding they hold the
// reference to it (findingDataReference), and the caller puts the data together
// afterwards for the whole page (Queries.listed).
const listedFindingColumns = findingColumnsBefore + findingDataReference + findingColumnsAfter

const (
	findingColumnsBefore = `f.id, f.artifact_id, f.type, f.datasource, f.key, `
	findingColumnsAfter  = `, f.platforms, f.first_seen_at,
	CASE WHEN f.resolved_at IS NULL THEN GREATEST(f.last_seen_at, fs.last_succeeded_at) ELSE f.last_seen_at END, f.resolved_at`
)

const findingFrom = ` FROM findings f LEFT JOIN artifact_scans fs ON fs.artifact_id = f.artifact_id AND fs.scanner = f.datasource`

// findingTargets are what findingColumns and listedFindingColumns are scanned into;
// advisory takes the data of the advisory of the finding, or the reference to it.
func findingTargets(f *Finding, advisory any) []any {
	return []any{
		&f.ID, &f.ArtifactID, &f.Type, &f.Datasource, &f.Key, (*[]byte)(&f.Data), advisory, &f.Platforms, &f.FirstSeenAt,
		&f.LastSeenAt, &f.ResolvedAt,
	}
}

func scanFinding(row pgx.Row) (Finding, error) {
	var (
		f        Finding
		advisory []byte
	)
	err := row.Scan(findingTargets(&f, &advisory)...)
	f.Data = assembleFindingData(f.Data, advisory)
	return f, err
}

// GetFinding returns a finding by id.
func (q Queries) GetFinding(ctx context.Context, id int64) (*Finding, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+findingColumns+findingFrom+` WHERE f.id = $1`, id), scanFinding))
}

// FindFinding returns the finding of an artifact with the given datasource, type and key
// (triage.ObservationKey), resolved or not.
func (q Queries) FindFinding(ctx context.Context, artifactID int64, datasource string, findingType scan.FindingType, key string) (*Finding, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+findingColumns+findingFrom+`
		WHERE f.artifact_id = $1 AND f.type = $2 AND f.datasource = $3 AND f.key = $4`,
		artifactID, findingType, datasource, key), scanFinding))
}

// FindingKey names a finding by what it is unique by: its artifact, datasource, type and
// key (triage.ObservationKey).
type FindingKey struct {
	ArtifactID int64
	Datasource string
	Type       scan.FindingType
	Key        string
}

// FindFindings returns the findings with the given keys, resolved or not, ordered by
// id. A key no finding has is left out; the caller tells them apart by the key fields of
// the findings.
func (q Queries) FindFindings(ctx context.Context, keys []FindingKey) ([]Finding, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	var (
		artifactIDs = make([]int64, len(keys))
		datasources = make([]string, len(keys))
		types       = make([]string, len(keys))
		names       = make([]string, len(keys))
	)
	for i, key := range keys {
		artifactIDs[i], datasources[i], types[i], names[i] = key.ArtifactID, key.Datasource, string(key.Type), key.Key
	}
	// One probe of the unique index of findings per key.
	rows, err := q.db.Query(ctx, `SELECT `+findingColumns+`
		FROM (SELECT DISTINCT k.artifact_id, k.type, k.datasource, k.key
		      FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS k(artifact_id, type, datasource, key)) k
		JOIN findings f ON f.artifact_id = k.artifact_id AND f.type = k.type AND f.datasource = k.datasource AND f.key = k.key
		LEFT JOIN artifact_scans fs ON fs.artifact_id = f.artifact_id AND fs.scanner = f.datasource
		ORDER BY f.id`, artifactIDs, types, datasources, names)
	findings, err := collect(rows, err, scanFinding)
	if err != nil {
		return nil, fmt.Errorf("reading findings by key: %w", err)
	}
	return findings, nil
}

// findingInput is a finding as the statement that merges findings reads it.
type findingInput struct {
	ArtifactID     int64    `json:"artifact_id"`
	Type           string   `json:"type"`
	Datasource     string   `json:"datasource"`
	Key            string   `json:"key"`
	SubjectKeys    []string `json:"subject_keys"`
	SubjectIDs     []string `json:"subject_ids"`
	LineageSubject string   `json:"lineage_subject"`
	// Data is the finding as it was reported; in what the statement reads, the part of
	// it that is stored with the finding (splitFindings).
	Data map[string]any `json:"data"`
	// AdvisoryRef is the row of the advisory of the finding, nil for a finding without
	// one. It is set by splitFindings.
	AdvisoryRef  *int64     `json:"advisory_ref"`
	Platforms    []string   `json:"platforms"`
	FirstSeenAt  *time.Time `json:"first_seen_at"`
	LastSeenAt   *time.Time `json:"last_seen_at"`
	DiscoveredAt *string    `json:"discovered_at"`
	// Position is the index of the finding in the input.
	Position int `json:"position"`
}

// newFindingInput derives what is stored beside the data of a finding: the subject
// rescorings match it on and the subject discovery dates are kept by. Both come from
// the triage library; a finding it cannot derive them from is ErrFindingNotKeyed.
func newFindingInput(artifactID int64, datasource string, o *triage.Observation) (findingInput, error) {
	subject, err := triage.FindingSubject(o.Type, o.Data)
	if err != nil {
		return findingInput{}, fmt.Errorf("%w: finding %s of type %s: %w", ErrFindingNotKeyed, o.Key, o.Type, err)
	}
	lineage, err := triage.LineageSubject(o.Type, o.Data)
	if err != nil {
		return findingInput{}, fmt.Errorf("%w: finding %s of type %s: %w", ErrFindingNotKeyed, o.Key, o.Type, err)
	}
	in := findingInput{
		ArtifactID: artifactID, Type: string(o.Type), Datasource: datasource, Key: o.Key,
		SubjectKeys: subject.Keys, SubjectIDs: subject.IDs, LineageSubject: lineage,
		Data: o.Data, Platforms: o.Platforms,
	}
	// The columns are NOT NULL: an empty list, not null.
	if in.SubjectKeys == nil {
		in.SubjectKeys = []string{}
	}
	if in.SubjectIDs == nil {
		in.SubjectIDs = []string{}
	}
	if in.Platforms == nil {
		in.Platforms = []string{}
	}
	return in, nil
}

// mergeOptions says how findings are merged into what is stored.
type mergeOptions struct {
	actor string
	// scanID is the scan the findings come from, nil for an upload.
	scanID *int64
	// scoped says that the input is everything one datasource has to say about one
	// artifact (a scan report). Unscoped input is a set of single findings (an upload).
	scoped     bool
	artifactID int64
	datasource string
	// resolve resolves the open findings in scope that the input does not contain, as
	// far as they are of one of the types; no types stands for every type.
	resolve bool
	types   []string
}

// mergedFinding says what a merge did with one finding.
type mergedFinding struct {
	opened, changed, reopened, resolved bool
}

// mergeResult says which findings a merge wrote.
type mergeResult struct {
	// ids are the findings that were opened, changed, reopened or resolved, findings
	// says which of that.
	ids      []int64
	findings map[int64]mergedFinding
	opened   int
	changed  int
	reopened int
	resolved int
}

// mergeFindings brings the stored findings in line with the input: a finding that is
// not stored is inserted (finding.opened), one whose data or platforms differ is
// updated (finding.changed, holding the previous data and platforms), one that was
// resolved is reopened (finding.reopened), and with mergeOptions.resolve an open one
// that the input lacks is resolved (finding.resolved with cause "source_absent").
//
// The data of a finding with an advisory is stored in two places (splitFindings): the
// advisories the input brings are stored first, then one statement merges the findings.
// A finding whose advisory says something else than before references another row from
// then on; that is a change of its data like any other, and the event holds the data
// as it was, advisory included.
//
// A finding that is stored as the input has it is not written at all: neither the row
// nor an event. Its last-seen time is the end of the last succeeded scan of its
// datasource (see Finding.LastSeenAt).
func (q Queries) mergeFindings(ctx context.Context, input []findingInput, o mergeOptions) (mergeResult, error) {
	var result mergeResult
	if len(input) == 0 && (!o.scoped || !o.resolve) {
		return result, nil
	}
	stored, err := q.splitFindings(ctx, input)
	if err != nil {
		return result, fmt.Errorf("merging findings: %w", err)
	}
	document, err := json.Marshal(stored, ocmruntime.JSONOptions)
	if err != nil {
		return result, fmt.Errorf("merging findings: %w", err)
	}

	// The rows that exist are locked in the order of their ids before anything is written.
	existing := `SELECT f.id, f.artifact_id, f.type, f.datasource, f.key, f.data, f.advisory_ref, f.platforms, f.resolved_at
		FROM findings f JOIN input i ON f.artifact_id = i.artifact_id AND f.type = i.type AND f.datasource = i.datasource AND f.key = i.key
		ORDER BY f.id FOR NO KEY UPDATE OF f`
	resolved := `SELECT NULL::bigint AS id, NULL::bigint AS artifact_id WHERE false`
	args := []any{document, o.actor, o.scanID}
	if o.scoped {
		existing = `SELECT f.id, f.artifact_id, f.type, f.datasource, f.key, f.data, f.advisory_ref, f.platforms, f.resolved_at
			FROM findings f WHERE f.artifact_id = $4 AND f.datasource = $5
			ORDER BY f.id FOR NO KEY UPDATE`
		resolved = `UPDATE findings f SET resolved_at = now(), resolved_by_scan_id = $3::bigint
			FROM existing e
			WHERE f.id = e.id AND $6::boolean AND e.resolved_at IS NULL AND ($7::text[] IS NULL OR e.type = ANY($7::text[]))
			  AND NOT EXISTS (SELECT 1 FROM input i WHERE i.type = e.type AND i.key = e.key)
			RETURNING f.id, f.artifact_id`
		args = append(args, o.artifactID, o.datasource, o.resolve, o.types)
	}
	rows, err := q.db.Query(ctx, `
WITH input AS MATERIALIZED (
	SELECT i.artifact_id, i.type, i.datasource, i.key, i.subject_keys, i.subject_ids, i.lineage_subject, i.data,
	       i.advisory_ref, i.platforms, i.first_seen_at, i.last_seen_at
	FROM jsonb_to_recordset($1::jsonb) AS i(artifact_id bigint, type text, datasource text, key text,
		subject_keys text[], subject_ids text[], lineage_subject text, data jsonb, advisory_ref bigint, platforms text[],
		first_seen_at timestamptz, last_seen_at timestamptz)
), existing AS MATERIALIZED (
	`+existing+`
), opened AS (
	INSERT INTO findings (artifact_id, type, datasource, key, subject_keys, subject_ids, lineage_subject, data, advisory_ref,
		platforms, first_seen_at, last_seen_at, first_scan_id, last_scan_id)
	SELECT i.artifact_id, i.type, i.datasource, i.key, i.subject_keys, i.subject_ids, i.lineage_subject, i.data, i.advisory_ref,
	       i.platforms, COALESCE(i.first_seen_at, now()), COALESCE(i.last_seen_at, i.first_seen_at, now()), $3::bigint, $3::bigint
	FROM input i
	WHERE NOT EXISTS (
		SELECT 1 FROM existing e
		WHERE e.artifact_id = i.artifact_id AND e.type = i.type AND e.datasource = i.datasource AND e.key = i.key)
	ORDER BY i.artifact_id, i.type, i.datasource, i.key
	ON CONFLICT (artifact_id, type, datasource, key) DO NOTHING
	RETURNING id, artifact_id
), updated AS (
	UPDATE findings f SET
		data = i.data, advisory_ref = i.advisory_ref, platforms = i.platforms, subject_keys = i.subject_keys,
		subject_ids = i.subject_ids, lineage_subject = i.lineage_subject, last_seen_at = COALESCE(i.last_seen_at, now()),
		last_scan_id = COALESCE($3::bigint, f.last_scan_id), resolved_at = NULL, resolved_by_scan_id = NULL
	FROM existing e
	JOIN input i ON i.artifact_id = e.artifact_id AND i.type = e.type AND i.datasource = e.datasource AND i.key = e.key
	WHERE f.id = e.id AND (e.resolved_at IS NOT NULL OR e.data IS DISTINCT FROM i.data
		OR e.advisory_ref IS DISTINCT FROM i.advisory_ref OR e.platforms IS DISTINCT FROM i.platforms)
	RETURNING f.id, f.artifact_id, e.resolved_at IS NOT NULL AS reopened,
	          (e.data IS DISTINCT FROM i.data OR e.advisory_ref IS DISTINCT FROM i.advisory_ref
	           OR e.platforms IS DISTINCT FROM i.platforms) AS changed,
	          e.data AS old_data, e.advisory_ref AS old_advisory, e.platforms AS old_platforms
), resolved AS (
	`+resolved+`
), recorded AS (
	INSERT INTO events (kind, actor, artifact_id, finding_id, scan_id, data)
	SELECT '`+EventFindingOpened+`', $2::text, artifact_id, id, $3::bigint, '{}'::jsonb FROM opened
	UNION ALL
	SELECT '`+EventFindingReopened+`', $2::text, artifact_id, id, $3::bigint, '{}'::jsonb FROM updated WHERE reopened
	UNION ALL
	SELECT '`+EventFindingChanged+`', $2::text, artifact_id, id, $3::bigint,
	       jsonb_build_object(
	           'data', CASE WHEN old_advisory IS NULL THEN old_data
	                   ELSE old_data || (SELECT a.data FROM advisories a WHERE a.id = old_advisory) END,
	           'platforms', to_jsonb(old_platforms)) FROM updated WHERE changed
	UNION ALL
	SELECT '`+EventFindingResolved+`', $2::text, artifact_id, id, $3::bigint, '{"cause":"source_absent"}'::jsonb FROM resolved
)
SELECT id, 'opened' FROM opened
UNION ALL
SELECT id, 'changed' FROM updated WHERE changed
UNION ALL
SELECT id, 'reopened' FROM updated WHERE reopened
UNION ALL
SELECT id, 'resolved' FROM resolved`, args...)
	if err != nil {
		return result, fmt.Errorf("merging findings: %w", err)
	}
	var (
		id   int64
		what string
	)
	result.findings = map[int64]mergedFinding{}
	_, err = pgx.ForEachRow(rows, []any{&id, &what}, func() error {
		// A finding that was reopened with other data is in two rows.
		finding, seen := result.findings[id]
		if !seen {
			result.ids = append(result.ids, id)
		}
		switch what {
		case "opened":
			finding.opened = true
			result.opened++
		case "changed":
			finding.changed = true
			result.changed++
		case "reopened":
			finding.reopened = true
			result.reopened++
		case "resolved":
			finding.resolved = true
			result.resolved++
		}
		result.findings[id] = finding
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("merging findings: %w", err)
	}
	return result, nil
}

// forgetReports makes the next report for the artifacts and datasources of the findings
// be compared finding by finding: the findings were changed by something else than a
// report, so the hash of the last report no longer says what is stored. For the same
// reason it counts the revision of their artifacts up: no scan says that the findings
// changed, and whoever read them is to know ([PolicyResource.Revision]). The summaries
// of the policies that select a usage of one of the artifacts become stale with it,
// whatever becomes of their counts: that is how a new revision of a resource reaches
// whoever follows the policies (see SaveSummary). The caller holds the locks of the
// artifacts.
func (q Queries) forgetReports(ctx context.Context, findingIDs []int64) error {
	if len(findingIDs) == 0 {
		return nil
	}
	_, err := q.db.Exec(ctx, `
UPDATE artifact_scans s SET last_report_hash = NULL
FROM (SELECT DISTINCT f.artifact_id, f.datasource FROM findings f WHERE f.id = ANY($1::bigint[])) t
WHERE s.artifact_id = t.artifact_id AND s.scanner = t.datasource AND s.last_report_hash IS NOT NULL`, findingIDs)
	if err != nil {
		return err
	}
	rows, err := q.db.Query(ctx, `
UPDATE artifacts a SET revision = a.revision + 1
WHERE a.id IN (SELECT f.artifact_id FROM findings f WHERE f.id = ANY($1::bigint[]))
RETURNING a.id`, findingIDs)
	if err != nil {
		return err
	}
	artifactIDs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	return q.mark(ctx, func(s *staleSummaries) { s.artifact(artifactIDs...) })
}

// FindingUpload is a single finding to store that does not come out of a scan report:
// one that is uploaded through the legacy API, or imported.
type FindingUpload struct {
	// ArtifactID is the artifact the finding is about (see UpsertUploadResource).
	ArtifactID int64
	Datasource string
	Type       scan.FindingType
	// Data is the finding in the shape odg-core stores for its type, with its severity.
	Data      map[string]any
	Platforms []string
	// FirstSeenAt and LastSeenAt are recorded when the finding is new; the zero time is
	// now. An import sets them.
	FirstSeenAt time.Time
	LastSeenAt  time.Time
	// DiscoveredAt, when set, is the discovery date the source has for the finding. It
	// becomes the first discovery in the lineage of every usage of the artifact, unless
	// an earlier one is recorded.
	DiscoveredAt time.Time
}

// FindingRef is the outcome of storing one uploaded finding.
type FindingRef struct {
	// ID is the id of the finding, 0 when it was skipped.
	ID int64
	// Skipped says that the finding is not kept: no policy can ever categorise it
	// (triage.Observe).
	Skipped  bool
	Opened   bool
	Changed  bool
	Reopened bool
}

// UpsertFindingsOptions configures UpsertFindings.
type UpsertFindingsOptions struct {
	// Actor is the actor of the events; empty is ActorSystem.
	Actor string
	// DeferAssessment leaves the findings unassessed: for a caller that assesses
	// everything afterwards (ReassessAll), as an import does.
	DeferAssessment bool
}

// UpsertFindings stores single findings by the rules a scan report is committed with,
// except that no other finding is resolved: a new finding is opened, one whose data
// differs is changed, a resolved one is reopened, each with its event; a finding that is
// stored as given is not written. The findings are then assessed in every usage of
// their artifacts with the cause "upload", and the summaries of the policies selecting
// the usages whose assessments changed are marked dirty.
//
// The artifacts of all uploads are locked first, in the order of their ids (see the
// package documentation on locks): a caller with findings for several artifacts passes
// them in one call.
//
// The result has one entry per upload, in order. An upload whose key cannot be worked
// out is an error; one that no policy can categorise is skipped.
func (q Queries) UpsertFindings(ctx context.Context, uploads []FindingUpload, o UpsertFindingsOptions) ([]FindingRef, AssessResult, error) {
	actor := o.Actor
	if actor == "" {
		actor = ActorSystem
	}
	refs := make([]FindingRef, len(uploads))
	input := make([]findingInput, 0, len(uploads))
	position := make([]int, 0, len(uploads))
	for i := range uploads {
		u := &uploads[i]
		if u.Datasource == "" {
			return nil, AssessResult{}, fmt.Errorf("storing findings: finding %d has no datasource", i)
		}
		observation, ok, err := triage.Observe(triage.Finding{Type: u.Type, Data: u.Data})
		if err != nil {
			return nil, AssessResult{}, fmt.Errorf("storing findings: %w: finding %d: %w", ErrFindingNotKeyed, i, err)
		}
		if !ok {
			refs[i].Skipped = true
			continue
		}
		observation.Platforms = u.Platforms
		in, err := newFindingInput(u.ArtifactID, u.Datasource, &observation)
		if err != nil {
			return nil, AssessResult{}, fmt.Errorf("storing findings: finding %d: %w", i, err)
		}
		in.FirstSeenAt, in.LastSeenAt = timeOrNil(u.FirstSeenAt), timeOrNil(u.LastSeenAt)
		if !u.DiscoveredAt.IsZero() {
			in.DiscoveredAt = new(u.DiscoveredAt.UTC().Format(time.DateOnly))
		}
		in.Position = len(input)
		input = append(input, in)
		position = append(position, i)
	}
	if len(input) == 0 {
		return refs, AssessResult{}, nil
	}

	artifactIDs := make([]int64, 0, len(input))
	for i := range input {
		if !slices.Contains(artifactIDs, input[i].ArtifactID) {
			artifactIDs = append(artifactIDs, input[i].ArtifactID)
		}
	}
	var assessed AssessResult
	err := q.atomic(ctx, func(q Queries) error {
		// The function runs again when the transaction was the victim of a deadlock.
		assessed = AssessResult{}
		for _, at := range position {
			refs[at] = FindingRef{}
		}
		if err := q.lockArtifacts(ctx, `SELECT unnest($1::bigint[])`, artifactIDs); err != nil {
			return err
		}
		merged, err := q.mergeFindings(ctx, input, mergeOptions{actor: actor})
		if err != nil {
			return err
		}
		if err := q.forgetReports(ctx, merged.ids); err != nil {
			return err
		}
		document, err := json.Marshal(input, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		// The first discovery of every finding in the lineage of every usage of its
		// artifact: the date the source has, the earlier one when another is recorded,
		// and today when there is neither. It is one statement, in the order of the
		// keys, after the triage lock is taken: discoveries are recorded in that place of
		// the lock order and in that order by everything that assesses, and the
		// assessment below finds them all recorded.
		if err := q.lockTriage(ctx, false); err != nil {
			return err
		}
		if _, err := q.db.Exec(ctx, `
INSERT INTO finding_lineage AS l (lineage_key, type, subject, first_discovered_at)
SELECT r.lineage_key, i.type, i.lineage_subject, min(COALESCE(i.discovered_at, (now() AT TIME ZONE 'utc')::date))
FROM jsonb_to_recordset($1::jsonb) AS i(artifact_id bigint, type text, lineage_subject text, discovered_at date)
JOIN resources r ON r.artifact_id = i.artifact_id
GROUP BY r.lineage_key, i.type, i.lineage_subject
HAVING bool_or(i.discovered_at IS NOT NULL) OR NOT EXISTS (
	SELECT 1 FROM finding_lineage known
	WHERE known.lineage_key = r.lineage_key AND known.type = i.type AND known.subject = i.lineage_subject)
ORDER BY 1, 2, 3
ON CONFLICT (lineage_key, type, subject) DO UPDATE SET first_discovered_at = EXCLUDED.first_discovered_at
WHERE l.first_discovered_at > EXCLUDED.first_discovered_at`, document); err != nil {
			return fmt.Errorf("recording discovery dates: %w", err)
		}
		// The ids of all of them, written or not.
		rows, err := q.db.Query(ctx, `
SELECT i.position, f.id
FROM jsonb_to_recordset($1::jsonb) AS i(artifact_id bigint, type text, datasource text, key text, position int)
JOIN findings f ON f.artifact_id = i.artifact_id AND f.type = i.type AND f.datasource = i.datasource AND f.key = i.key`, document)
		if err != nil {
			return err
		}
		var (
			at  int
			id  int64
			ids = make([]int64, 0, len(input))
		)
		if _, err := pgx.ForEachRow(rows, []any{&at, &id}, func() error {
			ref := &refs[position[at]]
			ref.ID = id
			if what, ok := merged.findings[id]; ok {
				ref.Opened, ref.Changed, ref.Reopened = what.opened, what.changed, what.reopened
			}
			ids = append(ids, id)
			return nil
		}); err != nil {
			return err
		}
		if o.DeferAssessment {
			return nil
		}
		assessed, _, err = q.reassess(ctx, AssessScope{FindingIDs: ids, Cause: AssessUpload, Actor: actor}, nil)
		return err
	})
	if err != nil {
		return nil, AssessResult{}, fmt.Errorf("storing findings: %w", err)
	}
	return refs, assessed, nil
}

// ResolveFinding resolves a finding on request (the "delete" of the legacy API): the row
// stays, a finding.deleted event names the actor, and its assessments are brought to
// state "resolved". It reports whether the finding was open; ErrNotFound when it does
// not exist.
//
// A scanner that still reports the finding reopens it with its next report. Like a
// report, the call locks the artifact of the finding before it writes.
func (q Queries) ResolveFinding(ctx context.Context, id int64, actor string) (resolved bool, err error) {
	if actor == "" {
		actor = ActorSystem
	}
	err = q.atomic(ctx, func(q Queries) error {
		resolved = false
		var artifactID int64
		err := q.db.QueryRow(ctx, `SELECT artifact_id FROM findings WHERE id = $1`, id).Scan(&artifactID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := q.lockArtifacts(ctx, `SELECT $1::bigint`, artifactID); err != nil {
			return err
		}
		tag, err := q.db.Exec(ctx, `
			UPDATE findings SET resolved_at = now(), resolved_by_scan_id = NULL
			WHERE id = $1 AND resolved_at IS NULL`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		resolved = true
		if err := q.AppendEvent(ctx, Event{Kind: EventFindingDeleted, Actor: actor, ArtifactID: &artifactID, FindingID: &id}); err != nil {
			return err
		}
		if err := q.forgetReports(ctx, []int64{id}); err != nil {
			return err
		}
		_, _, err = q.reassess(ctx, AssessScope{FindingIDs: []int64{id}, Cause: AssessDelete, Actor: actor}, nil)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("resolving finding %d: %w", id, err)
	}
	return resolved, nil
}

// UploadDigest returns the digest of the artifact that stands for a usage whose content
// is not known by digest: one that only exists because findings were uploaded or
// imported for it. It is "upload:" and the SHA-256 of the identity of the resource,
// versions included, and of the tenant when that is not the empty one: without a real
// digest nothing says that two tenants mean the same content, so each has an artifact,
// and findings, of its own.
func UploadDigest(tenant string, r scan.Resource) string {
	parts := []string{
		r.ComponentName, r.ComponentVersion, r.EffectiveKind(), r.Name, r.Type, r.Version,
		scan.NormaliseExtraIdentity(r.ExtraIdentity, false),
	}
	if tenant != "" {
		parts = append([]string{tenant}, parts...)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return "upload:" + hex.EncodeToString(sum[:])
}

// UpsertUploadResource records the usage of the tenant that findings are uploaded or
// imported for (origin is OriginUpload or OriginImport) and makes sure it is linked to
// an artifact: a usage that has none, because no scan policy of the tenant ever resolved
// it, is linked to the artifact of UploadDigest. A usage that is linked keeps its
// artifact, and the digest of r is not looked at.
//
// tenant is the tenant an upload names, and the empty tenant for one that names none and
// for an import. The artifact a usage is linked to by a scan policy is shared with the
// usages of other tenants (ArtifactTenants says with which): findings stored for it
// concern all of them.
func (q Queries) UpsertUploadResource(ctx context.Context, tenant string, r scan.Resource, origin string) (ResourceRef, error) {
	if origin != OriginUpload && origin != OriginImport {
		return ResourceRef{}, fmt.Errorf("upserting resource %q: origin %q is not an upload or an import", r.Name, origin)
	}
	r.Digest = ""
	var ref ResourceRef
	err := q.atomic(ctx, func(q Queries) error {
		var err error
		if ref, err = q.UpsertResource(ctx, tenant, r, origin, nil, nil); err != nil || ref.ArtifactID != nil {
			return err
		}
		artifactID, changed, err := q.LinkArtifact(ctx, ref.ID, UploadDigest(tenant, r), "")
		if err != nil {
			return err
		}
		ref.ArtifactID, ref.ArtifactChanged = &artifactID, changed
		return nil
	})
	return ref, err
}

// Assessment is the effective state of a finding in one usage, as it is listed.
type Assessment struct {
	ResourceID int64
	// Tenant is the tenant of the usage.
	Tenant string
	// Resource is the identity of the usage, with the digest of its artifact.
	Resource scan.Resource
	Finding  Finding

	// State is AssessmentOpen or AssessmentResolved.
	State string
	// Severity is the categorisation of the finding as its source reports it, under
	// TriagePolicy.
	Severity      string
	SeverityValue int
	// EffectiveSeverity is the categorisation that counts, after rescorings and accepted
	// external assessments. An effective value of 0 means that nothing is to be done.
	EffectiveSeverity string
	EffectiveValue    int
	// RescoringID is the rescoring that decided, empty when none applies.
	RescoringID string
	// Justification is why the finding does not affect the usage, as the rescoring that
	// decided says it; empty when none decided or it gives none.
	Justification triage.Justification
	DiscoveredAt  time.Time
	// DueDate is nil when there is no deadline.
	DueDate *time.Time
	// TriagePolicy is the hash of the policy the assessment was made under. For an open
	// assessment that is the policy in force (once its activation has finished); one in
	// state AssessmentResolved keeps the hash it had when it was last open.
	TriagePolicy string
	// ExternalApplied says that the effective state comes from External.
	ExternalApplied bool
	// External is what the source of the finding says about it, nil when it says nothing.
	External *ExternalAssessment
	// UpdatedAt is when the assessment last changed.
	UpdatedAt time.Time
}

// AssessmentFilter selects assessments. An empty field does not restrict.
type AssessmentFilter struct {
	// Visible restricts the list to usages of the tenants; the zero value sees nothing.
	Visible Tenants
	// Tenant selects the assessments of the usages of exactly this tenant, as far as
	// visible; nil does not restrict, a pointer to "" selects the empty tenant.
	Tenant *string
	// ResourceIDs selects the assessments of these usages; nil does not restrict, an
	// empty list selects nothing.
	ResourceIDs []int64
	// PolicyID selects the assessments of the usages a scan policy selects at present:
	// those it references now, in every mode of the list (a reference that ended
	// selects nothing, whatever IncludeResolved says).
	PolicyID string
	// FindingIDs selects the assessments of these findings.
	FindingIDs  []int64
	Types       []scan.FindingType
	Datasources []string
	// MinEffectiveValue selects assessments whose effective value is at least this.
	MinEffectiveValue int
	// DueBefore selects assessments that are due before that day.
	DueBefore time.Time
	// IncludeResolved also lists assessments in state AssessmentResolved.
	IncludeResolved bool
}

// conditions adds what the filter says about the assessments table a.
//
// Which tenants are visible, and which tenant is asked for, is a question about the
// usage of each assessment: one probe of the usage per assessment the statement looks
// at. A list by scan policy looks at about twice the assessments it returns, and it
// need not ask the question of any of them: a policy selects usages of its own tenant
// only. That is enforced where references are written and nowhere else has to hold it
// up: [Queries.SetPolicyResources] is the one writer of references and refuses a usage
// of another tenant with [ErrOtherTenant]; the tenant of a policy never changes
// ([Queries.PutPolicy], [ErrTenantConflict], also for a deleted policy), and neither
// does the tenant of a usage, which is part of what a usage is identified by
// ([Queries.UpsertResource]). So with PolicyID the question is asked once, of the
// policy: its tenant is visible and is the one asked for, or the list is empty. The
// answer is the same as that of the probe per usage for every combination of the
// fields, because every usage the policy condition lets through has the tenant of the
// policy; a policy that does not exist, and a deleted one, references nothing either
// way. Without PolicyID nothing says whose the usages are, and each is probed.
func (f *AssessmentFilter) conditions(c *conditions) {
	switch {
	case f.Visible.all && f.Tenant == nil:
	case f.PolicyID != "":
		policy := "vp.id = " + c.arg(f.PolicyID)
		if !f.Visible.all {
			policy += " AND vp.tenant = ANY(" + c.arg(f.Visible.arg()) + "::text[])"
		}
		if f.Tenant != nil {
			policy += " AND vp.tenant = " + c.arg(*f.Tenant)
		}
		// Nothing of the assessment is named: the statement evaluates it once.
		c.sql = append(c.sql, "EXISTS (SELECT 1 FROM scan_policies vp WHERE "+policy+")")
	default:
		// One probe of the usage for both conditions.
		usage := "vr.id = a.resource_id"
		if !f.Visible.all {
			usage += " AND vr.tenant = ANY(" + c.arg(f.Visible.arg()) + "::text[])"
		}
		if f.Tenant != nil {
			usage += " AND vr.tenant = " + c.arg(*f.Tenant)
		}
		c.sql = append(c.sql, "EXISTS (SELECT 1 FROM resources vr WHERE "+usage+")")
	}
	if f.ResourceIDs != nil {
		c.add("a.resource_id = ANY(?::bigint[])", f.ResourceIDs)
	}
	if f.PolicyID != "" {
		c.add("a.resource_id IN (SELECT pr.resource_id FROM policy_resources pr WHERE pr.policy_id = ? AND pr.ended_at IS NULL)", f.PolicyID)
	}
	if f.FindingIDs != nil {
		c.add("a.finding_id = ANY(?::bigint[])", f.FindingIDs)
	}
	if len(f.Types) > 0 {
		c.add("a.type = ANY(?::text[])", f.Types)
	}
	if len(f.Datasources) > 0 {
		c.add("a.datasource = ANY(?::text[])", f.Datasources)
	}
}

// assessmentSelect lists the columns of an Assessment from the tables pg (the page: the
// assessment values), r, ar (resource and its artifact), f, fs (finding and scan
// state) and x (the external assessment). The rows are scanned with scanAssessment and
// completed, a page at a time, with Queries.listed.
const assessmentSelect = `SELECT pg.resource_id, r.tenant, r.component_name, r.component_version, r.kind, r.name, r.type, r.version, r.extra_identity,
	COALESCE(ar.digest, ''), ` + listedFindingColumns + `,
	pg.state, pg.severity, pg.severity_value, pg.effective_severity, pg.effective_value, COALESCE(pg.rescoring_id::text, ''),
	COALESCE((SELECT rs.justification FROM rescorings rs WHERE rs.id = pg.rescoring_id), ''),
	pg.discovered_at, pg.due_date, pg.triage_policy, pg.external_applied, pg.updated_at,
	x.status IS NOT NULL, COALESCE(x.status, ''), COALESCE(x.comment, ''), COALESCE(x.automated, false), x.source_updated_at,
	COALESCE(x.observed_at, 'epoch'::timestamptz), COALESCE(x.raw, '{}'::jsonb)`

const assessmentJoins = `
	JOIN resources r ON r.id = pg.resource_id
	LEFT JOIN artifacts ar ON ar.id = r.artifact_id
	JOIN findings f ON f.id = pg.finding_id
	LEFT JOIN artifact_scans fs ON fs.artifact_id = f.artifact_id AND fs.scanner = f.datasource`

// listedAssessment is an assessment as a list statement returns it: the data of its
// finding is the part that is stored with the finding, and advisory names the row that
// holds the rest, nil for a finding without advisory.
type listedAssessment struct {
	Assessment

	advisory *int64
}

func scanAssessment(row pgx.Row) (listedAssessment, error) {
	var (
		a             listedAssessment
		extraIdentity []byte
		hasExternal   bool
		external      ExternalAssessment
	)
	targets := []any{
		&a.ResourceID, &a.Tenant, &a.Resource.ComponentName, &a.Resource.ComponentVersion, &a.Resource.Kind, &a.Resource.Name,
		&a.Resource.Type, &a.Resource.Version, &extraIdentity, &a.Resource.Digest,
	}
	targets = append(targets, findingTargets(&a.Finding, &a.advisory)...)
	targets = append(targets,
		&a.State, &a.Severity, &a.SeverityValue, &a.EffectiveSeverity, &a.EffectiveValue, &a.RescoringID, &a.Justification,
		&a.DiscoveredAt, &a.DueDate, &a.TriagePolicy, &a.ExternalApplied, &a.UpdatedAt,
		&hasExternal, &external.Status, &external.Comment, &external.Automated, &external.SourceUpdatedAt,
		&external.ObservedAt, (*[]byte)(&external.Raw))
	if err := row.Scan(targets...); err != nil {
		return listedAssessment{}, err
	}
	if err := json.Unmarshal(extraIdentity, &a.Resource.ExtraIdentity); err != nil {
		return listedAssessment{}, fmt.Errorf("resource %d: extra identity: %w", a.ResourceID, err)
	}
	if len(a.Resource.ExtraIdentity) == 0 {
		a.Resource.ExtraIdentity = nil
	}
	if hasExternal {
		external.Source = a.Finding.Datasource
		a.External = &external
	}
	return a, nil
}

// listed returns the assessments of a page with the data of their findings in one
// piece: the advisories the page references are fetched once each (Queries.advisoryData:
// from the cache of the store, and from the database what the cache does not hold) and
// put together with what is stored with each finding.
func (q Queries) listed(ctx context.Context, page []listedAssessment) ([]Assessment, error) {
	var ids []int64
	for i := range page {
		if ref := page[i].advisory; ref != nil {
			ids = append(ids, *ref)
		}
	}
	slices.Sort(ids)
	advisories, err := q.advisoryData(ctx, slices.Compact(ids))
	if err != nil {
		return nil, err
	}
	assessments := make([]Assessment, len(page))
	for i := range page {
		assessments[i] = page[i].Assessment
		if ref := page[i].advisory; ref != nil {
			assessments[i].Finding.Data = assembleSharedData(assessments[i].Finding.Data, advisories[*ref])
		}
	}
	return assessments, nil
}

const pageAssessments = "assessments"

// assessmentOrder is the order of ListAssessments, as the expressions of the index
// assessments_page_idx: one ascending key.
const assessmentOrder = `COALESCE(a.due_date, 'infinity'::date), -a.effective_value, a.resource_id, a.finding_id`

// ListAssessments returns one page of the assessments matching the filter: what is due
// first comes first (assessments without deadline last), then the higher effective
// value, then resource id and finding id.
//
// The statement is planned for the values of each call (it is never run from a plan made
// for other values), because the best way to it depends on them: a policy that selects
// much of the inventory is served by walking the order, a few resources by fetching
// their assessments and sorting.
func (q Queries) ListAssessments(ctx context.Context, f AssessmentFilter, page Page) ([]Assessment, string, error) {
	var c conditions
	if !f.IncludeResolved {
		c.sql = append(c.sql, "a.state = 'open'")
	}
	f.conditions(&c)
	if f.MinEffectiveValue > 0 {
		c.add("a.effective_value >= ?", f.MinEffectiveValue)
	}
	if !f.DueBefore.IsZero() {
		c.add("COALESCE(a.due_date, 'infinity'::date) < ?::date", dateOf(f.DueBefore))
	}
	if token, err := parsePageToken(pageAssessments, page.Token, 4); err != nil {
		return nil, "", err
	} else if token != nil {
		due := pgtype.Date{InfinityModifier: pgtype.Infinity, Valid: true}
		if token[0] != "" {
			day, err := time.Parse(time.DateOnly, token[0])
			if err != nil {
				return nil, "", ErrInvalidPageToken
			}
			due = pgtype.Date{Time: day, Valid: true}
		}
		value, err := parseTokenInt(token[1])
		if err != nil {
			return nil, "", err
		}
		resourceID, err := parseTokenInt(token[2])
		if err != nil {
			return nil, "", err
		}
		findingID, err := parseTokenInt(token[3])
		if err != nil {
			return nil, "", err
		}
		c.sql = append(c.sql, "("+assessmentOrder+") > ("+c.arg(due)+"::date, "+c.arg(-value)+"::int, "+
			c.arg(resourceID)+"::bigint, "+c.arg(findingID)+"::bigint)")
	}
	limit := page.limit()
	args := append([]any{pgx.QueryExecModeCacheDescribe}, c.args...)
	rows, err := q.db.Query(ctx, `
WITH pg AS (
	SELECT a.resource_id, a.finding_id, a.state, a.severity, a.severity_value, a.effective_severity, a.effective_value,
	       a.rescoring_id, a.discovered_at, a.due_date, a.triage_policy, a.external_applied, a.updated_at
	FROM assessments a`+c.where()+`
	ORDER BY `+assessmentOrder+`
	LIMIT `+strconv.Itoa(limit+1)+`
)
`+assessmentSelect+`
FROM pg`+assessmentJoins+`
LEFT JOIN external_assessments x ON x.finding_id = f.id AND x.source = f.datasource
ORDER BY COALESCE(pg.due_date, 'infinity'::date), -pg.effective_value, pg.resource_id, pg.finding_id`, args...)
	read, err := collect(rows, err, scanAssessment)
	if err != nil {
		return nil, "", fmt.Errorf("listing assessments: %w", err)
	}
	more := len(read) > limit
	if more {
		read = read[:limit]
	}
	assessments, err := q.listed(ctx, read)
	if err != nil {
		return nil, "", fmt.Errorf("listing assessments: %w", err)
	}
	next := ""
	if more {
		last := &assessments[limit-1]
		due := ""
		if last.DueDate != nil {
			due = last.DueDate.Format(time.DateOnly)
		}
		next = pageToken(pageAssessments, due, strconv.Itoa(last.EffectiveValue),
			strconv.FormatInt(last.ResourceID, 10), strconv.FormatInt(last.Finding.ID, 10))
	}
	return assessments, next, nil
}

const pageAssessmentsAsOf = "assessments-as-of"

// ListAssessmentsAsOf returns one page of the assessments matching the filter as they
// were at the instant asOf, ordered by resource id and finding id.
//
// The state of a pair then is what its last assessment.changed event at or before asOf
// says; a pair without such an event was not assessed yet and is left out. What the
// source of the finding said then comes from its last external_assessment.changed
// event. The data of the finding is the present one. History that retention dropped
// (DropExpiredPartitions) cannot be read back: a pair whose last change lies in a
// dropped month is left out.
func (q Queries) ListAssessmentsAsOf(ctx context.Context, f AssessmentFilter, asOf time.Time, page Page) ([]Assessment, string, error) {
	var c conditions
	at := c.arg(asOf)
	f.conditions(&c)
	if token, err := parsePageToken(pageAssessmentsAsOf, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		resourceID, err := parseTokenInt(token[0])
		if err != nil {
			return nil, "", err
		}
		findingID, err := parseTokenInt(token[1])
		if err != nil {
			return nil, "", err
		}
		c.sql = append(c.sql, "(a.resource_id, a.finding_id) > ("+c.arg(resourceID)+"::bigint, "+c.arg(findingID)+"::bigint)")
	}
	var then conditions
	then.args = c.args
	if !f.IncludeResolved {
		then.sql = append(then.sql, "s.state = 'open'")
	}
	if f.MinEffectiveValue > 0 {
		then.add("s.effective_value >= ?", f.MinEffectiveValue)
	}
	if !f.DueBefore.IsZero() {
		then.add("s.due_date < ?::date", dateOf(f.DueBefore))
	}
	limit := page.limit()
	args := append([]any{pgx.QueryExecModeCacheDescribe}, then.args...)
	rows, err := q.db.Query(ctx, `
WITH pg AS (
	SELECT s.resource_id, s.finding_id, s.state, s.severity, s.severity_value, s.effective_severity, s.effective_value,
	       s.rescoring_id, s.discovered_at, s.due_date, s.triage_policy, s.external_applied, s.updated_at
	FROM (
		SELECT a.resource_id, a.finding_id, ev.data->>'state' AS state, ev.data->>'severity' AS severity,
		       COALESCE((ev.data->>'severity_value')::int, 0) AS severity_value,
		       ev.data->>'effective_severity' AS effective_severity, (ev.data->>'effective_value')::int AS effective_value,
		       (ev.data->>'rescoring_id')::uuid AS rescoring_id,
		       COALESCE((ev.data->>'discovered_at')::date, a.discovered_at) AS discovered_at,
		       (ev.data->>'due_date')::date AS due_date, ev.data->>'triage_policy' AS triage_policy,
		       COALESCE((ev.data->>'external_applied')::boolean, false) AS external_applied, ev.at AS updated_at
		FROM assessments a
		CROSS JOIN LATERAL (
			SELECT e.data, e.at FROM events e
			WHERE e.kind = '`+EventAssessmentChanged+`' AND e.resource_id = a.resource_id AND e.finding_id = a.finding_id AND e.at <= `+at+`
			ORDER BY e.at DESC, e.id DESC LIMIT 1
		) ev`+c.where()+`
	) s`+then.where()+`
	ORDER BY s.resource_id, s.finding_id
	LIMIT `+strconv.Itoa(limit+1)+`
)
`+assessmentSelect+`
FROM pg`+assessmentJoins+`
LEFT JOIN LATERAL (
	SELECT e.data->>'status' AS status, e.data->>'comment' AS comment, (e.data->>'automated')::boolean AS automated,
	       (e.data->>'source_updated_at')::timestamptz AS source_updated_at, e.at AS observed_at, NULL::jsonb AS raw
	FROM events e
	WHERE e.kind = '`+EventExternalAssessmentChanged+`' AND e.finding_id = f.id AND e.at <= `+at+`
	ORDER BY e.at DESC, e.id DESC LIMIT 1
) x ON true
ORDER BY pg.resource_id, pg.finding_id`, args...)
	read, err := collect(rows, err, scanAssessment)
	if err != nil {
		return nil, "", fmt.Errorf("listing assessments as of %s: %w", asOf.UTC().Format(time.RFC3339), err)
	}
	more := len(read) > limit
	if more {
		read = read[:limit]
	}
	assessments, err := q.listed(ctx, read)
	if err != nil {
		return nil, "", fmt.Errorf("listing assessments as of %s: %w", asOf.UTC().Format(time.RFC3339), err)
	}
	for i := range assessments {
		// A finding that was resolved later was not resolved then.
		if resolved := assessments[i].Finding.ResolvedAt; resolved != nil && resolved.After(asOf) {
			assessments[i].Finding.ResolvedAt = nil
		}
	}
	next := ""
	if more {
		last := &assessments[limit-1]
		next = pageToken(pageAssessmentsAsOf, strconv.FormatInt(last.ResourceID, 10), strconv.FormatInt(last.Finding.ID, 10))
	}
	return assessments, next, nil
}

// SummaryRow counts the open assessments of one usage for one finding type and
// datasource. The store keeps these counts with the assessments (resource_summaries):
// whatever writes assessments brings them up to date in the same transaction, and
// reading them adds nothing up.
type SummaryRow struct {
	ResourceID int64
	Type       scan.FindingType
	Datasource string
	// Findings is the number of open assessments, those with an effective value of 0
	// included.
	Findings int
	// Open is the number of them something is to be done about: effective value above 0.
	Open int
	// WorstSeverity and WorstValue are the effective categorisation with the highest
	// value among them; of several with that value the one whose id sorts first.
	WorstSeverity string
	WorstValue    int
	// EarliestDue is the earliest due date among them, nil when none has one.
	EarliestDue *time.Time
}

// SummaryTotals sums up SummaryRows.
type SummaryTotals struct {
	Open          int
	WorstSeverity string
	WorstValue    int
	EarliestDue   *time.Time
}

// SumUp returns the totals of summary rows: the open findings, the worst effective
// categorisation (of several with the same value the first in the order of the rows)
// and the earliest due date. The worst severity is empty when there are no rows.
func SumUp(rows []SummaryRow) SummaryTotals {
	var totals SummaryTotals
	for i := range rows {
		row := &rows[i]
		totals.Open += row.Open
		if totals.WorstSeverity == "" || row.WorstValue > totals.WorstValue {
			totals.WorstSeverity, totals.WorstValue = row.WorstSeverity, row.WorstValue
		}
		if row.EarliestDue != nil && (totals.EarliestDue == nil || row.EarliestDue.Before(*totals.EarliestDue)) {
			totals.EarliestDue = row.EarliestDue
		}
	}
	return totals
}

// SummaryRows returns the summary of the open assessments of the given usages, ordered
// by resource id, finding type and datasource. A usage without open assessment has no
// row.
func (q Queries) SummaryRows(ctx context.Context, resourceIDs []int64) ([]SummaryRow, error) {
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	rows, err := q.summaryRows(ctx, `s.resource_id = ANY($1::bigint[])`, resourceIDs)
	if err != nil {
		return nil, fmt.Errorf("reading the summaries of resources: %w", err)
	}
	return rows, nil
}

// PolicyUsage is one usage a scan policy selects, with what a summary counts about it.
//
// The summary of the policy is marked out of date whenever one of these values changes
// (see MarkDirty), with one exception: a task that moves between pending and running,
// because it is claimed, released or waits for its scanner, marks nothing. A summary is
// therefore exact about the scans, about the tasks that failed and about the tasks that
// are open (TasksPending and TasksRunning together). How the open tasks split up, and
// which is the oldest pending one, it shows as of the last change that marked it; both
// are right again when the task ends.
//
// A summary counts resources, not scans or tasks: Scanned, Pending and Failed say
// whether a usage counts, and each is exact in the sense above.
type PolicyUsage struct {
	ResourceID       int64
	ComponentName    string
	ComponentVersion string
	// ArtifactID is nil while the digest of the resource is unknown.
	ArtifactID *int64
	LastSeenAt time.Time
	// ScansSucceeded, ScansFailed and ScansSkipped count the scanners by the outcome of
	// their last scan of the artifact.
	ScansSucceeded int
	ScansFailed    int
	ScansSkipped   int
	// LastScanAt is when a scanner last finished a scan of the artifact, nil when none did.
	LastScanAt *time.Time
	// TasksPending, TasksRunning (running or waiting for a scanner) and TasksFailed
	// count the scan tasks of the artifact and the task resolving the resource. A task
	// that writes decisions back to a source is no scan of the resource and does not
	// count.
	TasksPending int
	TasksRunning int
	TasksFailed  int
	// OldestPendingAt is when the oldest pending task was enqueued, nil without one.
	OldestPendingAt *time.Time
}

// Scanned reports whether the usage counts as scanned in the summary of its policy: at
// least one scanner's last scan of its artifact succeeded.
func (u PolicyUsage) Scanned() bool {
	return u.ScansSucceeded > 0
}

// Pending reports whether the usage counts as pending in the summary of its policy: a
// task of its artifact, or the task resolving it, is pending, running or waiting for
// its scanner.
func (u PolicyUsage) Pending() bool {
	return u.TasksPending+u.TasksRunning > 0
}

// Failed reports whether the usage counts as failed in the summary of its policy: a
// task of its artifact, or the task resolving it, has failed.
func (u PolicyUsage) Failed() bool {
	return u.TasksFailed > 0
}

// PolicySummaryData is what the summary of a scan policy is computed from, and what
// decides with it whether the policy gets a new revision.
type PolicySummaryData struct {
	// Usages are the resources the policy selects at present, ordered by id.
	Usages []PolicyUsage
	// Findings summarise their open assessments (see SummaryRows).
	Findings []SummaryRow
	// Resources is the digest of the revisions of the usages (ResourcesDigest), made of
	// the same read: it changes when something changed that a reader of a usage and
	// its findings can see, also where every count of the summary stays as it is.
	// SaveSummary takes it with the summary that is computed from this data.
	Resources []byte
}
