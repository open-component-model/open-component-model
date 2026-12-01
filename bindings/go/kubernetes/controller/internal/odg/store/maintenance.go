package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The tables whose history is partitioned by month.
const (
	// TableScans is the history of executed scans, partitioned by the time a scan finished.
	TableScans = "scans"
	// TableEvents is the history of events, partitioned by the time of the event.
	TableEvents = "events"
)

// partitionsAhead is how many months after the current one EnsurePartitions prepares.
const partitionsAhead = 2

// partitionLockTimeout bounds how long partition maintenance waits for the short
// exclusive lock it needs on a partitioned table. Behind a long transaction it gives up
// and is tried again with the next maintenance run, instead of making every insert queue
// behind it.
const partitionLockTimeout = "5s"

// partitionSuffix is the layout of the month in a partition name: scans_202612.
const partitionSuffix = "200601"

func checkPartitioned(table string) error {
	if table != TableScans && table != TableEvents {
		return fmt.Errorf("table %q is not partitioned by month: use %q or %q", table, TableScans, TableEvents)
	}
	return nil
}

// monthOf returns the first instant of the month of t, in UTC.
func monthOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// EnsurePartitions creates the monthly partitions of the scan and event history for the
// current month and the two after it, as far as they are missing. Rows therefore never
// land in the default partitions, which exist so that an insert cannot fail. When
// another process is at it, the call does nothing.
//
// Which month is the current one says the clock of the database, as for everything the
// store decides by time: it is the clock that stamps the rows.
func (s *Store) EnsurePartitions(ctx context.Context) error {
	var now time.Time
	if err := s.pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return fmt.Errorf("ensuring partitions: reading the time of the database: %w", err)
	}
	from := monthOf(now)
	to := from.AddDate(0, partitionsAhead, 0)
	return errors.Join(
		s.ensurePartitions(ctx, TableScans, from, to, false),
		s.ensurePartitions(ctx, TableEvents, from, to, false),
	)
}

// EnsurePartitionsRange creates the monthly partitions of a partitioned table for the
// months from the one of from to the one of to, as far as they are missing. It is for
// rows with historic times (an import); unlike EnsurePartitions it waits for a process
// that is doing partition maintenance.
func (s *Store) EnsurePartitionsRange(ctx context.Context, table string, from, to time.Time) error {
	if err := checkPartitioned(table); err != nil {
		return err
	}
	if to.Before(from) {
		return fmt.Errorf("ensuring partitions of %s: the range ends (%s) before it starts (%s)", table, to, from)
	}
	return s.ensurePartitions(ctx, table, monthOf(from), monthOf(to), true)
}

// ensurePartitions creates the missing partitions of the months first to last.
func (s *Store) ensurePartitions(ctx context.Context, table string, first, last time.Time, wait bool) error {
	var failed []error
	err := s.maintain(ctx, wait, func(tx pgx.Tx) error {
		existing, err := partitions(ctx, tx, table)
		if err != nil {
			return err
		}
		for month := first; !month.After(last); month = month.AddDate(0, 1, 0) {
			name := table + "_" + month.Format(partitionSuffix)
			if slices.Contains(existing, name) {
				continue
			}
			// The bounds are literals because a utility statement takes no arguments. They
			// are rendered from a time and carry their offset, so neither the session's
			// time zone nor any input decides what they mean.
			const bound = "2006-01-02 15:04:05+00"
			statement := "CREATE TABLE " + pgx.Identifier{name}.Sanitize() +
				" PARTITION OF " + pgx.Identifier{table}.Sanitize() +
				" FOR VALUES FROM ('" + month.Format(bound) + "') TO ('" + month.AddDate(0, 1, 0).Format(bound) + "')"
			// One partition that cannot be created (rows of its month sit in the default
			// partition) must not keep the others from being created.
			if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx, statement)
				return err
			}); err != nil {
				failed = append(failed, fmt.Errorf("creating partition %s: %w", name, err))
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("ensuring partitions of %s: %w", table, err)
	}
	return errors.Join(failed...)
}

// DropExpiredPartitions drops the monthly partitions of a partitioned table that only
// hold rows older than olderThan, by the clock of the database, and returns their names.
// This is the retention of the scan and event history, and the only way the store
// removes any of it. With olderThan zero or negative nothing is dropped: the default is
// to keep everything.
func (s *Store) DropExpiredPartitions(ctx context.Context, table string, olderThan time.Duration) ([]string, error) {
	if err := checkPartitioned(table); err != nil {
		return nil, err
	}
	if olderThan <= 0 {
		return nil, nil
	}
	var dropped []string
	err := s.maintain(ctx, false, func(tx pgx.Tx) error {
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return err
		}
		cutoff := now.Add(-olderThan)
		existing, err := partitions(ctx, tx, table)
		if err != nil {
			return err
		}
		for _, name := range existing {
			// Only partitions named for a month are dropped: never the default partition.
			month, err := time.Parse(partitionSuffix, strings.TrimPrefix(name, table+"_"))
			if err != nil {
				continue
			}
			if end := month.AddDate(0, 1, 0); end.After(cutoff) {
				continue
			}
			if _, err := tx.Exec(ctx, "DROP TABLE "+pgx.Identifier{name}.Sanitize()); err != nil {
				return fmt.Errorf("dropping partition %s: %w", name, err)
			}
			dropped = append(dropped, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("dropping expired partitions of %s: %w", table, err)
	}
	return dropped, nil
}

// maintain runs fn in a transaction that holds the partition maintenance lock. Without
// wait it returns without calling fn when another process holds the lock.
func (s *Store) maintain(ctx context.Context, wait bool, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if wait {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockPartitions); err != nil {
				return err
			}
		} else {
			var locked bool
			if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockPartitions).Scan(&locked); err != nil {
				return err
			}
			if !locked {
				return nil
			}
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, partitionLockTimeout); err != nil {
			return err
		}
		return fn(tx)
	})
}

// partitions returns the names of the partitions of a table, the default one included.
func partitions(ctx context.Context, tx pgx.Tx, table string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass($1) ORDER BY c.relname`, table)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DefaultPartitionRows returns the number of rows in the default partition of a
// partitioned table. It should be zero: a row there means its month had no partition
// when it was written, and that partition can no longer be created.
func (q Queries) DefaultPartitionRows(ctx context.Context, table string) (int64, error) {
	var statement string
	switch table {
	case TableScans:
		statement = `SELECT count(*) FROM scans_default`
	case TableEvents:
		statement = `SELECT count(*) FROM events_default`
	default:
		return 0, checkPartitioned(table)
	}
	var count int64
	if err := q.db.QueryRow(ctx, statement).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting the rows of the default partition of %s: %w", table, err)
	}
	return count, nil
}

// SweepAuth deletes the login flows and refresh tokens that have expired and returns how
// many of each.
func (q Queries) SweepAuth(ctx context.Context) (flows, tokens int64, err error) {
	tag, err := q.db.Exec(ctx, `DELETE FROM oidc_flows WHERE expires_at < now()`)
	if err != nil {
		return 0, 0, fmt.Errorf("sweeping expired login flows: %w", err)
	}
	flows = tag.RowsAffected()
	tag, err = q.db.Exec(ctx, `DELETE FROM refresh_tokens WHERE expires_at < now()`)
	if err != nil {
		return flows, 0, fmt.Errorf("sweeping expired refresh tokens: %w", err)
	}
	return flows, tag.RowsAffected(), nil
}

// ExpansionLag returns for how long the policy that has waited longest for its expansion
// has been due; zero when no policy is due. A policy that is being expanded is not due.
func (q Queries) ExpansionLag(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(next_expand_at)), 0)::float8
		FROM scan_policies WHERE deleted_at IS NULL AND next_expand_at <= now()`).Scan(&seconds)
	if err != nil {
		return 0, fmt.Errorf("reading the expansion lag: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// SummaryDirtyAge returns for how long the policy summary that has been out of date
// longest has been so; zero when every summary is current.
func (q Queries) SummaryDirtyAge(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(dirty_at)), 0)::float8
		FROM summary_marks WHERE dirty_at IS NOT NULL`).Scan(&seconds)
	if err != nil {
		return 0, fmt.Errorf("reading the age of dirty summaries: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
