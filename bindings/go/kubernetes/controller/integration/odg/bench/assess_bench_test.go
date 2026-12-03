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

// benchScanner is the scanner of the reports the benchmarks commit where no triage
// policy writes decisions back: none of the seeded findings is its.
const benchScanner = "bench-scanner"

// heldTask enqueues a task of the kind for the artifact and claims it, as the worker
// that then commits the report of its scan does.
func heldTask(tb testing.TB, db *storetest.DB, scanner string, kind store.TaskKind, artifactID int64) *store.TaskLease {
	tb.Helper()
	ctx := tb.Context()
	const owner = "bench-worker"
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

// advisoryVersions is a fingerprint of the advisories that changes when one is written.
func advisoryVersions(tb testing.TB, db *storetest.DB) string {
	tb.Helper()
	return storetest.Value[string](tb, db, `SELECT count(*)::text || ':' || COALESCE(max(xmin::text::bigint), 0)::text FROM advisories`)
}

// evidenceVersions is a fingerprint of the evidence that changes when a document is
// written.
func evidenceVersions(tb testing.TB, db *storetest.DB) string {
	tb.Helper()
	return storetest.Value[string](tb, db, `SELECT count(*)::text || ':' || COALESCE(max(xmin::text::bigint), 0)::text FROM evidence`)
}

// The database of B10 (e): one artifact that ten thousand resources are, of a thousand
// components in ten versions each, with 200 findings. It is a database of its own, so
// that the two million assessments do not change what the other benchmarks measure, and
// it is set up once per run.
const (
	manyUsages         = 10_000
	manyUsagesFindings = 200
)

// manyUsagesSetup is such a database, set up once: with the built-in triage policy, or
// with one that writes decisions back to the source of the scanner of its findings.
type manyUsagesSetup struct {
	once     sync.Once
	db       *storetest.DB
	artifact int64
	salt     int64
	// scanner is the scanner of the findings of the artifact.
	scanner string
	err     error
}

var manyUsagesPlain, manyUsagesWriting manyUsagesSetup

// artifactWithManyUsages returns the database of B10 (e). With writeback the triage
// policy in force writes decisions back to the source of the scanner of the findings
// (writebackSource), and write-back is switched on for that scanner.
func artifactWithManyUsages(tb testing.TB, writeback bool) *manyUsagesSetup {
	tb.Helper()
	srv := startServer(tb)
	setup := &manyUsagesPlain
	if writeback {
		setup = &manyUsagesWriting
	}
	setup.once.Do(func() {
		ctx := context.Background()
		setup.err = func() error {
			var err error
			if setup.db, err = srv.OpenDB(ctx, storeConns); err != nil {
				return err
			}
			st := setup.db.Store
			if err := st.EnsurePartitions(ctx); err != nil {
				return err
			}
			setup.scanner = benchScanner
			var options []triage.PolicyOption
			if writeback {
				setup.scanner = Scanner
				options = append(options, triage.WithWriteback(writebackSource()))
			}
			policy, err := triage.NewPolicy(triage.DefaultConfig(), nil, options...)
			if err != nil {
				return err
			}
			if _, err := st.EnsureTriagePolicy(ctx, policy, "bench"); err != nil {
				return err
			}
			if writeback {
				if _, err := st.SetScannerWriteback(ctx, setup.scanner, true); err != nil {
					return err
				}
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
					setup.artifact = *ref.ArtifactID
				}
				_, _, err := tx.SetPolicyResources(ctx, selecting.ID, selecting.Generation, resources)
				return err
			}); err != nil {
				return err
			}
			setup.salt = benchSequence.Add(1)
			res, err := st.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: setup.artifact, Scanner: setup.scanner, Kind: store.ScanKindContent, Cause: store.CauseExpansion,
				Report: syntheticReport(setup.salt, manyUsagesFindings, false, 0), FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			})
			if err != nil {
				return err
			}
			if res.Assessed.Changed != manyUsages*manyUsagesFindings {
				return fmt.Errorf("the first report was assessed in %d pairs, not %d", res.Assessed.Changed, manyUsages*manyUsagesFindings)
			}
			// As after seeding (Seed): nothing is left for autovacuum to do while the
			// benchmark runs.
			_, err = setup.db.Pool.Exec(ctx, `VACUUM (ANALYZE)`)
			return err
		}()
	})
	require.NoError(tb, setup.err, "setting up the artifact with many usages")
	return setup
}

// committing is what a benchmark of B10 commits reports with: a database with its
// inventory, and the scanner whose reports they are.
type committing struct {
	db      *storetest.DB
	data    Dataset
	scanner string
}

// params are the parameters of a commit as the dispatcher makes it: with the report as
// the evidence of the scan.
func (c committing) params(artifactID int64, kind store.ScanKind, report *scan.Report, task *store.TaskLease) store.CommitScanParams {
	return store.CommitScanParams{
		ArtifactID: artifactID, Scanner: c.scanner, Kind: kind, Cause: store.CauseRematch, Report: report, Task: task,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Evidence: store.ReportEvidence(report),
	}
}

// unchanged is B10 (a): a report of 200 findings that says what the last one said. It
// has other times than the last one, as the report of every re-match has, and so is
// another document; the scan references the evidence of the first report and stores
// none.
func (c committing) unchanged(b *testing.B) {
	db, ctx := c.db, b.Context()
	artifactID := freshArtifact(b, db, c.data)
	salt := benchSequence.Add(1)
	first, err := db.Store.CommitScan(ctx, c.params(artifactID, store.ScanKindContent, syntheticReport(salt, 200, false, 0), nil))
	require.NoError(b, err)
	require.Equal(b, 1, first.EvidenceStored)
	before := rowVersions(b, db, artifactID)
	advisories := advisoryVersions(b, db)
	evidence := evidenceVersions(b, db)
	events := storetest.Value[int](b, db, `SELECT count(*) FROM events`)

	written, stored := 0, 0
	for b.Loop() {
		b.StopTimer()
		task := heldTask(b, db, c.scanner, store.TaskMatch, artifactID)
		report := syntheticReport(salt, 200, false, 0)
		b.StartTimer()
		res, err := db.Store.CommitScan(ctx, c.params(artifactID, store.ScanKindMatch, report, task))
		if err != nil || !res.Unchanged || res.EvidenceDigest != first.EvidenceDigest {
			b.Fatalf("unchanged %t, evidence %q instead of %q, error %v", res.Unchanged, res.EvidenceDigest, first.EvidenceDigest, err)
		}
		written += res.Opened + res.Changed + res.Reopened + res.Resolved
		stored += res.EvidenceStored
	}
	b.StopTimer()
	require.Equal(b, before, rowVersions(b, db, artifactID), "no finding row is written")
	require.Equal(b, advisories, advisoryVersions(b, db), "no advisory is written")
	require.Equal(b, evidence, evidenceVersions(b, db), "no evidence is written")
	require.Equal(b, events, storetest.Value[int](b, db, `SELECT count(*) FROM events`), "no event is written")
	require.Equal(b, b.N, storetest.Value[int](b, db,
		`SELECT count(*) FROM scans WHERE artifact_id = $1 AND id <> $2 AND evidence_scan_id = $2`, artifactID, first.ScanID),
		"every scan references the evidence of the first")
	b.ReportMetric(float64(written)/float64(b.N), "finding_rows/op")
	b.ReportMetric(float64(stored)/float64(b.N), "evidence_rows/op")
}

// fresh is B10 (b) and (c): a report of n findings for an artifact that had none, every
// one of a vulnerability no report named before, so that the commit stores n advisories
// as well. It returns the artifact of the last report.
func (c committing) fresh(b *testing.B, n int) (artifactID int64) {
	b.Helper()
	return c.first(b, n, func() int64 { return benchSequence.Add(1) })
}

// known is B10 (f): a report of n findings for an artifact that had none, of
// vulnerabilities other artifacts have too: the advisories are stored, and the commit
// stores none.
func (c committing) known(b *testing.B, n int) {
	b.Helper()
	salt := benchSequence.Add(1)
	_, err := c.db.Store.CommitScan(b.Context(), c.params(freshArtifact(b, c.db, c.data), store.ScanKindContent, syntheticReport(salt, n, false, 0), nil))
	require.NoError(b, err)
	advisories := advisoryVersions(b, c.db)
	c.first(b, n, func() int64 { return salt })
	b.StopTimer()
	require.Equal(b, advisories, advisoryVersions(b, c.db), "no advisory is written")
}

// first commits the first report of fresh artifacts: n findings each, of the
// vulnerabilities of the salt.
func (c committing) first(b *testing.B, n int, salt func() int64) (artifactID int64) {
	b.Helper()
	db, ctx := c.db, b.Context()
	var written, stored int
	var compressed, size int64
	for b.Loop() {
		b.StopTimer()
		artifactID = freshArtifact(b, db, c.data)
		task := heldTask(b, db, c.scanner, store.TaskContent, artifactID)
		report := syntheticReport(salt(), n, false, 0)
		params := c.params(artifactID, store.ScanKindContent, report, task)
		b.StartTimer()
		res, err := db.Store.CommitScan(ctx, params)
		if err != nil || res.Opened != n || res.Assessed.Changed != int64(n*usagesPerArtifact) || res.EvidenceStored != 1 {
			b.Fatalf("opened %d, assessed %d, stored %d documents of evidence, error %v", res.Opened, res.Assessed.Changed, res.EvidenceStored, err)
		}
		written += res.Opened + res.Changed + res.Reopened + res.Resolved
		stored += res.EvidenceStored
		compressed += res.EvidenceBytes
		b.StopTimer()
		// Built once, by the commit: this reads what it built.
		documents, err := params.Evidence.Documents()
		if err != nil {
			b.Fatal(err)
		}
		size += documents[0].Size
		b.StartTimer()
	}
	b.ReportMetric(float64(written)/float64(b.N), "finding_rows/op")
	b.ReportMetric(float64(stored)/float64(b.N), "evidence_rows/op")
	b.ReportMetric(float64(size)/float64(b.N), "evidence_B/op")
	b.ReportMetric(float64(compressed)/float64(b.N), "evidence_stored_B/op")
	return artifactID
}

// manyUsages is B10 (e): a report that changes all findings of the artifact that ten
// thousand resources are, and nothing about what is to be done about them.
func (c committing) manyUsages(b *testing.B, artifactID, salt int64) {
	b.Helper()
	db, ctx := c.db, b.Context()
	var (
		measured time.Duration
		pairs    int64
	)
	for b.Loop() {
		b.StopTimer()
		task := heldTask(b, db, c.scanner, store.TaskMatch, artifactID)
		// The same findings with other advice in each of them: every finding changes,
		// and what is to be done about it does not.
		report := syntheticReport(salt, manyUsagesFindings, false, 0)
		revision := strconv.FormatInt(benchSequence.Add(1), 10)
		for k := range report.Results[0].Vulnerabilities {
			report.Results[0].Vulnerabilities[k].Recommendation += " (advisory revision " + revision + ")"
		}
		b.StartTimer()
		start := time.Now()
		res, err := db.Store.CommitScan(ctx, c.params(artifactID, store.ScanKindMatch, report, task))
		measured += time.Since(start)
		if err != nil || res.Changed != manyUsagesFindings || res.Assessed.Pairs != manyUsages*manyUsagesFindings ||
			res.Assessed.Changed != 0 || res.Assessed.Writebacks != 0 {
			b.Fatalf("changed %d findings, assessed %d pairs and changed %d of them, rewrote %d states to write back, error %v",
				res.Changed, res.Assessed.Pairs, res.Assessed.Changed, res.Assessed.Writebacks, err)
		}
		pairs += res.Assessed.Pairs
	}
	b.ReportMetric(float64(pairs)/measured.Seconds(), "pairs/s")
	b.ReportMetric(float64(measured.Milliseconds())/float64(b.N), "ms/op")
}

// B10: committing the report of a scan.
//
// Budgets: (a) a report of 200 findings that says what the last one said in at most 3 ms
// and without writing a finding row, an advisory or evidence; (b) 200 new findings in
// at most 60 ms; (c) 5 000 new findings in at most 1.2 s; (d) the same findings on
// other platforms: the rows written are the findings that changed.
//
// Every report is committed as the dispatcher commits it, with the report as the
// evidence of the scan: a report that says something new is put into its canonical form,
// compressed and stored inside the commit, which (b) and (c) include.
//
// The new findings of (b) and (c) are of vulnerabilities nobody reported before: each
// commit stores as many advisories as findings, which is the most it can have to store.
// (f) is (b) with vulnerabilities other artifacts have, whose advisories are stored: the
// usual first report of an artifact. It has no budget of its own.
//
// (e) has no budget yet: a report that changes all 200 findings of an artifact that ten
// thousand resources are. Two million pairs are assessed and none of the assessments
// changes; the commit is one transaction, and for as long as it takes it holds the lock
// on the artifact and, shared, the lock that orders assessing against rescorings.
func BenchmarkCommitScan(b *testing.B) {
	scale := tier(b)
	db, data := mutable(b, scale)
	ctx := b.Context()
	c := committing{db: db, data: data, scanner: benchScanner}
	params := c.params

	b.Run("unchanged=200", c.unchanged)

	for _, n := range []int{200, 5000} {
		b.Run("new="+strconv.Itoa(n), func(b *testing.B) { c.fresh(b, n) })
	}
	b.Run("known=200", func(b *testing.B) { c.known(b, 200) })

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
			task := heldTask(b, db, benchScanner, store.TaskMatch, artifactID)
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
		many := artifactWithManyUsages(b, false)
		committing{db: many.db, scanner: many.scanner}.manyUsages(b, many.artifact, many.salt)
	})
}

// BenchmarkReportEvidence is what a commit spends, inside its transaction, on putting a
// report that says something new into the documents it is kept as: the canonical form,
// its digest and its compression. It is the part of B10 (b) to (d) that the evidence
// store adds, apart from the statement that stores the document; a report that says
// what the one before it said is never built. It needs no database.
func BenchmarkReportEvidence(b *testing.B) {
	tier(b)
	for _, n := range []int{200, 5000} {
		b.Run("findings="+strconv.Itoa(n), func(b *testing.B) {
			report := syntheticReport(benchSequence.Add(1), n, false, 0)
			var size, stored int64
			for b.Loop() {
				documents, err := store.ReportEvidence(report).Documents()
				if err != nil {
					b.Fatal(err)
				}
				size, stored = documents[0].Size, int64(len(documents[0].Content))
			}
			b.SetBytes(size)
			b.ReportMetric(float64(size), "evidence_B/op")
			b.ReportMetric(float64(stored), "evidence_stored_B/op")
		})
	}
}

// writebackSource is the entry of the triage policy of the benchmarks that run with
// write-back in effect: decisions about findings of the seeded scanner are written back
// to its source, where a finding that every usage of its artifact has rescored to NONE
// is not affected.
func writebackSource() triage.WritebackSource {
	return triage.WritebackSource{Source: Scanner, Open: "open", Statuses: map[string]string{"NONE": "not_affected"}}
}

// B10 (a), (b) and (e) with write-back in effect for the source of the findings: the
// triage policy in force maps decisions for it, and write-back is switched on for its
// scanner. Nobody decides anything about the findings of the reports, so nothing is
// written back: what is measured is what it costs to find that out, on top of
// BenchmarkCommitScan. For every finding a commit assesses, the store keeps the state
// its source is to hold, and works it out from the assessments the finding has in
// every usage of its artifact: per finding one more row to insert or lock, and one
// probe per usage.
//
// No budget of its own: (a) is held to the budget of BenchmarkCommitScan, 3 ms, because
// a report that changes nothing assesses nothing; (b) and (e) are reported.
func BenchmarkCommitScanWriteback(b *testing.B) {
	scale := tier(b)
	db, data := writing(b, scale)
	c := committing{db: db, data: data, scanner: Scanner}
	kept := func(b *testing.B, db *storetest.DB, artifactID int64, findings int) {
		b.Helper()
		require.Equal(b, findings, storetest.Value[int](b, db,
			`SELECT count(*) FROM source_writebacks WHERE artifact_id = $1 AND source = $2 AND NOT pending`, artifactID, Scanner),
			"the state of the source of every finding is kept, and none is to be written")
		require.Zero(b, storetest.Value[int](b, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback'`), "nothing is queued to be written")
	}

	b.Run("unchanged=200", c.unchanged)
	b.Run("new=200", func(b *testing.B) {
		artifactID := c.fresh(b, 200)
		b.StopTimer()
		kept(b, db, artifactID, 200)
	})
	b.Run("usages=10000", func(b *testing.B) {
		many := artifactWithManyUsages(b, true)
		committing{db: many.db, scanner: many.scanner}.manyUsages(b, many.artifact, many.salt)
		b.StopTimer()
		kept(b, many.db, many.artifact, manyUsagesFindings)
	})
}

// B11: assessing 100 000 pairs of a usage and a finding again, with the seeded
// rescorings as candidates, when one in a hundred assessments is out of date.
//
// Budget: at least 25 000 pairs/s; the rows written are the pairs that changed.
func BenchmarkReassess(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)
	reassessStale(b, db, data)
}

// B11 with write-back in effect for the source of the seeded findings. Assessing a pair
// again also works out, for its finding, what the source is to hold: 100 000 findings
// whose rows are locked and whose usages are read, and none of the states changes.
//
// No budget of its own; held against the budget of BenchmarkReassess, 25 000 pairs/s.
func BenchmarkReassessWriteback(b *testing.B) {
	scale := tier(b)
	db, data := writing(b, scale)
	reassessStale(b, db, data)
	b.StopTimer()
	require.Zero(b, storetest.Value[int](b, db, `SELECT count(*) FROM source_writebacks WHERE pending`), "no state became pending")
	require.Zero(b, storetest.Value[int](b, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback'`), "nothing is queued to be written")
}

// reassessStale is B11: the first 100 000 pairs of an inventory are assessed again when
// one in a hundred of their assessments is out of date.
func reassessStale(b *testing.B, db *storetest.DB, data Dataset) {
	b.Helper()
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
		if err != nil || res.Pairs != 100_000 || res.Changed != tag.RowsAffected() || res.Writebacks != 0 {
			b.Fatalf("%d pairs, %d changed of %d that were out of date, %d states to write back rewritten, error %v",
				res.Pairs, res.Changed, tag.RowsAffected(), res.Writebacks, err)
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

// B17, the part the save adds: a summary of the policy that selects half of the
// resources is saved the way a summariser saves it, and is no new one. The save reads
// nothing of the usages: the digest of their revisions (store.ResourcesDigest), which
// is what gives a policy a new revision for a change of a resource that no summary
// counts, comes with what the summary is computed from (BenchmarkSummarise) and is
// handed in. With BenchmarkSummarise it is one round of the summariser for the policy.
//
// Budget: with BenchmarkSummarise at most 400 ms.
func BenchmarkSaveSummary(b *testing.B) {
	scale := tier(b)
	db, data := mutable(b, scale)
	ctx := b.Context()
	policy, err := db.Store.GetPolicy(ctx, data.BigPolicy)
	require.NoError(b, err)
	// claim marks the summary of the policy as dirty for longer than any other, and
	// claims it.
	claim := func() int64 {
		db.Exec(b, `
			INSERT INTO summary_marks AS m (policy_id, dirty_seq, dirty_at)
			VALUES ($1, nextval('summary_mark_seq'), now() - interval '1 year')
			ON CONFLICT (policy_id) DO UPDATE SET dirty_seq = nextval('summary_mark_seq'), dirty_at = EXCLUDED.dirty_at, claimed_until = NULL`,
			data.BigPolicy)
		claimed, err := db.Store.ClaimDirty(ctx, 0, 1, time.Hour)
		if err != nil || len(claimed) != 1 || claimed[0].ID != data.BigPolicy {
			b.Fatalf("claimed %v, error %v", claimed, err)
		}
		return claimed[0].Seq
	}
	read, err := db.Store.PolicySummary(ctx, data.BigPolicy)
	require.NoError(b, err)
	// What other benchmarks left of the policy on this database is saved once, so that
	// every save that is measured finds nothing new.
	_, _, err = db.Store.SaveSummary(ctx, data.BigPolicy, policy.Summary, read.Resources, claim())
	require.NoError(b, err)
	for b.Loop() {
		b.StopTimer()
		seq := claim()
		b.StartTimer()
		if _, changed, err := db.Store.SaveSummary(ctx, data.BigPolicy, policy.Summary, read.Resources, seq); err != nil || changed {
			b.Fatalf("a new revision: %t, error %v", changed, err)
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
