package store_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

func Test_Integration_Open(t *testing.T) {
	t.Parallel()
	cfg := storetest.NewEmpty(t)

	t.Run("connects and answers", func(t *testing.T) {
		s, err := store.Open(t.Context(), cfg, 2)
		require.NoError(t, err)
		defer s.Close()
		require.NoError(t, s.Ping(t.Context()))
	})

	t.Run("a wrong login is an error of Open, not of the first statement", func(t *testing.T) {
		wrong := cfg
		wrong.Password += "-but-not-quite" // derived, so that no literal looks like a secret
		_, err := store.Open(t.Context(), wrong, 2)
		require.ErrorContains(t, err, "connecting to the database")
	})

	t.Run("a database that does not exist", func(t *testing.T) {
		missing := cfg
		missing.Database = "no_such_database"
		_, err := store.Open(t.Context(), missing, 2)
		require.ErrorContains(t, err, `"no_such_database"`)
	})

	t.Run("an unknown TLS mode is refused before connecting", func(t *testing.T) {
		bad := cfg
		bad.SSLMode = "sometimes"
		_, err := store.Open(t.Context(), bad, 2)
		require.ErrorContains(t, err, "opening the database")
	})

	t.Run("host, database and a pool size are required", func(t *testing.T) {
		_, err := store.Open(t.Context(), store.ConnConfig{Database: "odg"}, 2)
		require.Error(t, err)
		_, err = store.Open(t.Context(), store.ConnConfig{Host: "localhost"}, 2)
		require.Error(t, err)
		_, err = store.Open(t.Context(), cfg, 0)
		require.Error(t, err)
	})
}

func Test_Integration_Migrate(t *testing.T) {
	t.Parallel()

	t.Run("creates the schema, and a second run changes nothing", func(t *testing.T) {
		t.Parallel()
		cfg := storetest.NewEmpty(t)
		s, err := store.Open(t.Context(), cfg, 4)
		require.NoError(t, err)
		defer s.Close()
		pool, err := storetest.OpenPool(t.Context(), cfg, 2)
		require.NoError(t, err)
		defer pool.Close()

		require.NoError(t, s.Migrate(t.Context()))
		applied, wanted, err := s.SchemaVersion(t.Context())
		require.NoError(t, err)
		assert.Equal(t, wanted, applied)
		assert.GreaterOrEqual(t, wanted, 1)

		snapshot := func() (tables int, appliedAt string) {
			require.NoError(t, pool.QueryRow(t.Context(),
				`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'`).Scan(&tables))
			require.NoError(t, pool.QueryRow(t.Context(),
				`SELECT string_agg(version || '@' || applied_at, ',' ORDER BY version) FROM schema_migrations`).Scan(&appliedAt))
			return tables, appliedAt
		}
		tables, appliedAt := snapshot()
		assert.Greater(t, tables, 20)

		require.NoError(t, s.Migrate(t.Context()))
		tablesAgain, appliedAtAgain := snapshot()
		assert.Equal(t, tables, tablesAgain)
		assert.Equal(t, appliedAt, appliedAtAgain, "a migration was applied a second time")
	})

	t.Run("processes migrating at once take turns", func(t *testing.T) {
		t.Parallel()
		cfg := storetest.NewEmpty(t)
		// Every store has a pool of its own, as every process of the service has.
		const processes = 6
		errs := make([]error, processes)
		var wg sync.WaitGroup
		for i := range processes {
			wg.Go(func() {
				s, err := store.Open(t.Context(), cfg, 2)
				if err != nil {
					errs[i] = err
					return
				}
				defer s.Close()
				errs[i] = s.Migrate(t.Context())
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}

		pool, err := storetest.OpenPool(t.Context(), cfg, 2)
		require.NoError(t, err)
		defer pool.Close()
		var versions, distinct int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*), count(DISTINCT version) FROM schema_migrations`).Scan(&versions, &distinct))
		assert.Equal(t, distinct, versions)
		assert.GreaterOrEqual(t, versions, 1)
		// The session lock is released: nothing holds an advisory lock any more.
		var locks int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&locks))
		assert.Zero(t, locks)
	})

	t.Run("a schema newer than the binary is left alone", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		db.Exec(t, `INSERT INTO schema_migrations (version) VALUES (9999)`)
		require.NoError(t, db.Store.Migrate(t.Context()))
		applied, wanted, err := db.Store.SchemaVersion(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 9999, applied)
		assert.Less(t, wanted, applied)
	})

	t.Run("a cancelled context does not leave the lock behind", func(t *testing.T) {
		t.Parallel()
		cfg := storetest.NewEmpty(t)
		s, err := store.Open(t.Context(), cfg, 2)
		require.NoError(t, err)
		defer s.Close()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.Error(t, s.Migrate(ctx))
		require.NoError(t, s.Migrate(t.Context()), "the lock of the cancelled run was not released")
	})
}
