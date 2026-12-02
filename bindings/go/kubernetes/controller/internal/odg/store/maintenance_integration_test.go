package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// partitionsOf returns the names of the partitions of a table.
func partitionsOf(t *testing.T, db *storetest.DB, table string) []string {
	t.Helper()
	rows, err := db.Pool.Query(t.Context(), `
		SELECT c.relname::text FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass($1) ORDER BY 1`, table)
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

func month(t time.Time, add int) string {
	first := time.Date(t.UTC().Year(), t.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, add, 0).Format("200601")
}

func insertScan(t *testing.T, db *storetest.DB, finished time.Time) {
	t.Helper()
	db.Exec(t, `INSERT INTO scans (artifact_id, scanner, kind, status, started_at, finished_at)
		VALUES (1, 'trivy', 'content', 'succeeded', $1, $1)`, finished)
}

func Test_Integration_Partitions(t *testing.T) {
	t.Parallel()

	t.Run("this month and the two after it, once", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		now := db.Now(t)
		ctx := t.Context()
		require.Equal(t, []string{"scans_default"}, partitionsOf(t, db, store.TableScans), "a new schema has the default partition only")

		require.NoError(t, db.Store.EnsurePartitions(ctx))
		for _, table := range []string{store.TableScans, store.TableEvents} {
			assert.Equal(t, []string{
				table + "_" + month(now, 0), table + "_" + month(now, 1), table + "_" + month(now, 2), table + "_default",
			}, partitionsOf(t, db, table))
		}
		require.NoError(t, db.Store.EnsurePartitions(ctx), "a second run finds nothing to do")
		assert.Len(t, partitionsOf(t, db, store.TableScans), 4)

		// Rows of now go to their month, not to the default partition.
		insertScan(t, db, now)
		require.NoError(t, db.Store.AppendEvent(ctx, store.Event{Kind: store.EventAuthLogin}))
		assert.Equal(t, "scans_"+month(now, 0), storetest.Value[string](t, db, `SELECT tableoid::regclass::text FROM scans`))
		assert.Equal(t, "events_"+month(now, 0), storetest.Value[string](t, db, `SELECT tableoid::regclass::text FROM events`))
		for _, table := range []string{store.TableScans, store.TableEvents} {
			rows, err := db.Store.DefaultPartitionRows(ctx, table)
			require.NoError(t, err)
			assert.Zero(t, rows)
		}
	})

	t.Run("month boundaries are UTC", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		now := db.Now(t)
		require.NoError(t, db.Store.EnsurePartitions(t.Context()))
		first := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		// The session of this connection lives in another time zone; the partition bounds must not care.
		tx, err := db.Pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(t.Context()) }()
		_, err = tx.Exec(t.Context(), `SET LOCAL TIME ZONE 'Pacific/Kiritimati'`)
		require.NoError(t, err)
		for _, at := range []time.Time{first.Add(-time.Microsecond), first} {
			_, err = tx.Exec(t.Context(), `INSERT INTO scans (artifact_id, scanner, kind, status, started_at, finished_at)
				VALUES (1, 'trivy', 'content', 'succeeded', $1, $1)`, at)
			require.NoError(t, err)
		}
		var before, after string
		require.NoError(t, tx.QueryRow(t.Context(),
			`SELECT min(tableoid::regclass::text), max(tableoid::regclass::text) FROM scans`).Scan(&before, &after))
		assert.Equal(t, "scans_"+month(now, 0), before)
		assert.Equal(t, "scans_"+month(now, 1), after)
	})

	t.Run("a historic range, for an import", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		from := time.Date(2024, 11, 17, 13, 0, 0, 0, time.UTC)
		to := time.Date(2025, 2, 3, 9, 0, 0, 0, time.UTC)
		require.NoError(t, db.Store.EnsurePartitionsRange(ctx, store.TableScans, from, to))
		assert.Equal(t, []string{"scans_202411", "scans_202412", "scans_202501", "scans_202502", "scans_default"},
			partitionsOf(t, db, store.TableScans))
		assert.Equal(t, []string{"events_default"}, partitionsOf(t, db, store.TableEvents), "only the table asked for")

		// Overlapping ranges add what is missing.
		require.NoError(t, db.Store.EnsurePartitionsRange(ctx, store.TableScans, to, to.AddDate(0, 1, 0)))
		assert.Contains(t, partitionsOf(t, db, store.TableScans), "scans_202503")

		insertScan(t, db, from)
		insertScan(t, db, time.Date(2023, 5, 1, 0, 0, 0, 0, time.UTC)) // outside the range
		rows, err := db.Store.DefaultPartitionRows(ctx, store.TableScans)
		require.NoError(t, err)
		assert.EqualValues(t, 1, rows, "what has no partition lands in the default one and is counted")

		require.Error(t, db.Store.EnsurePartitionsRange(ctx, "findings", from, to))
		require.Error(t, db.Store.EnsurePartitionsRange(ctx, store.TableScans, to, from))
		_, err = db.Store.DefaultPartitionRows(ctx, "findings")
		require.Error(t, err)
	})

	t.Run("a month whose rows sit in the default partition cannot be created; the others are", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		insertScan(t, db, time.Date(2025, 2, 10, 0, 0, 0, 0, time.UTC)) // no partition yet: default
		err := db.Store.EnsurePartitionsRange(ctx, store.TableScans,
			time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC))
		require.ErrorContains(t, err, "scans_202502")
		assert.Equal(t, []string{"scans_202501", "scans_202503", "scans_default"}, partitionsOf(t, db, store.TableScans))
	})

	t.Run("retention drops whole months, and only when it is set", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		now := db.Now(t)
		ctx := t.Context()
		require.NoError(t, db.Store.EnsurePartitions(ctx))
		// Months are counted from the first of this month: adding months to the 31st skips some.
		old := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 12, 0, 0, 0, time.UTC).AddDate(0, -5, 0)
		require.NoError(t, db.Store.EnsurePartitionsRange(ctx, store.TableScans, old, now))
		for i := range 6 {
			insertScan(t, db, old.AddDate(0, i, 0))
		}
		insertScan(t, db, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)) // in the default partition
		before := partitionsOf(t, db, store.TableScans)
		require.Len(t, before, 9, "six past and current months, two ahead, the default")

		// No retention configured: everything is kept.
		for _, retention := range []time.Duration{0, -time.Hour} {
			dropped, err := db.Store.DropExpiredPartitions(ctx, store.TableScans, retention)
			require.NoError(t, err)
			assert.Empty(t, dropped)
		}
		assert.Equal(t, before, partitionsOf(t, db, store.TableScans))

		// Keep 90 days: a month is dropped when all of it is older.
		dropped, err := db.Store.DropExpiredPartitions(ctx, store.TableScans, 90*24*time.Hour)
		require.NoError(t, err)
		cutoff := now.Add(-90 * 24 * time.Hour)
		var want []string
		for i := range 6 {
			m := time.Date(old.UTC().Year(), old.UTC().Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0)
			if !m.AddDate(0, 1, 0).After(cutoff) {
				want = append(want, "scans_"+m.Format("200601"))
			}
		}
		require.NotEmpty(t, want)
		assert.Equal(t, want, dropped)
		after := partitionsOf(t, db, store.TableScans)
		assert.Len(t, after, len(before)-len(want))
		assert.Contains(t, after, "scans_default", "the default partition is never dropped")
		assert.Contains(t, after, "scans_"+month(now, 0))
		assert.EqualValues(t, 6-len(want)+1, storetest.Value[int64](t, db, `SELECT count(*) FROM scans`), "the rows of the dropped months are gone, no others")

		again, err := db.Store.DropExpiredPartitions(ctx, store.TableScans, 90*24*time.Hour)
		require.NoError(t, err)
		assert.Empty(t, again)
		assert.Len(t, partitionsOf(t, db, store.TableEvents), 4, "the other table keeps its partitions")

		_, err = db.Store.DropExpiredPartitions(ctx, "findings", time.Hour)
		require.Error(t, err)
	})

	t.Run("maintenance that cannot get the lock leaves it to the one who has it", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		tx, err := db.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7306003)`)
		require.NoError(t, err)

		require.NoError(t, db.Store.EnsurePartitions(ctx))
		assert.Equal(t, []string{"scans_default"}, partitionsOf(t, db, store.TableScans))
		dropped, err := db.Store.DropExpiredPartitions(ctx, store.TableScans, time.Hour)
		require.NoError(t, err)
		assert.Empty(t, dropped)

		require.NoError(t, tx.Rollback(ctx))
		require.NoError(t, db.Store.EnsurePartitions(ctx))
		assert.Len(t, partitionsOf(t, db, store.TableScans), 4)
	})
}

func Test_Integration_SweepAuth(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	user, err := db.Store.UpsertUser(ctx, store.UserLogin{Issuer: "https://idp.example.org", Subject: "alice"})
	require.NoError(t, err)

	for name, expires := range map[string]time.Duration{"old": -time.Hour, "fresh": time.Hour} {
		require.NoError(t, db.Store.CreateOIDCFlow(ctx, store.OIDCFlow{State: name, Provider: "corp", ExpiresAt: db.Now(t).Add(expires)}))
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte(name), user.ID, time.Time{}, db.Now(t).Add(expires)))
	}
	flows, tokens, err := db.Store.SweepAuth(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, flows)
	assert.EqualValues(t, 1, tokens)
	assert.Equal(t, "fresh", storetest.Value[string](t, db, `SELECT state FROM oidc_flows`))
	assert.Equal(t, []byte("fresh"), storetest.Value[[]byte](t, db, `SELECT token_hash FROM refresh_tokens`))
	assert.EqualValues(t, 1, storetest.Value[int64](t, db, `SELECT count(*) FROM users`), "users are not swept")
}
