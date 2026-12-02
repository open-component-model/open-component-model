package bench

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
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

// tierEnv selects the benchmark tier; the database benchmarks run for "m" and "l".
const tierEnv = "ODG_BENCH_TIER"

// storeConns is the pool size of the stores the benchmarks open: more than the workers
// of any of them.
const storeConns = 48

// The benchmarks of one run share a server that is as durable as a production server
// (fsync on), and those that read the inventory share one seeded database.
var (
	serverOnce sync.Once
	server     *storetest.Server
	errServer  error

	seededOnce sync.Once
	seededDB   *storetest.DB
	seededData Dataset
	errSeeded  error

	mutableOnce sync.Once
	mutableDB   *storetest.DB
	mutableData Dataset
	errMutable  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, db := range []*storetest.DB{seededDB, mutableDB, manyUsagesDB} {
		if db != nil {
			db.Close()
		}
	}
	if server != nil {
		if err := server.Stop(); err != nil && code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// tier returns the scale to run at and skips when the tier has no database benchmarks.
// Nothing is started for what is skipped.
func tier(tb testing.TB) Scale {
	tb.Helper()
	scale, ok := ParseScale(os.Getenv(tierEnv))
	if !ok {
		tb.Skipf("needs a PostgreSQL container: runs with %s=m or %s=l", tierEnv, tierEnv)
	}
	return scale
}

func startServer(tb testing.TB) *storetest.Server {
	tb.Helper()
	serverOnce.Do(func() {
		server, errServer = storetest.Start(context.Background(), storetest.Durable())
	})
	require.NoError(tb, errServer, "starting PostgreSQL")
	return server
}

// seeded returns the database with the inventory of the scale, seeding it on first use.
// Benchmarks leave it as they found it.
func seeded(tb testing.TB, scale Scale) (*storetest.DB, Dataset) {
	tb.Helper()
	srv := startServer(tb)
	seededOnce.Do(func() {
		ctx := context.Background()
		if seededDB, errSeeded = srv.OpenDB(ctx, storeConns); errSeeded != nil {
			return
		}
		if errSeeded = seededDB.Store.EnsurePartitions(ctx); errSeeded != nil {
			return
		}
		seededData, errSeeded = Seed(ctx, seededDB.Pool, scale)
	})
	require.NoError(tb, errSeeded, "seeding the inventory")
	return seededDB, seededData
}

// mutable returns a second database with the inventory of the scale, for the benchmarks
// that change what they measure (commit reports, put another triage policy in force).
// What one of them leaves behind does not disturb the benchmarks on the first.
func mutable(tb testing.TB, scale Scale) (*storetest.DB, Dataset) {
	tb.Helper()
	srv := startServer(tb)
	mutableOnce.Do(func() {
		ctx := context.Background()
		if mutableDB, errMutable = srv.OpenDB(ctx, storeConns); errMutable != nil {
			return
		}
		if errMutable = mutableDB.Store.EnsurePartitions(ctx); errMutable != nil {
			return
		}
		mutableData, errMutable = Seed(ctx, mutableDB.Pool, scale)
	})
	require.NoError(tb, errMutable, "seeding the inventory")
	return mutableDB, mutableData
}

// B8: a queue of 100 000 pending tasks, 32 workers claiming and finishing them the way
// dispatcher workers do (every fourth claim oldest first).
//
// Budget: at least 1 500 claims/s, p99 of a claim at most 50 ms.
func BenchmarkClaim(b *testing.B) {
	tier(b)
	const (
		pending = 100_000
		workers = 32
	)
	ctx := b.Context()
	srv := startServer(b)
	db, err := srv.OpenDB(ctx, storeConns)
	require.NoError(b, err)
	defer func() {
		db.Close()
		_ = srv.DropDatabase(context.WithoutCancel(ctx), db.Config.Database)
	}()

	// The queue holds the pending tasks plus the ones this run claims, so that it stays
	// at its size while it is measured. The tasks have been due for an hour: the clock of
	// the database may step back while the benchmark runs (see storetest.DB.Now), and a
	// task that is due "now" would then be hidden from the claims.
	db.Exec(b, `INSERT INTO artifacts (digest) SELECT 'sha256:' || g FROM generate_series(1, $1) g`, pending+b.N)
	db.Exec(b, `INSERT INTO scan_tasks (kind, scanner, artifact_id, priority, enqueued_at, not_before, cause)
		SELECT 'match', $1, id, (ARRAY[1,1,1,1,2,2,4,8])[1 + id % 8], now() - make_interval(secs => id % 3600), now() - interval '1 hour', 'rematch'
		FROM artifacts`, Scanner)
	db.Exec(b, `ANALYZE`)

	latencies := make([][]time.Duration, workers)
	var next atomic.Int64
	var failed atomic.Pointer[error]
	var wg sync.WaitGroup

	b.ResetTimer()
	start := time.Now()
	for w := range workers {
		wg.Go(func() {
			owner := "worker-" + strconv.Itoa(w)
			for n := 0; next.Add(1) <= int64(b.N) && failed.Load() == nil; n++ {
				claimStart := time.Now()
				task, err := db.Store.Claim(ctx, Scanner, owner, 5*time.Minute, n%4 == 3)
				latencies[w] = append(latencies[w], time.Since(claimStart))
				if err == nil && task == nil {
					err = errors.New("the queue ran empty")
				}
				if err == nil {
					err = db.Store.FinishTask(ctx, task.ID)
				}
				if err != nil {
					failed.CompareAndSwap(nil, &err)
					return
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()
	if err := failed.Load(); err != nil {
		b.Fatal(*err)
	}

	all := slices.Concat(latencies...)
	slices.Sort(all)
	b.ReportMetric(float64(b.N)/elapsed.Seconds(), "claims/s")
	b.ReportMetric(float64(all[len(all)*99/100].Microseconds())/1000, "p99-ms")
	b.ReportMetric(float64(all[len(all)/2].Microseconds())/1000, "p50-ms")
}

// B9: the match tasks of a re-match wave for every tracked artifact of the scale.
//
// Budget: at least 50 000 rows/s.
func BenchmarkEnqueueMatch(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)
	ctx := b.Context()
	clearQueue := func() { db.Exec(b, `TRUNCATE scan_tasks`) }
	clearQueue()
	defer clearQueue() // not a Cleanup: by then the context of the benchmark is cancelled

	var rows int64
	var measured time.Duration
	for b.Loop() {
		start := time.Now()
		enqueued, err := db.Store.EnqueueMatchForScanner(ctx, Scanner, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
		measured += time.Since(start)
		require.NoError(b, err)
		require.EqualValues(b, data.Artifacts, enqueued, "one task per tracked artifact")
		rows += enqueued
		b.StopTimer()
		clearQueue()
		b.StartTimer()
	}
	b.ReportMetric(float64(rows)/measured.Seconds(), "rows/s")
}

// The seed is checked wherever the benchmarks run: numbers measured on an inventory that
// is not what it claims to be mean nothing.
func Test_Integration_Seed(t *testing.T) {
	scale := tier(t)
	ctx := t.Context()
	srv, err := storetest.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })
	db, err := srv.OpenDB(ctx, 8)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	require.NoError(t, db.Store.EnsurePartitions(ctx))

	data, err := Seed(ctx, db.Pool, scale)
	require.NoError(t, err)
	t.Logf("seeded scale %s in %s", scale, data.Elapsed.Round(time.Millisecond))

	count := func(query string) int { return storetest.Value[int](t, db, query) }
	for table, want := range map[string]int{
		"artifacts": data.Artifacts, "resources": data.Resources, "scan_policies": data.Policies,
		"policy_resources": data.PolicyResources, "findings": data.Findings, "finding_lineage": data.Findings,
		"assessments": data.Assessments, "rescorings": data.Rescorings, "artifact_scans": data.Artifacts,
		"scans": data.Artifacts, "triage_policies": 1, "resource_summaries": data.Resources,
	} {
		got := count("SELECT count(*) FROM " + table)
		assert.Equal(t, want, got, table)
		t.Logf("%-17s %9d rows", table, got)
	}

	twoPlatforms := data.Artifacts / twoPlatformsEvery
	for name, check := range map[string]struct {
		query string
		want  int
	}{
		"resources of the big policy": {
			`SELECT count(*) FROM policy_resources WHERE policy_id = '` + data.BigPolicy + `'`, data.Resources / 2,
		},
		"policies with resources":      {`SELECT count(DISTINCT policy_id) FROM policy_resources`, data.Policies},
		"artifacts with two platforms": {`SELECT count(*) FROM artifact_scans WHERE cardinality(last_platforms) = 2`, twoPlatforms},
		"findings on two platforms": {
			`SELECT count(*) FROM findings WHERE cardinality(platforms) = 2`, twoPlatforms * (findingsPerArtifact - secondPlatformLacks),
		},
		"scan history in the default partition": {`SELECT count(*) FROM scans_default`, 0},
		"assessments whose finding is not one of the resource's artifact": {`
			SELECT count(*) FROM assessments a WHERE NOT EXISTS (
				SELECT 1 FROM findings f JOIN resources r ON r.artifact_id = f.artifact_id
				WHERE f.id = a.finding_id AND r.id = a.resource_id)`, 0},
		"assessments whose discovery date is not the lineage's": {`
			SELECT count(*) FROM assessments a
			JOIN resources r ON r.id = a.resource_id JOIN findings f ON f.id = a.finding_id
			LEFT JOIN finding_lineage l ON l.lineage_key = r.lineage_key AND l.type = f.type AND l.subject = f.lineage_subject
			WHERE l.first_discovered_at IS DISTINCT FROM a.discovered_at`, 0},
		// A rescoring may still decide nothing: a more specific one about the same finding wins.
		"rescorings about a finding that does not exist": {`
			SELECT count(*) FROM rescorings r WHERE NOT EXISTS (
				SELECT 1 FROM findings f WHERE f.subject_ids && r.subject_ids AND r.subject_key = ANY(f.subject_keys))`, 0},
		"assessments made under another policy than the active one": {`
			SELECT count(*) FROM assessments
			WHERE triage_policy <> (SELECT value->>'hash' FROM settings WHERE key = 'active_triage_policy')`, 0},
		"rescored assessments whose severity is not the rescoring's": {`
			SELECT count(*) FROM assessments a JOIN rescorings r ON r.id = a.rescoring_id WHERE r.severity <> a.effective_severity`, 0},
		"assessments without rescoring whose severity was changed": {`
			SELECT count(*) FROM assessments WHERE rescoring_id IS NULL AND severity <> effective_severity`, 0},
	} {
		assert.Equal(t, check.want, count(check.query), name)
	}
	rescored := count(`SELECT count(*) FROM assessments WHERE rescoring_id IS NOT NULL`)
	assert.GreaterOrEqual(t, rescored, data.Rescorings)
	t.Logf("%d of %d assessments are rescored, %d have a due date", rescored, data.Assessments,
		count(`SELECT count(*) FROM assessments WHERE due_date IS NOT NULL`))

	// The summaries of the resources are what the store makes of the assessments: it adds
	// them up again for the usages whose assessments it writes, and has nothing to write.
	summaries := func() string {
		return storetest.Value[string](t, db, `SELECT string_agg(ctid::text || xmin::text, ',' ORDER BY ctid) FROM resource_summaries`)
	}
	seededSummaries := summaries()
	db.Exec(t, `UPDATE assessments SET due_date = due_date + 1 WHERE resource_id % 10 = 1 AND finding_id % 7 = 0 AND due_date IS NOT NULL`)
	sample := make([]int64, 0, data.Resources/10)
	for id := int64(1); id <= int64(data.Resources); id += 10 {
		sample = append(sample, id)
	}
	reassessed, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: sample, Cause: store.AssessLink})
	require.NoError(t, err)
	assert.Greater(t, reassessed.Changed, int64(len(sample)), "assessments of the sample were put right")
	assert.Equal(t, seededSummaries, summaries(), "the store writes no summary of a resource again")

	// The stored report hash is that of the report the dataset hands out.
	report := data.Report(4)
	require.Len(t, report.Results, 2, "every fourth artifact has two platforms")
	assert.Len(t, report.Results[0].Vulnerabilities, findingsPerArtifact)

	// The sequences follow the copied ids: the store can go on writing.
	ref, err := db.Store.UpsertResource(ctx, "", scan.Resource{
		ComponentName: "example.org/bench/new", ComponentVersion: "1.0.0", Name: "new", Version: "1.0.0", Type: "ociImage",
		Digest: Digest(data.Artifacts + 1),
	}, store.OriginPolicy, nil, nil)
	require.NoError(t, err)
	assert.EqualValues(t, data.Resources+1, ref.ID)
	require.NotNil(t, ref.ArtifactID)
	assert.EqualValues(t, data.Artifacts+1, *ref.ArtifactID)

	// Every artifact is tracked and has a succeeded scan: a wave reaches all of them.
	enqueued, err := db.Store.EnqueueMatchForScanner(ctx, Scanner, "")
	require.NoError(t, err)
	assert.EqualValues(t, data.Artifacts, enqueued)
}
