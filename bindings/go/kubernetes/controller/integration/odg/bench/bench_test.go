package bench

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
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

	writingOnce sync.Once
	writingDB   *storetest.DB
	writingData Dataset
	errWriting  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, db := range []*storetest.DB{seededDB, mutableDB, writingDB, manyUsagesPlain.db, manyUsagesWriting.db} {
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

// writing returns a third database with the inventory of the scale, for the benchmarks
// that run with write-back in effect: its triage policy writes decisions about the
// findings of the seeded scanner back to their source (writebackSource), the states the
// source is to hold are seeded, and write-back is switched on for the scanner. It is
// what the databases of the other benchmarks are, with that on top: what a benchmark
// measures on it is held against what it measures on them.
func writing(tb testing.TB, scale Scale) (*storetest.DB, Dataset) {
	tb.Helper()
	srv := startServer(tb)
	writingOnce.Do(func() {
		ctx := context.Background()
		if writingDB, errWriting = srv.OpenDB(ctx, storeConns); errWriting != nil {
			return
		}
		if errWriting = writingDB.Store.EnsurePartitions(ctx); errWriting != nil {
			return
		}
		if writingData, errWriting = Seed(ctx, writingDB.Pool, scale, WithWriteback(writebackSource())); errWriting != nil {
			return
		}
		_, errWriting = writingDB.Store.SetScannerWriteback(ctx, Scanner, true)
	})
	require.NoError(tb, errWriting, "seeding the inventory with write-back in effect")
	return writingDB, writingData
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
					err = db.Store.FinishTask(ctx, task.ID, task.Kind)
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

// seedCounts is what the inventory of each scale holds: the seed is the same on every
// run, and a change of its shape shows here.
var seedCounts = map[Scale]struct {
	artifacts, resources, policyResources, findings, assessments, rescorings int
	// tenantless rescorings, artifacts two tenants use, usages two policies select,
	// usages the big policy selects, usages per tenant.
	tenantless, twoTenants, shared, bigPolicy int
	ofTenant                                  [tenants]int
}{
	ScaleS: {400, 840, 920, 20_000, 42_000, 50, 10, 40, 80, 400, [tenants]int{420, 138, 141, 141}},
	ScaleM: {5000, 10_500, 11_508, 250_000, 525_000, 500, 100, 500, 1008, 5000, [tenants]int{5250, 1749, 1751, 1750}},
	ScaleL: {50_000, 105_000, 115_000, 2_500_000, 5_250_000, 5000, 1000, 5000, 10_000, 50_000, [tenants]int{52_500, 17_499, 17_501, 17_500}},
}

// The shape of the inventory of every scale, without a database: what is laid out is
// the same on every run, every tenant and every policy has its share, a tenth of the
// artifacts are used by two tenants, and a policy selects usages of its own tenant only.
func TestSeedLayout(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for scale, want := range seedCounts {
		t.Run(string(scale), func(t *testing.T) {
			s, data, err := describe(scale, now)
			require.NoError(t, err)
			again, _, err := describe(scale, now)
			require.NoError(t, err)
			require.Equal(t, s.usages, again.usages)
			require.Equal(t, s.references, again.references)
			require.Equal(t, s.rows, again.rows)

			assert.Equal(t, want.artifacts, data.Artifacts)
			assert.Equal(t, want.resources, data.Resources)
			assert.Equal(t, want.policyResources, data.PolicyResources)
			assert.Equal(t, want.findings, data.Findings)
			assert.Equal(t, want.assessments, data.Assessments)
			assert.Equal(t, want.rescorings, data.Rescorings)
			assert.Equal(t, want.tenantless, data.TenantlessRescorings)
			assert.Equal(t, want.twoTenants, data.ArtifactsOfTwoTenants)
			assert.Equal(t, want.shared, data.SharedResources)
			assert.Equal(t, want.bigPolicy, data.BigPolicyResources)
			assert.Equal(t, policies, data.Policies)
			for n, tenant := range data.Tenants {
				assert.Equal(t, want.ofTenant[n], data.ResourcesOfTenant[tenant], tenant)
			}
			t.Logf("scale %s: %d artifacts (%d of two tenants), %d resources %v, %d policies, %d policy_resources (%d resources of two policies, %d of the big policy), "+
				"%d findings, %d assessments, %d rescorings (%d of no tenant)", scale, data.Artifacts, data.ArtifactsOfTwoTenants, data.Resources,
				want.ofTenant, data.Policies, data.PolicyResources, data.SharedResources, data.BigPolicyResources,
				data.Findings, data.Assessments, data.Rescorings, data.TenantlessRescorings)

			type key struct {
				res    string
				tenant int
			}
			seen := make(map[key]bool, len(s.usages))
			tenantsOf := make(map[int]map[int]bool, s.artifacts)
			for _, u := range s.usages {
				res := u.resource()
				k := key{res.ComponentName + "|" + res.ComponentVersion + "|" + res.Name, u.tenant}
				require.False(t, seen[k], "a tenant has one usage of a resource of a component version")
				seen[k] = true
				if tenantsOf[u.artifact] == nil {
					tenantsOf[u.artifact] = map[int]bool{}
				}
				tenantsOf[u.artifact][u.tenant] = true
			}
			byCount := map[int]int{}
			for _, of := range tenantsOf {
				byCount[len(of)]++
			}
			assert.Equal(t, map[int]int{1: data.Artifacts - data.ArtifactsOfTwoTenants, 2: data.ArtifactsOfTwoTenants}, byCount,
				"artifacts by the number of tenants that use them")

			selected := make([]int, policies)
			for _, r := range s.references {
				require.Equal(t, r.policy%tenants, s.usages[r.resource-1].tenant, "a policy selects usages of its own tenant")
				selected[r.policy]++
			}
			// The small policies are no smaller than before usages had tenants (a
			// nineteenth of half of the resources), so that what lists them works as much.
			for p := 1; p < policies; p++ {
				assert.GreaterOrEqual(t, selected[p], data.Artifacts/(policies-1), "policy %d", p)
			}
			byTenant := map[string]int{}
			for i := range s.rows {
				byTenant[s.rows[i].tenant]++
			}
			assert.Len(t, byTenant, tenants+1, "rescorings of every tenant and of none: %v", byTenant)
		})
	}
}

// seedTier returns the scale the seed is checked at: the small one unless the tier of
// the benchmarks is selected.
func seedTier(t *testing.T) Scale {
	t.Helper()
	if testing.Short() {
		t.Skip("needs a PostgreSQL container")
	}
	name := os.Getenv(tierEnv)
	if name == "" || Scale(name) == ScaleS {
		return ScaleS
	}
	scale, ok := ParseScale(name)
	require.True(t, ok, "%s=%q is no tier", tierEnv, name)
	return scale
}

// The seed is checked wherever the benchmarks run: numbers measured on an inventory that
// is not what it claims to be mean nothing. Without a tier it is checked at the small
// scale.
func Test_Integration_Seed(t *testing.T) {
	scale := seedTier(t)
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
	want := seedCounts[scale]
	assert.Equal(t, want.resources, data.Resources)
	assert.Equal(t, want.policyResources, data.PolicyResources)
	assert.Equal(t, want.assessments, data.Assessments)
	tables := map[string]int{
		"artifacts": data.Artifacts, "resources": data.Resources, "scan_policies": data.Policies,
		"policy_resources": data.PolicyResources, "findings": data.Findings, "finding_lineage": data.Findings,
		"assessments": data.Assessments, "rescorings": data.Rescorings, "artifact_scans": data.Artifacts,
		"scans": data.Artifacts, "triage_policies": 1, "resource_summaries": data.Resources,
		"advisories": data.Advisories, "evidence": data.Evidence,
	}
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		got := count("SELECT count(*) FROM " + table)
		assert.Equal(t, tables[table], got, table)
		t.Logf("%-18s %9d rows", table, got)
	}
	// What the findings take, and how far they share their advisories: what is measured
	// on the inventory depends on both.
	for _, table := range []string{"findings", "advisories"} {
		t.Logf("%-18s %s with indexes, %d bytes of data per row", table,
			storetest.Value[string](t, db, `SELECT pg_size_pretty(pg_total_relation_size($1::regclass))`, table),
			count("SELECT avg(pg_column_size(data))::int FROM "+table))
	}
	t.Logf("evidence           %s with indexes, %d documents of %d bytes on average, %d compressed",
		storetest.Value[string](t, db, `SELECT pg_size_pretty(pg_total_relation_size('evidence'))`),
		count(`SELECT count(*) FROM evidence`), count(`SELECT avg(size)::int FROM evidence`), count(`SELECT avg(octet_length(content))::int FROM evidence`))
	t.Logf("database           %s", storetest.Value[string](t, db, `SELECT pg_size_pretty(pg_database_size(current_database()))`))
	t.Logf("%d advisories are referenced, each by the findings of %d artifacts on average",
		count(`SELECT count(DISTINCT advisory_ref) FROM findings`),
		count(`SELECT avg(n)::int FROM (SELECT count(DISTINCT artifact_id) AS n FROM findings GROUP BY advisory_ref) x`))
	for _, tenant := range data.Tenants {
		got := storetest.Value[int](t, db, `SELECT count(*) FROM resources WHERE tenant = $1`, tenant)
		assert.Equal(t, data.ResourcesOfTenant[tenant], got, tenant)
		t.Logf("resources of %-8s %7d rows", tenant, got)
	}

	twoPlatforms := data.Artifacts / twoPlatformsEvery
	for name, check := range map[string]struct {
		query string
		want  int
	}{
		"resources of the big policy": {
			`SELECT count(*) FROM policy_resources WHERE policy_id = '` + data.BigPolicy + `'`, data.BigPolicyResources,
		},
		"resources of the big policy in its summary": {
			`SELECT (summary->>'resources')::int FROM scan_policies WHERE id = '` + data.BigPolicy + `'`, data.BigPolicyResources,
		},
		"policies without a summary":         {`SELECT count(*) FROM scan_policies WHERE summary = '{}' OR summary_revision = 0`, 0},
		"resources that no policy selects":   {`SELECT count(*) FROM resources r WHERE NOT EXISTS (SELECT 1 FROM policy_resources pr WHERE pr.resource_id = r.id)`, 0},
		"resources that two policies select": {`SELECT count(*) FROM (SELECT 1 FROM policy_resources GROUP BY resource_id HAVING count(*) = 2) x`, data.SharedResources},
		"resources selected by a policy of another tenant": {`
			SELECT count(*) FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id JOIN scan_policies p ON p.id = pr.policy_id
			WHERE p.tenant <> r.tenant`, 0},
		"artifacts that two tenants use": {
			`SELECT count(*) FROM (SELECT 1 FROM resources GROUP BY artifact_id HAVING count(DISTINCT tenant) = 2) x`, data.ArtifactsOfTwoTenants,
		},
		"artifacts that one tenant uses": {
			`SELECT count(*) FROM (SELECT 1 FROM resources GROUP BY artifact_id HAVING count(DISTINCT tenant) = 1) x`,
			data.Artifacts - data.ArtifactsOfTwoTenants,
		},
		"rescorings of no tenant": {`SELECT count(*) FROM rescorings WHERE tenant = ''`, data.TenantlessRescorings},
		"rescorings of a tenant that has no usage": {`
			SELECT count(*) FROM rescorings r WHERE r.tenant <> '' AND NOT EXISTS (SELECT 1 FROM resources u WHERE u.tenant = r.tenant)`, 0},
		"assessments rescored by a rescoring of another tenant": {`
			SELECT count(*) FROM assessments a JOIN rescorings r ON r.id = a.rescoring_id JOIN resources u ON u.id = a.resource_id
			WHERE r.tenant NOT IN ('', u.tenant)`, 0},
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
		"findings whose advisory is not stored": {`
			SELECT count(*) FROM findings f WHERE NOT EXISTS (SELECT 1 FROM advisories a WHERE a.id = f.advisory_ref)`, 0},
		"findings whose advisory is that of another vulnerability or source": {`
			SELECT count(*) FROM findings f JOIN advisories a ON a.id = f.advisory_ref
			WHERE a.datasource <> f.datasource OR NOT a.advisory_id = ANY(f.subject_ids) OR a.data->>'cve' <> a.advisory_id`, 0},
		"advisories that are stored twice": {`
			SELECT count(*) FROM (SELECT 1 FROM advisories GROUP BY datasource, advisory_id, data HAVING count(*) > 1) x`, 0},
		"documents of evidence": {`SELECT count(*) FROM evidence WHERE kind = 'report' AND parts = '{}'`, data.Evidence},
		"scans whose evidence is not stored": {`
			SELECT count(*) FROM scans s WHERE s.evidence_scan_id IS DISTINCT FROM s.id OR NOT EXISTS (
				SELECT 1 FROM evidence e WHERE e.digest = s.evidence_digest AND e.kind = 'report')`, 0},
		"artifacts whose scan state names other evidence than their last scan": {`
			SELECT count(*) FROM artifact_scans a JOIN scans s ON s.id = a.last_scan_id
			WHERE a.last_evidence_digest IS DISTINCT FROM s.evidence_digest`, 0},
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
	t.Logf("%d of %d assessments are rescored (%d by a rescoring of a tenant), %d have a due date", rescored, data.Assessments,
		count(`SELECT count(*) FROM assessments a JOIN rescorings r ON r.id = a.rescoring_id WHERE r.tenant <> ''`),
		count(`SELECT count(*) FROM assessments WHERE due_date IS NOT NULL`))

	// The assessments are what the store makes of the findings, the policy in force and
	// the rescorings of each usage's tenant and of none: it assesses every pair again
	// and has nothing to write, neither an assessment nor a summary of a resource.
	versionsOf := func(table string) string {
		return storetest.Value[string](t, db, `SELECT count(*)::text || ':' || max(xmin::text::bigint)::text FROM `+table)
	}
	// What the summaries say, whatever version their rows have: a row whose assessments
	// were written gets a new revision, and says the same when the sums are the same.
	summaries := func() string {
		return storetest.Value[string](t, db, `
			SELECT string_agg(concat_ws('|', resource_id, type, datasource, findings, open, worst_severity, worst_value, earliest_due), ','
			                  ORDER BY resource_id, type, datasource)
			FROM resource_summaries`)
	}
	seededAssessments, seededSummaries := versionsOf("assessments"), summaries()
	every := make([]int64, data.Resources)
	for i := range every {
		every[i] = int64(i + 1)
	}
	var pairs int64
	for chunk := range slices.Chunk(every, 2000) {
		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: chunk, Cause: store.AssessLink})
		require.NoError(t, err)
		require.Zero(t, res.Changed, "the store assesses a seeded pair otherwise")
		require.Zero(t, res.Kept)
		pairs += res.Pairs
	}
	assert.EqualValues(t, data.Assessments, pairs)
	assert.Equal(t, seededAssessments, versionsOf("assessments"), "the store writes no assessment again")
	assert.Equal(t, seededSummaries, summaries(), "the store writes no summary of a resource again")
	assert.Zero(t, count(`SELECT count(*) FROM events`))

	// The summaries of the policies are what the summariser of the service makes of
	// them: every summary is marked, computed again from what the store reads and saved,
	// and none of them is new.
	seededPolicies := versionsOf("scan_policies")
	require.NoError(t, db.Store.MarkDirty(ctx, every))
	// Dirty for an hour, whatever the clock of the database does meanwhile.
	db.Exec(t, `UPDATE summary_marks SET dirty_at = dirty_at - interval '1 hour' WHERE dirty_at IS NOT NULL`)
	dirty, err := db.Store.ClaimDirty(ctx, time.Minute, 2*data.Policies, time.Hour)
	require.NoError(t, err)
	require.Len(t, dirty, data.Policies)
	for _, claim := range dirty {
		computed, err := db.Store.PolicySummary(ctx, claim.ID)
		require.NoError(t, err)
		raw, err := json.Marshal(scheduler.Summarise(computed), ocmruntime.JSONOptions)
		require.NoError(t, err)
		_, changed, err := db.Store.SaveSummary(ctx, claim.ID, raw, computed.Resources, claim.Seq)
		require.NoError(t, err)
		assert.False(t, changed, "the summary of policy %s is not what the summariser computes: %s", claim.ID, raw)
	}
	assert.Equal(t, seededPolicies, versionsOf("scan_policies"), "the store writes no summary of a policy again")
	assert.Equal(t, data.SummaryRevision, storetest.Value[int64](t, db, `SELECT max(summary_revision) FROM scan_policies`))

	// Where an assessment is wrong the store puts it right, and the summaries stay.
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

	// The findings are stored as the store stores them, divided into what it keeps with
	// the finding and the advisory: every finding reads as the report has it, and with
	// the hash of the last report forgotten, so that the report of an artifact is
	// compared finding by finding, the store has neither a finding nor an advisory to
	// write. The same holds for the evidence: the report of the seeded scan is stored as
	// the store stores what a scanner delivered, so the store finds the document it
	// would store, and a report that says the same references it.
	seededFindings, seededAdvisories, seededEvidence := versionsOf("findings"), versionsOf("advisories"), versionsOf("evidence")
	for _, i := range []int{1, 4, data.Artifacts} {
		observations, _, err := triage.Observations(data.Report(i))
		require.NoError(t, err)
		for _, o := range observations {
			stored, err := db.Store.FindFinding(ctx, int64(i), Scanner, o.Type, o.Key)
			require.NoError(t, err)
			var read map[string]any
			require.NoError(t, json.Unmarshal(stored.Data, &read))
			require.Equal(t, o.Data, read, "finding %s of artifact %d", o.Key, i)
		}
		digest, err := store.ReportEvidence(data.Report(i)).Digest()
		require.NoError(t, err)
		seeded, err := db.Store.ScanEvidence(ctx, store.AllTenants(), int64(i))
		require.NoError(t, err)
		assert.Equal(t, digest, seeded.Digest, "the evidence of the seeded scan of artifact %d", i)
		sum := sha256.New()
		require.NoError(t, db.Store.WriteEvidence(ctx, seeded, sum))
		assert.Equal(t, digest, "sha256:"+hex.EncodeToString(sum.Sum(nil)), "the document that is read is the one the digest names")

		db.Exec(t, `UPDATE artifact_scans SET last_report_hash = NULL WHERE artifact_id = $1`, i)
		for _, unchanged := range []bool{false, true} {
			report := data.Report(i)
			res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: int64(i), Scanner: Scanner, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: report,
				FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Evidence: store.ReportEvidence(report),
			})
			require.NoError(t, err)
			assert.Equal(t, unchanged, res.Unchanged, "the first report is compared finding by finding, the second by its hash")
			assert.Zero(t, res.Opened+res.Changed+res.Reopened+res.Resolved, "the store stores a seeded finding otherwise")
			assert.Zero(t, res.Assessed.Changed)
			assert.Equal(t, digest, res.EvidenceDigest)
			assert.Zero(t, res.EvidenceStored, "the store stores a document of its own otherwise")
		}
	}
	assert.Equal(t, seededFindings, versionsOf("findings"), "the store writes no finding again")
	assert.Equal(t, seededAdvisories, versionsOf("advisories"), "the store writes no advisory again")
	assert.Equal(t, seededEvidence, versionsOf("evidence"), "the store writes no evidence again")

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

	t.Run("with write-back", func(t *testing.T) { seedWithWriteback(t, srv, scale, data) })
}

// seedWithWriteback checks the inventory Seed loads with WithWriteback: the same
// inventory under a triage policy that writes decisions back to the source of the
// seeded findings, with the state the source of every finding is to hold as the store
// works it out.
func seedWithWriteback(t *testing.T, srv *storetest.Server, scale Scale, plain Dataset) {
	t.Helper()
	ctx := t.Context()
	db, err := srv.OpenDB(ctx, 8)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	require.NoError(t, db.Store.EnsurePartitions(ctx))
	data, err := Seed(ctx, db.Pool, scale, WithWriteback(writebackSource()))
	require.NoError(t, err)
	t.Logf("seeded scale %s with write-back in %s", scale, data.Elapsed.Round(time.Millisecond))
	count := func(query string, args ...any) int { return storetest.Value[int](t, db, query, args...) }

	assert.Equal(t, plain.Assessments, data.Assessments, "the inventory is the same")
	assert.Zero(t, plain.Writebacks)
	assert.Equal(t, data.Findings, data.Writebacks)
	assert.NotEqual(t, plain.TriagePolicy, data.TriagePolicy, "what is written back is part of the triage policy")
	policy, err := db.Store.ActiveTriagePolicy(ctx)
	require.NoError(t, err)
	assert.Equal(t, data.TriagePolicy, policy.Hash)
	entry, writes := policy.WritebackSourceFor(Scanner)
	require.True(t, writes)

	assert.Equal(t, data.Writebacks, count(`SELECT count(*) FROM source_writebacks`))
	assert.Zero(t, count(`SELECT count(*) FROM source_writebacks w JOIN findings f ON f.id = w.finding_id
		WHERE (w.source, w.artifact_id) IS DISTINCT FROM (f.datasource, f.artifact_id)`), "a state is that of its finding")
	assert.Zero(t, count(`SELECT count(*) FROM source_writebacks WHERE pending`), "nothing is to be written")
	decided := count(`SELECT count(*) FROM source_writebacks WHERE desired_status <> $1`, entry.Open)
	assert.Positive(t, decided, "some findings are decided in every usage of their artifact")
	assert.Equal(t, decided, count(`SELECT count(*) FROM source_writebacks
		WHERE written_at IS NOT NULL AND result = 'written' AND (written_status, written_comment) = (desired_status, desired_comment)`),
		"what is decided is seeded as written")
	assert.Zero(t, count(`SELECT count(*) FROM source_writebacks WHERE desired_status = $1 AND (written_status IS NOT NULL OR desired_comment <> '')`, entry.Open),
		"nothing was ever written for a finding nobody decided about")
	// A decision takes every usage of the artifact: no usage is left out of it.
	assert.Zero(t, count(`SELECT count(*) FROM source_writebacks w JOIN resources r ON r.artifact_id = w.artifact_id
		LEFT JOIN assessments a ON a.resource_id = r.id AND a.finding_id = w.finding_id
		WHERE w.desired_status <> $1 AND (a.rescoring_id IS NULL OR a.effective_severity <> 'NONE')`, entry.Open))
	t.Logf("%d of %d findings are decided in every usage of their artifact", decided, data.Writebacks)

	// The states are what the store makes of the assessments: with write-back switched
	// on it assesses every pair again, and has no state to write and no task to ask for.
	changed, err := db.Store.SetScannerWriteback(ctx, Scanner, true)
	require.NoError(t, err)
	require.True(t, changed)
	seeded := storetest.Value[string](t, db, `SELECT count(*)::text || ':' || max(xmin::text::bigint)::text FROM source_writebacks`)
	every := make([]int64, data.Resources)
	for i := range every {
		every[i] = int64(i + 1)
	}
	for chunk := range slices.Chunk(every, 2000) {
		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: chunk, Cause: store.AssessLink})
		require.NoError(t, err)
		require.Zero(t, res.Changed, "the store assesses a seeded pair otherwise")
		require.Zero(t, res.Writebacks, "the store works out another state for a source than the seeded one")
	}
	assert.Equal(t, seeded, storetest.Value[string](t, db, `SELECT count(*)::text || ':' || max(xmin::text::bigint)::text FROM source_writebacks`),
		"the store writes no state again")
	assert.Zero(t, count(`SELECT count(*) FROM scan_tasks`))

	// A decision that is taken back is to be taken back at the source: the seeded
	// states are states the store goes on from. The first rescoring is of no tenant,
	// for every component, and rescores to NONE.
	_, revoked, err := db.Store.RevokeRescoring(ctx, "00000000-0000-4000-8000-000000000001", "", store.ActorSystem)
	require.NoError(t, err)
	require.True(t, revoked)
	pending := count(`SELECT count(*) FROM source_writebacks WHERE pending`)
	assert.Positive(t, pending)
	assert.Equal(t, pending, count(`SELECT count(*) FROM source_writebacks WHERE pending AND desired_status = $1 AND written_status <> $1`, entry.Open))
	assert.Equal(t, count(`SELECT count(DISTINCT artifact_id) FROM source_writebacks WHERE pending`),
		count(`SELECT count(*) FROM scan_tasks WHERE kind = 'writeback' AND scanner = $1 AND state = 'pending'`, Scanner),
		"one task per artifact with a state to write")
}
