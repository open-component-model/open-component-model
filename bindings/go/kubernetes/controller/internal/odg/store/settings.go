package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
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
// It is kept so that a process that starts while the scanner is down can still say
// what the findings stored for the scanner are findings of. It is for reading only:
// which scanner is asked about which resource is decided from what the scanner
// answers the deciding process, never from this record.
type ScannerDeclaration struct {
	// Version is the version the scanner declared.
	Version string
	// FindingTypes are the finding types the scanner reports.
	FindingTypes []scan.FindingType
	// ResourceTypes are the resource types the scanner scans; empty means any.
	ResourceTypes []string
	// TargetKinds are the kinds of input the scanner accepts; empty means any.
	TargetKinds []scan.TargetKind
}

// GetScannerState returns the record of a scanner, the zero value when there is none.
func (q Queries) GetScannerState(ctx context.Context, scanner string) (ScannerState, error) {
	var (
		state                                    ScannerState
		declared                                 bool
		version                                  string
		findingTypes, resourceTypes, targetKinds []string
	)
	err := q.db.QueryRow(ctx, `
		SELECT (s.value->>'db_updated_at')::timestamptz, COALESCE(s.value->>'cursor', ''), (s.value->>'cursor_checked_at')::timestamptz,
		       d.value IS NOT NULL, COALESCE(d.value->>'version', ''),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'finding_types', '[]'))),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'resource_types', '[]'))),
		       ARRAY(SELECT jsonb_array_elements_text(COALESCE(d.value->'target_kinds', '[]')))
		FROM settings s, LATERAL (SELECT NULLIF(s.value->'declared', 'null'::jsonb) AS value) d
		WHERE s.key = $1`, settingScannerPrefix+scanner).
		Scan(&state.DBUpdatedAt, &state.Cursor, &state.CursorCheckedAt, &declared, &version, &findingTypes, &resourceTypes, &targetKinds)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScannerState{}, nil
	}
	if err != nil {
		return ScannerState{}, fmt.Errorf("reading the state of scanner %q: %w", scanner, err)
	}
	if declared {
		state.Declared = &ScannerDeclaration{Version: version, ResourceTypes: resourceTypes}
		for _, findingType := range findingTypes {
			state.Declared.FindingTypes = append(state.Declared.FindingTypes, scan.FindingType(findingType))
		}
		for _, kind := range targetKinds {
			state.Declared.TargetKinds = append(state.Declared.TargetKinds, scan.TargetKind(kind))
		}
	}
	return state, nil
}

// RecordScannerDeclaration records what a scanner declared when it was asked for its
// capabilities (ScannerState.Declared: the version, the finding types, the resource
// types and the target kinds), replacing what was recorded before. Every process that
// asks scanners calls it with every answer; nothing is written when the record says
// the same already.
func (q Queries) RecordScannerDeclaration(ctx context.Context, scanner string, declared scan.Capabilities) error {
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
	_, err := q.db.Exec(ctx, `
WITH d AS (
	SELECT jsonb_build_object('version', $2::text, 'finding_types', to_jsonb($3::text[]),
		'resource_types', to_jsonb($4::text[]), 'target_kinds', to_jsonb($5::text[])) AS value
)
INSERT INTO settings AS s (key, value) SELECT $1::text, jsonb_build_object('declared', d.value) FROM d
ON CONFLICT (key) DO UPDATE
	SET value = s.value || EXCLUDED.value, updated_at = now()
	WHERE s.value->'declared' IS DISTINCT FROM EXCLUDED.value->'declared'`,
		settingScannerPrefix+scanner, declared.Version, findingTypes, resourceTypes, targetKinds)
	if err != nil {
		return fmt.Errorf("recording what scanner %q declared: %w", scanner, err)
	}
	return nil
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
