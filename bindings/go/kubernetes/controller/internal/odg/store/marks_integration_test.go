package store_test

import (
	"context"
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
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// bounded is how long a test waits for something that must not wait for anything: long
// enough for a loaded machine, short enough that a wait for a lock fails the test instead
// of hanging it.
const bounded = 30 * time.Second

// summaryFixture: policies a and b select r1; b also selects r2; c selects nothing.
func summaryFixture(t *testing.T) (db *storetest.DB, r1, r2 store.ResourceRef) {
	t.Helper()
	db = storetest.New(t)
	for _, id := range []string{"a", "b", "c"} {
		putPolicy(t, db, id, "")
	}
	r1, r2 = upsert(t, db, usage("1.0.0", "one", 1)), upsert(t, db, usage("1.0.0", "two", 2))
	setResources(t, db, "a", r1.ID)
	setResources(t, db, "b", r1.ID, r2.ID)
	clean(t, db)
	return db, r1, r2
}

func Test_Integration_SummaryMarks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("marking dirty reaches the policies that select the resources", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := summaryFixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, nil))
		assert.Empty(t, dirty(t, db))

		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r2.ID}))
		assert.Equal(t, []string{"b"}, dirty(t, db))
		since := storetest.Value[time.Time](t, db, `SELECT dirty_at FROM summary_marks WHERE policy_id = 'b'`)
		seq := storetest.Value[int64](t, db, `SELECT dirty_seq FROM summary_marks WHERE policy_id = 'b'`)
		policy, err := db.Store.GetPolicy(ctx, "b")
		require.NoError(t, err)
		require.NotNil(t, policy.SummaryDirtyAt)
		assert.True(t, since.Equal(*policy.SummaryDirtyAt))

		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))
		assert.Equal(t, []string{"a", "b"}, dirty(t, db))
		assert.Equal(t, since, storetest.Value[time.Time](t, db, `SELECT dirty_at FROM summary_marks WHERE policy_id = 'b'`),
			"a summary that is dirty keeps the time since when")
		assert.Greater(t, storetest.Value[int64](t, db, `SELECT dirty_seq FROM summary_marks WHERE policy_id = 'b'`), seq,
			"and every mark gets a higher number")
	})

	t.Run("marking by artifact, and not through ended references", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := summaryFixture(t)
		setResources(t, db, "b", r2.ID) // b drops r1
		clean(t, db)
		require.NoError(t, db.Store.MarkArtifactDirty(ctx, *r1.ArtifactID))
		assert.Equal(t, []string{"a"}, dirty(t, db))
	})

	t.Run("the marks of a transaction are written when it commits, once", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := summaryFixture(t)
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			// In any order, as often as the methods of a transaction like.
			for _, ids := range [][]int64{{r2.ID}, {r1.ID}, {r2.ID, r1.ID}} {
				if err := tx.MarkDirty(ctx, ids); err != nil {
					return err
				}
			}
			if err := tx.MarkArtifactDirty(ctx, *r1.ArtifactID); err != nil {
				return err
			}
			assert.Empty(t, dirty(t, db), "nobody sees a mark before the change it belongs to is committed")
			return nil
		}))
		assert.Equal(t, []string{"a", "b"}, dirty(t, db))
		assert.Equal(t, 2, count(t, db, `SELECT count(DISTINCT dirty_seq) FROM summary_marks WHERE dirty_seq IS NOT NULL`))

		clean(t, db)
		errAbort := errors.New("abort")
		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			if err := tx.MarkDirty(ctx, []int64{r1.ID}); err != nil {
				return err
			}
			return errAbort
		})
		require.ErrorIs(t, err, errAbort)
		assert.Empty(t, dirty(t, db), "a transaction that is rolled back marks nothing")
	})

	t.Run("the age of the oldest dirty summary", func(t *testing.T) {
		t.Parallel()
		db, r1, _ := summaryFixture(t)
		age, err := db.Store.SummaryDirtyAge(ctx)
		require.NoError(t, err)
		assert.Zero(t, age)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))
		db.Exec(t, `UPDATE summary_marks SET dirty_at = now() - interval '7 minutes' WHERE policy_id = 'a'`)
		age, err = db.Store.SummaryDirtyAge(ctx)
		require.NoError(t, err)
		assert.InDelta(t, (7 * time.Minute).Seconds(), age.Seconds(), 30)
	})
}

func Test_Integration_SummaryClaims(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	summary := jsontext.Value(`{"resources":1,"findings":[]}`)
	ids := func(claimed []store.DirtyPolicy) []string {
		out := make([]string, len(claimed))
		for i, p := range claimed {
			out[i] = p.ID
		}
		return out
	}

	t.Run("claim, save, and a revision only for a summary that changed", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := summaryFixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))
		// Marks of "now" get an age: a has been dirty for ten minutes, b for one.
		db.Exec(t, `UPDATE summary_marks SET dirty_at = now() - interval '10 minutes' WHERE policy_id = 'a'`)
		db.Exec(t, `UPDATE summary_marks SET dirty_at = now() - interval '1 minute' WHERE policy_id = 'b'`)

		// Debounce: only what has been dirty long enough.
		claimed, err := db.Store.ClaimDirty(ctx, 5*time.Minute, 10, lease)
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, ids(claimed))
		assert.InDelta(t, (10 * time.Minute).Seconds(), db.Now(t).Sub(claimed[0].DirtyAt).Seconds(), 60)

		// What is claimed is not claimed again while the lease runs.
		rest, err := db.Store.ClaimDirty(ctx, 0, 10, lease)
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, ids(rest))
		none, err := db.Store.ClaimDirty(ctx, 0, 10, lease)
		require.NoError(t, err)
		assert.Empty(t, none)

		first, changed, err := db.Store.SaveSummary(ctx, "a", summary, nil, claimed[0].Seq)
		require.NoError(t, err)
		assert.True(t, changed)
		second, changed, err := db.Store.SaveSummary(ctx, "b", summary, nil, rest[0].Seq)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Greater(t, second, first, "revisions increase")
		assert.Empty(t, dirty(t, db))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM summary_marks WHERE claimed_until IS NOT NULL`), "a save ends the claim")

		// The same summary again, in other words: the mark is cleared, the revision stays.
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r2.ID}))
		again := claimDirty(t, db, 10)
		require.Equal(t, []string{"b"}, ids(again))
		revision, changed, err := db.Store.SaveSummary(ctx, "b", jsontext.Value(`{"findings": [], "resources": 1}`), nil, again[0].Seq)
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, second, revision)
		assert.Empty(t, dirty(t, db))

		// Another summary: a new revision.
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r2.ID}))
		again = claimDirty(t, db, 10)
		revision, changed, err = db.Store.SaveSummary(ctx, "b", jsontext.Value(`{"resources":2,"findings":[]}`), nil, again[0].Seq)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Greater(t, revision, second)
		got, err := db.Store.GetPolicy(ctx, "b")
		require.NoError(t, err)
		assert.JSONEq(t, `{"resources":2,"findings":[]}`, string(got.Summary))
		assert.Equal(t, revision, got.SummaryRevision)
		assert.Nil(t, got.SummaryDirtyAt)

		_, _, err = db.Store.SaveSummary(ctx, "unknown", summary, nil, 1)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, _, err = db.Store.SaveSummary(ctx, "c", summary, nil, 1)
		require.ErrorIs(t, err, store.ErrLeaseLost, "a summary that was never claimed")
		_, _, err = db.Store.SaveSummary(ctx, "b", summary, nil, again[0].Seq)
		require.ErrorIs(t, err, store.ErrLeaseLost, "a claim is good for one save")
	})

	t.Run("dirty longest first, and no more than asked for", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		const policies = 5
		for n := 1; n <= policies; n++ {
			id := fmt.Sprintf("p%d", n)
			putPolicy(t, db, id, "")
			db.Exec(t, `INSERT INTO summary_marks (policy_id, dirty_seq, dirty_at)
				VALUES ($1, nextval('summary_mark_seq'), now() - make_interval(hours => $2))`, id, n)
		}
		claimed, err := db.Store.ClaimDirty(ctx, 0, 2, lease)
		require.NoError(t, err)
		assert.Equal(t, []string{"p5", "p4"}, ids(claimed))
		claimed, err = db.Store.ClaimDirty(ctx, 0, 10, lease)
		require.NoError(t, err)
		assert.Equal(t, []string{"p3", "p2", "p1"}, ids(claimed))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM summary_marks WHERE claim_seq <= dirty_seq`),
			"a claim has a higher number than every mark that was set before it")

		// A deleted policy is summarised one last time.
		putPolicy(t, db, "gone", "")
		r := upsert(t, db, usage("1.0.0", "one", 1))
		setResources(t, db, "gone", r.ID)
		_, err = db.Store.DeletePolicy(ctx, "gone")
		require.NoError(t, err)
		last := claimDirty(t, db, 10)
		require.Equal(t, []string{"gone"}, ids(last))
		_, _, err = db.Store.SaveSummary(ctx, "gone", jsontext.Value(`{"resources":0}`), nil, last[0].Seq)
		require.NoError(t, err)
	})

	t.Run("a change that is marked while the summary is computed is not lost", func(t *testing.T) {
		t.Parallel()
		db, r1, _ := summaryFixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))
		claimed := claimDirty(t, db, 10)
		require.Equal(t, []string{"a", "b"}, ids(claimed))

		// The summariser is computing. A change is committed meanwhile, and marks a again.
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))

		for _, p := range claimed {
			_, changed, err := db.Store.SaveSummary(ctx, p.ID, summary, nil, p.Seq)
			require.NoError(t, err, "the summary is saved all the same: it is newer than the one before")
			assert.True(t, changed)
		}
		assert.Equal(t, []string{"a", "b"}, dirty(t, db), "but the policies stay dirty: the summary was computed without the change")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM summary_marks WHERE dirty_at > claimed_at`),
			"dirty since the claim at the latest")

		// They are claimed again at once, and this time nothing happens meanwhile.
		again, err := db.Store.ClaimDirty(ctx, 0, 10, lease)
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, ids(again))
		for i, p := range again {
			assert.Greater(t, p.Seq, claimed[i].Seq)
			_, changed, err := db.Store.SaveSummary(ctx, p.ID, summary, nil, p.Seq)
			require.NoError(t, err)
			assert.False(t, changed)
		}
		assert.Empty(t, dirty(t, db))
	})

	t.Run("a change that commits after the summary was computed is not lost", func(t *testing.T) {
		t.Parallel()
		db, r1, _ := summaryFixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID}))

		// A change is being committed: its transaction has done its work, which makes the
		// summaries stale, and is still open.
		var once sync.Once
		working := make(chan struct{})
		commit := make(chan struct{})
		changeDone := make(chan error, 1)
		go func() {
			changeDone <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				if err := tx.MarkDirty(ctx, []int64{r1.ID}); err != nil {
					return err
				}
				once.Do(func() { close(working) })
				<-commit
				return nil
			})
		}()
		<-working

		// The summariser claims and computes meanwhile: what it reads is without the change.
		claimed := claimDirty(t, db, 10)
		require.Equal(t, []string{"a", "b"}, ids(claimed))
		close(commit)
		require.NoError(t, <-changeDone)

		for _, p := range claimed {
			_, _, err := db.Store.SaveSummary(ctx, p.ID, summary, nil, p.Seq)
			require.NoError(t, err)
		}
		assert.Equal(t, []string{"a", "b"}, dirty(t, db), "the mark of the change came after the claim and survives the save")
	})

	t.Run("two summarisers do not compute the same summary, and one that died is replaced", func(t *testing.T) {
		t.Parallel()
		db, r1, r2 := summaryFixture(t)
		require.NoError(t, db.Store.MarkDirty(ctx, []int64{r1.ID, r2.ID}))
		db.Exec(t, `UPDATE summary_marks SET dirty_at = now() - interval '2 hours' WHERE policy_id = 'a'`)
		db.Exec(t, `UPDATE summary_marks SET dirty_at = now() - interval '1 hour' WHERE policy_id = 'b'`)

		// Many summarisers at once: every dirty summary goes to exactly one of them.
		const summarisers = 8
		var (
			mu  sync.Mutex
			got = map[string]int{}
			wg  sync.WaitGroup
		)
		byWhom := map[string]store.DirtyPolicy{}
		for range summarisers {
			wg.Go(func() {
				claimed, err := db.Store.ClaimDirty(ctx, 0, 1, time.Hour)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				for _, p := range claimed {
					got[p.ID]++
					byWhom[p.ID] = p
				}
			})
		}
		wg.Wait()
		require.Equal(t, map[string]int{"a": 1, "b": 1}, got)

		// The one that has a dies: its lease runs out, and a is claimed again.
		db.Exec(t, `UPDATE summary_marks SET claimed_until = now() - interval '1 hour' WHERE policy_id = 'a'`)
		retried, err := db.Store.ClaimDirty(ctx, 0, 10, time.Hour)
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, ids(retried), "b is still held")
		assert.Greater(t, retried[0].Seq, byWhom["a"].Seq)

		// It was only slow after all, and comes with its summary: it is refused, in a
		// transaction of the caller as well, which stays usable and holds nothing of it.
		_, _, err = db.Store.SaveSummary(ctx, "a", jsontext.Value(`{"resources":"stale"}`), nil, byWhom["a"].Seq)
		require.ErrorIs(t, err, store.ErrLeaseLost)
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			if _, _, err := tx.SaveSummary(ctx, "a", jsontext.Value(`{"resources":"stale"}`), nil, byWhom["a"].Seq); !errors.Is(err, store.ErrLeaseLost) {
				return fmt.Errorf("a late save in a transaction: %w", err)
			}
			_, err := tx.GetPolicy(ctx, "a")
			return err
		}))
		stored, err := db.Store.GetPolicy(ctx, "a")
		require.NoError(t, err)
		assert.JSONEq(t, `{}`, string(stored.Summary))
		assert.Zero(t, stored.SummaryRevision)

		_, changed, err := db.Store.SaveSummary(ctx, "a", summary, nil, retried[0].Seq)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, []string{"b"}, dirty(t, db))
	})
}

// A summariser holds a claim and is busy computing, for as long as it likes. Nothing
// waits for it: reports are committed, rescorings are made (which takes the lock that
// orders assessing exclusively) and tasks end, each within a bound that only holds when
// no lock is in the way.
func Test_Integration_SummariserHoldsNoLock(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	res := usage("1.0.0", "img", 1)
	ref := upsert(t, db, res)
	selected(t, db, "app", "", ref.ID)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))

	claimed := claimDirty(t, db, 10)
	require.Len(t, claimed, 1)
	// The summariser computes: it reads, here in a transaction that stays open, which is
	// more than a summariser needs to hold.
	var once sync.Once
	reading := make(chan struct{})
	finish := make(chan struct{})
	computed := make(chan error, 1)
	go func() {
		computed <- db.Store.InTx(ctx, func(tx *store.Tx) error {
			_, err := tx.PolicySummary(ctx, "app")
			once.Do(func() { close(reading) })
			<-finish
			return err
		})
	}()
	<-reading
	defer func() {
		// Whatever fails: the summariser is let go before the database of the test is.
		select {
		case <-finish:
		default:
			close(finish)
		}
	}()

	within, cancel := context.WithTimeout(ctx, bounded)
	defer cancel()
	// A changed report: findings, assessments under the shared triage lock, and the mark.
	task := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *ref.ArtifactID})
	db.Settle(t)
	held, err := db.Store.Claim(within, trivy, "worker", lease, false)
	require.NoError(t, err)
	require.Equal(t, task.ID, held.ID)
	changed, err := db.Store.CommitScan(within, store.CommitScanParams{
		ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
		Report:       reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		Task:         &store.TaskLease{ID: held.ID, Owner: "worker"},
	})
	require.NoError(t, err, "a commit waits for the summariser")
	assert.Equal(t, 1, changed.Opened)
	// A rescoring: the triage lock, exclusively. It does not queue behind the summariser,
	// and the commits after it do not queue behind it.
	_, err = db.Store.CreateRescoring(within, store.NewRescoring{
		FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
		Scope: triage.ScopeFor(res, triage.ScopeGlobal), Severity: "LOW", Comment: "because",
	})
	require.NoError(t, err, "a rescoring waits for the summariser")
	unchanged, err := db.Store.CommitScan(within, store.CommitScanParams{
		ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
		Report:       reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	})
	require.NoError(t, err)
	assert.True(t, unchanged.Unchanged)
	require.NoError(t, within.Err())

	close(finish)
	require.NoError(t, <-computed)
	_, _, err = db.Store.SaveSummary(ctx, "app", jsontext.Value(`{"resources":1}`), nil, claimed[0].Seq)
	require.NoError(t, err)
	assert.Equal(t, []string{"app"}, dirty(t, db), "what happened meanwhile is still to be summarised")
	assert.Zero(t, db.Store.Retried())
}

// A summary counts the scans and the tasks of the resources a policy selects. Whatever
// changes those marks the summary, also when no finding changes: a summary that was
// computed while a wave ran would otherwise keep saying that tasks are pending.
func Test_Integration_TasksAndScansMarkSummaries(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"on the store", "in a transaction"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db := newTriageDB(t)
			ctx := t.Context()
			// The policy app selects an image (artifact 1); the policy charts selects a
			// chart whose digest is not known yet.
			img := upsert(t, db, usage("1.0.0", "img", 1))
			chart := upsert(t, db, usage("1.0.0", "chart", 0))
			selected(t, db, "app", "", img.ID)
			selected(t, db, "charts", "", chart.ID)
			putPolicy(t, db, "empty", "")
			artifactID := *img.ArtifactID

			// marked runs a step and returns the summaries it made stale.
			marked := func(t *testing.T, step func(q store.Queries) error) []string {
				t.Helper()
				clean(t, db)
				if mode == "on the store" {
					require.NoError(t, step(db.Store.Queries))
				} else {
					require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error { return step(tx.Queries) }))
				}
				return dirty(t, db)
			}
			match := store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: artifactID, Priority: store.PriorityLow, Cause: store.CauseRematch}
			report := func() store.CommitScanParams {
				return store.CommitScanParams{
					ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
					Report:       reportOf(result("", vuln("openssl", "CVE-1", 9.8))),
					FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
				}
			}
			var task *store.Task
			claimIt := func(q store.Queries) error {
				db.Settle(t)
				claimed, err := q.Claim(ctx, trivy, "worker", lease, false)
				if err == nil && (claimed == nil || claimed.ID != task.ID) {
					err = errors.New("the task was not claimed")
				}
				return err
			}

			// A task is enqueued; asking for what is queued changes nothing.
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) (err error) {
				task, err = q.Enqueue(ctx, match)
				return err
			}))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				_, err := q.Enqueue(ctx, match)
				return err
			}))
			// A task that moves between pending, running and waiting is still open.
			assert.Empty(t, marked(t, claimIt))
			assert.Empty(t, marked(t, func(q store.Queries) error { return q.Heartbeat(ctx, task.ID, "worker", lease) }))
			assert.Empty(t, marked(t, func(q store.Queries) error { return q.Release(ctx, task.ID, "worker", 0, false, "busy") }))
			assert.Empty(t, marked(t, claimIt))
			assert.Empty(t, marked(t, func(q store.Queries) error { return q.Wait(ctx, task.ID, "worker", "scan-1", 0, nil) }))
			assert.Empty(t, marked(t, claimIt))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				_, err := q.UpdatePriority(ctx, task.ID, store.PriorityHigh)
				return err
			}))
			// It fails, is retried, and is finished.
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error { return q.Fail(ctx, task.ID, "worker", "scanner error") }))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				_, err := q.Retry(ctx, task.ID)
				return err
			}))
			assert.Empty(t, marked(t, claimIt))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error { return q.FinishTask(ctx, task.ID, task.Kind) }))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks`))

			// A failed task that is asked for again, and a task that is deleted.
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) (err error) {
				task, err = q.Enqueue(ctx, match)
				return err
			}))
			require.NoError(t, claimIt(db.Store.Queries))
			require.NoError(t, db.Store.Fail(ctx, task.ID, "worker", "scanner error"))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				revived, err := q.Enqueue(ctx, match)
				if err == nil && revived.State != store.TaskPending {
					err = errors.New("the failed task was not revived")
				}
				return err
			}))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				_, err := q.DeleteTasks(ctx, []int64{task.ID})
				return err
			}))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				deleted, err := q.DeleteTasks(ctx, []int64{task.ID})
				if err == nil && deleted != 0 {
					err = errors.New("the task was deleted twice")
				}
				return err
			}))

			// The task that resolves a resource matters to the policies selecting the resource.
			var resolve *store.Task
			assert.Equal(t, []string{"charts"}, marked(t, func(q store.Queries) (err error) {
				resolve, err = q.Enqueue(ctx, store.NewTask{Kind: store.TaskResolve, ResourceID: chart.ID, Priority: store.PriorityMedium, Cause: store.CauseResolve})
				return err
			}))
			assert.Equal(t, []string{"charts"}, marked(t, func(q store.Queries) error { return q.FinishTask(ctx, resolve.ID, resolve.Kind) }))

			// Scans: one that failed, a report, and the same report again, which changes no
			// finding and still is the last scan.
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				_, err := q.RecordScan(ctx, store.ScanRecord{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindContent, Status: store.ScanFailed, Error: "boom"})
				return err
			}))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				res, err := q.CommitScan(ctx, report())
				if err == nil && res.Unchanged {
					err = errors.New("the first report is unchanged")
				}
				return err
			}))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				res, err := q.CommitScan(ctx, report())
				if err == nil && !res.Unchanged {
					err = errors.New("the same report changed something")
				}
				return err
			}), "an unchanged report")
			// With its task, which ends with it.
			require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) (err error) {
				task, err = tx.Enqueue(ctx, match)
				return err
			}))
			require.NoError(t, claimIt(db.Store.Queries))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				p := report()
				p.Task = &store.TaskLease{ID: task.ID, Owner: "worker"}
				_, err := q.CommitScan(ctx, p)
				return err
			}))

			// A wave reaches every policy.
			assert.Equal(t, []string{"app", "charts", "empty"}, marked(t, func(q store.Queries) error {
				enqueued, err := q.EnqueueMatchForScanner(ctx, trivy, "")
				if err == nil && enqueued != 1 {
					err = fmt.Errorf("%d tasks enqueued", enqueued)
				}
				return err
			}))

			// The inventory: a resource is linked to an artifact, or to another one, and what
			// a policy selects changes.
			assert.Equal(t, []string{"charts"}, marked(t, func(q store.Queries) error {
				_, changed, err := q.LinkArtifact(ctx, chart.ID, digest(2), "application/vnd.oci.image.manifest.v1+json")
				if err == nil && !changed {
					err = errors.New("the link did not change")
				}
				return err
			}))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				_, _, err := q.LinkArtifact(ctx, chart.ID, digest(2), "")
				return err
			}))
			assert.Equal(t, []string{"app"}, marked(t, func(q store.Queries) error {
				_, err := q.UpsertResource(ctx, "", usage("1.0.0", "img", 3), store.OriginPolicy, repository, nil)
				return err
			}))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				_, err := q.UpsertResource(ctx, "", usage("1.0.0", "img", 3), store.OriginPolicy, repository, nil)
				return err
			}))
			app, err := db.Store.GetPolicy(ctx, "app")
			require.NoError(t, err)
			// The chart is a resource of two policies from here on, and says so: the
			// summary of the policy that selected it before is stale as well.
			assert.Equal(t, []string{"app", "charts"}, marked(t, func(q store.Queries) error {
				_, _, err := q.SetPolicyResources(ctx, "app", app.Generation, []int64{img.ID, chart.ID})
				return err
			}))
			assert.Empty(t, marked(t, func(q store.Queries) error {
				_, _, err := q.SetPolicyResources(ctx, "app", app.Generation, []int64{img.ID, chart.ID})
				return err
			}))

			// Why a usage is not linked is something its readers see, also when it was
			// not linked before for another reason.
			refuse := func(reason string) func(q store.Queries) error {
				return func(q store.Queries) error {
					_, err := q.UpsertRefusedResource(ctx, "", usage("1.0.0", "chart", 0), repository, nil, reason)
					return err
				}
			}
			assert.Equal(t, []string{"app", "charts"}, marked(t, refuse("the tenant may not read charts.example.org")), "the usage is unlinked")
			assert.Equal(t, []string{"app", "charts"}, marked(t, refuse("the tenant may not read example.org")), "another reason")
			assert.Empty(t, marked(t, refuse("the tenant may not read example.org")))

			// A policy that is deleted no longer selects what others select too.
			assert.Equal(t, []string{"charts"}, marked(t, func(q store.Queries) error {
				_, err := q.DeletePolicy(ctx, "app")
				return err
			}))
		})
	}
}

// What a summary is computed from converges: once the last task has ended, a summary
// computed then says so, and the policy is clean.
func Test_Integration_SummaryConvergesAfterAWave(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := upsert(t, db, usage("1.0.0", "img", 1))
	selected(t, db, "app", "", img.ID)
	report := func() *scan.Report { return reportOf(result("", vuln("openssl", "CVE-1", 9.8))) }
	commit(t, db, *img.ArtifactID, trivy, report())

	// summarised computes the summary the way a summariser does and returns what it says
	// about open tasks, and whether the policy is clean afterwards.
	summarised := func(t *testing.T) (open int, cleanAfter bool) {
		t.Helper()
		claimed := claimDirty(t, db, 10)
		require.Len(t, claimed, 1)
		data, err := db.Store.PolicySummary(ctx, "app")
		require.NoError(t, err)
		require.Len(t, data.Usages, 1)
		open = data.Usages[0].TasksPending + data.Usages[0].TasksRunning
		_, _, err = db.Store.SaveSummary(ctx, "app", jsontext.Value(fmt.Sprintf(`{"pending":%d}`, open)), nil, claimed[0].Seq)
		require.NoError(t, err)
		return open, len(dirty(t, db)) == 0
	}
	open, cleanAfter := summarised(t)
	require.Zero(t, open)
	require.True(t, cleanAfter)

	// A wave: the summary is computed while the task of the image is still to be done.
	enqueued, err := db.Store.EnqueueMatchForScanner(ctx, trivy, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, enqueued)
	open, cleanAfter = summarised(t)
	assert.Equal(t, 1, open)
	assert.True(t, cleanAfter)

	// The task runs and its report says what the report before it said.
	db.Settle(t)
	task, err := db.Store.Claim(ctx, trivy, "worker", lease, false)
	require.NoError(t, err)
	require.NotNil(t, task)
	res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: *img.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: report(),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Task: &store.TaskLease{ID: task.ID, Owner: "worker"},
	})
	require.NoError(t, err)
	require.True(t, res.Unchanged)

	// The summary is out of date, and the next one counts no open task.
	require.Equal(t, []string{"app"}, dirty(t, db))
	open, cleanAfter = summarised(t)
	assert.Zero(t, open)
	assert.True(t, cleanAfter)
	policy, err := db.Store.GetPolicy(ctx, "app")
	require.NoError(t, err)
	assert.JSONEq(t, `{"pending":0}`, string(policy.Summary))
}
