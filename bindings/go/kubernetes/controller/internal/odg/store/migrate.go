package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Advisory lock keys of the store. They are arbitrary numbers that must not change:
// processes of different versions meet on them.
const (
	// lockMigrate serialises Migrate (session lock).
	lockMigrate int64 = 7306001
	// lockRevision orders the commits that assign a summary revision (transaction lock).
	lockRevision int64 = 7306002
	// lockPartitions serialises partition maintenance (transaction lock).
	lockPartitions int64 = 7306003
	// lockTriage orders assessing against changes of what assessments are made from
	// (transaction lock, shared by those who assess; see lockTriage in assess.go).
	lockTriageKey int64 = 7306004
	// lockDeclarations orders the recording of a scanner declaration that changes which
	// scans the scan policies need against the transactions that record what was
	// planned from the declarations (transaction lock: exclusive for
	// RecordScannerDeclaration, shared for FinishExpansion and
	// HoldScannerDeclarations). It is the first lock of a transaction that takes it.
	lockDeclarations int64 = 7306005
	// lockWritebackKey orders the recording of whether decisions are written back
	// through a scanner (SetScannerWriteback, exclusive) against the transactions that
	// enqueue write-back tasks for states that became pending (shared): one of the two
	// sees what the other committed, so that no pending state is left without a task
	// when write-back is switched on. A transaction that enqueues write-back tasks
	// takes it after the rows of the states and before the tasks.
	lockWritebackKey int64 = 7306006
)

// unlockTimeout bounds releasing the migration lock when the caller's context is gone.
const unlockTimeout = 5 * time.Second

// migration is one embedded file migrations/NNNN_name.sql.
type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations returns the embedded migrations in the order of their versions.
func loadMigrations(files fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(files, "migrations")
	if err != nil {
		return nil, fmt.Errorf("reading the embedded migrations: %w", err)
	}
	migrations := make([]migration, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		number, _, ok := strings.Cut(name, "_")
		version, err := strconv.Atoi(number)
		if !ok || err != nil || version < 1 || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("migration %q is not named NNNN_name.sql", name)
		}
		content, err := fs.ReadFile(files, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("reading the embedded migration %q: %w", name, err)
		}
		migrations = append(migrations, migration{version: version, name: name, sql: string(content)})
	}
	slices.SortFunc(migrations, func(a, b migration) int { return a.version - b.version })
	for i, m := range migrations {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration %q: versions must be consecutive from 1, expected %d", m.name, i+1)
		}
	}
	return migrations, nil
}

// Migrate brings the schema to the version this binary was built with.
//
// Migrations are forward-only and each runs in one transaction. Processes that migrate
// at the same time take turns; the ones that come later find nothing left to do. A
// schema that is newer than this binary (a rolling update) is left as it is.
func (s *Store) Migrate(ctx context.Context) error {
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return err
	}

	// A session lock belongs to a connection: take and release it on the same one.
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrating the database: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockMigrate); err != nil {
		return fmt.Errorf("migrating the database: taking the migration lock: %w", err)
	}
	defer func() {
		// The lock must go even when ctx is already cancelled. A connection that cannot
		// release it is closed, which releases it too.
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockMigrate); err != nil {
			_ = conn.Conn().Close(unlockCtx)
		}
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("migrating the database: %w", err)
	}
	var applied int
	if err := conn.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&applied); err != nil {
		return fmt.Errorf("migrating the database: reading the schema version: %w", err)
	}

	for _, m := range migrations {
		if m.version <= applied {
			continue
		}
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			// Without arguments the file is sent as one simple query, which may hold
			// any number of statements.
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, m.version)
			return err
		})
		if err != nil {
			return fmt.Errorf("migrating the database: %s: %w", m.name, err)
		}
	}
	return nil
}

// SchemaVersion returns the version of the newest migration that was applied, and the
// version this binary migrates to.
func (s *Store) SchemaVersion(ctx context.Context) (applied, wanted int, err error) {
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return 0, 0, err
	}
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&applied)
	if err != nil {
		return 0, 0, fmt.Errorf("reading the schema version: %w", err)
	}
	return applied, len(migrations), nil
}
