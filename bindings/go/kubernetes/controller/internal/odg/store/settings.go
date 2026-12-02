package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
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
}

// GetScannerState returns the record of a scanner, the zero value when there is none.
func (q Queries) GetScannerState(ctx context.Context, scanner string) (ScannerState, error) {
	var state ScannerState
	err := q.db.QueryRow(ctx, `
		SELECT (value->>'db_updated_at')::timestamptz, COALESCE(value->>'cursor', ''), (value->>'cursor_checked_at')::timestamptz
		FROM settings WHERE key = $1`, settingScannerPrefix+scanner).Scan(&state.DBUpdatedAt, &state.Cursor, &state.CursorCheckedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScannerState{}, nil
	}
	if err != nil {
		return ScannerState{}, fmt.Errorf("reading the state of scanner %q: %w", scanner, err)
	}
	return state, nil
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
