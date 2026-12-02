package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
)

// Keys of the settings table.
const (
	// SettingActiveTriagePolicy holds {"hash": <hash of the triage policy in force>}.
	SettingActiveTriagePolicy = "active_triage_policy"
	// settingScannerPrefix precedes a scanner name: the record of that scanner.
	settingScannerPrefix = "scanner/"
	// settingScannerDeclarations holds {"revision": <n>}: how often what a scanner
	// declares to scan was recorded for the first time or changed
	// (RecordScannerDeclaration). There is none before the first time.
	settingScannerDeclarations = "scanner_declarations"
)

// GetSetting returns the JSON value stored under key; ok is false when there is none.
func (q Queries) GetSetting(ctx context.Context, key string) (value jsontext.Value, ok bool, err error) {
	err = q.db.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan((*[]byte)(&value))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading setting %q: %w", key, err)
	}
	return value, true, nil
}

// PutSetting stores a JSON value under key, replacing what is there.
func (q Queries) PutSetting(ctx context.Context, key string, value jsontext.Value) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, key, []byte(value))
	if err != nil {
		return fmt.Errorf("storing setting %q: %w", key, err)
	}
	return nil
}

// ScannerState is what the processes of the service have recorded about a scanner.
type ScannerState struct {
	// DBUpdatedAt is the newest vulnerability database a re-match wave was started for,
	// nil before the first.
	DBUpdatedAt *time.Time
	// Cursor is the position in the scanner's change feed, empty before the first poll.
	Cursor string
	// CursorCheckedAt is when the change feed was last read: when SetScannerCursor was
	// last called for the scanner, whatever became of the cursor. Nil before the first.
	CursorCheckedAt *time.Time
	// Declared is what the scanner declared when a process of the service last asked
	// it for its capabilities and got an answer (RecordScannerDeclaration). Nil when
	// no process ever did.
	Declared *ScannerDeclaration
}

// ScannerDeclaration is the part of the capabilities of a scanner that says what it is:
// what does not change while the scanner is merely unreachable. The state of its
// vulnerability database is not part of it.
//
// It is kept for all processes of the service and beyond the life of each. A process
// that starts while the scanner is down can still say what the findings stored for the
// scanner are findings of, and still plans the scans of the scanner: which scanner is
// asked about which resource is decided from this record (ScannerDeclarations), so
// that every process decides the same, whichever of them the scanner answered last.
type ScannerDeclaration struct {
	// Version is the version the scanner declared.
	Version string
	// FindingTypes are the finding types the scanner reports.
	FindingTypes []scan.FindingType
	// ResourceTypes are the resource types the scanner scans; empty means any.
	ResourceTypes []string
	// TargetKinds are the kinds of input the scanner accepts; empty means any.
	TargetKinds []scan.TargetKind
	// Writeback says that the scanner declared that it writes assessments back to its
	// source (scan.Capabilities.Writeback). Whether decisions are written through it is
	// another matter: that also takes the configuration of the service and the triage
	// policy in force (SetScannerWriteback).
	Writeback bool
}

// GetScannerState returns the record of a scanner, the zero value when there is none.
func (q Queries) GetScannerState(ctx context.Context, scanner string) (ScannerState, error) {
	var (
		state                                    ScannerState
		declared, writeback                      bool
		version                                  string
		findingTypes, resourceTypes, targetKinds []string
	)
	err := q.db.QueryRow(ctx, `
		SELECT (s.value->>'db_updated_at')::timestamptz, COALESCE(s.value->>'cursor', ''), (s.value->>'cursor_checked_at')::timestamptz,
		       d.value IS NOT NULL, COALESCE(d.value->>'version', ''),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'finding_types', '[]'))),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'resource_types', '[]'))),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'target_kinds', '[]'))),
		       COALESCE((d.value->>'writeback')::boolean, false)
		FROM settings s, LATERAL (SELECT NULLIF(s.value->'declared', 'null'::jsonb) AS value) d
		WHERE s.key = $1`, settingScannerPrefix+scanner).
		Scan(&state.DBUpdatedAt, &state.Cursor, &state.CursorCheckedAt, &declared, &version, &findingTypes, &resourceTypes, &targetKinds, &writeback)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScannerState{}, nil
	}
	if err != nil {
		return ScannerState{}, fmt.Errorf("reading the state of scanner %q: %w", scanner, err)
	}
	if declared {
		state.Declared = &ScannerDeclaration{Version: version, ResourceTypes: resourceTypes, Writeback: writeback}
		for _, findingType := range findingTypes {
			state.Declared.FindingTypes = append(state.Declared.FindingTypes, scan.FindingType(findingType))
		}
		for _, kind := range targetKinds {
			state.Declared.TargetKinds = append(state.Declared.TargetKinds, scan.TargetKind(kind))
		}
	}
	return state, nil
}

// declaredValue is the WITH clause that builds the declaration of a scanner as it is
// kept in the record of the scanner, from the parameters $2 (version), $3 (finding
// types), $4 (resource types), $5 (target kinds) and $6 (writes assessments back). The
// member writeback is there only for a scanner that declares it: the record of every
// other scanner is what it was before there was write-back.
const declaredValue = `
WITH d AS (
	SELECT jsonb_build_object('version', $2::text, 'finding_types', to_jsonb($3::text[]),
		'resource_types', to_jsonb($4::text[]), 'target_kinds', to_jsonb($5::text[]))
		|| CASE WHEN $6::boolean THEN jsonb_build_object('writeback', true) ELSE '{}'::jsonb END AS value
)`

// declarationsRevision is the SQL of the revision of the scanner declarations: 0 before
// the first declaration was recorded.
const declarationsRevision = `COALESCE((SELECT (r.value->>'revision')::bigint FROM settings r WHERE r.key = '` +
	settingScannerDeclarations + `'), 0)`

// sortedTexts is the SQL of the texts of a JSON array as a sorted array without
// duplicates: what two lists that mean the same in any order are equal by.
func sortedTexts(array string) string {
	return `ARRAY(SELECT DISTINCT e FROM jsonb_array_elements_text(COALESCE(` + array + `, '[]'::jsonb)) AS e ORDER BY e)`
}

// sameTexts is the SQL that says whether a member of two declarations lists the same
// texts.
func sameTexts(member string) string {
	return sortedTexts("old.value->'"+member+"'") + ` = ` + sortedTexts("d.value->'"+member+"'")
}

var (
	// declarationRecorded says whether the record of a scanner ($1) holds exactly the
	// declaration of the parameters already.
	declarationRecorded = declaredValue + `
SELECT COALESCE((SELECT s.value->'declared' = d.value FROM settings s WHERE s.key = $1), false) FROM d`

	// recordDeclaration writes the declaration of the parameters into the record of a
	// scanner ($1) unless the record holds it, and says whether it wrote and whether
	// the declaration it replaced said the same about what the scanner scans: the same
	// finding types, resource types and target kinds, in whatever order.
	recordDeclaration = declaredValue + `, old AS MATERIALIZED (
	SELECT NULLIF(s.value->'declared', 'null'::jsonb) AS value FROM settings s WHERE s.key = $1
), written AS (
	INSERT INTO settings AS s (key, value) SELECT $1::text, jsonb_build_object('declared', d.value) FROM d
	ON CONFLICT (key) DO UPDATE
		SET value = s.value || EXCLUDED.value, updated_at = now()
		WHERE s.value->'declared' IS DISTINCT FROM EXCLUDED.value->'declared'
	RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM written),
       EXISTS (SELECT 1 FROM old WHERE old.value IS NOT NULL
           AND ` + sameTexts("finding_types") + `
           AND ` + sameTexts("resource_types") + `
           AND ` + sameTexts("target_kinds") + `)
FROM d`
)

// RecordScannerDeclaration records what a scanner declared when it was asked for its
// capabilities (ScannerState.Declared: the version, the finding types, the resource
// types, the target kinds and whether it writes assessments back), replacing what was
// recorded before. Every process that asks scanners calls it with every answer. An
// answer that says what the record holds, which nearly every answer does, costs one
// read and writes nothing.
//
// It reports whether the declaration is news about what the scanner scans: nothing was
// recorded for the scanner before, or the finding types, the resource types or the
// target kinds are other ones than those recorded (their order does not matter, and
// neither another version nor another answer about writing back is news). That is true
// for exactly one caller per change, also when several processes get the same answer
// at once.
//
// Such news changes which scans the scan policies need: a policy that names no
// scanners is planned with every scanner that scans its resources. With the news, in
// the same transaction, the revision of the scanner declarations is counted up
// (ScannerDeclarations) and every scan policy that is not deleted becomes due for
// expansion at once, so that none waits for its interval. The policies are not spread
// over time: what they wait for is there now, and how many of them are expanded at a
// time is what the expansion workers of the schedulers are for. A policy that was due
// before keeps its place in front of them. An expansion that is running at that moment
// planned without the news; it stays due when it ends (FinishExpansion).
//
// The method exists on the store alone: the transaction that records news takes the
// lock of the scanner declarations first, before any policy (see the package
// documentation on locks), which a caller's transaction could not promise.
func (s *Store) RecordScannerDeclaration(ctx context.Context, scanner string, declared scan.Capabilities) (news bool, err error) {
	findingTypes := make([]string, 0, len(declared.FindingTypes))
	for _, findingType := range declared.FindingTypes {
		findingTypes = append(findingTypes, string(findingType))
	}
	targetKinds := make([]string, 0, len(declared.TargetKinds))
	for _, kind := range declared.TargetKinds {
		targetKinds = append(targetKinds, string(kind))
	}
	resourceTypes := declared.ResourceTypes
	if resourceTypes == nil {
		resourceTypes = []string{}
	}
	args := []any{settingScannerPrefix + scanner, declared.Version, findingTypes, resourceTypes, targetKinds, declared.Writeback}

	var recorded bool
	if err := s.db.QueryRow(ctx, declarationRecorded, args...).Scan(&recorded); err != nil {
		return false, fmt.Errorf("recording what scanner %q declared: %w", scanner, err)
	}
	if recorded {
		return false, nil
	}

	err = s.transact(ctx, func(q Queries) error {
		// The function runs again when the transaction was the victim of a deadlock.
		news = false
		// One declaration is recorded at a time, and none while an expansion records its
		// end. The lock is a statement of its own: the statements after it see what
		// those it waited for have committed.
		if _, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockDeclarations); err != nil {
			return err
		}
		var written, sameScans bool
		if err := q.db.QueryRow(ctx, recordDeclaration, args...).Scan(&written, &sameScans); err != nil {
			return err
		}
		if !written || sameScans {
			return nil
		}
		_, err := q.db.Exec(ctx, `
INSERT INTO settings AS s (key, value) VALUES ($1, jsonb_build_object('revision', 1))
ON CONFLICT (key) DO UPDATE
	SET value = jsonb_build_object('revision', COALESCE((s.value->>'revision')::bigint, 0) + 1), updated_at = now()`,
			settingScannerDeclarations)
		if err != nil {
			return err
		}
		// A policy that is due already keeps the time it has been due since: it is
		// claimed before those that become due now.
		if _, err := q.db.Exec(ctx, `UPDATE scan_policies SET next_expand_at = now() WHERE deleted_at IS NULL AND next_expand_at > now()`); err != nil {
			return err
		}
		news = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("recording what scanner %q declared: %w", scanner, err)
	}
	return news, nil
}

// ScannerDeclarations returns what the named scanners declared last, to whichever
// process of the service (RecordScannerDeclaration), and the revision of the scanner
// declarations. A scanner nothing is recorded for is not in the result. Of the
// capabilities only what a declaration holds is set: the version, the finding types,
// the resource types, the target kinds and whether the scanner writes assessments back.
//
// The revision counts how often a declaration was news about what a scanner scans: it
// is 0 before the first declaration was recorded, and both are read at one moment.
// Whoever plans tasks from the declarations reads them here first and says which
// revision it planned with when it records the result (FinishExpansion,
// HoldScannerDeclarations): what was planned without a declaration that came in
// meanwhile is then planned again.
func (q Queries) ScannerDeclarations(ctx context.Context, scanners []string) (declared map[string]scan.Capabilities, revision int64, err error) {
	keys := make([]string, 0, len(scanners))
	for _, scanner := range scanners {
		keys = append(keys, settingScannerPrefix+scanner)
	}
	rows, err := q.db.Query(ctx, `
SELECT `+declarationsRevision+`, COALESCE(s.key, ''), COALESCE(d.value->>'version', ''),
       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'finding_types', '[]'))),
       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'resource_types', '[]'))),
       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'target_kinds', '[]'))),
       COALESCE((d.value->>'writeback')::boolean, false)
FROM (SELECT 1) one
LEFT JOIN settings s ON s.key = ANY($1::text[]) AND NULLIF(s.value->'declared', 'null'::jsonb) IS NOT NULL
LEFT JOIN LATERAL (SELECT s.value->'declared' AS value) d ON true`, keys)
	if err != nil {
		return nil, 0, fmt.Errorf("reading what the scanners declared: %w", err)
	}
	declared = make(map[string]scan.Capabilities, len(scanners))
	var (
		key, version                             string
		findingTypes, resourceTypes, targetKinds []string
		writeback                                bool
	)
	_, err = pgx.ForEachRow(rows, []any{&revision, &key, &version, &findingTypes, &resourceTypes, &targetKinds, &writeback}, func() error {
		if key == "" {
			// The row that carries the revision when nothing is recorded for any of them.
			return nil
		}
		capabilities := scan.Capabilities{Version: version, Writeback: writeback}
		for _, findingType := range findingTypes {
			capabilities.FindingTypes = append(capabilities.FindingTypes, scan.FindingType(findingType))
		}
		capabilities.ResourceTypes = append(capabilities.ResourceTypes, resourceTypes...)
		for _, kind := range targetKinds {
			capabilities.TargetKinds = append(capabilities.TargetKinds, scan.TargetKind(kind))
		}
		declared[strings.TrimPrefix(key, settingScannerPrefix)] = capabilities
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("reading what the scanners declared: %w", err)
	}
	return declared, revision, nil
}

// HoldScannerDeclarations reports whether the scanner declarations are at the given
// revision (the one ScannerDeclarations returned), and keeps them at the revision they
// have until the transaction ends: a declaration that is news waits for it.
//
// It is the first statement of a transaction that enqueues tasks it planned from the
// declarations and has no expansion to end (FinishExpansion does the same for one). At
// another revision the caller plans again and tries anew. When the declarations are
// held, a declaration that comes in is recorded after the transaction, and the
// expansions it makes due see what the transaction wrote. Outside a transaction
// nothing is held, and the answer is that of the moment.
func (q Queries) HoldScannerDeclarations(ctx context.Context, revision int64) (held bool, err error) {
	// Two statements: the second reads what those the lock waited for have committed.
	if _, err := q.db.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, lockDeclarations); err != nil {
		return false, fmt.Errorf("holding the scanner declarations: %w", err)
	}
	if err := q.db.QueryRow(ctx, `SELECT `+declarationsRevision+` = $1`, revision).Scan(&held); err != nil {
		return false, fmt.Errorf("holding the scanner declarations: %w", err)
	}
	return held, nil
}

// AdvanceScannerDB records that the scanner's vulnerability database was updated at
// dbUpdatedAt and reports whether that is news: true for exactly one caller per newer
// time, also when several processes notice it at once. That caller starts the re-match
// wave. The first time recorded for a scanner is news as well.
func (q Queries) AdvanceScannerDB(ctx context.Context, scanner string, dbUpdatedAt time.Time) (bool, error) {
	tag, err := q.db.Exec(ctx, `
INSERT INTO settings AS s (key, value) VALUES ($1, jsonb_build_object('db_updated_at', $2::timestamptz))
ON CONFLICT (key) DO UPDATE
	SET value = s.value || jsonb_build_object('db_updated_at', $2::timestamptz), updated_at = now()
	WHERE s.value->>'db_updated_at' IS NULL OR (s.value->>'db_updated_at')::timestamptz < $2::timestamptz`,
		settingScannerPrefix+scanner, dbUpdatedAt)
	if err != nil {
		return false, fmt.Errorf("recording the database time of scanner %q: %w", scanner, err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetScannerCursor moves the change-feed cursor of a scanner from old to next and
// reports whether it did: false when another process moved it first. An empty old
// stands for "no cursor yet".
//
// A caller calls it after it has read the feed from old. Every call therefore records
// the time of the database as the time the feed was last read
// (ScannerState.CursorCheckedAt): also when the feed had nothing new (next equals old)
// and when the call does not move the cursor because another process read the same
// stretch of the feed first. A read that failed is not followed by a call and leaves
// the time alone.
func (q Queries) SetScannerCursor(ctx context.Context, scanner, old, next string) (bool, error) {
	// The record exists after the first statement, with or without a cursor, so the
	// second is a plain compare-and-set.
	_, err := q.db.Exec(ctx, `
INSERT INTO settings AS s (key, value) VALUES ($1, jsonb_build_object('cursor_checked_at', now()))
ON CONFLICT (key) DO UPDATE
	SET value = s.value || jsonb_build_object('cursor_checked_at', GREATEST(now(), (s.value->>'cursor_checked_at')::timestamptz)),
	    updated_at = now()`,
		settingScannerPrefix+scanner)
	if err != nil {
		return false, fmt.Errorf("recording that the change feed of scanner %q was read: %w", scanner, err)
	}
	tag, err := q.db.Exec(ctx, `
UPDATE settings s SET value = s.value || jsonb_build_object('cursor', $3::text), updated_at = now()
WHERE s.key = $1 AND COALESCE(s.value->>'cursor', '') = $2::text`,
		settingScannerPrefix+scanner, old, next)
	if err != nil {
		return false, fmt.Errorf("moving the change-feed cursor of scanner %q: %w", scanner, err)
	}
	return tag.RowsAffected() == 1, nil
}
