package store_test

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// keptSummaries are the summaries the store keeps, one line per usage, finding type and
// datasource that has an open assessment.
const keptSummaries = `
SELECT s.resource_id || '|' || s.type || '|' || s.datasource || '|' || s.findings || '|' || s.open || '|' ||
       s.worst_severity || '|' || s.worst_value || '|' || COALESCE(s.earliest_due::text, '-')
FROM resource_summaries s
WHERE s.findings > 0
ORDER BY s.resource_id, s.type, s.datasource`

// rebuiltSummaries are the same lines, added up from the assessments as they are.
const rebuiltSummaries = `
SELECT a.resource_id || '|' || a.type || '|' || a.datasource || '|' || count(*) || '|' ||
       count(*) FILTER (WHERE a.effective_value > 0) || '|' ||
       (SELECT w.effective_severity FROM assessments w
        WHERE w.resource_id = a.resource_id AND w.type = a.type AND w.datasource = a.datasource AND w.state = 'open'
        ORDER BY w.effective_value DESC, w.effective_severity LIMIT 1) || '|' ||
       max(a.effective_value) || '|' || COALESCE(min(a.due_date)::text, '-')
FROM assessments a
WHERE a.state = 'open'
GROUP BY a.resource_id, a.type, a.datasource
ORDER BY a.resource_id, a.type, a.datasource`

// lines returns the texts a query yields, one per row.
func lines(t *testing.T, db *storetest.DB, query string) []string {
	t.Helper()
	rows, err := db.Pool.Query(t.Context(), query)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}

// summaryLine is a summary row as the queries above write it.
func summaryLine(row store.SummaryRow) string {
	due := "-"
	if row.EarliestDue != nil {
		due = row.EarliestDue.Format(time.DateOnly)
	}
	return fmt.Sprintf("%d|%s|%s|%d|%d|%s|%d|%s", row.ResourceID, row.Type, row.Datasource, row.Findings, row.Open,
		row.WorstSeverity, row.WorstValue, due)
}

// requireSummaries fails the test unless the summaries the store keeps are exactly what
// the assessments add up to, a row that counts nothing says nothing else either, and
// the store reads back what it keeps.
func requireSummaries(t *testing.T, db *storetest.DB, after string) {
	t.Helper()
	kept := lines(t, db, keptSummaries)
	require.Equal(t, lines(t, db, rebuiltSummaries), kept, "after %s", after)
	require.Equal(t, 0, count(t, db, `
		SELECT count(*) FROM resource_summaries
		WHERE findings = 0 AND (open <> 0 OR worst_severity <> '' OR worst_value <> 0 OR earliest_due IS NOT NULL)`), "after %s", after)

	var resourceIDs []int64
	for _, id := range lines(t, db, `SELECT id::text FROM resources ORDER BY id`) {
		n, err := strconv.ParseInt(id, 10, 64)
		require.NoError(t, err)
		resourceIDs = append(resourceIDs, n)
	}
	rows, err := db.Store.SummaryRows(t.Context(), resourceIDs)
	require.NoError(t, err)
	var read []string
	for _, row := range rows {
		read = append(read, summaryLine(row))
	}
	require.Equal(t, kept, read, "after %s", after)
}

// dice yields the same sequence of numbers for the same start.
type dice uint64

// roll returns a number below n.
func (d *dice) roll(n int) int {
	*d = *d*6364136223846793005 + 1442695040888963407
	return int((uint64(*d) >> 33) % uint64(n))
}

// sastConfiguration is a finding type beside vulnerabilities, so that a usage has
// assessments of more than one type.
const sastConfiguration = `
- type: finding/sast
  categorisations:
    - {id: NONE, display_name: None, value: 0}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 14}
`

// The summaries of the resources are kept wherever assessments are written. Whatever
// happens to the inventory, in whatever order, they say exactly what the assessments
// add up to: reports that open, change and resolve findings on one and two platforms,
// rescorings of every scope that are created and revoked, findings that are resolved on
// request, uploads of another finding type, usages that move to another artifact and
// usages whose link is taken away because their tenant may not read the content any
// more, policies that begin and stop to select usages, and other triage policies that
// are put in force. The sequences are made up from numbers that are the same in every
// run.
func Test_Integration_SummariesFollowAssessments(t *testing.T) {
	t.Parallel()
	const (
		steps     = 90
		artifacts = 5
	)
	packages := [...][2]string{
		{"openssl", "CVE-1"}, {"zlib", "CVE-2"}, {"musl", "CVE-3"}, {"busybox", "CVE-4"}, {"curl", "CVE-5"}, {"expat", "CVE-6"},
	}
	scores := [...]float64{3.1, 5.0, 7.5, 9.8}
	severities := [...]string{"NONE", "LOW", "MEDIUM", "HIGH", "CRITICAL"}
	scopes := [...]triage.Scope{triage.ScopeGlobal, triage.ScopeComponent, triage.ScopeArtefact, triage.ScopeSingle}

	for _, start := range []dice{1, 2, 3} {
		t.Run("sequence "+strconv.FormatUint(uint64(start), 10), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := start
			db := storetest.New(t)
			withSAST := policyOf(t, sastConfiguration)
			// The policy put in force after a third of the steps has no configuration for
			// the second finding type; after two thirds the first policy is back.
			policies := []triage.Policy{strictPolicy(t), withSAST}
			inForce(t, db, withSAST)

			// Six usages of three resources in two components: four of team-a, one of
			// team-b and one of the empty tenant. Three more are the same resources as the
			// first three, used by team-b: other usages of the same artifacts, each with
			// assessments and summaries of its own. One policy per tenant selects some of
			// its usages.
			var (
				usages  []scan.Resource
				tenants []string
				refs    []store.ResourceRef
			)
			for i := range 6 {
				u := usage([]string{"1.0.0", "1.1.0"}[i%2], "img-"+strconv.Itoa(i/2), 1+d.roll(artifacts))
				if i >= 4 {
					u.ComponentName = "example.org/other"
				}
				usages = append(usages, u)
				tenants = append(tenants, []string{"team-a", "team-a", "team-a", "team-b", "team-a", ""}[i])
			}
			for i := range 3 {
				usages = append(usages, usages[i])
				tenants = append(tenants, "team-b")
			}
			for i, u := range usages {
				refs = append(refs, upsertIn(t, db, tenants[i], u))
			}
			require.Equal(t, *refs[0].ArtifactID, *refs[6].ArtifactID, "two tenants, one artifact")
			require.NotEqual(t, refs[0].ID, refs[6].ID, "and two usages")
			selected(t, db, "one", "team-a", refs[0].ID, refs[1].ID, refs[4].ID)
			selected(t, db, "two", "team-b", refs[3].ID, refs[6].ID)
			artifactIDs := make([]int64, artifacts)
			for n := range artifactIDs {
				artifactIDs[n] = storetest.Value[int64](t, db,
					`INSERT INTO artifacts (digest) VALUES ($1) ON CONFLICT (digest) DO UPDATE SET digest = EXCLUDED.digest RETURNING id`, digest(n+1))
			}

			report := func() *scan.Report {
				platforms := []string{amd64, arm64}[:1+d.roll(2)]
				results := make([]scan.PlatformResult, len(platforms))
				for i, platform := range platforms {
					var found []scan.VulnerabilityFinding
					for _, p := range packages {
						switch d.roll(4) {
						case 0:
						case 1:
							found = append(found, unscored(p[0], p[1], "LOW"))
						default:
							found = append(found, vuln(p[0], p[1], scores[d.roll(len(scores))]))
						}
					}
					results[i] = result(platform, found...)
				}
				return reportOf(results...)
			}
			var rescorings []string
			unlinked := 0
			for step := range steps {
				var did string
				switch action := d.roll(14); {
				case step == steps/3 || step == 2*steps/3:
					next := policies[step*3/steps-1]
					did = "putting triage policy " + next.Hash[:8] + " in force"
					inForce(t, db, next)
				case action < 4:
					n, scanner := d.roll(artifacts), []string{trivy, grype}[d.roll(2)]
					did = fmt.Sprintf("a report of %s for artifact %d", scanner, n+1)
					commit(t, db, artifactIDs[n], scanner, report())
				case action < 6:
					p, u := packages[d.roll(len(packages))], d.roll(len(usages))
					scope, severity := scopes[d.roll(len(scopes))], severities[d.roll(len(severities))]
					tenant := []string{"", "", "team-a", "team-b"}[d.roll(4)]
					did = fmt.Sprintf("rescoring %s to %s in scope %s of usage %d for tenant %q", p[1], severity, scope, u, tenant)
					created := rescore(t, db, scopeOf(usages[u], scope), severity, func(in *store.NewRescoring) {
						in.Selector = map[string]any{"package_name": p[0], "cve": p[1]}
						in.Tenant = tenant
					})
					rescorings = append(rescorings, created.ID)
				case action < 7:
					if len(rescorings) == 0 {
						continue
					}
					i := d.roll(len(rescorings))
					did = "revoking rescoring " + rescorings[i]
					_, revoked, err := db.Store.RevokeRescoring(ctx, rescorings[i], "", "tester")
					require.NoError(t, err)
					require.True(t, revoked)
					rescorings = append(rescorings[:i], rescorings[i+1:]...)
				case action < 8:
					open := lines(t, db, `SELECT id::text FROM findings WHERE resolved_at IS NULL ORDER BY id`)
					if len(open) == 0 {
						continue
					}
					id, err := strconv.ParseInt(open[d.roll(len(open))], 10, 64)
					require.NoError(t, err)
					did = fmt.Sprintf("resolving finding %d", id)
					_, err = db.Store.ResolveFinding(ctx, id, "tester")
					require.NoError(t, err)
				case action < 9:
					n := d.roll(artifacts)
					did = fmt.Sprintf("uploading findings for artifact %d", n+1)
					_, _, err := db.Store.UpsertFindings(ctx, []store.FindingUpload{
						{
							ArtifactID: artifactIDs[n], Datasource: "sast-lint", Type: triage.FindingTypeSAST,
							Data: map[string]any{
								"sast_status": []string{"no-linter", "outdated"}[d.roll(2)], "sub_type": "local-linting",
								"severity": []string{"NONE", "BLOCKER"}[d.roll(2)],
							},
						},
						{
							ArtifactID: artifactIDs[n], Datasource: "bdba", Type: scan.FindingTypeVulnerability,
							Data: map[string]any{
								"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1",
								"cvss_score": scores[d.roll(len(scores))], "severity": "HIGH",
							},
						},
					}, store.UpsertFindingsOptions{Actor: "uploader"})
					require.NoError(t, err)
				case action < 11:
					u, n := d.roll(len(usages)), d.roll(artifacts)
					did = fmt.Sprintf("usage %d becoming artifact %d", u, n+1)
					usages[u].Digest = digest(n + 1)
					ref := upsertIn(t, db, tenants[u], usages[u])
					if ref.ArtifactChanged {
						_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
						require.NoError(t, err)
					}
				case action < 13:
					u := d.roll(len(usages))
					did = fmt.Sprintf("usage %d losing its link", u)
					var ref store.ResourceRef
					require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
						var err error
						if ref, err = tx.UpsertRefusedResource(ctx, tenants[u], usages[u], nil, nil, "location not allowed for the tenant"); err != nil {
							return err
						}
						if ref.Unlinked {
							_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
						}
						return err
					}))
					require.Equal(t, refs[u].ID, ref.ID, "the usage it was")
					require.Nil(t, ref.ArtifactID)
					require.False(t, ref.ArtifactChanged)
					if ref.Unlinked {
						unlinked++
					}
					require.Zero(t, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1 AND state = 'open'`, ref.ID),
						"step %d: %s: nothing of the artifact is the usage's any more", step, did)
					require.Equal(t, "location not allowed for the tenant",
						storetest.Value[string](t, db, `SELECT link_error FROM resources WHERE id = $1`, ref.ID))
				default:
					policy := []string{"one", "two"}[d.roll(2)]
					tenant := map[string]string{"one": "team-a", "two": "team-b"}[policy]
					var selection []int64
					for i, ref := range refs {
						if tenants[i] == tenant && d.roll(2) == 0 {
							selection = append(selection, ref.ID)
						}
					}
					did = fmt.Sprintf("policy %s selecting %v", policy, selection)
					if started, _ := setResources(t, db, policy, selection...); len(started) > 0 {
						_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: started, Cause: store.AssessLink})
						require.NoError(t, err)
					}
				}
				requireSummaries(t, db, fmt.Sprintf("step %d: %s", step, did))
				// Whatever happened: no usage is decided by a rescoring of another tenant.
				require.Zero(t, count(t, db, `
					SELECT count(*) FROM assessments a
					JOIN resources r ON r.id = a.resource_id
					JOIN rescorings rs ON rs.id = a.rescoring_id
					WHERE rs.tenant <> '' AND rs.tenant <> r.tenant`), "step %d: %s", step, did)
				// And no usage has an open assessment of a finding of an artifact it is not
				// linked to, or is linked while it says why it may not be.
				require.Zero(t, count(t, db, `
					SELECT count(*) FROM assessments a
					JOIN resources r ON r.id = a.resource_id
					JOIN findings f ON f.id = a.finding_id
					WHERE a.state = 'open' AND r.artifact_id IS DISTINCT FROM f.artifact_id`), "step %d: %s", step, did)
				require.Zero(t, count(t, db, `SELECT count(*) FROM resources WHERE link_error <> '' AND artifact_id IS NOT NULL`),
					"step %d: %s", step, did)
			}

			// The sequence had something to keep: summaries of both finding types, rows
			// that count nothing any more, and assessments that ended.
			assert.Positive(t, count(t, db, `SELECT count(*) FROM resource_summaries WHERE findings > 0`))
			assert.Positive(t, count(t, db, `SELECT count(DISTINCT datasource) FROM resource_summaries`))
			assert.Positive(t, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'resolved'`))
			assert.Positive(t, unlinked, "and usages that lost their link")
			assert.Zero(t, db.Store.Retried())
		})
	}
}

func Test_Integration_ResourceSummaries(t *testing.T) {
	t.Parallel()

	t.Run("a summary is written when it has something else to say, and kept when nothing is open", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		img := usage("1.0.0", "img", 1)
		ref := upsert(t, db, img)
		selected(t, db, "app", "", ref.ID)
		summary := func() []store.SummaryRow {
			rows, err := db.Store.SummaryRows(ctx, []int64{ref.ID})
			require.NoError(t, err)
			return rows
		}
		assert.Empty(t, summary())
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM resource_summaries`))

		commit(t, db, *ref.ArtifactID, trivy, reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		critical, medium := today(t, db).Add(30*day), today(t, db).Add(90*day)
		assert.Equal(t, []store.SummaryRow{{
			ResourceID: ref.ID, Type: scan.FindingTypeVulnerability, Datasource: trivy,
			Findings: 2, Open: 2, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: &critical,
		}}, summary())

		// What changes no assessment, or none of what the summary says, writes no summary.
		before := written(t, db, "resource_summaries")
		commit(t, db, *ref.ArtifactID, trivy, reportOf(
			result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)),
			result(arm64, vuln("openssl", "CVE-1", 9.8)),
		))
		_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result(amd64, vuln("openssl", "CVE-1", 9.1), vuln("zlib", "CVE-2", 5.0))))
		assert.Equal(t, before, written(t, db, "resource_summaries"), "still two findings, the worst critical and due the same day")

		// A rescoring to nothing leaves the finding open and takes it out of what is to do.
		rescoring := rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE")
		assert.Equal(t, []store.SummaryRow{{
			ResourceID: ref.ID, Type: scan.FindingTypeVulnerability, Datasource: trivy,
			Findings: 2, Open: 1, WorstSeverity: "MEDIUM", WorstValue: 2, EarliestDue: &medium,
		}}, summary())
		_, _, err = db.Store.RevokeRescoring(ctx, rescoring.ID, "", "tester")
		require.NoError(t, err)
		assert.Equal(t, 2, summary()[0].Open)

		// Another scanner has a summary of its own.
		commit(t, db, *ref.ArtifactID, grype, reportOf(result(amd64, vuln("openssl", "CVE-1", 7.5))))
		require.Len(t, summary(), 2)
		assert.Equal(t, grype, summary()[0].Datasource)
		assert.Equal(t, "HIGH", summary()[0].WorstSeverity)

		// The last open assessments end: the rows stay, count nothing and are not read.
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result(amd64)))
		commit(t, db, *ref.ArtifactID, grype, reportOf(result(amd64)))
		assert.Empty(t, summary())
		assert.Equal(t, 2, count(t, db, `
			SELECT count(*) FROM resource_summaries
			WHERE findings = 0 AND open = 0 AND worst_severity = '' AND worst_value = 0 AND earliest_due IS NULL`))
		tracked, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, tracked, 1)
		assert.Empty(t, tracked[0].Summary)
		data, err := db.Store.PolicySummary(ctx, "app")
		require.NoError(t, err)
		assert.Empty(t, data.Findings)

		// A finding that comes back is counted in the row that was kept.
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result(amd64, vuln("zlib", "CVE-2", 5.0))))
		assert.Equal(t, []store.SummaryRow{{
			ResourceID: ref.ID, Type: scan.FindingTypeVulnerability, Datasource: trivy,
			Findings: 1, Open: 1, WorstSeverity: "MEDIUM", WorstValue: 2, EarliestDue: &medium,
		}}, summary())
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM resource_summaries`))
		data, err = db.Store.PolicySummary(ctx, "app")
		require.NoError(t, err)
		assert.Equal(t, summary(), data.Findings)
		report, err := db.Store.GetPolicyResource(ctx, "app", ref.ID, store.AllTenants())
		require.NoError(t, err)
		assert.Equal(t, summary(), report.Summary)
		requireSummaries(t, db, "everything")
	})

	// A usage that moved to another artifact keeps assessments of the one it was until
	// they are brought to an end. Whoever ends them holds the lock of the old artifact,
	// a report for the new one holds the lock of the new one: the two write assessments
	// of the same usage at the same time, and what orders them is the summary row.
	moved := func(t *testing.T) (db *storetest.DB, resourceID, second int64) {
		t.Helper()
		db = newTriageDB(t)
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		again := upsert(t, db, usage("1.0.0", "img", 2))
		require.Equal(t, ref.ID, again.ID)
		require.True(t, again.ArtifactChanged)
		return db, ref.ID, *again.ArtifactID
	}
	endOld := func(ctx context.Context, q store.Queries) error {
		_, result, err := q.ReassessAll(ctx, store.Pair{}, 0, store.AssessLink, "")
		if err == nil && result.Changed != 2 {
			err = fmt.Errorf("%d assessments were brought to an end, not 2", result.Changed)
		}
		return err
	}
	commitNew := func(ctx context.Context, q store.Queries, artifactID int64) error {
		_, err := q.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
			Report:       reportOf(result("", vuln("musl", "CVE-3", 7.5))),
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		})
		return err
	}
	for name, order := range map[string]bool{
		"assessments of a usage that end while a report adds others wait for each other at its summary": true,
		"a report that adds assessments of a usage while others end waits at its summary":               false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, resourceID, second := moved(t)
			ctx := t.Context()
			first, then := func(q store.Queries) error { return endOld(ctx, q) }, func(q store.Queries) error { return commitNew(ctx, q, second) }
			if !order {
				first, then = then, first
			}

			held, release := make(chan struct{}, 1), make(chan struct{})
			holder, waiter := make(chan error, 1), make(chan error, 1)
			go func() {
				holder <- db.Store.InTx(ctx, func(tx *store.Tx) error {
					if err := first(tx.Queries); err != nil {
						return err
					}
					select {
					case held <- struct{}{}:
					default:
					}
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-held:
			case err := <-holder:
				close(release)
				require.NoError(t, err)
				require.FailNow(t, "the first transaction ended before it was released")
			}
			go func() { waiter <- then(db.Store.Queries) }()
			blocked := waitBlocked(ctx, db, 1)
			close(release)
			require.NoError(t, <-holder)
			require.NoError(t, <-waiter)
			require.NoError(t, blocked, "the second transaction did not wait for the summary the first one holds")

			requireSummaries(t, db, "both")
			rows, err := db.Store.SummaryRows(ctx, []int64{resourceID})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, 1, rows[0].Findings, "the finding of the new artifact, and none of the old one")
			assert.Equal(t, "HIGH", rows[0].WorstSeverity)
			assert.Zero(t, db.Store.Retried())
		})
	}

	t.Run("in whatever order they meet", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		for round := range lockOrderRounds {
			name := "img-" + strconv.Itoa(round)
			ref := upsert(t, db, usage("1.0.0", name, 2*round+1))
			commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
			again := upsert(t, db, usage("1.0.0", name, 2*round+2))
			require.True(t, again.ArtifactChanged)
			require.NoError(t, race(
				func() error { return commitNew(ctx, db.Store.Queries, *again.ArtifactID) },
				func() error {
					_, _, err := db.Store.ReassessAll(ctx, store.Pair{}, 0, store.AssessLink, "")
					return err
				},
			), "round %d", round)
			requireSummaries(t, db, "round "+strconv.Itoa(round))
		}
		assert.Equal(t, lockOrderRounds, count(t, db, `SELECT count(*) FROM resource_summaries WHERE findings = 1 AND worst_severity = 'HIGH'`))
		assert.Zero(t, db.Store.Retried())
	})
}

func Test_Integration_ListTenants(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	tenants := func() []string {
		list, err := db.Store.ListTenants(ctx)
		require.NoError(t, err)
		return list
	}
	assert.Empty(t, tenants())

	img := usage("1.0.0", "img", 1)
	bound := func(tenant string) func(*store.NewRescoring) {
		return func(in *store.NewRescoring) { in.Tenant = tenant }
	}
	// A rescoring that applies to every tenant names none.
	rescore(t, db, scopeOf(img, triage.ScopeGlobal), "LOW")
	assert.Empty(t, tenants())

	// A rescoring can be of a tenant no policy has, also after it was revoked.
	lonely := rescore(t, db, scopeOf(img, triage.ScopeGlobal), "LOW", bound("team-c"))
	rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", bound("team-c"))
	assert.Equal(t, []string{"team-c"}, tenants())
	putPolicy(t, db, "app", "team-a")
	putPolicy(t, db, "tools", "")
	rescore(t, db, scopeOf(img, triage.ScopeComponent), "LOW", bound("team-a"))
	assert.Equal(t, []string{"", "team-a", "team-c"}, tenants())
	_, _, err := db.Store.RevokeRescoring(ctx, lonely.ID, "", "tester")
	require.NoError(t, err)
	assert.Equal(t, []string{"", "team-a", "team-c"}, tenants())

	// The tenant can be found by who lists rescorings with it.
	list, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.OnlyTenants(tenants()...), IncludeRevoked: true}, store.Page{})
	require.NoError(t, err)
	assert.Len(t, list, 4)
}
