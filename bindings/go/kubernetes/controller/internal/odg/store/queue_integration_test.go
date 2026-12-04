package store_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

func Test_Integration_Enqueue(t *testing.T) {
	t.Parallel()

	t.Run("a new task is pending with the defaults", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		id := artifact(t, db, 1)
		got := enqueue(t, db, store.NewTask{
			Kind: store.TaskContent, Scanner: trivy, ArtifactID: id, Priority: store.PriorityHigh,
			Cause: store.CauseExpansion, Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		})
		assert.Equal(t, store.TaskContent, got.Kind)
		assert.Equal(t, store.TaskPending, got.State)
		assert.Equal(t, store.PriorityHigh, got.Priority)
		assert.Equal(t, scan.DefaultMode, got.Mode, "the default scan mode is binary")
		assert.Equal(t, digest(1), got.Digest)
		assert.Equal(t, id, *got.ArtifactID)
		assert.Nil(t, got.ResourceID)
		assert.Zero(t, got.Attempts)
		assert.Equal(t, store.CauseExpansion, got.Cause)
		assert.Equal(t, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", got.Traceparent)
		assert.False(t, got.TraceLink)
		assert.Empty(t, got.LeaseOwner)
		assert.Nil(t, got.LeaseExpiresAt)
		assert.Equal(t, time.UTC, got.EnqueuedAt.Location())
	})

	t.Run("there is one task per scanner and artifact; the higher priority wins", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		id := artifact(t, db, 1)
		first := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Priority: store.PriorityMedium})
		raised := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Priority: store.PriorityCritical})
		assert.Equal(t, first.ID, raised.ID)
		assert.Equal(t, store.PriorityCritical, raised.Priority)

		lower := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Priority: store.PriorityLow})
		assert.Equal(t, first.ID, lower.ID)
		assert.Equal(t, store.PriorityCritical, lower.Priority, "a lower priority must not lower the task")

		other := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: id})
		assert.NotEqual(t, first.ID, other.ID, "another scanner has a task of its own")
		assert.Equal(t, int64(2), storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("a match task becomes a content task, never the other way round", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		id := artifact(t, db, 1)
		enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id})
		upgraded := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: id, Mode: scan.ModeSBOM})
		assert.Equal(t, store.TaskContent, upgraded.Kind)
		assert.Equal(t, scan.ModeSBOM, upgraded.Mode, "the mode comes with the content request")

		still := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id})
		assert.Equal(t, store.TaskContent, still.Kind)
		assert.Equal(t, scan.ModeSBOM, still.Mode)
	})

	t.Run("a failed task becomes pending again with its attempts reset", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claimed := claim(t, db, "w")
		require.NoError(t, db.Store.Fail(t.Context(), claimed.ID, "w", "scanner said no"))
		require.Equal(t, store.TaskFailed, task(t, db, queued.ID).State)

		again := enqueue(t, db, store.NewTask{
			Kind: store.TaskContent, Scanner: trivy, ArtifactID: *queued.ArtifactID, Cause: store.CauseTrigger,
		})
		assert.Equal(t, queued.ID, again.ID)
		assert.Equal(t, store.TaskPending, again.State)
		assert.Zero(t, again.Attempts)
		assert.Equal(t, store.CauseTrigger, again.Cause)
		assert.Equal(t, "scanner said no", again.LastError, "the last error stays visible until the next attempt")
	})

	t.Run("enqueueing what is queued writes nothing", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityHigh)
		version := func() string {
			return storetest.Value[string](t, db, `SELECT xmin::text FROM scan_tasks WHERE id = $1`, queued.ID)
		}
		before := version()
		same := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *queued.ArtifactID, Priority: store.PriorityHigh})
		assert.Equal(t, queued.ID, same.ID)
		assert.Equal(t, before, version(), "the row was rewritten although nothing changed")
	})

	t.Run("a running task satisfies a request unless a rerun is asked for", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claim(t, db, "w")

		plain := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *queued.ArtifactID})
		assert.Equal(t, store.TaskRunning, plain.State)
		assert.False(t, plain.Rerun)

		rerun := enqueue(t, db, store.NewTask{
			Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *queued.ArtifactID,
			Cause: store.CauseChangeFeed, Traceparent: "00-11111111111111111111111111111111-2222222222222222-01", RerunIfRunning: true,
		})
		assert.Equal(t, store.TaskRunning, rerun.State)
		assert.True(t, rerun.Rerun)
		assert.Equal(t, store.TaskContent, rerun.Kind, "the run in progress stays what it is")
		assert.Equal(t, store.CauseChangeFeed, rerun.Cause, "the next run is the one of the new request")

		// The run ends: the task is not deleted but queued once more, to match.
		require.NoError(t, db.Store.FinishTask(t.Context(), queued.ID, store.TaskContent))
		after := task(t, db, queued.ID)
		assert.Equal(t, store.TaskPending, after.State)
		assert.Equal(t, store.TaskMatch, after.Kind)
		assert.False(t, after.Rerun)
		assert.Zero(t, after.Attempts)
		assert.Empty(t, after.LeaseOwner)

		// And that run ends it.
		claim(t, db, "w")
		require.NoError(t, db.Store.FinishTask(t.Context(), queued.ID, store.TaskMatch))
		_, err := db.Store.GetTask(t.Context(), queued.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
		require.NoError(t, db.Store.FinishTask(t.Context(), queued.ID, store.TaskMatch), "finishing a task that is gone is not an error")
	})

	t.Run("a pending task ignores a rerun request", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		got := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *queued.ArtifactID, RerunIfRunning: true})
		assert.False(t, got.Rerun)
	})

	t.Run("there is one resolve task per resource", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ref := upsert(t, db, usage("1.0.0", "chart", 0))
		first := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: ref.ID, Cause: store.CauseResolve})
		assert.Equal(t, store.TaskResolve, first.Kind)
		assert.Empty(t, first.Scanner)
		assert.Empty(t, first.Digest)
		assert.Equal(t, ref.ID, *first.ResourceID)
		assert.Nil(t, first.ArtifactID)

		second := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: ref.ID, Priority: store.PriorityCritical})
		assert.Equal(t, first.ID, second.ID)
		assert.Equal(t, store.PriorityCritical, second.Priority)

		same := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: ref.ID, Priority: store.PriorityLow})
		assert.Equal(t, first.ID, same.ID)
	})

	t.Run("what cannot be a task is refused", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		id := artifact(t, db, 1)
		for name, bad := range map[string]store.NewTask{
			"no priority":              {Kind: store.TaskContent, Scanner: trivy, ArtifactID: id},
			"a priority in between":    {Kind: store.TaskContent, Scanner: trivy, ArtifactID: id, Priority: 3},
			"content without scanner":  {Kind: store.TaskContent, ArtifactID: id, Priority: store.PriorityLow},
			"content without artifact": {Kind: store.TaskContent, Scanner: trivy, Priority: store.PriorityLow},
			"resolve with a scanner":   {Kind: store.TaskResolve, Scanner: trivy, ResourceID: 1, Priority: store.PriorityLow},
			"resolve of an artifact":   {Kind: store.TaskResolve, ArtifactID: id, Priority: store.PriorityLow},
			"an unknown kind":          {Kind: "poll", Scanner: trivy, ArtifactID: id, Priority: store.PriorityLow},
		} {
			_, err := db.Store.Enqueue(t.Context(), bad)
			require.Error(t, err, name)
		}
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks`))
	})
}

func Test_Integration_Claim(t *testing.T) {
	t.Parallel()

	// queue enqueues tasks with the given priorities, each a minute younger than the one
	// before, and returns their ids in that order.
	queue := func(t *testing.T, db *storetest.DB, priorities ...store.Priority) []int64 {
		t.Helper()
		ids := make([]int64, len(priorities))
		for i, p := range priorities {
			ids[i] = contentTask(t, db, i+1, p).ID
			db.Exec(t, `UPDATE scan_tasks SET enqueued_at = now() - make_interval(mins => $2) WHERE id = $1`, ids[i], len(priorities)-i)
		}
		return ids
	}
	claimAll := func(t *testing.T, db *storetest.DB, oldestFirst bool) []int64 {
		t.Helper()
		var order []int64
		db.Settle(t)
		for {
			got, err := db.Store.Claim(t.Context(), trivy, "w", lease, oldestFirst)
			require.NoError(t, err)
			if got == nil {
				return order
			}
			order = append(order, got.ID)
		}
	}

	t.Run("by priority, then by age", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ids := queue(t, db, store.PriorityLow, store.PriorityHigh, store.PriorityCritical, store.PriorityHigh, store.PriorityMedium)
		assert.Equal(t, []int64{ids[2], ids[1], ids[3], ids[4], ids[0]}, claimAll(t, db, false))
	})

	t.Run("oldest first ignores the priority", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ids := queue(t, db, store.PriorityLow, store.PriorityHigh, store.PriorityCritical)
		assert.Equal(t, ids, claimAll(t, db, true))
	})

	t.Run("a claimed task is running, leased, and counted once", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		contentTask(t, db, 1, store.PriorityMedium)
		got := claim(t, db, "worker-1")
		assert.Equal(t, store.TaskRunning, got.State)
		assert.Equal(t, "worker-1", got.LeaseOwner)
		assert.Equal(t, 1, got.Attempts)
		assert.Equal(t, digest(1), got.Digest)
		require.NotNil(t, got.LeaseExpiresAt)
		assert.InDelta(t, lease.Seconds(), got.LeaseExpiresAt.Sub(db.Now(t)).Seconds(), 30)

		none, err := db.Store.Claim(t.Context(), trivy, "worker-2", lease, false)
		require.NoError(t, err)
		assert.Nil(t, none, "a running task was claimed a second time")
	})

	t.Run("only tasks of the scanner that are due", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		later := contentTask(t, db, 1, store.PriorityCritical)
		db.Exec(t, `UPDATE scan_tasks SET not_before = now() + interval '1 hour' WHERE id = $1`, later.ID)
		enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: grype, ArtifactID: artifact(t, db, 2)})
		ref := upsert(t, db, usage("1.0.0", "chart", 0))
		resolve := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: ref.ID})

		none, err := db.Store.Claim(t.Context(), trivy, "w", lease, false)
		require.NoError(t, err)
		assert.Nil(t, none)

		db.Settle(t)
		got, err := db.Store.Claim(t.Context(), "", "w", lease, false)
		require.NoError(t, err)
		require.NotNil(t, got, "the resolve lane is the empty scanner")
		assert.Equal(t, resolve.ID, got.ID)
	})

	t.Run("sixteen workers claim every task exactly once", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		const tasks, workers = 400, 16
		db.Exec(t, `INSERT INTO artifacts (digest) SELECT 'sha256:' || g FROM generate_series(1, $1) g`, tasks)
		db.Exec(t, `INSERT INTO scan_tasks (kind, scanner, artifact_id, priority)
			SELECT 'content', 'trivy', id, (ARRAY[1,2,4,8])[1 + id % 4] FROM artifacts`)
		db.Settle(t)

		var claimed sync.Map
		var total, duplicates atomic.Int64
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				owner := fmt.Sprintf("worker-%d", w)
				for n := 0; ; n++ {
					got, err := db.Store.Claim(t.Context(), trivy, owner, lease, n%4 == 3)
					if err != nil {
						t.Errorf("claim: %v", err)
						return
					}
					if got == nil {
						return
					}
					if _, seen := claimed.LoadOrStore(got.ID, owner); seen {
						duplicates.Add(1)
					}
					total.Add(1)
					if got.Attempts != 1 {
						t.Errorf("task %d: %d attempts after the first claim", got.ID, got.Attempts)
					}
					if err := db.Store.FinishTask(t.Context(), got.ID, got.Kind); err != nil {
						t.Errorf("finish: %v", err)
						return
					}
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, tasks, total.Load())
		assert.Zero(t, duplicates.Load())
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks`))
	})
}

func Test_Integration_TaskLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("release without counting takes the attempt back", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claim(t, db, "w")
		require.NoError(t, db.Store.Release(t.Context(), queued.ID, "w", 30*time.Second, false, ""))

		got := task(t, db, queued.ID)
		assert.Equal(t, store.TaskPending, got.State)
		assert.Zero(t, got.Attempts, "a busy scanner must not use up an attempt")
		assert.Empty(t, got.LeaseOwner)
		assert.Nil(t, got.LeaseExpiresAt)
		assert.InDelta(t, 30, got.NotBefore.Sub(db.Now(t)).Seconds(), 10)

		none, err := db.Store.Claim(t.Context(), trivy, "w", lease, false)
		require.NoError(t, err)
		assert.Nil(t, none, "a released task is not due before its delay is over")
	})

	t.Run("tasks that wait out a delay are woken, and no others", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		first, second := artifact(t, db, 1), artifact(t, db, 2)
		// queued enqueues a task of a scanner for an artifact; with held the task is
		// claimed, which is what a worker does before it puts a task off.
		queued := func(scanner string, artifactID int64, held bool) *store.Task {
			t.Helper()
			queued := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: scanner, ArtifactID: artifactID, Cause: store.CauseExpansion})
			if held {
				db.Settle(t)
				claimed, err := db.Store.Claim(ctx, scanner, "w", lease, false)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				require.Equal(t, queued.ID, claimed.ID)
			}
			return queued
		}
		putOff := func(scanner string, artifactID int64) *store.Task {
			t.Helper()
			task := queued(scanner, artifactID, true)
			require.NoError(t, db.Store.Release(ctx, task.ID, "w", 10*time.Minute, false, "waiting for sboms"))
			return task
		}
		reader, another := putOff(grype, first), putOff("license", first)
		unnamed, elsewhere := putOff("extra", first), putOff(grype, second)
		running := queued(trivy, first, true)
		polled := queued("async", first, true)
		require.NoError(t, db.Store.Wait(ctx, polled.ID, "w", "scan-1", 10*time.Minute, nil))
		failed := queued("broken", first, true)
		require.NoError(t, db.Store.Fail(ctx, failed.ID, "w", "no"))
		due := queued("fresh", first, false)
		notBefore := map[int64]time.Time{}
		for _, id := range []int64{unnamed.ID, elsewhere.ID, running.ID, polled.ID, failed.ID, due.ID} {
			notBefore[id] = task(t, db, id).NotBefore
		}

		woken, err := db.Store.WakeTasks(ctx, first, []string{grype, "license", trivy, "async", "broken", "fresh", "nobody"})
		require.NoError(t, err)
		assert.EqualValues(t, 2, woken)
		for _, id := range []int64{reader.ID, another.ID} {
			got := task(t, db, id)
			assert.Equal(t, store.TaskPending, got.State)
			assert.False(t, got.NotBefore.After(db.Now(t).Add(time.Minute)), "the task is due")
			assert.Zero(t, got.Attempts)
			assert.Equal(t, "waiting for sboms", got.LastError, "nothing else about the task changes")
		}
		for id, before := range notBefore {
			assert.Equal(t, before, task(t, db, id).NotBefore, "task %d", id)
		}
		assert.Equal(t, store.TaskRunning, task(t, db, running.ID).State)
		assert.Equal(t, store.TaskWaiting, task(t, db, polled.ID).State)
		assert.Equal(t, store.TaskFailed, task(t, db, failed.ID).State)

		db.Settle(t)
		claimed, err := db.Store.Claim(ctx, grype, "w", lease, false)
		require.NoError(t, err)
		require.NotNil(t, claimed, "a woken task is claimed at its next turn")
		assert.Equal(t, reader.ID, claimed.ID)

		again, err := db.Store.WakeTasks(ctx, first, []string{grype, "license"})
		require.NoError(t, err)
		assert.Zero(t, again, "nothing waits any more")
		none, err := db.Store.WakeTasks(ctx, first, nil)
		require.NoError(t, err)
		assert.Zero(t, none)
	})

	t.Run("release with counting keeps the attempt and the error", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		for attempt := 1; attempt <= 3; attempt++ {
			got := claim(t, db, "w")
			assert.Equal(t, attempt, got.Attempts)
			require.NoError(t, db.Store.Release(t.Context(), queued.ID, "w", 0, true, fmt.Sprintf("attempt %d failed", attempt)))
		}
		got := task(t, db, queued.ID)
		assert.Equal(t, 3, got.Attempts)
		assert.Equal(t, "attempt 3 failed", got.LastError)

		// An error text is kept when a later release has none.
		claim(t, db, "w")
		require.NoError(t, db.Store.Release(t.Context(), queued.ID, "w", 0, false, ""))
		assert.Equal(t, "attempt 3 failed", task(t, db, queued.ID).LastError)
	})

	t.Run("a worker that lost its lease changes nothing", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claim(t, db, "first")
		// The lease expires, the task is reaped and another worker takes it.
		db.Exec(t, `UPDATE scan_tasks SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, queued.ID)
		reaped, err := db.Store.ReapExpired(t.Context())
		require.NoError(t, err)
		require.EqualValues(t, 1, reaped)
		second := claim(t, db, "second")
		require.Equal(t, 2, second.Attempts, "the attempt of the worker that vanished stays counted")

		require.ErrorIs(t, db.Store.Heartbeat(t.Context(), queued.ID, "first", lease), store.ErrLeaseLost)
		require.ErrorIs(t, db.Store.Release(t.Context(), queued.ID, "first", 0, true, "late"), store.ErrLeaseLost)
		require.ErrorIs(t, db.Store.Wait(t.Context(), queued.ID, "first", "scan-1", time.Second, nil), store.ErrLeaseLost)
		require.ErrorIs(t, db.Store.Fail(t.Context(), queued.ID, "first", "late"), store.ErrLeaseLost)

		got := task(t, db, queued.ID)
		assert.Equal(t, store.TaskRunning, got.State)
		assert.Equal(t, "second", got.LeaseOwner)
		assert.Empty(t, got.LastError)
		require.NoError(t, db.Store.Heartbeat(t.Context(), queued.ID, "second", lease))
	})

	t.Run("a heartbeat extends the lease", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claim(t, db, "w")
		db.Exec(t, `UPDATE scan_tasks SET lease_expires_at = now() + interval '1 minute' WHERE id = $1`, queued.ID)
		require.NoError(t, db.Store.Heartbeat(t.Context(), queued.ID, "w", lease))
		assert.InDelta(t, lease.Seconds(), task(t, db, queued.ID).LeaseExpiresAt.Sub(db.Now(t)).Seconds(), 30)

		require.ErrorIs(t, db.Store.Heartbeat(t.Context(), queued.ID+1000, "w", lease), store.ErrLeaseLost, "a deleted task")
	})

	t.Run("a task an asynchronous scanner accepted waits and is polled", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)
		claim(t, db, "w")
		const decided = `{"fetch": "content", "fetch_fallback": "static_credentials: the registry has no token service"}`
		require.Error(t, db.Store.Wait(t.Context(), queued.ID, "w", "", time.Minute, nil), "an id of the scan is required")
		require.Error(t, db.Store.Wait(t.Context(), queued.ID, "w", "scan-42", time.Minute, []byte(`["no","object"]`)), "details are an object")
		require.NoError(t, db.Store.Wait(t.Context(), queued.ID, "w", "scan-42", time.Minute, []byte(decided)))

		waiting := task(t, db, queued.ID)
		assert.Equal(t, store.TaskWaiting, waiting.State)
		assert.Equal(t, "scan-42", waiting.ExternalID)
		assert.JSONEq(t, decided, string(waiting.Details), "what was decided at the request waits with the task")
		assert.Empty(t, waiting.LeaseOwner)
		none, err := db.Store.Claim(t.Context(), trivy, "w", lease, false)
		require.NoError(t, err)
		assert.Nil(t, none, "not polled before the delay is over")

		// The poll is due: claiming it does not count an attempt, and whoever claims
		// it, another process maybe, is handed what was kept.
		db.Exec(t, `UPDATE scan_tasks SET not_before = now() WHERE id = $1`, queued.ID)
		poll := claim(t, db, "another")
		assert.Equal(t, "scan-42", poll.ExternalID)
		assert.JSONEq(t, decided, string(poll.Details))
		assert.Equal(t, 1, poll.Attempts)

		// Still running at the scanner, and the scanner is busy for the next poll.
		require.NoError(t, db.Store.Wait(t.Context(), queued.ID, "another", "scan-42", 0, poll.Details))
		claim(t, db, "w")
		require.NoError(t, db.Store.Release(t.Context(), queued.ID, "w", 0, false, ""))
		parked := task(t, db, queued.ID)
		assert.Equal(t, store.TaskWaiting, parked.State, "a poll that did not happen leaves the scan waiting")
		assert.Equal(t, "scan-42", parked.ExternalID)
		assert.JSONEq(t, decided, string(parked.Details))
		assert.Equal(t, 1, parked.Attempts)

		// Its lease expires while it is polled: it waits again, with what it kept.
		claim(t, db, "w")
		db.Exec(t, `UPDATE scan_tasks SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, queued.ID)
		reaped, err := db.Store.ReapExpired(t.Context())
		require.NoError(t, err)
		require.EqualValues(t, 1, reaped)
		assert.JSONEq(t, decided, string(task(t, db, queued.ID).Details))

		// The scanner lost the scan: a counted release starts the work over, and what
		// was kept for the lost scan goes with its id.
		claim(t, db, "w")
		require.NoError(t, db.Store.Release(t.Context(), queued.ID, "w", 0, true, "scan-42 is unknown to the scanner"))
		restart := task(t, db, queued.ID)
		assert.Equal(t, store.TaskPending, restart.State)
		assert.Empty(t, restart.ExternalID)
		assert.Nil(t, restart.Details)
		assert.Equal(t, 1, restart.Attempts)
		assert.Equal(t, 2, claim(t, db, "w").Attempts)

		// A scan that is requested again keeps what is decided then, which may be
		// nothing, and a task that fails or runs once more keeps nothing.
		require.NoError(t, db.Store.Wait(t.Context(), queued.ID, "w", "scan-43", 0, nil))
		again := claim(t, db, "w")
		assert.Equal(t, "scan-43", again.ExternalID)
		assert.Nil(t, again.Details)
		require.NoError(t, db.Store.Wait(t.Context(), queued.ID, "w", "scan-43", 0, []byte(`{"fetch": "reference"}`)))
		claim(t, db, "w")
		require.NoError(t, db.Store.Fail(t.Context(), queued.ID, "w", "the scanner says the scan failed"))
		failed := task(t, db, queued.ID)
		assert.Empty(t, failed.ExternalID)
		assert.Nil(t, failed.Details)

		rerun := contentTask(t, db, 2, store.PriorityMedium)
		claim(t, db, "w")
		require.NoError(t, db.Store.Wait(t.Context(), rerun.ID, "w", "scan-44", 0, []byte(`{"fetch": "reference"}`)))
		claim(t, db, "w")
		db.Exec(t, `UPDATE scan_tasks SET rerun = true WHERE id = $1`, rerun.ID)
		require.NoError(t, db.Store.FinishTask(t.Context(), rerun.ID, store.TaskContent))
		once := task(t, db, rerun.ID)
		assert.Equal(t, store.TaskPending, once.State, "asked for again while it ran")
		assert.Empty(t, once.ExternalID)
		assert.Nil(t, once.Details)
	})

	t.Run("expired leases are reaped: back to pending, or to waiting with a scan id", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		plain := contentTask(t, db, 1, store.PriorityMedium)
		async := contentTask(t, db, 2, store.PriorityMedium)
		alive := contentTask(t, db, 3, store.PriorityMedium)
		for range 3 {
			claim(t, db, "w")
		}
		db.Exec(t, `UPDATE scan_tasks SET external_id = 'scan-7' WHERE id = $1`, async.ID)
		db.Exec(t, `UPDATE scan_tasks SET lease_expires_at = now() - interval '1 hour' WHERE id = ANY($1)`, []int64{plain.ID, async.ID})

		reaped, err := db.Store.ReapExpired(t.Context())
		require.NoError(t, err)
		assert.EqualValues(t, 2, reaped)

		gotPlain, gotAsync, gotAlive := task(t, db, plain.ID), task(t, db, async.ID), task(t, db, alive.ID)
		assert.Equal(t, store.TaskPending, gotPlain.State)
		assert.Empty(t, gotPlain.LeaseOwner)
		assert.Equal(t, 1, gotPlain.Attempts)
		assert.Equal(t, store.TaskWaiting, gotAsync.State)
		assert.Equal(t, "scan-7", gotAsync.ExternalID)
		assert.Equal(t, store.TaskRunning, gotAlive.State)

		again, err := db.Store.ReapExpired(t.Context())
		require.NoError(t, err)
		assert.Zero(t, again)
	})

	t.Run("fail, retry, priority, delete", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		queued := contentTask(t, db, 1, store.PriorityMedium)

		_, err := db.Store.Retry(t.Context(), queued.ID)
		require.ErrorIs(t, err, store.ErrNotFailed)
		_, err = db.Store.Retry(t.Context(), queued.ID+1000)
		require.ErrorIs(t, err, store.ErrNotFound)

		claim(t, db, "w")
		require.NoError(t, db.Store.Fail(t.Context(), queued.ID, "w", "five attempts, five errors"))
		failed := task(t, db, queued.ID)
		assert.Equal(t, store.TaskFailed, failed.State)
		assert.Equal(t, "five attempts, five errors", failed.LastError)
		none, err := db.Store.Claim(t.Context(), trivy, "w", lease, false)
		require.NoError(t, err)
		assert.Nil(t, none, "a failed task is not claimed")

		retried, err := db.Store.Retry(t.Context(), queued.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TaskPending, retried.State)
		assert.Zero(t, retried.Attempts)
		assert.Equal(t, store.CauseRetry, retried.Cause)

		raised, err := db.Store.UpdatePriority(t.Context(), queued.ID, store.PriorityCritical)
		require.NoError(t, err)
		assert.Equal(t, store.PriorityCritical, raised.Priority)
		_, err = db.Store.UpdatePriority(t.Context(), queued.ID, 5)
		require.Error(t, err)
		_, err = db.Store.UpdatePriority(t.Context(), queued.ID+1000, store.PriorityLow)
		require.ErrorIs(t, err, store.ErrNotFound)

		deleted, err := db.Store.DeleteTasks(t.Context(), []int64{queued.ID, queued.ID + 1000})
		require.NoError(t, err)
		assert.EqualValues(t, 1, deleted)
		_, err = db.Store.GetTask(t.Context(), queued.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func Test_Integration_TaskReads(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)

	// Two tenants: policy a selects image-1 and image-2, policy b selects image-3 and a
	// chart without digest. Team b also uses the artifact of image-1, under another name.
	putPolicy(t, db, "a", "team-a")
	putPolicy(t, db, "b", "team-b")
	var refs []store.ResourceRef
	for n := 1; n <= 3; n++ {
		tenant := "team-a"
		if n == 3 {
			tenant = "team-b"
		}
		refs = append(refs, upsertIn(t, db, tenant, usage("1.0.0", fmt.Sprintf("image-%d", n), n)))
	}
	setResources(t, db, "a", refs[0].ID, refs[1].ID)
	setResources(t, db, "b", refs[2].ID)
	chart := upsertIn(t, db, "team-b", usage("1.0.0", "chart", 0))
	shared := upsertIn(t, db, "team-b", usage("1.0.0", "mirror-of-image-1", 1))
	require.Equal(t, *refs[0].ArtifactID, *shared.ArtifactID)
	setResources(t, db, "b", refs[2].ID, chart.ID, shared.ID)

	content1 := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *refs[0].ArtifactID, Priority: store.PriorityHigh})
	match2 := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *refs[1].ArtifactID, Priority: store.PriorityLow})
	grype3 := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: grype, ArtifactID: *refs[2].ArtifactID})
	resolve := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: chart.ID})
	db.Exec(t, `UPDATE scan_tasks SET enqueued_at = now() - interval '10 minutes' WHERE id = $1`, match2.ID)
	db.Exec(t, `UPDATE scan_tasks SET not_before = now() + interval '1 hour' WHERE id = $1`, grype3.ID)
	claim(t, db, "w") // content1 runs

	ids := func(tasks []store.Task) []int64 {
		out := make([]int64, len(tasks))
		for i, task := range tasks {
			out[i] = task.ID
		}
		return out
	}
	list := func(t *testing.T, f store.TaskFilter) []int64 {
		t.Helper()
		tasks, next, err := db.Store.ListTasks(t.Context(), f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return ids(tasks)
	}

	t.Run("filters", func(t *testing.T) {
		all := store.AllTenants()
		assert.Equal(t, []int64{content1.ID, match2.ID, grype3.ID, resolve.ID}, list(t, store.TaskFilter{Visible: all}))
		assert.Equal(t, []int64{content1.ID, match2.ID}, list(t, store.TaskFilter{Visible: all, Scanner: trivy}))
		assert.Equal(t, []int64{resolve.ID}, list(t, store.TaskFilter{Visible: all, Kind: store.TaskResolve}))
		assert.Equal(t, []int64{content1.ID}, list(t, store.TaskFilter{Visible: all, States: []store.TaskState{store.TaskRunning}}))
		assert.Equal(t, []int64{match2.ID, grype3.ID, resolve.ID},
			list(t, store.TaskFilter{Visible: all, States: []store.TaskState{store.TaskPending, store.TaskFailed}}))
		assert.Equal(t, []int64{match2.ID}, list(t, store.TaskFilter{Visible: all, Digest: digest(2)}))
		assert.Empty(t, list(t, store.TaskFilter{Visible: all, Digest: "sha256:unknown"}))
	})

	t.Run("a tenant sees the tasks of the artifacts it uses and of its resources, and the zero value nothing", func(t *testing.T) {
		assert.Equal(t, []int64{content1.ID, match2.ID}, list(t, store.TaskFilter{Visible: store.OnlyTenants("team-a")}))
		assert.Equal(t, []int64{content1.ID, grype3.ID, resolve.ID}, list(t, store.TaskFilter{Visible: store.OnlyTenants("team-b")}),
			"the task of an artifact two tenants use is seen by both")
		assert.Empty(t, list(t, store.TaskFilter{Visible: store.OnlyTenants("team-c")}))
		assert.Empty(t, list(t, store.TaskFilter{Visible: store.OnlyTenants("")}))
		assert.Empty(t, list(t, store.TaskFilter{}))
	})

	t.Run("pages", func(t *testing.T) {
		var got []int64
		page := store.Page{Size: 3}
		for {
			tasks, next, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants()}, page)
			require.NoError(t, err)
			require.LessOrEqual(t, len(tasks), 3)
			got = append(got, ids(tasks)...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Equal(t, []int64{content1.ID, match2.ID, grype3.ID, resolve.ID}, got)

		_, _, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants()}, store.Page{Token: "not a token"})
		require.ErrorIs(t, err, store.ErrInvalidPageToken)
		// The token of another list is refused as well.
		_, foreign, err := db.Store.ListPolicies(t.Context(), store.PolicyFilter{Visible: store.AllTenants()}, store.Page{Size: 1})
		require.NoError(t, err)
		require.NotEmpty(t, foreign)
		_, _, err = db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants()}, store.Page{Token: foreign})
		require.ErrorIs(t, err, store.ErrInvalidPageToken)
	})

	t.Run("counts by state", func(t *testing.T) {
		counts, err := db.Store.CountByState(t.Context())
		require.NoError(t, err)
		assert.ElementsMatch(t, []store.TaskCount{
			{Kind: store.TaskContent, Scanner: trivy, State: store.TaskRunning, Count: 1},
			{Kind: store.TaskMatch, Scanner: trivy, State: store.TaskPending, Count: 1},
			{Kind: store.TaskContent, Scanner: grype, State: store.TaskPending, Count: 1},
			{Kind: store.TaskResolve, Scanner: "", State: store.TaskPending, Count: 1},
		}, counts)
	})

	t.Run("the oldest pending task per lane counts only what is due", func(t *testing.T) {
		lanes, err := db.Store.OldestPending(t.Context())
		require.NoError(t, err)
		require.Len(t, lanes, 2, "the running task and the one that is not due yet have no lane")
		assert.Equal(t, store.TaskMatch, lanes[0].Kind)
		assert.Equal(t, trivy, lanes[0].Scanner)
		assert.InDelta(t, 600, db.Now(t).Sub(lanes[0].EnqueuedAt).Seconds(), 30)
		assert.Equal(t, store.TaskResolve, lanes[1].Kind)
		assert.Empty(t, lanes[1].Scanner)
	})

	t.Run("what remains of a wave", func(t *testing.T) {
		// "Now" is the time of the database, with a margin for a clock that steps.
		now := db.Now(t).Add(time.Minute)
		remaining, err := db.Store.WaveRemaining(t.Context(), trivy, now)
		require.NoError(t, err)
		assert.EqualValues(t, 2, remaining, "running and pending tasks of the scanner remain")
		remaining, err = db.Store.WaveRemaining(t.Context(), trivy, now.Add(-6*time.Minute))
		require.NoError(t, err)
		assert.EqualValues(t, 1, remaining, "only what was enqueued before the wave started")

		require.NoError(t, db.Store.Fail(t.Context(), content1.ID, "w", "gave up"))
		remaining, err = db.Store.WaveRemaining(t.Context(), trivy, now)
		require.NoError(t, err)
		assert.EqualValues(t, 1, remaining, "a failed task does not hold a wave open")
	})
}

func Test_Integration_EnqueueMatchForScanner(t *testing.T) {
	t.Parallel()

	t.Run("only tracked artifacts the scanner scanned successfully", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		putPolicy(t, db, "p", "")
		putPolicy(t, db, "elsewhere", "")
		// 1: tracked and scanned; 2: tracked, every scan failed; 3: tracked, never scanned by trivy;
		// 4: scanned but no policy selects it; 5: scanned, its reference ended; 6: tracked
		// and scanned, a task is pending; 7: tracked and scanned, a task is running;
		// 8: tracked, scanned successfully once, and its last scan failed.
		ref := make(map[int]store.ResourceRef)
		for n := 1; n <= 8; n++ {
			ref[n] = upsert(t, db, usage("1.0.0", fmt.Sprintf("image-%d", n), n))
		}
		finished := db.Now(t).Add(-time.Hour)
		for _, n := range []int{1, 4, 5, 6, 7} {
			scanned(t, db, *ref[n].ArtifactID, trivy, store.ScanSucceeded, finished)
		}
		scanned(t, db, *ref[2].ArtifactID, trivy, store.ScanFailed, finished)
		scanned(t, db, *ref[3].ArtifactID, grype, store.ScanSucceeded, finished)
		scanned(t, db, *ref[8].ArtifactID, trivy, store.ScanSucceeded, finished.Add(-24*time.Hour))
		scanned(t, db, *ref[8].ArtifactID, trivy, store.ScanFailed, finished)
		setResources(t, db, "p", ref[1].ID, ref[2].ID, ref[3].ID, ref[5].ID, ref[6].ID, ref[7].ID, ref[8].ID)
		setResources(t, db, "p", ref[1].ID, ref[2].ID, ref[3].ID, ref[6].ID, ref[7].ID, ref[8].ID)

		running := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *ref[7].ArtifactID, Priority: store.PriorityCritical, Cause: store.CauseTrigger})
		claim(t, db, "w")
		pending := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *ref[6].ArtifactID, Priority: store.PriorityHigh, Cause: store.CauseExpansion})

		clean(t, db)
		const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		enqueued, err := db.Store.EnqueueMatchForScanner(t.Context(), trivy, traceparent)
		require.NoError(t, err)
		assert.EqualValues(t, 3, enqueued, "two new tasks, and the running one runs again")
		assert.Equal(t, []string{"elsewhere", "p"}, dirty(t, db), "a wave makes every summary stale")

		tasks, _, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants(), Scanner: trivy}, store.Page{})
		require.NoError(t, err)
		byDigest := make(map[string]store.Task)
		for _, task := range tasks {
			byDigest[task.Digest] = task
		}
		require.Len(t, byDigest, 4)

		// The artifact whose last scan failed belongs to the wave: what counts is that the
		// scanner succeeded once, so there is an SBOM to match.
		recovered := byDigest[digest(8)]
		assert.Equal(t, store.TaskMatch, recovered.Kind)
		assert.Equal(t, store.TaskPending, recovered.State)
		assert.Equal(t, store.CauseRematch, recovered.Cause)

		created := byDigest[digest(1)]
		assert.Equal(t, store.TaskMatch, created.Kind)
		assert.Equal(t, store.PriorityLow, created.Priority)
		assert.Equal(t, store.TaskPending, created.State)
		assert.Equal(t, store.CauseRematch, created.Cause)
		assert.Equal(t, traceparent, created.Traceparent)
		assert.True(t, created.TraceLink, "a wave fans out: its tasks link to it")

		untouched := byDigest[digest(6)]
		assert.Equal(t, pending.ID, untouched.ID)
		assert.Equal(t, store.TaskContent, untouched.Kind)
		assert.Equal(t, store.PriorityHigh, untouched.Priority)
		assert.Equal(t, store.CauseExpansion, untouched.Cause)
		assert.False(t, untouched.TraceLink)

		marked := byDigest[digest(7)]
		assert.Equal(t, running.ID, marked.ID)
		assert.Equal(t, store.TaskRunning, marked.State)
		assert.True(t, marked.Rerun, "a scan in flight has not seen the new database")
		assert.Equal(t, store.CauseRematch, marked.Cause)
		assert.True(t, marked.TraceLink)

		// A second wave before the first is worked off adds nothing, and marks nothing.
		clean(t, db)
		again, err := db.Store.EnqueueMatchForScanner(t.Context(), trivy, "")
		require.NoError(t, err)
		assert.Zero(t, again)
		assert.Empty(t, dirty(t, db))
	})

	t.Run("more artifacts than one batch, in the caller's transaction", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		const artifacts = 10_050
		putPolicy(t, db, "p", "")
		db.Exec(t, `INSERT INTO artifacts (digest) SELECT 'sha256:' || g FROM generate_series(1, $1) g`, artifacts)
		db.Exec(t, `INSERT INTO resources (component_name, component_version, name, type, version, lineage_key, artifact_id, origin)
			SELECT 'example.org/app', '1.0.0', 'r' || id, 'ociImage', '1.0.0', 'k' || id, id, 'policy' FROM artifacts`)
		db.Exec(t, `INSERT INTO policy_resources (policy_id, resource_id) SELECT 'p', id FROM resources`)
		db.Exec(t, `INSERT INTO artifact_scans (artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_succeeded_at)
			SELECT id, 'trivy', 1, 'succeeded', now(), now() FROM artifacts`)

		errRollback := fmt.Errorf("roll back")
		err := db.Store.InTx(t.Context(), func(tx *store.Tx) error {
			enqueued, err := tx.EnqueueMatchForScanner(t.Context(), trivy, "")
			require.NoError(t, err)
			assert.EqualValues(t, artifacts, enqueued)
			return errRollback
		})
		require.ErrorIs(t, err, errRollback)
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks`), "nothing is committed behind the caller's back")
		assert.Empty(t, dirty(t, db), "nor is a summary marked")

		enqueued, err := db.Store.EnqueueMatchForScanner(t.Context(), trivy, "")
		require.NoError(t, err)
		assert.EqualValues(t, artifacts, enqueued)
		assert.EqualValues(t, artifacts, storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'match' AND priority = 1`))
		assert.Equal(t, []string{"p"}, dirty(t, db))
	})
}

func TestPriority(t *testing.T) {
	t.Parallel()
	for _, p := range []store.Priority{store.PriorityLow, store.PriorityMedium, store.PriorityHigh, store.PriorityCritical} {
		assert.True(t, p.Valid())
		parsed, err := store.ParsePriority(p.String())
		require.NoError(t, err)
		assert.Equal(t, p, parsed)
	}
	assert.False(t, store.Priority(3).Valid())
	_, err := store.ParsePriority("urgent")
	require.Error(t, err)
}
