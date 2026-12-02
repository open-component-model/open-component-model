package bench

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// benchSequence makes the artifacts and reports the benchmarks create distinct from each
// other and from the seeded ones.
var benchSequence atomic.Int64

// syntheticReport is a report of n vulnerabilities that no other artifact has, on one
// platform or on two. With two platforms the second one lacks the first armLacks of them.
func syntheticReport(salt int64, n int, twoPlatforms bool, armLacks int) *scan.Report {
	now := time.Now().UTC()
	findings := make([]scan.VulnerabilityFinding, n)
	for k := range findings {
		name := "bench-package-" + strconv.Itoa(k%700)
		id := "CVE-2025-" + strconv.FormatInt(salt, 10) + "-" + strconv.Itoa(k)
		findings[k] = scan.VulnerabilityFinding{
			PackageName:    name,
			PackageVersion: "2." + strconv.Itoa(k%9) + ".0",
			PURL:           "pkg:deb/debian/" + name + "@2." + strconv.Itoa(k%9) + ".0?arch=amd64&distro=debian-12",
			CVE:            id,
			CVSSScore:      new([4]float64{2.5, 5.0, 7.5, 9.8}[k%4]),
			CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
			RatingSource:   "nvd",
			Summary:        "A flaw was found in the way " + name + " handles its input.",
			Recommendation: "Upgrade " + name + " to version 3.0.0",
			URLs:           []string{"https://nvd.nist.gov/vuln/detail/" + id},
		}
	}
	report := &scan.Report{
		Target: scan.TargetKindSBOM, ScannerVersion: "0.76.2", DBUpdatedAt: now.Add(-6 * time.Hour),
		Results: []scan.PlatformResult{{Platform: "linux/amd64", Vulnerabilities: findings}},
	}
	if twoPlatforms {
		report.Results = append(report.Results, scan.PlatformResult{Platform: "linux/arm64", Vulnerabilities: findings[armLacks:]})
	}
	return report
}

// freshArtifact creates an artifact that a tenant uses in two component versions, both
// selected by a policy of the tenant, as nine in ten of the seeded artifacts are.
func freshArtifact(tb testing.TB, db *storetest.DB, data Dataset) int64 {
	tb.Helper()
	ctx := tb.Context()
	n := benchSequence.Add(1)
	var artifactID int64
	for _, version := range versions {
		ref, err := db.Store.UpsertResource(ctx, data.PolicyTenant(1), scan.Resource{
			ComponentName: "example.org/bench/fresh", ComponentVersion: version,
			Name: "fresh-" + strconv.FormatInt(n, 10), Version: version, Type: "ociImage",
			Digest: Digest(10_000_000 + int(n)),
		}, store.OriginPolicy, []byte(`{"type":"OCIRegistry","baseUrl":"registry.example.org/bench"}`), nil)
		require.NoError(tb, err)
		db.Exec(tb, `INSERT INTO policy_resources (policy_id, resource_id) VALUES ($1, $2)`, data.PolicyIDs[1], ref.ID)
		artifactID = *ref.ArtifactID
	}
	return artifactID
}

// heldTask enqueues a task of the kind for the artifact and claims it, as the worker
// that then commits the report of its scan does.
func heldTask(tb testing.TB, db *storetest.DB, kind store.TaskKind, artifactID int64) *store.TaskLease {
	tb.Helper()
	ctx := tb.Context()
	const scanner, owner = "bench-scanner", "bench-worker"
	_, err := db.Store.Enqueue(ctx, store.NewTask{Kind: kind, Scanner: scanner, ArtifactID: artifactID, Priority: store.PriorityLow, Cause: store.CauseRematch})
	require.NoError(tb, err)
	db.Settle(tb)
	task, err := db.Store.Claim(ctx, scanner, owner, 5*time.Minute, false)
	require.NoError(tb, err)
	require.NotNil(tb, task)
	require.Equal(tb, artifactID, *task.ArtifactID)
	return &store.TaskLease{ID: task.ID, Owner: owner}
}

// rowVersions is a fingerprint of the finding rows of an artifact that changes when one
// of them is written.
func rowVersions(tb testing.TB, db *storetest.DB, artifactID int64) string {
	tb.Helper()
	return storetest.Value[string](tb, db,
		`SELECT count(*)::text || ':' || COALESCE(string_agg(ctid::text || xmin::text, ',' ORDER BY id), '') FROM findings WHERE artifact_id = $1`, artifactID)
}

// The database of B10 (e): one artifact that ten thousand resources are, of a thousand
// components in ten versions each, with 200 findings. It is a database of its own, so
// that the two million assessments do not change what the other benchmarks measure, and
// it is set up once per run.
const (
	manyUsages         = 10_000
	manyUsagesFindings = 200
)

var (
	manyUsagesOnce     sync.Once
	manyUsagesDB       *storetest.DB
	manyUsagesArtifact int64
	manyUsagesSalt     int64
	errManyUsages      error
)

func artifactWithManyUsages(tb testing.TB) (db *storetest.DB, artifactID, salt int64) {
	tb.Helper()
	srv := startServer(tb)
	manyUsagesOnce.Do(func() {
		ctx := context.Background()
		errManyUsages = func() error {
			var err error
			if manyUsagesDB, err = srv.OpenDB(ctx, storeConns); err != nil {
				return err
			}
			st := manyUsagesDB.Store
			if err := st.EnsurePartitions(ctx); err != nil {
				return err
			}
			policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
			if err != nil {
				return err
			}
			if _, err := st.EnsureTriagePolicy(ctx, policy, "bench"); err != nil {
				return err
			}
			selecting, _, err := st.PutPolicy(ctx, store.PolicyInput{ID: "many-usages", Tenant: "bench", Spec: []byte(`{"component":"example.org/bench/many"}`)})
			if err != nil {
				return err
			}
			if err := st.InTx(ctx, func(tx *store.Tx) error {
				resources := make([]int64, 0, manyUsages)
				for u := range manyUsages {
					version := "1." + strconv.Itoa(u/1000) + ".0"
					ref, err := tx.UpsertResource(ctx, "bench", scan.Resource{
						ComponentName: "example.org/bench/many/" + strconv.Itoa(u%1000), ComponentVersion: version,
						Name: "base", Version: version, Type: "ociImage", Digest: Digest(20_000_000),
					}, store.OriginPolicy, []byte(`{"type":"OCIRegistry","baseUrl":"registry.example.org/bench"}`), nil)
					if err != nil {
						return err
					}
					resources = append(resources, ref.ID)
					manyUsagesArtifact = *ref.ArtifactID
				}
				_, _, err := tx.SetPolicyResources(ctx, selecting.ID, selecting.Generation, resources)
				return err
			}); err != nil {
				return err
			}
			manyUsagesSalt = benchSequence.Add(1)
			res, err := st.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: manyUsagesArtifact, Scanner: "bench-scanner", Kind: store.ScanKindContent, Cause: store.CauseExpansion,
				Report: syntheticReport(manyUsagesSalt, manyUsagesFindings, false, 0), FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			})
			if err != nil {
				return err
			}
			if res.Assessed.Changed != manyUsages*manyUsagesFindings {
				return fmt.Errorf("the first report was assessed in %d pairs, not %d", res.Assessed.Changed, manyUsages*manyUsagesFindings)
			}
			_, err = manyUsagesDB.Pool.Exec(ctx, `ANALYZE`)
			return err
		}()
	})
	require.NoError(tb, errManyUsages, "setting up the artifact with many usages")
	return manyUsagesDB, manyUsagesArtifact, manyUsagesSalt
}

// B10: committing the report of a scan.
//
// Budgets: (a) a report of 200 findings that says what the last one said in at most 3 ms
// and without writing a finding row; (b) 200 new findings in at most 60 ms; (c) 5 000 new
// findings in at most 1.2 s; (d) the same findings on other platforms: the rows written
// are the findings that changed.
//
// (e) has no budget yet: a report that changes all 200 findings of an artifact that ten
// thousand resources are. Two million pairs are assessed and none of the assessments
// changes; the commit is one transaction, and for as long as it takes it holds the lock
// on the artifact and, shared, the lock that orders assessing against rescorings.
func BenchmarkCommitScan(b *testing.B) {
	scale := tier(b)
	db, data := mutable(b, scale)
	ctx := b.Context()
	const scanner = "bench-scanner"
	params := func(artifactID int64, kind store.ScanKind, report *scan.Report, task *store.TaskLease) store.CommitScanParams {
		return store.CommitScanParams{
			ArtifactID: artifactID, Scanner: scanner, Kind: kind, Cause: store.CauseRematch, Report: report, Task: task,
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		}
	}

	b.Run("unchanged=200", func(b *testing.B) {
		artifactID := freshArtifact(b, db, data)
		salt := benchSequence.Add(1)
		_, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindContent, syntheticReport(salt, 200, false, 0), nil))
		require.NoError(b, err)
		before := rowVersions(b, db, artifactID)
		events := storetest.Value[int](b, db, `SELECT count(*) FROM events`)

		written := 0
		for b.Loop() {
			b.StopTimer()
			task := heldTask(b, db, store.TaskMatch, artifactID)
			report := syntheticReport(salt, 200, false, 0)
			b.StartTimer()
			res, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindMatch, report, task))
			if err != nil || !res.Unchanged {
				b.Fatalf("unchanged %t, error %v", res.Unchanged, err)
			}
			written += res.Opened + res.Changed + res.Reopened + res.Resolved
		}
		b.StopTimer()
		require.Equal(b, before, rowVersions(b, db, artifactID), "no finding row is written")
		require.Equal(b, events, storetest.Value[int](b, db, `SELECT count(*) FROM events`), "no event is written")
		b.ReportMetric(float64(written)/float64(b.N), "finding_rows/op")
	})

	for _, n := range []int{200, 5000} {
		b.Run("new="+strconv.Itoa(n), func(b *testing.B) {
			written := 0
			for b.Loop() {
				b.StopTimer()
				artifactID := freshArtifact(b, db, data)
				task := heldTask(b, db, store.TaskContent, artifactID)
				report := syntheticReport(benchSequence.Add(1), n, false, 0)
				b.StartTimer()
				res, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindContent, report, task))
				if err != nil || res.Opened != n || res.Assessed.Changed != int64(n*usagesPerArtifact) {
					b.Fatalf("opened %d, assessed %d, error %v", res.Opened, res.Assessed.Changed, err)
				}
				written += res.Opened + res.Changed + res.Reopened + res.Resolved
			}
			b.ReportMetric(float64(written)/float64(b.N), "finding_rows/op")
		})
	}

	b.Run("platforms=200", func(b *testing.B) {
		const changing = 10
		artifactID := freshArtifact(b, db, data)
		salt := benchSequence.Add(1)
		_, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindContent, syntheticReport(salt, 200, true, 0), nil))
		require.NoError(b, err)

		written := 0
		lacks := changing
		for b.Loop() {
			b.StopTimer()
			task := heldTask(b, db, store.TaskMatch, artifactID)
			// By turns the second platform lacks some findings and has them all again.
			report := syntheticReport(salt, 200, true, lacks)
			lacks = changing - lacks
			b.StartTimer()
			res, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindMatch, report, task))
			if err != nil || res.Changed != changing || res.Opened+res.Reopened+res.Resolved != 0 || res.Assessed.Changed != 0 {
				b.Fatalf("changed %d, assessments changed %d, error %v", res.Changed, res.Assessed.Changed, err)
			}
			written += res.Changed
			b.StopTimer()
			rows := storetest.Value[int](b, db, `SELECT count(*) FROM findings WHERE artifact_id = $1 AND last_scan_id = $2`, artifactID, res.ScanID)
			if rows != changing {
				b.Fatalf("%d finding rows were written for %d changed findings", rows, changing)
			}
			b.StartTimer()
		}
		b.ReportMetric(float64(written)/float64(b.N), "finding_rows/op")
	})

	b.Run("usages=10000", func(b *testing.B) {
		db, artifactID, salt := artifactWithManyUsages(b)
		var (
			measured time.Duration
			pairs    int64
		)
		for b.Loop() {
			b.StopTimer()
			task := heldTask(b, db, store.TaskMatch, artifactID)
			// The same findings with other advice in each of them: every finding changes,
			// and what is to be done about it does not.
			report := syntheticReport(salt, manyUsagesFindings, false, 0)
			revision := strconv.FormatInt(benchSequence.Add(1), 10)
			for k := range report.Results[0].Vulnerabilities {
				report.Results[0].Vulnerabilities[k].Recommendation += " (advisory revision " + revision + ")"
			}
			b.StartTimer()
			start := time.Now()
			res, err := db.Store.CommitScan(ctx, params(artifactID, store.ScanKindMatch, report, task))
			measured += time.Since(start)
			if err != nil || res.Changed != manyUsagesFindings || res.Assessed.Pairs != manyUsages*manyUsagesFindings || res.Assessed.Changed != 0 {
				b.Fatalf("changed %d findings, assessed %d pairs and changed %d of them, error %v", res.Changed, res.Assessed.Pairs, res.Assessed.Changed, err)
			}
			pairs += res.Assessed.Pairs
		}
		b.ReportMetric(float64(pairs)/measured.Seconds(), "pairs/s")
		b.ReportMetric(float64(measured.Milliseconds())/float64(b.N), "ms/op")
	})
}

// B11: assessing 100 000 pairs of a usage and a finding again, with the seeded
// rescorings as candidates, when one in a hundred assessments is out of date.
//
// Budget: at least 25 000 pairs/s; the rows written are the pairs that changed.
func BenchmarkReassess(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)
	ctx := b.Context()
	const resources = 100_000 / findingsPerArtifact
	require.LessOrEqual(b, resources, data.Resources)
	ids := make([]int64, resources)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	defer db.Exec(b, `TRUNCATE events`) // the database is left as it was found

	var (
		measured time.Duration
		pairs    int64
		changed  int64
		turn     int
	)
	for b.Loop() {
		b.StopTimer()
		// One assessment in a hundred is made wrong; assessing puts it right again.
		tag, err := db.Pool.Exec(ctx, `UPDATE assessments SET due_date = due_date + 1
			WHERE resource_id <= $1 AND finding_id % 100 = $2 AND due_date IS NOT NULL`, resources, turn%100)
		require.NoError(b, err)
		turn++
		b.StartTimer()
		start := time.Now()
		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: ids, Cause: store.AssessLink})
		measured += time.Since(start)
		if err != nil || res.Pairs != 100_000 || res.Changed != tag.RowsAffected() {
			b.Fatalf("%d pairs, %d changed of %d that were out of date, error %v", res.Pairs, res.Changed, tag.RowsAffected(), err)
		}
		pairs += res.Pairs
		changed += res.Changed
	}
	b.ReportMetric(float64(pairs)/measured.Seconds(), "pairs/s")
	b.ReportMetric(float64(changed)/float64(b.N), "rows_written/op")
}

// The token of page 500 of the big policy's assessments is found once.
var (
	deepPageOnce  sync.Once
	deepPageToken string
	errDeepPage   error
)

// B12: one page of 500 assessments of a scan policy, the first and the 500th, as a
// principal that sees every tenant (the plan's workload names none).
//
// Budget: p95 at most 40 ms; page 500 costs at most twice what page 1 costs.
func BenchmarkListAssessments(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)
	ctx := b.Context()
	const size = 500
	big := store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: data.BigPolicy}
	small := store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: data.PolicyIDs[1]}
	deepPageOnce.Do(func() {
		for range 499 {
			var page []store.Assessment
			if page, deepPageToken, errDeepPage = db.Store.ListAssessments(context.Background(), big, store.Page{Size: size, Token: deepPageToken}); errDeepPage != nil {
				return
			}
			if len(page) != size || deepPageToken == "" {
				errDeepPage = errShortList
				return
			}
		}
	})
	require.NoError(b, errDeepPage, "walking to page 500")

	for _, c := range []struct {
		name   string
		filter store.AssessmentFilter
		token  string
	}{
		{"policy=big/page=1", big, ""},
		{"policy=big/page=500", big, deepPageToken},
		// A policy that selects a thirtieth of the inventory, for comparison.
		{"policy=small/page=1", small, ""},
		// The first page again as a principal that sees the one tenant of the policy,
		// for comparison.
		{"policy=big/page=1/tenant", store.AssessmentFilter{Visible: store.OnlyTenants(data.BigTenant), PolicyID: data.BigPolicy}, ""},
	} {
		b.Run(c.name, func(b *testing.B) {
			var latencies []time.Duration
			for b.Loop() {
				start := time.Now()
				page, _, err := db.Store.ListAssessments(ctx, c.filter, store.Page{Size: size, Token: c.token})
				latencies = append(latencies, time.Since(start))
				if err != nil || len(page) != size {
					b.Fatalf("%d assessments, error %v", len(page), err)
				}
			}
			slices.Sort(latencies)
			b.ReportMetric(float64(latencies[len(latencies)*95/100].Microseconds())/1000, "p95-ms")
			b.ReportMetric(float64(latencies[len(latencies)/2].Microseconds())/1000, "p50-ms")
		})
	}
}

// errShortList says that the big policy has fewer than 500 pages of assessments.
var errShortList = errors.New("the list ended before page 500")

// B17, the part of the store: everything the summary of the policy that selects half of
// the resources is computed from.
//
// Budget: at most 400 ms.
func BenchmarkSummarise(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)
	ctx := b.Context()
	for b.Loop() {
		summary, err := db.Store.PolicySummary(ctx, data.BigPolicy)
		if err != nil || len(summary.Usages) != data.BigPolicyResources || len(summary.Findings) != data.BigPolicyResources {
			b.Fatalf("%d usages, %d summary rows, error %v", len(summary.Usages), len(summary.Findings), err)
		}
	}
}

// B15, the part of the store: putting another triage policy in force assesses every
// pair again and changes each of them; the runner is killed once, after its first batch,
// and another one finishes.
//
// Budget: at least 25 000 pairs/s; at most one batch is repeated after the kill.
func BenchmarkActivation(b *testing.B) {
	scale := tier(b)
	db, _ := mutable(b, scale)
	ctx := b.Context()

	// Two policies that differ in a deadline, put in force by turns.
	strict := triage.DefaultConfig()
	for i := range strict[0].Categorisations {
		if strict[0].Categorisations[i].ID == "CRITICAL" {
			strict[0].Categorisations[i].AllowedProcessingTime = triage.APTSeconds(10 * 24 * 3600)
		}
	}
	var policies [2]triage.Policy
	for i, cfgs := range [][]triage.FindingConfig{triage.DefaultConfig(), strict} {
		var err error
		policies[i], err = triage.NewPolicy(cfgs, nil)
		require.NoError(b, err)
		_, err = db.Store.ProposeTriagePolicy(ctx, policies[i])
		require.NoError(b, err)
	}
	activation := []store.OperationKind{store.OperationTriagePolicyActivation}

	var (
		measured time.Duration
		pairs    int64
		repeated int64
	)
	for b.Loop() {
		b.StopTimer()
		db.Exec(b, `TRUNCATE events`)
		active, err := db.Store.ActiveTriagePolicy(ctx)
		require.NoError(b, err)
		target := policies[0]
		if active.Hash == target.Hash {
			target = policies[1]
		}
		operation, err := db.Store.ActivateTriagePolicy(ctx, target.Hash, "bench", "")
		require.NoError(b, err)
		first, err := db.Store.ClaimOperation(ctx, activation, "runner-1", time.Minute)
		require.NoError(b, err)
		require.NotNil(b, first)
		b.StartTimer()

		start := time.Now()
		killed, kill := context.WithCancel(ctx)
		err = db.Store.RunActivation(killed, first, store.ActivationOptions{Progress: func(int64, *int64) { kill() }})
		measured += time.Since(start)
		kill()
		if err == nil {
			b.Fatal("the first runner finished: the inventory is smaller than two batches")
		}

		b.StopTimer()
		db.Exec(b, `UPDATE operations SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, operation.ID)
		second, err := db.Store.ClaimOperation(ctx, activation, "runner-2", time.Minute)
		require.NoError(b, err)
		require.NotNil(b, second)
		b.StartTimer()

		start = time.Now()
		err = db.Store.RunActivation(ctx, second, store.ActivationOptions{})
		measured += time.Since(start)
		require.NoError(b, err)

		b.StopTimer()
		finished, err := db.Store.GetOperation(ctx, operation.ID)
		require.NoError(b, err)
		require.Equal(b, store.OperationSucceeded, finished.State)
		pairs += finished.Processed
		// Every pair changes (it carries the hash of the policy): an assessment that was
		// written twice shows as a second event.
		events := storetest.Value[int64](b, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`)
		assessed := storetest.Value[int64](b, db, `SELECT count(*) FROM assessments WHERE triage_policy = $1`, target.Hash)
		if assessed != storetest.Value[int64](b, db, `SELECT count(*) FROM assessments`) {
			b.Fatal("not every assessment is under the policy that was put in force")
		}
		repeated += events - assessed
		b.StartTimer()
	}
	b.ReportMetric(float64(pairs)/measured.Seconds(), "pairs/s")
	b.ReportMetric(float64(repeated)/float64(b.N), "repeated_pairs/op")
}
