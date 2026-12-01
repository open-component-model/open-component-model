package store_test

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

func Test_Integration_PutPolicy(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	in := store.PolicyInput{
		ID: "prod.team-a.app", Tenant: "prod/team-a",
		Origin:      store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app"},
		Spec:        jsontext.Value(`{"component":"example.org/app","versions":{"latest":2}}`),
		Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	}

	created, changed, err := db.Store.PutPolicy(ctx, in)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, in.ID, created.ID)
	assert.Equal(t, in.Tenant, created.Tenant)
	assert.Equal(t, in.Origin, created.Origin)
	assert.JSONEq(t, string(in.Spec), string(created.Spec))
	assert.EqualValues(t, 1, created.Generation)
	assert.Equal(t, in.Traceparent, created.Traceparent)
	assert.JSONEq(t, `{}`, string(created.Summary))
	assert.Zero(t, created.SummaryRevision)
	assert.Nil(t, created.LastExpandedAt)
	assert.Nil(t, created.DeletedAt)
	assert.False(t, created.NextExpandAt.After(time.Now().Add(time.Minute)), "a new policy is due at once")

	t.Run("putting what is stored changes nothing", func(t *testing.T) {
		// The policy was expanded in the meantime and is due in an hour.
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() + interval '1 hour' WHERE id = $1`, in.ID)
		same := in
		same.Spec = jsontext.Value(`{ "versions": {"latest": 2}, "component": "example.org/app" }`) // the same document, written differently
		same.Traceparent = "00-11111111111111111111111111111111-2222222222222222-01"
		got, changed, err := db.Store.PutPolicy(ctx, same)
		require.NoError(t, err)
		assert.False(t, changed)
		assert.EqualValues(t, 1, got.Generation)
		assert.True(t, got.NextExpandAt.After(time.Now().Add(30*time.Minute)), "an unchanged put must not cause an expansion")
		assert.Equal(t, in.Traceparent, got.Traceparent)
	})

	t.Run("a changed spec is a new generation that is due at once", func(t *testing.T) {
		next := in
		next.Spec = jsontext.Value(`{"component":"example.org/app","versions":{"latest":3}}`)
		next.Traceparent = "00-11111111111111111111111111111111-2222222222222222-01"
		got, changed, err := db.Store.PutPolicy(ctx, next)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.EqualValues(t, 2, got.Generation)
		assert.False(t, got.NextExpandAt.After(time.Now().Add(time.Minute)))
		assert.Equal(t, next.Traceparent, got.Traceparent)
		assert.Equal(t, created.CreatedAt, got.CreatedAt)

		read, err := db.Store.GetPolicy(ctx, in.ID)
		require.NoError(t, err)
		assert.Equal(t, got, read)
	})

	t.Run("another tenant cannot take the id", func(t *testing.T) {
		foreign := in
		foreign.Tenant = "prod/team-b"
		_, _, err := db.Store.PutPolicy(ctx, foreign)
		require.ErrorIs(t, err, store.ErrTenantConflict)

		// Inside a transaction the conflict leaves the transaction usable.
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			_, _, err := tx.PutPolicy(ctx, foreign)
			require.ErrorIs(t, err, store.ErrTenantConflict)
			_, err = tx.GetPolicy(ctx, in.ID)
			return err
		})
		require.NoError(t, err)
	})

	t.Run("an unknown policy and an empty spec", func(t *testing.T) {
		_, err := db.Store.GetPolicy(ctx, "nope")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, _, err = db.Store.PutPolicy(ctx, store.PolicyInput{ID: "empty"})
		require.Error(t, err)
	})
}

func Test_Integration_SetPolicyResources(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	putPolicy(t, db, "p", "")
	var ids []int64
	for n := 1; n <= 4; n++ {
		ids = append(ids, upsert(t, db, usage("1.0.0", fmt.Sprintf("image-%d", n), n)).ID)
	}
	active := func() []int64 {
		refs, _, err := db.Store.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: store.AllTenants(), PolicyID: "p"}, store.Page{})
		require.NoError(t, err)
		out := make([]int64, len(refs))
		for i, ref := range refs {
			out[i] = ref.ID
		}
		return out
	}
	rows := func() int64 { return storetest.Value[int64](t, db, `SELECT count(*) FROM policy_resources`) }

	started, ended, err := db.Store.SetPolicyResources(ctx, "p", ids[:3])
	require.NoError(t, err)
	assert.Equal(t, ids[:3], started)
	assert.Empty(t, ended)
	assert.Equal(t, ids[:3], active())

	// The same selection again: nothing starts, nothing ends, no row is written.
	started, ended, err = db.Store.SetPolicyResources(ctx, "p", ids[:3])
	require.NoError(t, err)
	assert.Empty(t, started)
	assert.Empty(t, ended)
	assert.EqualValues(t, 3, rows())

	// The selection moves: 1 is dropped, 4 is new.
	started, ended, err = db.Store.SetPolicyResources(ctx, "p", ids[1:])
	require.NoError(t, err)
	assert.Equal(t, ids[3:], started)
	assert.Equal(t, ids[:1], ended)
	assert.Equal(t, ids[1:], active())
	assert.EqualValues(t, 4, rows(), "the ended reference stays as history")
	assert.EqualValues(t, 1, storetest.Value[int64](t, db, `SELECT count(*) FROM policy_resources WHERE ended_at IS NOT NULL AND resource_id = $1`, ids[0]))

	// 1 is selected again: a new reference beside the ended one.
	time.Sleep(10 * time.Millisecond) // a reference is identified by its start
	started, ended, err = db.Store.SetPolicyResources(ctx, "p", ids)
	require.NoError(t, err)
	assert.Equal(t, ids[:1], started)
	assert.Empty(t, ended)
	assert.EqualValues(t, 5, rows())

	// Nothing selected ends everything and deletes nothing.
	started, ended, err = db.Store.SetPolicyResources(ctx, "p", nil)
	require.NoError(t, err)
	assert.Empty(t, started)
	assert.Equal(t, ids, ended)
	assert.Empty(t, active())
	assert.EqualValues(t, 5, rows())

	t.Run("a policy that is unknown or deleted gets no references", func(t *testing.T) {
		_, _, err := db.Store.SetPolicyResources(ctx, "unknown", ids)
		require.ErrorIs(t, err, store.ErrNotFound)

		putPolicy(t, db, "gone", "")
		_, err = db.Store.DeletePolicy(ctx, "gone")
		require.NoError(t, err)
		_, _, err = db.Store.SetPolicyResources(ctx, "gone", ids)
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'gone'`))
	})
}

func Test_Integration_DeletePolicy(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	putPolicy(t, db, "p", "team-a")
	a, b := upsert(t, db, usage("1.0.0", "a", 1)), upsert(t, db, usage("1.0.0", "b", 2))
	_, _, err := db.Store.SetPolicyResources(ctx, "p", []int64{a.ID, b.ID})
	require.NoError(t, err)

	ended, err := db.Store.DeletePolicy(ctx, "p")
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{a.ID, b.ID}, ended)

	deleted, err := db.Store.GetPolicy(ctx, "p")
	require.NoError(t, err)
	require.NotNil(t, deleted.DeletedAt, "the row stays, marked deleted")
	assert.EqualValues(t, 2, storetest.Value[int64](t, db, `SELECT count(*) FROM policy_resources WHERE ended_at IS NOT NULL`))
	assert.EqualValues(t, 2, storetest.Value[int64](t, db, `SELECT count(*) FROM resources`))

	_, err = db.Store.DeletePolicy(ctx, "p")
	require.ErrorIs(t, err, store.ErrNotFound, "deleted already")
	_, err = db.Store.DeletePolicy(ctx, "unknown")
	require.ErrorIs(t, err, store.ErrNotFound)

	// A deleted policy is neither listed nor expanded.
	listed, _, err := db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: store.AllTenants()}, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, listed)
	listed, _, err = db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: store.AllTenants(), IncludeDeleted: true}, store.Page{})
	require.NoError(t, err)
	assert.Len(t, listed, 1)
	due, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
	require.NoError(t, err)
	assert.Nil(t, due)

	// Putting it again brings it back: a new generation, due at once, the old references stay ended.
	back, changed, err := db.Store.PutPolicy(ctx, store.PolicyInput{ID: "p", Tenant: "team-a", Spec: deleted.Spec})
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Nil(t, back.DeletedAt)
	assert.Equal(t, deleted.Generation+1, back.Generation)
	assert.Equal(t, deleted.CreatedAt, back.CreatedAt)
}

func Test_Integration_Expansion(t *testing.T) {
	t.Parallel()

	t.Run("the policy due longest is claimed and held for the lease", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		for i, id := range []string{"newest", "oldest", "middle", "later"} {
			putPolicy(t, db, id, "")
			db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() + make_interval(mins => $2) WHERE id = $1`,
				id, []int{-1, -30, -10, 60}[i])
		}

		var order []string
		for {
			p, err := db.Store.ClaimDuePolicy(ctx, 10*time.Minute)
			require.NoError(t, err)
			if p == nil {
				break
			}
			order = append(order, p.ID)
			assert.InDelta(t, 600, time.Until(p.NextExpandAt).Seconds(), 30, "the claim is a lease")
		}
		assert.Equal(t, []string{"oldest", "middle", "newest"}, order, "a claimed policy is not claimed again, one that is not due not at all")

		// A claimer that died: when its lease is over the policy is due again.
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '1 second' WHERE id = 'middle'`)
		again, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, again)
		assert.Equal(t, "middle", again.ID)
	})

	t.Run("claimers skip what another transaction is claiming", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		for i, id := range []string{"first", "second"} {
			putPolicy(t, db, id, "")
			db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - make_interval(mins => $2) WHERE id = $1`, id, 10-i)
		}

		inside := make(chan string)
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				p, err := tx.ClaimDuePolicy(ctx, time.Minute)
				if err != nil {
					return err
				}
				inside <- p.ID
				<-release
				return nil
			})
		}()
		var held string
		select {
		case held = <-inside:
		case err := <-done:
			require.NoError(t, err)
			t.Fatal("the transaction ended before it claimed")
		}
		assert.Equal(t, "first", held)

		// The row of "first" is locked by a transaction that has not committed: this
		// claim must neither wait for it nor return it.
		start := time.Now()
		other, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, other)
		assert.Equal(t, "second", other.ID)
		assert.Less(t, time.Since(start), 5*time.Second, "the claim waited for the locked row")

		none, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		assert.Nil(t, none)
		close(release)
		require.NoError(t, <-done)
	})

	t.Run("many claimers, every policy once", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		const policies, claimers = 60, 12
		db.Exec(t, `INSERT INTO scan_policies (id, spec, next_expand_at)
			SELECT 'p' || g, '{}', now() - make_interval(secs => g) FROM generate_series(1, $1) g`, policies)
		var mu sync.Mutex
		seen := make(map[string]int)
		var wg sync.WaitGroup
		for range claimers {
			wg.Go(func() {
				for {
					p, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
					if err != nil {
						t.Errorf("claim: %v", err)
						return
					}
					if p == nil {
						return
					}
					mu.Lock()
					seen[p.ID]++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		assert.Len(t, seen, policies)
		for id, n := range seen {
			assert.Equal(t, 1, n, "policy %s", id)
		}
	})

	t.Run("finishing records the outcome", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		put, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{
			ID: "p", Spec: jsontext.Value(`{"component":"c"}`), Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		})
		require.NoError(t, err)
		claimed, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.Equal(t, put.Traceparent, claimed.Traceparent, "the expansion continues the trace of the put")

		// The first expansion fails twice.
		next := time.Now().Add(2 * time.Minute)
		require.NoError(t, db.Store.FinishExpansion(ctx, "p", claimed.Generation, next, "registry unreachable"))
		failed, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.Equal(t, "registry unreachable", failed.LastError)
		assert.Equal(t, 1, failed.ExpansionFailures)
		assert.Nil(t, failed.LastExpandedAt)
		assert.WithinDuration(t, next, failed.NextExpandAt, time.Second)
		assert.Empty(t, failed.Traceparent, "the trace context is used once")
		assert.NotNil(t, failed.SummaryDirtyAt, "an expansion makes the summary stale")
		assert.Positive(t, failed.SummaryRevision, "a new error must reach the clients that follow revisions")

		require.NoError(t, db.Store.FinishExpansion(ctx, "p", claimed.Generation, next, "registry unreachable"))
		failedAgain, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.Equal(t, 2, failedAgain.ExpansionFailures)
		assert.Equal(t, failed.SummaryRevision, failedAgain.SummaryRevision, "the same error is no news")

		// Then it succeeds.
		require.NoError(t, db.Store.FinishExpansion(ctx, "p", claimed.Generation, next, ""))
		ok, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.Empty(t, ok.LastError)
		assert.Zero(t, ok.ExpansionFailures)
		require.NotNil(t, ok.LastExpandedAt)
		assert.WithinDuration(t, time.Now(), *ok.LastExpandedAt, time.Minute)
		assert.Greater(t, ok.SummaryRevision, failed.SummaryRevision, "the error going away is news as well")

		require.ErrorIs(t, db.Store.FinishExpansion(ctx, "unknown", 1, next, ""), store.ErrNotFound)
	})

	t.Run("a policy put during its expansion stays due", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		putPolicy(t, db, "p", "")
		claimed, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)

		// A long expansion extends its lease while it works.
		require.NoError(t, db.Store.ExtendExpansion(ctx, "p", claimed.Generation, time.Hour))
		extended, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.InDelta(t, time.Hour.Seconds(), time.Until(extended.NextExpandAt).Seconds(), 60)
		none, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		assert.Nil(t, none)

		changed, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{
			ID: "p", Spec: jsontext.Value(`{"component":"other"}`), Traceparent: "00-11111111111111111111111111111111-2222222222222222-01",
		})
		require.NoError(t, err)
		require.Equal(t, claimed.Generation+1, changed.Generation)

		// The expansion learns of it when it extends its lease, and does not push the policy out again.
		require.ErrorIs(t, db.Store.ExtendExpansion(ctx, "p", claimed.Generation, time.Hour), store.ErrLeaseLost)
		stillDue, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.False(t, stillDue.NextExpandAt.After(time.Now().Add(time.Minute)))

		// The expansion that worked on the old spec finishes.
		require.NoError(t, db.Store.FinishExpansion(ctx, "p", claimed.Generation, time.Now().Add(time.Hour), ""))
		got, err := db.Store.GetPolicy(ctx, "p")
		require.NoError(t, err)
		assert.False(t, got.NextExpandAt.After(time.Now().Add(time.Minute)), "the new spec was not expanded yet")
		assert.Equal(t, changed.Traceparent, got.Traceparent, "the trace context of the put is still to be picked up")

		next, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, next)
		assert.Equal(t, changed.Generation, next.Generation)
	})

	t.Run("the expansion lag is the wait of the policy due longest", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		lag, err := db.Store.ExpansionLag(ctx)
		require.NoError(t, err)
		assert.Zero(t, lag)

		putPolicy(t, db, "due", "")
		putPolicy(t, db, "later", "")
		putPolicy(t, db, "deleted", "")
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '20 minutes' WHERE id = 'due'`)
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() + interval '20 minutes' WHERE id = 'later'`)
		db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '2 hours', deleted_at = now() WHERE id = 'deleted'`)
		lag, err = db.Store.ExpansionLag(ctx)
		require.NoError(t, err)
		assert.InDelta(t, (20 * time.Minute).Seconds(), lag.Seconds(), 30)
	})
}

func Test_Integration_Summaries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// fixture: policies a and b select r1; b also selects r2; c selects nothing.
	fixture := func(t *testing.T) (db *storetest.DB, r1, r2 store.ResourceRef) {
		t.Helper()
		db = storetest.New(t)
		for _, id := range []string{"a", "b", "c"} {
			putPolicy(t, db, id, "")
		}
		r1, r2 = upsert(t, db, usage("1.0.0", "one", 1)), upsert(t, db, usage("1.0.0", "two", 2))
		_, _, err := db.Store.SetPolicyResources(t.Context(), "a", []int64{r1.ID})
		require.NoError(t, err)
		_, _, err = db.Store.SetPolicyResources(t.Context(), "b", []int64{r1.ID, r2.ID})
		require.NoError(t, err)
		return db, r1, r2
	}
	dirty := func(t *testing.T, db *storetest.DB) []string {
		t.Helper()
		var ids []string
		rows, err := db.Pool.Query(t.Context(), `SELECT id FROM scan_policies WHERE summary_dirty_at IS NOT NULL ORDER BY id`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}

	t.Run("marking dirty reaches the policies that select the resources", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := fixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, nil))
		assert.Empty(t, dirty(t, db))

		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r2.ID}))
		assert.Equal(t, []string{"b"}, dirty(t, db))
		since := storetest.Value[time.Time](t, db, `SELECT summary_dirty_at FROM scan_policies WHERE id = 'b'`)

		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))
		assert.Equal(t, []string{"a", "b"}, dirty(t, db))
		assert.Equal(t, since, storetest.Value[time.Time](t, db, `SELECT summary_dirty_at FROM scan_policies WHERE id = 'b'`),
			"a summary that is dirty keeps the time since when")
	})

	t.Run("marking by artifact, and not through ended references", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := fixture(t)
		_, _, err := db.Store.SetPolicyResources(ctx, "b", []int64{r2.ID}) // b drops r1
		require.NoError(t, err)
		require.NoError(t, db.Store.MarkArtifactDirty(ctx, *r1.ArtifactID))
		assert.Equal(t, []string{"a"}, dirty(t, db))
	})

	t.Run("the dirty mark of a change is not lost to a summariser that runs meanwhile", func(t *testing.T) {
		t.Parallel()
		db, r1, _ := fixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))

		// A change is being committed: it has marked the policies dirty in its transaction.
		marked := make(chan struct{})
		commit := make(chan struct{})
		changeDone := make(chan error, 1)
		go func() {
			changeDone <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				if err := tx.MarkDirty(ctx, []int64{r1.ID}); err != nil {
					return err
				}
				close(marked)
				<-commit
				return nil
			})
		}()
		<-marked

		// The summariser runs while that transaction is open: the policies it holds are skipped.
		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			claimed, err := tx.ClaimDirty(ctx, 0, 10)
			require.NoError(t, err)
			assert.Empty(t, claimed, "a summary was computed without the change that is being committed")
			return nil
		})
		require.NoError(t, err)
		close(commit)
		require.NoError(t, <-changeDone)
		assert.Equal(t, []string{"a", "b"}, dirty(t, db))
	})

	t.Run("claim, save, and a revision only for a summary that changed", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := fixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))
		db.Exec(t, `UPDATE scan_policies SET summary_dirty_at = now() - interval '1 minute' WHERE id = 'a'`)

		// Debounce: only what has been dirty long enough.
		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			claimed, err := tx.ClaimDirty(ctx, 30*time.Second, 10)
			require.NoError(t, err)
			require.Len(t, claimed, 1)
			assert.Equal(t, "a", claimed[0].ID)
			return nil
		})
		require.NoError(t, err)

		summary := jsontext.Value(`{"resources":1,"findings":[]}`)
		var first int64
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			claimed, err := tx.ClaimDirty(ctx, 0, 10)
			require.NoError(t, err)
			require.Len(t, claimed, 2)
			assert.Equal(t, "a", claimed[0].ID, "dirty longest first")
			for _, p := range claimed {
				revision, changed, err := tx.SaveSummary(ctx, p.ID, summary)
				require.NoError(t, err)
				assert.True(t, changed)
				assert.Greater(t, revision, first, "revisions increase")
				first = revision
			}
			return nil
		})
		require.NoError(t, err)
		assert.Empty(t, dirty(t, db))

		// The same summary again: the mark is cleared, the revision stays.
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r2.ID}))
		revision, changed, err := db.Store.SaveSummary(ctx, "b", jsontext.Value(`{"findings": [], "resources": 1}`))
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, first, revision)
		assert.Empty(t, dirty(t, db))

		// Another summary: a new revision.
		revision, changed, err = db.Store.SaveSummary(ctx, "b", jsontext.Value(`{"resources":2,"findings":[]}`))
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Greater(t, revision, first)
		got, err := db.Store.GetPolicy(ctx, "b")
		require.NoError(t, err)
		assert.JSONEq(t, `{"resources":2,"findings":[]}`, string(got.Summary))
		assert.Equal(t, revision, got.SummaryRevision)

		_, _, err = db.Store.SaveSummary(ctx, "unknown", summary)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("two summarisers claim different policies", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := fixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))

		firstClaimed := make(chan []store.Policy)
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				claimed, err := tx.ClaimDirty(ctx, 0, 1)
				if err != nil {
					return err
				}
				firstClaimed <- claimed
				<-release
				return nil
			})
		}()
		first := <-firstClaimed
		require.Len(t, first, 1)

		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			second, err := tx.ClaimDirty(ctx, 0, 10)
			require.NoError(t, err)
			require.Len(t, second, 1, "the other summariser's policy is skipped, not waited for")
			assert.NotEqual(t, first[0].ID, second[0].ID)
			return nil
		})
		require.NoError(t, err)
		close(release)
		require.NoError(t, <-done)
	})

	t.Run("the age of the oldest dirty summary", func(t *testing.T) {
		t.Parallel()
		db, r1, _ := fixture(t)
		age, err := db.Store.SummaryDirtyAge(ctx)
		require.NoError(t, err)
		assert.Zero(t, age)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))
		db.Exec(t, `UPDATE scan_policies SET summary_dirty_at = now() - interval '7 minutes' WHERE id = 'a'`)
		age, err = db.Store.SummaryDirtyAge(ctx)
		require.NoError(t, err)
		assert.InDelta(t, (7 * time.Minute).Seconds(), age.Seconds(), 30)
	})
}

func Test_Integration_ListPolicies(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	for _, p := range []struct{ id, tenant, cluster string }{
		{"prod.a.one", "prod/a", "prod"},
		{"prod.a.two", "prod/a", "prod"},
		{"prod.b.one", "prod/b", "prod"},
		{"dev.a.one", "dev/a", "dev"},
		{"api-made", "", ""},
	} {
		_, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{
			ID: p.id, Tenant: p.tenant, Origin: store.PolicyOrigin{Cluster: p.cluster}, Spec: jsontext.Value(`{}`),
		})
		require.NoError(t, err)
	}
	// Summaries arrive in this order; api-made and prod.a.two never get one.
	for i, id := range []string{"prod.b.one", "dev.a.one", "prod.a.one"} {
		_, _, err := db.Store.SaveSummary(ctx, id, jsontext.Value(fmt.Sprintf(`{"resources":%d}`, i+1)))
		require.NoError(t, err)
	}
	ids := func(policies []store.Policy) []string {
		out := make([]string, len(policies))
		for i, p := range policies {
			out[i] = p.ID
		}
		return out
	}
	list := func(t *testing.T, f store.PolicyFilter) []string {
		t.Helper()
		policies, next, err := db.Store.ListPolicies(ctx, f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return ids(policies)
	}

	all := store.AllTenants()
	assert.Equal(t, []string{"api-made", "prod.a.two", "prod.b.one", "dev.a.one", "prod.a.one"}, list(t, store.PolicyFilter{Visible: all}),
		"ordered by summary revision, then id")
	assert.Equal(t, []string{"prod.a.two", "prod.b.one", "prod.a.one"}, list(t, store.PolicyFilter{Visible: all, OriginCluster: "prod"}))
	assert.Equal(t, []string{"prod.a.two", "prod.a.one"}, list(t, store.PolicyFilter{Visible: store.OnlyTenants("prod/a")}))
	assert.Equal(t, []string{"api-made"}, list(t, store.PolicyFilter{Visible: store.OnlyTenants("")}))
	assert.Empty(t, list(t, store.PolicyFilter{}), "the zero value of Tenants sees nothing")

	t.Run("a poller follows revisions", func(t *testing.T) {
		since := int64(0)
		assert.Equal(t, []string{"prod.b.one", "prod.a.one"}, list(t, store.PolicyFilter{Visible: all, OriginCluster: "prod", SinceRevision: &since}))

		seen, _, err := db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: all, SinceRevision: &since}, store.Page{})
		require.NoError(t, err)
		cursor := seen[len(seen)-1].SummaryRevision
		assert.Empty(t, list(t, store.PolicyFilter{Visible: all, SinceRevision: &cursor}), "nothing changed since")

		_, _, err = db.Store.SaveSummary(ctx, "prod.b.one", jsontext.Value(`{"resources":9}`))
		require.NoError(t, err)
		assert.Equal(t, []string{"prod.b.one"}, list(t, store.PolicyFilter{Visible: all, SinceRevision: &cursor}))
	})

	t.Run("pages", func(t *testing.T) {
		var got []string
		page := store.Page{Size: 2}
		for {
			policies, next, err := db.Store.ListPolicies(ctx, store.PolicyFilter{Visible: all}, page)
			require.NoError(t, err)
			got = append(got, ids(policies)...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Equal(t, []string{"api-made", "prod.a.two", "dev.a.one", "prod.a.one", "prod.b.one"}, got)
	})

	t.Run("the policies that select a resource", func(t *testing.T) {
		r := upsert(t, db, usage("1.0.0", "image", 1))
		_, _, err := db.Store.SetPolicyResources(ctx, "prod.a.one", []int64{r.ID})
		require.NoError(t, err)
		_, _, err = db.Store.SetPolicyResources(ctx, "dev.a.one", []int64{r.ID})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"dev.a.one", "prod.a.one"}, list(t, store.PolicyFilter{Visible: all, ResourceID: r.ID}))

		tenants, err := db.Store.ListTenants(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "dev/a", "prod/a", "prod/b"}, tenants)
	})
}

func Test_Integration_InTx(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	errAbort := errors.New("abort")
	err := db.Store.InTx(ctx, func(tx *store.Tx) error {
		_, _, err := tx.PutPolicy(ctx, store.PolicyInput{ID: "p", Spec: jsontext.Value(`{}`)})
		require.NoError(t, err)
		_, err = tx.GetPolicy(ctx, "p")
		require.NoError(t, err, "a transaction sees its own writes")
		_, err = db.Store.GetPolicy(ctx, "p")
		require.ErrorIs(t, err, store.ErrNotFound, "nobody else does before the commit")
		return errAbort
	})
	require.ErrorIs(t, err, errAbort)
	_, err = db.Store.GetPolicy(ctx, "p")
	require.ErrorIs(t, err, store.ErrNotFound, "an error rolls everything back")

	require.Panics(t, func() {
		_ = db.Store.InTx(ctx, func(tx *store.Tx) error {
			_, _, _ = tx.PutPolicy(ctx, store.PolicyInput{ID: "p", Spec: jsontext.Value(`{}`)})
			panic("boom")
		})
	})
	_, err = db.Store.GetPolicy(ctx, "p")
	require.ErrorIs(t, err, store.ErrNotFound, "a panic rolls everything back")

	require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
		_, _, err := tx.PutPolicy(ctx, store.PolicyInput{ID: "p", Spec: jsontext.Value(`{}`)})
		return err
	}))
	_, err = db.Store.GetPolicy(ctx, "p")
	require.NoError(t, err)
}
