package store_test

import (
	"encoding/json/jsontext"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

func Test_Integration_Operations(t *testing.T) {
	t.Parallel()
	activation := store.OperationTriagePolicyActivation
	kinds := []store.OperationKind{activation}

	t.Run("create writes the operation and its event", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		total := int64(12000)
		op, err := db.Store.CreateOperation(ctx, store.NewOperation{
			Kind: activation, Subject: "hash-1", Actor: "user-7", Total: &total,
			Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		})
		require.NoError(t, err)
		assert.Equal(t, store.OperationPending, op.State)
		assert.Equal(t, "hash-1", op.Subject)
		assert.Equal(t, "user-7", op.Actor)
		assert.JSONEq(t, `{}`, string(op.Cursor))
		assert.Zero(t, op.Processed)
		require.NotNil(t, op.Total)
		assert.EqualValues(t, 12000, *op.Total)
		assert.Nil(t, op.StartedAt)
		assert.Nil(t, op.FinishedAt)
		assert.Empty(t, op.LeaseOwner)

		events, _, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: store.AllTenants(), Kinds: []string{store.EventOperationCreated}}, store.Page{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "user-7", events[0].Actor)
		assert.JSONEq(t, `{"kind":"triage_policy_activation","subject":"hash-1","state":"pending","processed":0,"total":12000,"error":""}`,
			string(events[0].Data))

		read, err := db.Store.GetOperation(ctx, op.ID)
		require.NoError(t, err)
		assert.Equal(t, op, read)
		_, err = db.Store.GetOperation(ctx, op.ID+1000)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("one active operation per kind and subject, and one activation at a time", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		wave := store.NewOperation{Kind: store.OperationRematchWave, Subject: trivy, State: store.OperationRunning}
		first, err := db.Store.CreateOperation(ctx, wave)
		require.NoError(t, err)
		assert.Equal(t, store.OperationRunning, first.State)
		assert.NotNil(t, first.StartedAt, "work its creator tracks is running from the start")
		assert.Equal(t, store.ActorSystem, first.Actor)

		// The first unique index: same kind and subject.
		_, err = db.Store.CreateOperation(ctx, wave)
		require.ErrorIs(t, err, store.ErrOperationActive)
		// Another subject of that kind is fine.
		_, err = db.Store.CreateOperation(ctx, store.NewOperation{Kind: store.OperationRematchWave, Subject: grype, State: store.OperationRunning})
		require.NoError(t, err)

		// The second unique index: any other activation, whatever its subject.
		_, err = db.Store.CreateOperation(ctx, store.NewOperation{Kind: activation, Subject: "hash-1"})
		require.NoError(t, err)
		_, err = db.Store.CreateOperation(ctx, store.NewOperation{Kind: activation, Subject: "hash-2"})
		require.ErrorIs(t, err, store.ErrOperationActive)

		// The conflict is not a failed statement: a transaction goes on after it.
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			_, err := tx.CreateOperation(ctx, store.NewOperation{Kind: activation, Subject: "hash-2"})
			require.ErrorIs(t, err, store.ErrOperationActive)
			_, err = tx.GetOperation(ctx, first.ID)
			return err
		})
		require.NoError(t, err)
		assert.EqualValues(t, 3, storetest.Value[int64](t, db, `SELECT count(*) FROM events WHERE kind = 'operation.created'`),
			"a refused operation writes no event")

		// A finished operation makes room for the next.
		require.NoError(t, db.Store.FinishOperation(ctx, first.ID, "", store.OperationSuperseded, ""))
		next, err := db.Store.CreateOperation(ctx, wave)
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, next.ID)

		_, err = db.Store.CreateOperation(ctx, store.NewOperation{Kind: store.OperationLegacyImport, Subject: "x", State: store.OperationSucceeded})
		require.Error(t, err, "an operation cannot be created finished")
	})

	t.Run("claim, advance in the transaction of a batch, finish", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		created, err := db.Store.CreateOperation(ctx, store.NewOperation{Kind: activation, Subject: "hash-1"})
		require.NoError(t, err)

		none, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationLegacyImport}, "runner-1", time.Minute)
		require.NoError(t, err)
		assert.Nil(t, none, "only the kinds asked for")

		claimed, err := db.Store.ClaimOperation(ctx, kinds, "runner-1", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, created.ID, claimed.ID)
		assert.Equal(t, store.OperationRunning, claimed.State)
		assert.Equal(t, "runner-1", claimed.LeaseOwner)
		require.NotNil(t, claimed.StartedAt)
		require.NotNil(t, claimed.LeaseExpiresAt)

		again, err := db.Store.ClaimOperation(ctx, kinds, "runner-2", time.Minute)
		require.NoError(t, err)
		assert.Nil(t, again, "a leased operation is not claimed")

		// A batch and the position after it are one change.
		total := int64(10000)
		errBatch := errors.New("the batch failed")
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			require.NoError(t, tx.AdvanceOperation(ctx, claimed.ID, "runner-1",
				store.OperationProgress{Cursor: jsontext.Value(`{"resource_id":5,"finding_id":9}`), Processed: 5000, Total: &total}, time.Minute))
			return errBatch
		})
		require.ErrorIs(t, err, errBatch)
		rolledBack, err := db.Store.GetOperation(ctx, claimed.ID)
		require.NoError(t, err)
		assert.Zero(t, rolledBack.Processed, "the cursor moved although the batch was rolled back")

		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			return tx.AdvanceOperation(ctx, claimed.ID, "runner-1",
				store.OperationProgress{Cursor: jsontext.Value(`{"resource_id":5,"finding_id":9}`), Processed: 5000, Total: &total}, time.Minute)
		}))
		advanced, err := db.Store.GetOperation(ctx, claimed.ID)
		require.NoError(t, err)
		assert.EqualValues(t, 5000, advanced.Processed)
		assert.JSONEq(t, `{"resource_id":5,"finding_id":9}`, string(advanced.Cursor))
		require.NotNil(t, advanced.Total)
		assert.EqualValues(t, 10000, *advanced.Total)

		// Progress without a cursor or total keeps both.
		require.NoError(t, db.Store.AdvanceOperation(ctx, claimed.ID, "runner-1", store.OperationProgress{Processed: 6000}, time.Minute))
		kept, err := db.Store.GetOperation(ctx, claimed.ID)
		require.NoError(t, err)
		assert.JSONEq(t, `{"resource_id":5,"finding_id":9}`, string(kept.Cursor))
		assert.EqualValues(t, 10000, *kept.Total)

		require.NoError(t, db.Store.FinishOperation(ctx, claimed.ID, "runner-1", store.OperationSucceeded, ""))
		done, err := db.Store.GetOperation(ctx, claimed.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OperationSucceeded, done.State)
		assert.NotNil(t, done.FinishedAt)
		assert.Empty(t, done.LeaseOwner)
		assert.Nil(t, done.LeaseExpiresAt)

		events, _, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: store.AllTenants(), Kinds: []string{store.EventOperationFinished}}, store.Page{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.JSONEq(t, `{"kind":"triage_policy_activation","subject":"hash-1","state":"succeeded","processed":6000,"total":10000,"error":""}`,
			string(events[0].Data))

		// A finished operation is finished.
		require.ErrorIs(t, db.Store.FinishOperation(ctx, claimed.ID, "runner-1", store.OperationFailed, "late"), store.ErrLeaseLost)
		require.ErrorIs(t, db.Store.AdvanceOperation(ctx, claimed.ID, "runner-1", store.OperationProgress{Processed: 7000}, time.Minute), store.ErrLeaseLost)
		require.Error(t, db.Store.FinishOperation(ctx, claimed.ID, "runner-1", store.OperationRunning, ""), "running is not an end")
	})

	t.Run("a runner that vanished is replaced, and cannot come back", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		_, err := db.Store.CreateOperation(ctx, store.NewOperation{Kind: activation, Subject: "hash-1"})
		require.NoError(t, err)
		first, err := db.Store.ClaimOperation(ctx, kinds, "runner-1", time.Minute)
		require.NoError(t, err)
		require.NoError(t, db.Store.AdvanceOperation(ctx, first.ID, "runner-1",
			store.OperationProgress{Cursor: jsontext.Value(`{"resource_id":3}`), Processed: 5000}, time.Minute))

		// Its lease runs out.
		db.Exec(t, `UPDATE operations SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, first.ID)
		second, err := db.Store.ClaimOperation(ctx, kinds, "runner-2", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, second, "an operation with an expired lease is claimed again")
		assert.Equal(t, first.ID, second.ID)
		assert.Equal(t, "runner-2", second.LeaseOwner)
		assert.EqualValues(t, 5000, second.Processed, "the new runner resumes")
		assert.JSONEq(t, `{"resource_id":3}`, string(second.Cursor))
		assert.Equal(t, first.StartedAt, second.StartedAt, "the start is recorded once")

		// The first runner wakes up: its batch must fail, and it must not end the operation.
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			return tx.AdvanceOperation(ctx, first.ID, "runner-1", store.OperationProgress{Processed: 9999}, time.Minute)
		})
		require.ErrorIs(t, err, store.ErrLeaseLost)
		require.ErrorIs(t, db.Store.FinishOperation(ctx, first.ID, "runner-1", store.OperationFailed, "boom"), store.ErrLeaseLost)
		still, err := db.Store.GetOperation(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OperationRunning, still.State)
		assert.EqualValues(t, 5000, still.Processed)

		require.NoError(t, db.Store.FinishOperation(ctx, first.ID, "runner-2", store.OperationFailed, "the policy is gone"))
		failed, err := db.Store.GetOperation(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OperationFailed, failed.State)
		assert.Equal(t, "the policy is gone", failed.Error)
	})

	t.Run("an operation nobody holds is tracked without an owner", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		total := int64(40)
		wave, err := db.Store.CreateOperation(ctx, store.NewOperation{
			Kind: store.OperationRematchWave, Subject: trivy, State: store.OperationRunning, Total: &total,
			Cursor: jsontext.Value(`{"db_updated_at":"2026-12-01T06:00:00Z"}`),
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"db_updated_at":"2026-12-01T06:00:00Z"}`, string(wave.Cursor))

		none, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationRematchWave}, "runner", time.Minute)
		require.NoError(t, err)
		assert.Nil(t, none, "a running operation without lease is not up for claiming")

		require.NoError(t, db.Store.AdvanceOperation(ctx, wave.ID, "", store.OperationProgress{Processed: 25}, time.Minute))
		tracked, err := db.Store.GetOperation(ctx, wave.ID)
		require.NoError(t, err)
		assert.EqualValues(t, 25, tracked.Processed)
		assert.Nil(t, tracked.LeaseExpiresAt)
		require.ErrorIs(t, db.Store.AdvanceOperation(ctx, wave.ID, "someone", store.OperationProgress{Processed: 30}, time.Minute), store.ErrLeaseLost)
		require.NoError(t, db.Store.FinishOperation(ctx, wave.ID, "", store.OperationSucceeded, ""))
	})

	t.Run("several runners, every operation once", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		const operations = 30
		db.Exec(t, `INSERT INTO operations (kind, subject) SELECT 'legacy_import', 's' || g FROM generate_series(1, $1) g`, operations)
		var mu sync.Mutex
		seen := make(map[int64]int)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for {
					op, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationLegacyImport}, "runner", time.Minute)
					if err != nil {
						t.Errorf("claim: %v", err)
						return
					}
					if op == nil {
						return
					}
					mu.Lock()
					seen[op.ID]++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		assert.Len(t, seen, operations)
		for id, n := range seen {
			assert.Equal(t, 1, n, "operation %d", id)
		}
	})

	t.Run("list, newest first", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		var ids []int64
		for _, in := range []store.NewOperation{
			{Kind: store.OperationRematchWave, Subject: trivy, State: store.OperationRunning},
			{Kind: store.OperationRematchWave, Subject: grype, State: store.OperationRunning},
			{Kind: store.OperationLegacyImport, Subject: "legacy"},
			{Kind: activation, Subject: "hash"},
		} {
			op, err := db.Store.CreateOperation(ctx, in)
			require.NoError(t, err)
			ids = append(ids, op.ID)
		}
		require.NoError(t, db.Store.FinishOperation(ctx, ids[0], "", store.OperationSuperseded, ""))

		list := func(f store.OperationFilter, page store.Page) ([]int64, string) {
			operations, next, err := db.Store.ListOperations(ctx, f, page)
			require.NoError(t, err)
			out := make([]int64, len(operations))
			for i, op := range operations {
				out[i] = op.ID
			}
			return out, next
		}
		got, _ := list(store.OperationFilter{}, store.Page{})
		assert.Equal(t, []int64{ids[3], ids[2], ids[1], ids[0]}, got)
		got, _ = list(store.OperationFilter{Kinds: []store.OperationKind{store.OperationRematchWave}}, store.Page{})
		assert.Equal(t, []int64{ids[1], ids[0]}, got)
		got, _ = list(store.OperationFilter{Kinds: []store.OperationKind{store.OperationRematchWave}, States: []store.OperationState{store.OperationRunning}}, store.Page{})
		assert.Equal(t, []int64{ids[1]}, got, "the running wave of a scanner is found this way")
		got, _ = list(store.OperationFilter{Subject: trivy}, store.Page{})
		assert.Equal(t, []int64{ids[0]}, got)
		got, _ = list(store.OperationFilter{States: []store.OperationState{store.OperationPending, store.OperationSuperseded}}, store.Page{})
		assert.Equal(t, []int64{ids[3], ids[2], ids[0]}, got)

		first, next := list(store.OperationFilter{}, store.Page{Size: 3})
		assert.Equal(t, []int64{ids[3], ids[2], ids[1]}, first)
		require.NotEmpty(t, next)
		rest, next := list(store.OperationFilter{}, store.Page{Size: 3, Token: next})
		assert.Equal(t, []int64{ids[0]}, rest)
		assert.Empty(t, next)
	})
}
