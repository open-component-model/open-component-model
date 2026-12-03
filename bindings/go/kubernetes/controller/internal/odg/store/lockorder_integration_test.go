package store_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// lockOrderRounds is how often each race of Test_Integration_LockOrder is run. The
// transactions of a round start together; with the locks in the order they had before
// the order was fixed, each of the races met in opposite order within a few rounds.
const lockOrderRounds = 60

// race runs the functions at once and returns their errors, joined.
func race(fns ...func() error) error {
	errs := make([]error, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Go(func() {
			<-start
			errs[i] = fn()
		})
	}
	close(start)
	wg.Wait()
	return errors.Join(errs...)
}

// Transactions that meet on the same artifact, task, discoveries and policies, in the
// shapes the service runs them in. Each side must succeed in every round, and nobody may
// have been the victim of a deadlock: a transaction that was run again would hide one,
// so the retries of the store are counted. Every wait is bounded by the context.
func Test_Integration_LockOrder(t *testing.T) {
	t.Parallel()
	vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}
	// changing is a report that differs from the one before it in every round.
	changing := func(round int, more ...scan.VulnerabilityFinding) *scan.Report {
		return reportOf(result("", append([]scan.VulnerabilityFinding{
			vuln("openssl", "CVE-1", []float64{9.8, 7.5}[round%2]), vuln("zlib", "CVE-2", 5.0),
		}, more...)...))
	}

	t.Run("a finding is resolved on request while a report for its artifact is committed", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		selected(t, db, "app", "", ref.ID)
		commit(t, db, *ref.ArtifactID, trivy, changing(1))

		for round := range lockOrderRounds {
			// The scanner reports the finding in every round: the commit before reopened it.
			finding, err := db.Store.FindFinding(ctx, *ref.ArtifactID, trivy, scan.FindingTypeVulnerability, "openssl|1.0.0|CVE-1")
			require.NoError(t, err)
			require.Nil(t, finding.ResolvedAt)
			require.NoError(t, race(
				func() error {
					_, err := db.Store.ResolveFinding(ctx, finding.ID, "user")
					return err
				},
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: changing(round), FindingTypes: vulnerabilities,
					})
					return err
				},
			), "round %d", round)
			// Whoever came second decided: the commit reopens what was resolved before it.
			reported, err := db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: changing(round), FindingTypes: vulnerabilities,
			})
			require.NoError(t, err)
			require.LessOrEqual(t, reported.Reopened, 1)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments a JOIN findings f ON f.id = a.finding_id
			WHERE (a.state = 'resolved') <> (f.resolved_at IS NOT NULL)`))
	})

	t.Run("a usage is linked and tasks are enqueued while the report of that task is committed", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		res := usage("1.0.0", "img", 1)
		ref := upsert(t, db, res)
		other := upsert(t, db, usage("1.0.0", "other", 2))
		selected(t, db, "app", "", ref.ID, other.ID)
		commit(t, db, *ref.ArtifactID, trivy, changing(1))
		commit(t, db, *other.ArtifactID, trivy, changing(1))
		task := store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *ref.ArtifactID, Priority: store.PriorityLow, Cause: store.CauseRematch}

		previous := ""
		for round := range lockOrderRounds {
			// A worker holds the task of the artifact and has its report.
			_, err := db.Store.Enqueue(ctx, task)
			require.NoError(t, err)
			held := claim(t, db, "worker")
			require.Equal(t, *ref.ArtifactID, *held.ArtifactID)

			// linking is what a resolve worker and an expansion do: a usage turns out to be
			// an artifact, its findings are assessed for it, and a task is asked for.
			linking := func(name string, n int) func() error {
				return func() error {
					return db.Store.InTx(ctx, func(tx *store.Tx) error {
						linked, err := tx.UpsertResource(ctx, "", usage("2."+strconv.Itoa(round)+".0", name, n), store.OriginPolicy, repository, nil)
						if err != nil {
							return err
						}
						if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{linked.ID}, Cause: store.AssessLink}); err != nil {
							return err
						}
						again := task
						again.RerunIfRunning = round%2 == 0
						_, err = tx.Enqueue(ctx, again)
						return err
					})
				}
			}
			require.NoError(t, race(
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: changing(round, vuln("curl", "CVE-"+strconv.Itoa(100+round), 2.0)),
						FindingTypes: vulnerabilities, Task: &store.TaskLease{ID: held.ID, Owner: "worker"},
					})
					return err
				},
				// The same artifact as the task, and another one: that transaction holds no
				// lock the commit takes first.
				linking("img", 1),
				linking("other", 2),
				// Somebody makes a rescoring meanwhile, which takes the triage lock
				// exclusively: whoever holds it shared and waits for a task would make the
				// commit, which holds the task and asks for the lock, wait in a circle.
				func() error {
					created, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
						FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
						Scope: triage.ScopeFor(res, triage.ScopeComponent), Severity: []string{"LOW", "MEDIUM"}[round%2], Comment: "because",
					})
					if err != nil {
						return err
					}
					if previous != "" {
						if _, _, err := db.Store.RevokeRescoring(ctx, previous, "", ""); err != nil {
							return err
						}
					}
					previous = created.ID
					return nil
				},
			), "round %d", round)
			// The task is done, or asked for again: either way it is not running any more.
			require.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks WHERE state = 'running'`))
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		assert.Equal(t, 0, count(t, db, `
			SELECT count(*) FROM resources r JOIN findings f ON f.artifact_id = r.artifact_id
			WHERE f.resolved_at IS NULL AND NOT EXISTS (
				SELECT 1 FROM assessments a WHERE a.resource_id = r.id AND a.finding_id = f.id AND a.state = 'open')`),
			"every usage has an assessment for every open finding of its artifact")
	})

	t.Run("findings are uploaded while a report records the same discoveries", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		// Two versions of one resource are two artifacts and one lineage: what is found
		// in either is discovered for both.
		v1, v2 := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.1.0", "img", 2))
		selected(t, db, "app", "", v1.ID, v2.ID)

		for round := range lockOrderRounds {
			early, late := "CVE-"+strconv.Itoa(1000+round), "CVE-"+strconv.Itoa(5000+round)
			upload := func(pkg, cve string, discovered time.Time) store.FindingUpload {
				return store.FindingUpload{
					ArtifactID: *v1.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability, DiscoveredAt: discovered,
					Data: map[string]any{"package_name": pkg, "package_version": "1.0.0", "cve": cve, "cvss_score": 9.8, "severity": "CRITICAL"},
				}
			}
			require.NoError(t, race(
				// The upload knows the discovery date of the finding whose key sorts last,
				// and not that of the one that sorts first.
				func() error {
					_, _, err := db.Store.UpsertFindings(ctx, []store.FindingUpload{
						upload("zlib", late, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)), upload("openssl", early, time.Time{}),
					}, store.UpsertFindingsOptions{Actor: "uploader"})
					return err
				},
				// The scanner finds the same two in the other version.
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: *v2.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, FindingTypes: vulnerabilities, Partial: false,
						Report: reportOf(result("", vuln("zlib", late, 5.0), vuln("openssl", early, 9.8))),
					})
					return err
				},
			), "round %d", round)
			require.Equal(t, 2, count(t, db, `SELECT count(*) FROM finding_lineage WHERE subject IN ($1, $2)`, "zlib|"+late, "openssl|"+early))
			require.Equal(t, 1, count(t, db, `SELECT count(*) FROM finding_lineage WHERE subject = $1 AND first_discovered_at = '2025-01-01'`, "zlib|"+late),
				"the date the source has is the earlier one, whoever recorded first")
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	})

	t.Run("an expansion sets what its policy selects and assesses it while reports are committed and summaries saved", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		first, second := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.1.0", "img", 1))
		policy := putPolicy(t, db, "app", "")
		setResources(t, db, "app", first.ID)
		putPolicy(t, db, "shared", "")
		setResources(t, db, "shared", first.ID, second.ID)
		commit(t, db, *first.ArtifactID, trivy, changing(1))
		next := db.Now(t).Add(time.Hour)

		for round := range lockOrderRounds {
			selection := [][]int64{{first.ID, second.ID}, {first.ID}}[round%2]
			require.NoError(t, race(
				// The last transaction of an expansion: the row of its policy first.
				func() error {
					return db.Store.InTx(ctx, func(tx *store.Tx) error {
						started, _, err := tx.SetPolicyResources(ctx, "app", policy.Generation, selection)
						if err != nil {
							return err
						}
						if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: append(started, first.ID), Cause: store.AssessLink}); err != nil {
							return err
						}
						_, err = tx.Enqueue(ctx, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: *first.ArtifactID, Priority: store.PriorityLow})
						return err
					})
				},
				// A report for the artifact the policies select: it marks their summaries.
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: *first.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: changing(round), FindingTypes: vulnerabilities,
					})
					return err
				},
				// The expansion ends, and the summariser saves what it computed.
				func() error {
					return db.Store.FinishExpansion(ctx, "app", policy.Generation, 0, next, "")
				},
				func() error {
					claimed, err := db.Store.ClaimDirty(ctx, 0, 10, lease)
					if err != nil {
						return err
					}
					for _, p := range claimed {
						if _, _, err := db.Store.SaveSummary(ctx, p.ID, jsontext.Value(fmt.Sprintf(`{"round":%d}`, round)), nil, p.Seq); err != nil {
							return err
						}
					}
					return nil
				},
			), "round %d", round)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		// What the rounds left to summarise is claimed and saved, and then nothing is.
		for _, p := range claimDirty(t, db, 10) {
			_, _, err := db.Store.SaveSummary(ctx, p.ID, jsontext.Value(`{"round":"last"}`), nil, p.Seq)
			require.NoError(t, err)
		}
		assert.Empty(t, dirty(t, db))
	})

	t.Run("a scanner declares something new while expansions end and the policies are written", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		first, second := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.1.0", "img", 1))
		policy := putPolicy(t, db, "app", "")
		setResources(t, db, "app", first.ID)
		other := putPolicy(t, db, "other", "")

		for round := range lockOrderRounds {
			// Two expansions planned with the declarations as they are now.
			_, planned := declarations(t, db, trivy)
			next := db.Now(t).Add(time.Hour)
			// The scanner declares something it did not declare the round before.
			answered := scan.Capabilities{Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}
			if round%2 == 1 {
				answered.FindingTypes = append(answered.FindingTypes, scan.FindingTypeLicense)
			}
			selection := [][]int64{{first.ID, second.ID}, {first.ID}}[round%2]
			var news bool
			require.NoError(t, race(
				// The declaration takes every policy.
				func() error {
					var err error
					news, err = db.Store.RecordScannerDeclaration(ctx, trivy, answered)
					return err
				},
				// The expansions end, each on the row of its policy.
				func() error {
					return db.Store.FinishExpansion(ctx, "app", policy.Generation, planned, next, "")
				},
				func() error {
					return db.Store.FinishExpansion(ctx, "other", other.Generation, planned, next, "")
				},
				// The last transaction of an expansion holds the row of its policy for long.
				func() error {
					return db.Store.InTx(ctx, func(tx *store.Tx) error {
						started, _, err := tx.SetPolicyResources(ctx, "app", policy.Generation, selection)
						if err != nil {
							return err
						}
						if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: append(started, first.ID), Cause: store.AssessLink}); err != nil {
							return err
						}
						_, err = tx.Enqueue(ctx, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: *first.ArtifactID, Priority: store.PriorityLow})
						return err
					})
				},
				// A resource is resolved: its scans were planned from the declarations.
				func() error {
					return db.Store.InTx(ctx, func(tx *store.Tx) error {
						held, err := tx.HoldScannerDeclarations(ctx, planned)
						if err != nil || !held {
							return err
						}
						_, err = tx.Enqueue(ctx, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *first.ArtifactID, Priority: store.PriorityHigh})
						return err
					})
				},
				// The summariser saves what it computed.
				func() error {
					claimed, err := db.Store.ClaimDirty(ctx, 0, 10, lease)
					if err != nil {
						return err
					}
					for _, p := range claimed {
						if _, _, err := db.Store.SaveSummary(ctx, p.ID, jsontext.Value(fmt.Sprintf(`{"round":%d}`, round)), nil, p.Seq); err != nil {
							return err
						}
					}
					return nil
				},
			), "round %d", round)

			// Whichever came first, the declaration or the end of an expansion that was
			// planned without it: both policies are to be expanded again.
			require.True(t, news, "round %d", round)
			for _, id := range []string{"app", "other"} {
				got, err := db.Store.GetPolicy(ctx, id)
				require.NoError(t, err)
				assert.False(t, got.NextExpandAt.After(db.Now(t).Add(time.Minute)), "round %d: policy %q is not due", round, id)
			}
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	})

	t.Run("reports for several artifacts bring the same new advisories", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		const (
			artifacts = 6
			perRound  = 12
		)
		ids := make([]int64, artifacts)
		resources := make([]int64, artifacts)
		for n := range ids {
			ref := upsert(t, db, usage("1.0.0", "img-"+strconv.Itoa(n), n+1))
			ids[n], resources[n] = *ref.ArtifactID, ref.ID
		}
		selected(t, db, "app", "", resources...)

		for round := range lockOrderRounds {
			// Every artifact has the vulnerabilities of the round, which nobody reported
			// before, each in a package of its own: the findings of an artifact are stored
			// in the order of their packages, which is another order of the
			// vulnerabilities for every artifact. One report is an upload.
			report := func(n int) []scan.VulnerabilityFinding {
				findings := make([]scan.VulnerabilityFinding, perRound)
				for k := range findings {
					pkg := "package-" + strconv.Itoa((k*(n+1)+n)%perRound) + "-of-" + strconv.Itoa(n)
					findings[k] = vuln(pkg, "CVE-"+strconv.Itoa(round)+"-"+strconv.Itoa(k), 5)
				}
				return findings
			}
			commits := make([]func() error, artifacts)
			for n := range artifacts - 1 {
				commits[n] = func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: ids[n], Scanner: trivy, Kind: store.ScanKindMatch, Report: reportOf(result("", report(n)...)), FindingTypes: vulnerabilities,
					})
					return err
				}
			}
			commits[artifacts-1] = func() error {
				observations, _, err := triage.Observations(reportOf(result("", report(artifacts-1)...)))
				if err != nil {
					return err
				}
				uploads := make([]store.FindingUpload, len(observations))
				for i, o := range observations {
					uploads[i] = store.FindingUpload{ArtifactID: ids[artifacts-1], Datasource: trivy, Type: o.Type, Data: o.Data}
				}
				_, _, err = db.Store.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{})
				return err
			}
			require.NoError(t, race(commits...), "round %d", round)
			require.Equal(t, (round+1)*perRound, count(t, db, `SELECT count(*) FROM advisories`), "round %d: every advisory once", round)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		assert.Equal(t, lockOrderRounds*perRound*artifacts, count(t, db, `SELECT count(*) FROM findings f JOIN advisories a ON a.id = f.advisory_ref
			WHERE a.advisory_id = ANY(f.subject_ids)`), "every finding has the advisory of its vulnerability")
		assert.Equal(t, artifacts, count(t, db, `SELECT min(n) FROM (SELECT count(*) AS n FROM findings GROUP BY advisory_ref) x`),
			"and shares it with the finding of every other artifact")
	})

	t.Run("reports for several artifacts bring the same evidence while the retention removes what nothing references", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		const artifacts = 6
		ids := make([]int64, artifacts)
		resources := make([]int64, artifacts)
		for n := range ids {
			ref := upsert(t, db, usage("1.0.0", "img-"+strconv.Itoa(n), n+1))
			ids[n], resources[n] = *ref.ArtifactID, ref.ID
		}
		selected(t, db, "app", "", resources...)

		// Two reports take turns. Each is a report and two SBOM documents, one of which
		// both carry; every scanner delivers the same bytes, so all commits of a round
		// bring the same three documents, and new advisories with them every time the
		// findings are new.
		const shared = `{"bomFormat":"CycloneDX","components":[{"name":"openssl"}]}`
		reports := [2]func(round int) *scan.Report{}
		for variant := range reports {
			reports[variant] = func(round int) *scan.Report {
				report := reportOf(
					result("linux/amd64", vuln("openssl", "CVE-of-"+strconv.Itoa(variant), 9.8)),
					result("linux/arm64", vuln("zlib", "CVE-of-"+strconv.Itoa(variant), 5)))
				report.Results[0].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(shared)}
				report.Results[1].SBOM = &scan.SBOM{
					Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","serialNumber":"` + strconv.Itoa(variant) + `"}`),
				}
				if round < 2 {
					return report
				}
				// From the third round on a report also has what only its round has.
				report.Details = map[string]string{"round": strconv.Itoa(round % 7)}
				return report
			}
		}

		for round := range lockOrderRounds {
			// What the rounds before left is referenced by nothing any more, and old: the
			// retention may remove it, while the commits of this round deliver documents
			// of it again.
			db.Exec(t, `UPDATE scans SET evidence_digest = NULL, evidence_scan_id = NULL WHERE evidence_digest IS NOT NULL`)
			db.Exec(t, `UPDATE artifact_scans SET last_evidence_digest = NULL`)
			db.Exec(t, `UPDATE evidence SET created_at = created_at - interval '2 days'`)

			report := reports[round%2](round)
			fns := make([]func() error, 0, artifacts+1)
			for n := range artifacts {
				fns = append(fns, func() error {
					res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: ids[n], Scanner: trivy, Kind: store.ScanKindMatch, Report: report, FindingTypes: vulnerabilities,
						Evidence: store.ReportEvidence(report),
					})
					if err == nil && (res.Unchanged || res.EvidenceDigest == "") {
						err = fmt.Errorf("artifact %d: the report was committed without evidence", n)
					}
					return err
				})
			}
			fns = append(fns, func() error {
				_, err := db.Store.SweepEvidence(ctx, 24*time.Hour, 1000)
				return err
			})
			require.NoError(t, race(fns...), "round %d", round)

			// Every scan of the round references a report that is stored, with the SBOM
			// documents it names.
			require.Equal(t, artifacts, count(t, db, `
				SELECT count(*) FROM scans s JOIN evidence e ON e.digest = s.evidence_digest AND e.kind = 'report'
				WHERE s.evidence_scan_id = s.id AND cardinality(e.parts) = 2 AND NOT EXISTS (
					SELECT 1 FROM unnest(e.parts) AS p(digest)
					WHERE NOT EXISTS (SELECT 1 FROM evidence b WHERE b.digest = p.digest AND b.kind = 'sbom'))`), "round %d", round)
			require.Equal(t, 1, count(t, db, `SELECT count(DISTINCT last_evidence_digest) FROM artifact_scans`), "round %d", round)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		assert.Positive(t, count(t, db, `SELECT count(*) FROM evidence`))
	})
}

// A deadlock that happens all the same, because a caller takes locks in another order
// than the package asks for, loses nothing: the transaction the database ends is run
// again, the one of a caller as well as the one a method of the store begins itself.
func Test_Integration_DeadlockIsRetried(t *testing.T) {
	t.Parallel()
	vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}

	t.Run("two transactions of callers that lock artifacts in opposite order", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		a, b := upsert(t, db, usage("1.0.0", "a", 1)), upsert(t, db, usage("1.0.0", "b", 2))
		selected(t, db, "app", "", a.ID, b.ID)

		// Each assesses its own usage, which locks its artifact, and then commits a report
		// for the artifact of the other: assessing twice in one transaction, in no order.
		var calls atomic.Int64
		bothHold := make(chan struct{})
		var holding sync.WaitGroup
		holding.Add(2)
		go func() {
			holding.Wait()
			close(bothHold)
		}()
		crossing := func(own, other store.ResourceRef) func() error {
			var once sync.Once
			return func() error {
				return db.Store.InTx(ctx, func(tx *store.Tx) error {
					calls.Add(1)
					if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{own.ID}, Cause: store.AssessLink}); err != nil {
						return err
					}
					once.Do(holding.Done)
					select {
					case <-bothHold:
					case <-ctx.Done():
						return ctx.Err()
					}
					_, err := tx.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: *other.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, FindingTypes: vulnerabilities,
						Report: reportOf(result("", vuln("openssl", "CVE-1", 9.8))),
					})
					return err
				})
			}
		}
		require.NoError(t, race(crossing(a, b), crossing(b, a)), "the transaction the database ended was not run again")

		assert.EqualValues(t, 1, db.Store.Retried(), "one of the two was the victim")
		assert.EqualValues(t, 3, calls.Load(), "and its function ran a second time")
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM scans`), "each report is committed once")
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'open'`))
		assert.Equal(t, []string{"app"}, dirty(t, db))
	})

	t.Run("a report that is committed on the store and a caller that holds what it needs", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		selected(t, db, "app", "", ref.ID)
		claimed := claimDirty(t, db, 10)
		require.Len(t, claimed, 1)

		// The caller saves a summary, which locks the mark of the policy, and then
		// assesses in the same transaction, which locks the artifact: the order of a
		// commit, backwards (a summary is saved in a transaction that does nothing else).
		var once sync.Once
		saved := make(chan struct{})
		proceed := make(chan struct{})
		backwards := make(chan error, 1)
		go func() {
			backwards <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				if _, _, err := tx.SaveSummary(ctx, "app", jsontext.Value(`{"resources":1}`), nil, claimed[0].Seq); err != nil {
					return err
				}
				once.Do(func() { close(saved) })
				select {
				case <-proceed:
				case <-ctx.Done():
					return ctx.Err()
				}
				_, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
				return err
			})
		}()
		<-saved

		// The commit locks the artifact, writes the report, and waits for the mark of the
		// policy, which is the last thing it writes.
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		committed := make(chan error, 1)
		var result store.CommitScanResult
		go func() {
			var err error
			result, err = db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindContent, Report: report, FindingTypes: vulnerabilities,
			})
			committed <- err
		}()
		require.NoError(t, waitBlocked(ctx, db, 1))
		close(proceed)

		require.NoError(t, <-committed, "the report is lost to a deadlock")
		require.NoError(t, <-backwards)
		assert.GreaterOrEqual(t, db.Store.Retried(), int64(1))
		assert.Equal(t, 1, result.Opened)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans`), "the report is committed once, whichever of the two was run again")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM findings`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.opened'`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'open'`))
		stored, err := db.Store.GetPolicy(ctx, "app")
		require.NoError(t, err)
		assert.JSONEq(t, `{"resources":1}`, string(stored.Summary), "and so is the summary")
		assert.Equal(t, []string{"app"}, dirty(t, db), "which the report made stale")
	})

	t.Run("no more often than the bound, and nothing else is retried", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		for _, code := range []string{"40P01", "40001"} {
			ended := &pgconn.PgError{Code: code, Message: "ended by the database"}
			calls := 0
			err := db.Store.InTx(ctx, func(tx *store.Tx) error {
				calls++
				_, _, err := tx.PutPolicy(ctx, store.PolicyInput{ID: "p-" + code, Spec: jsontext.Value(`{}`)})
				if err != nil {
					return err
				}
				return fmt.Errorf("a statement failed: %w", ended)
			})
			require.ErrorIs(t, err, ended, "the error of the database is returned when the retries are used up")
			assert.Equal(t, 1+store.TxRetries, calls)
			_, err = db.Store.GetPolicy(ctx, "p-"+code)
			require.ErrorIs(t, err, store.ErrNotFound, "every attempt is rolled back")
		}
		assert.EqualValues(t, 2*store.TxRetries, db.Store.Retried())

		// The third attempt succeeds: its work is committed once.
		calls := 0
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			calls++
			if _, _, err := tx.PutPolicy(ctx, store.PolicyInput{ID: "third", Spec: jsontext.Value(`{}`)}); err != nil {
				return err
			}
			if calls < 3 {
				return &pgconn.PgError{Code: "40P01"}
			}
			return nil
		}))
		assert.Equal(t, 3, calls)
		third, err := db.Store.GetPolicy(ctx, "third")
		require.NoError(t, err)
		assert.EqualValues(t, 1, third.Generation)

		// Any other error ends the transaction at once, and so does a context that is over.
		calls = 0
		other := &pgconn.PgError{Code: "23505"}
		err = db.Store.InTx(ctx, func(*store.Tx) error {
			calls++
			return other
		})
		require.ErrorIs(t, err, other)
		assert.Equal(t, 1, calls)
		cancelled, cancel := context.WithCancel(ctx)
		calls = 0
		err = db.Store.InTx(cancelled, func(*store.Tx) error {
			calls++
			cancel()
			return &pgconn.PgError{Code: "40P01"}
		})
		require.Error(t, err)
		assert.Equal(t, 1, calls)
	})
}
