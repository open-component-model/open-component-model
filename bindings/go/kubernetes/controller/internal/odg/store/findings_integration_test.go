package store_test

import (
	"slices"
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

func Test_Integration_ListAssessments(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	// Six images, three of each of two tenants, each with findings of every severity;
	// those of team-a are also reported by a second scanner. Discoveries are spread over
	// the last days, so that due dates differ.
	var all, teamA, teamB []int64
	for n := 1; n <= 6; n++ {
		tenant := "team-b"
		if n%2 == 0 {
			tenant = "team-a"
		}
		ref := upsertIn(t, db, tenant, usage("1.0.0", "img-"+strconv.Itoa(n), n))
		all = append(all, ref.ID)
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 7.5), vuln("curl", "CVE-3", 5.0), vuln("musl", "CVE-4", 2.0)))
		commit(t, db, *ref.ArtifactID, trivy, report)
		if n%2 == 0 {
			commit(t, db, *ref.ArtifactID, grype, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
			teamA = append(teamA, ref.ID)
		} else {
			teamB = append(teamB, ref.ID)
		}
	}
	selected(t, db, "a", "team-a", teamA...)
	selected(t, db, "b", "team-b", teamB...)
	ofTeamA, ofNobody := "team-a", ""
	db.Exec(t, `UPDATE finding_lineage SET first_discovered_at = first_discovered_at - (hashtext(lineage_key || subject) & 15)`)
	_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: all, Cause: store.AssessLink})
	require.NoError(t, err)
	// One finding is accepted: no due date, value 0.
	rescore(t, db, triage.ScopeFor(usage("1.0.0", "img-1", 1), triage.ScopeGlobal), "NONE")
	const total = 6*4 + 3

	walk := func(f store.AssessmentFilter, size int) []store.Assessment {
		var out []store.Assessment
		token := ""
		for pages := 0; ; pages++ {
			require.Less(t, pages, 100)
			page, next, err := db.Store.ListAssessments(ctx, f, store.Page{Size: size, Token: token})
			require.NoError(t, err)
			require.LessOrEqual(t, len(page), size)
			out = append(out, page...)
			if token = next; token == "" {
				return out
			}
		}
	}
	// ordered checks the order of the list: due date (none last), effective value
	// descending, resource, finding.
	ordered := func(list []store.Assessment) {
		assert.True(t, slices.IsSortedFunc(list, func(a, b store.Assessment) int {
			switch {
			case a.DueDate != nil && b.DueDate == nil:
				return -1
			case a.DueDate == nil && b.DueDate != nil:
				return 1
			case a.DueDate != nil && !a.DueDate.Equal(*b.DueDate):
				return a.DueDate.Compare(*b.DueDate)
			case a.EffectiveValue != b.EffectiveValue:
				return b.EffectiveValue - a.EffectiveValue
			case a.ResourceID != b.ResourceID:
				return int(a.ResourceID - b.ResourceID)
			default:
				return int(a.Finding.ID - b.Finding.ID)
			}
		}), "the list is in order")
	}
	everything := store.AssessmentFilter{Visible: store.AllTenants()}

	whole := walk(everything, store.MaxPageSize)
	require.Len(t, whole, total)
	ordered(whole)
	// The nine accepted findings have no deadline and come last.
	for i := total - 9; i < total; i++ {
		assert.Nil(t, whole[i].DueDate)
		assert.Zero(t, whole[i].EffectiveValue)
	}
	assert.NotNil(t, whole[total-10].DueDate)
	distinctDues := map[time.Time]struct{}{}
	for _, a := range whole {
		if a.DueDate != nil {
			distinctDues[*a.DueDate] = struct{}{}
		}
	}
	require.Greater(t, len(distinctDues), 5, "the due dates differ")

	// Pages of every size give the same list.
	key := func(list []store.Assessment) []store.Pair {
		out := make([]store.Pair, len(list))
		for i, a := range list {
			out[i] = store.Pair{ResourceID: a.ResourceID, FindingID: a.Finding.ID}
		}
		return out
	}
	for _, size := range []int{1, 4, 7, total, total + 1} {
		assert.Equal(t, key(whole), key(walk(everything, size)), "pages of %d", size)
	}

	t.Run("filters", func(t *testing.T) {
		for name, c := range map[string]struct {
			filter store.AssessmentFilter
			want   int
		}{
			"sees nothing by default":      {store.AssessmentFilter{}, 0},
			"a tenant sees its usages":     {store.AssessmentFilter{Visible: store.OnlyTenants("team-a")}, 3*4 + 3},
			"another tenant":               {store.AssessmentFilter{Visible: store.OnlyTenants("team-b")}, 3 * 4},
			"no tenant: uploads only":      {store.AssessmentFilter{Visible: store.OnlyTenants("")}, 0},
			"the usages of one tenant":     {store.AssessmentFilter{Visible: store.AllTenants(), Tenant: &ofTeamA}, 3*4 + 3},
			"of the empty tenant":          {store.AssessmentFilter{Visible: store.AllTenants(), Tenant: &ofNobody}, 0},
			"of a tenant that is not seen": {store.AssessmentFilter{Visible: store.OnlyTenants("team-b"), Tenant: &ofTeamA}, 0},
			"of a tenant that is seen":     {store.AssessmentFilter{Visible: store.OnlyTenants("team-b", "team-a"), Tenant: &ofTeamA}, 3*4 + 3},
			"a policy":                     {store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: "a"}, 3*4 + 3},
			"a policy that is not there":   {store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: "nope"}, 0},
			"a policy of another tenant":   {store.AssessmentFilter{Visible: store.OnlyTenants("team-b"), PolicyID: "a"}, 0},
			"resources":                    {store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: all[:2]}, 2*4 + 1},
			"no resources":                 {store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: []int64{}}, 0},
			"a datasource":                 {store.AssessmentFilter{Visible: store.AllTenants(), Datasources: []string{grype}}, 3},
			"a type":                       {store.AssessmentFilter{Visible: store.AllTenants(), Types: []scan.FindingType{scan.FindingTypeVulnerability}}, total},
			"another type":                 {store.AssessmentFilter{Visible: store.AllTenants(), Types: []scan.FindingType{scan.FindingTypeLicense}}, 0},
			"at least HIGH":                {store.AssessmentFilter{Visible: store.AllTenants(), MinEffectiveValue: 4}, 6},
			"something to do":              {store.AssessmentFilter{Visible: store.AllTenants(), MinEffectiveValue: 1}, total - 9},
			"due within a month":           {store.AssessmentFilter{Visible: store.AllTenants(), DueBefore: today(t, db).Add(31 * day)}, 6},
			"policy, datasource and value": {store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: "a", Datasources: []string{trivy}, MinEffectiveValue: 4}, 3},
		} {
			list := walk(c.filter, 5)
			assert.Len(t, list, c.want, name)
			ordered(list)
		}
		one, _, err := db.Store.ListAssessments(ctx, store.AssessmentFilter{Visible: store.AllTenants(), FindingIDs: []int64{whole[0].Finding.ID}}, store.Page{})
		require.NoError(t, err)
		require.Len(t, one, 1)
		assert.Equal(t, whole[0].Finding.Key, one[0].Finding.Key)
		_, _, err = db.Store.ListAssessments(ctx, everything, store.Page{Token: "nonsense"})
		require.ErrorIs(t, err, store.ErrInvalidPageToken)
		asOfToken, _, err := db.Store.ListAssessments(ctx, everything, store.Page{Size: 1})
		require.NoError(t, err)
		require.Len(t, asOfToken, 1)
	})

	t.Run("a page that follows is not disturbed by what changes before it", func(t *testing.T) {
		first, token, err := db.Store.ListAssessments(ctx, everything, store.Page{Size: 10})
		require.NoError(t, err)
		require.NotEmpty(t, token)
		// Meanwhile the first entries of the list go away and a new one comes to the front.
		resolved, err := db.Store.ResolveFinding(ctx, first[0].Finding.ID, "tester")
		require.NoError(t, err)
		require.True(t, resolved)
		fresh := upsert(t, db, usage("1.0.0", "fresh", 99))
		commit(t, db, *fresh.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-9", 9.9))))
		db.Exec(t, `UPDATE finding_lineage SET first_discovered_at = first_discovered_at - 29 WHERE lineage_key LIKE '%fresh%'`)
		_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{fresh.ID}, Cause: store.AssessLink})
		require.NoError(t, err)

		var rest []store.Assessment
		for token != "" {
			var page []store.Assessment
			page, token, err = db.Store.ListAssessments(ctx, everything, store.Page{Size: 10, Token: token})
			require.NoError(t, err)
			rest = append(rest, page...)
		}
		assert.Equal(t, key(whole[10:]), key(rest), "what followed the first page is listed once and completely")

		// The tombstone: the row stays, an event names who did it, the assessments end.
		finding, err := db.Store.GetFinding(ctx, first[0].Finding.ID)
		require.NoError(t, err)
		assert.NotNil(t, finding.ResolvedAt)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.deleted' AND actor = 'tester' AND finding_id = $1`, finding.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE finding_id = $1 AND state = 'resolved'`, finding.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND finding_id = $1 AND data->>'cause' = 'delete'`, finding.ID))
		again, err := db.Store.ResolveFinding(ctx, finding.ID, "tester")
		require.NoError(t, err)
		assert.False(t, again, "resolved before")
		_, err = db.Store.ResolveFinding(ctx, 4711, "tester")
		require.ErrorIs(t, err, store.ErrNotFound)
		byKey, err := db.Store.FindFinding(ctx, finding.ArtifactID, finding.Datasource, finding.Type, finding.Key)
		require.NoError(t, err)
		assert.Equal(t, finding.ID, byKey.ID)
		_, err = db.Store.FindFinding(ctx, finding.ArtifactID, finding.Datasource, finding.Type, "no|such|key")
		require.ErrorIs(t, err, store.ErrNotFound)

		// The scanner still reports it: its next report, though the same as its last,
		// brings the finding back.
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 7.5), vuln("curl", "CVE-3", 5.0), vuln("musl", "CVE-4", 2.0)))
		if finding.Datasource == grype {
			report = reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		}
		res := commit(t, db, finding.ArtifactID, finding.Datasource, report)
		assert.False(t, res.Unchanged)
		assert.Equal(t, 1, res.Reopened)
		assert.Zero(t, res.Opened+res.Changed+res.Resolved)
	})
}

func Test_Integration_ListAssessmentsAsOf(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	other := upsert(t, db, usage("1.0.0", "other", 2))
	selected(t, db, "app", "team-a", ref.ID)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
	commit(t, db, *other.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	beforeAnything := db.Now(t).Add(-24 * time.Hour)
	t1 := chapter(t, db)

	// Afterwards: one finding is rescored, one is resolved, one is new.
	rescore(t, db, triage.ScopeFor(img, triage.ScopeArtefact), "NONE")
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("curl", "CVE-3", 7.5))))
	// An instant after all of it: the clock of the database cannot step ahead of it.
	t2 := db.Now(t).Add(time.Hour)

	filter := store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: []int64{ref.ID}}
	now := effective(t, assessments(t, db, ref.ID))
	assert.Equal(t, map[string]string{"CVE-1": "NONE", "CVE-3": "HIGH"}, now)

	then, next, err := db.Store.ListAssessmentsAsOf(ctx, filter, t1, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, next)
	require.Len(t, then, 2)
	assert.Equal(t, map[string]string{"CVE-1": "CRITICAL", "CVE-2": "MEDIUM"}, effective(t, then), "the state before the later changes")
	for _, a := range then {
		assert.Equal(t, store.AssessmentOpen, a.State)
		assert.Nil(t, a.Finding.ResolvedAt, "not resolved then")
		assert.Empty(t, a.RescoringID)
		require.NotNil(t, a.DueDate)
		assert.Equal(t, today(t, db), a.DiscoveredAt)
		assert.Equal(t, defaultPolicy(t).Hash, a.TriagePolicy)
		assert.Equal(t, "img", a.Resource.Name)
	}
	assert.Equal(t, today(t, db).Add(30*day), *then[0].DueDate)
	assert.Less(t, then[0].Finding.ID, then[1].Finding.ID, "ordered by resource and finding")

	at2, _, err := db.Store.ListAssessmentsAsOf(ctx, filter, t2, store.Page{})
	require.NoError(t, err)
	assert.Equal(t, now, effective(t, at2), "as of now is the present")
	withResolved := filter
	withResolved.IncludeResolved = true
	at2, _, err = db.Store.ListAssessmentsAsOf(ctx, withResolved, t2, store.Page{})
	require.NoError(t, err)
	assert.Len(t, at2, 3)

	nothing, _, err := db.Store.ListAssessmentsAsOf(ctx, filter, beforeAnything, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, nothing, "nothing was assessed yet")

	// Paged, filtered and restricted like the present list.
	both := store.AssessmentFilter{Visible: store.AllTenants()}
	page1, token, err := db.Store.ListAssessmentsAsOf(ctx, both, t1, store.Page{Size: 2})
	require.NoError(t, err)
	require.Len(t, page1, 2)
	require.NotEmpty(t, token)
	page2, token, err := db.Store.ListAssessmentsAsOf(ctx, both, t1, store.Page{Size: 2, Token: token})
	require.NoError(t, err)
	require.Len(t, page2, 1)
	assert.Empty(t, token)
	assert.Equal(t, "other", page2[0].Resource.Name)
	critical := both
	critical.MinEffectiveValue = 8
	high, _, err := db.Store.ListAssessmentsAsOf(ctx, critical, t1, store.Page{})
	require.NoError(t, err)
	assert.Len(t, high, 2)
	critical.DueBefore = today(t, db)
	high, _, err = db.Store.ListAssessmentsAsOf(ctx, critical, t1, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, high)
	tenant, _, err := db.Store.ListAssessmentsAsOf(ctx, store.AssessmentFilter{Visible: store.OnlyTenants("team-a")}, t1, store.Page{})
	require.NoError(t, err)
	assert.Len(t, tenant, 2)
	none, _, err := db.Store.ListAssessmentsAsOf(ctx, store.AssessmentFilter{}, t1, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, none)
	_, _, err = db.Store.ListAssessmentsAsOf(ctx, both, t1, store.Page{Token: "nonsense"})
	require.ErrorIs(t, err, store.ErrInvalidPageToken)
}

func Test_Integration_AssessmentSummaries(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	first := upsertIn(t, db, "team-a", img)
	second := upsertIn(t, db, "team-a", usage("1.1.0", "img", 2))
	unresolved := upsertIn(t, db, "team-a", usage("1.2.0", "img", 0))
	clean := upsertIn(t, db, "team-a", usage("1.0.0", "clean", 3))
	selected(t, db, "app", "team-a", first.ID, second.ID, unresolved.ID, clean.ID)

	commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0), vuln("curl", "CVE-3", 5.5), vuln("musl", "CVE-4", 2.0))))
	commit(t, db, *first.ArtifactID, grype, reportOf(result("", vuln("openssl", "CVE-1", 7.0))))
	commit(t, db, *second.ArtifactID, trivy, reportOf(result("", vuln("musl", "CVE-4", 2.0))))
	commit(t, db, *clean.ArtifactID, trivy, reportOf(result("")))
	_, err := db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: *second.ArtifactID, Scanner: grype, Kind: store.ScanKindContent, Status: store.ScanFailed, Error: "boom"})
	require.NoError(t, err)
	// The low finding is accepted everywhere; the oldest medium one was discovered earlier.
	rescore(t, db, triage.ScopeFor(img, triage.ScopeGlobal), "NONE", func(in *store.NewRescoring) {
		in.Selector = map[string]any{"package_name": "musl", "cve": "CVE-4"}
	})
	db.Exec(t, `UPDATE finding_lineage SET first_discovered_at = first_discovered_at - 20 WHERE subject = 'zlib|CVE-2'`)
	_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{first.ID}, Cause: store.AssessLink})
	require.NoError(t, err)
	day0 := today(t, db)

	rows, err := db.Store.SummaryRows(ctx, []int64{first.ID, second.ID, unresolved.ID, clean.ID})
	require.NoError(t, err)
	vulnerability := scan.FindingTypeVulnerability
	assert.Equal(t, []store.SummaryRow{
		{ResourceID: first.ID, Type: vulnerability, Datasource: grype, Findings: 1, Open: 1, WorstSeverity: "HIGH", WorstValue: 4, EarliestDue: new(day0.Add(30 * day))},
		{ResourceID: first.ID, Type: vulnerability, Datasource: trivy, Findings: 4, Open: 3, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: new(day0.Add(30 * day))},
		{ResourceID: second.ID, Type: vulnerability, Datasource: trivy, Findings: 1, Open: 0, WorstSeverity: "NONE", WorstValue: 0},
	}, rows, "a usage without open assessment has no row")
	assert.Equal(t, store.SummaryTotals{Open: 4, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: new(day0.Add(30 * day))}, store.SumUp(rows[:2]))
	assert.Equal(t, store.SummaryTotals{WorstSeverity: "NONE"}, store.SumUp(rows[2:]))
	assert.Equal(t, store.SummaryTotals{}, store.SumUp(nil))
	none, err := db.Store.SummaryRows(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	// A task for the first artifact, one that failed for the second, and the resolving
	// of the usage without digest.
	enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *first.ArtifactID, Cause: store.CauseRematch})
	failing := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *second.ArtifactID, Cause: store.CauseRematch})
	enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: unresolved.ID, Cause: store.CauseResolve})
	db.Exec(t, `UPDATE scan_tasks SET state = 'failed' WHERE id = $1`, failing.ID)
	db.Exec(t, `UPDATE scan_tasks SET state = 'running', lease_owner = 'w', lease_expires_at = now() + interval '1 minute' WHERE kind = 'resolve'`)

	summary, err := db.Store.PolicySummary(ctx, "app")
	require.NoError(t, err)
	require.Len(t, summary.Usages, 4)
	assert.Equal(t, rows, summary.Findings)
	u := summary.Usages
	assert.Equal(t, []int64{first.ID, second.ID, unresolved.ID, clean.ID}, []int64{u[0].ResourceID, u[1].ResourceID, u[2].ResourceID, u[3].ResourceID})
	assert.Equal(t, "example.org/app", u[0].ComponentName)
	assert.Equal(t, "1.1.0", u[1].ComponentVersion)
	assert.Equal(t, [3]int{2, 0, 0}, [3]int{u[0].ScansSucceeded, u[0].ScansFailed, u[0].ScansSkipped})
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{u[1].ScansSucceeded, u[1].ScansFailed, u[1].ScansSkipped})
	assert.NotNil(t, u[0].LastScanAt)
	assert.Equal(t, [3]int{1, 0, 0}, [3]int{u[0].TasksPending, u[0].TasksRunning, u[0].TasksFailed})
	assert.NotNil(t, u[0].OldestPendingAt)
	assert.Equal(t, [3]int{0, 0, 1}, [3]int{u[1].TasksPending, u[1].TasksRunning, u[1].TasksFailed})
	assert.Nil(t, u[1].OldestPendingAt)
	assert.Nil(t, u[2].ArtifactID)
	assert.Nil(t, u[2].LastScanAt)
	assert.Equal(t, [3]int{0, 1, 0}, [3]int{u[2].TasksPending, u[2].TasksRunning, u[2].TasksFailed})
	assert.Equal(t, 1, u[3].ScansSucceeded)
	// What a summary counts is resources: scanned, pending (also while a task runs or the
	// digest is being resolved) and failed.
	counts := func(u store.PolicyUsage) [3]bool { return [3]bool{u.Scanned(), u.Pending(), u.Failed()} }
	assert.Equal(t, [3]bool{true, true, false}, counts(u[0]))
	assert.Equal(t, [3]bool{true, false, true}, counts(u[1]), "one scanner succeeded, the other did not")
	assert.Equal(t, [3]bool{false, true, false}, counts(u[2]), "a running task that resolves the digest")
	assert.Equal(t, [3]bool{true, false, false}, counts(u[3]))
	empty, err := db.Store.PolicySummary(ctx, "nope")
	require.NoError(t, err)
	assert.Empty(t, empty.Usages)
	assert.Empty(t, empty.Findings)

	// The lists of resources carry the same summaries.
	tracked, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: store.AllTenants(), PolicyID: "app"}, store.Page{})
	require.NoError(t, err)
	require.Len(t, tracked, 4)
	assert.Equal(t, rows[:2], tracked[0].Summary)
	assert.Equal(t, rows[2:], tracked[1].Summary)
	assert.Empty(t, tracked[2].Summary)
	report, err := db.Store.GetPolicyResource(ctx, "app", first.ID, store.AllTenants())
	require.NoError(t, err)
	assert.Equal(t, rows[:2], report.Summary)
	assert.Len(t, report.Tasks, 1)
	assert.Len(t, report.LastScans, 2)
	require.NotNil(t, report.LastScans[0].SucceededAt)
	reports, _, err := db.Store.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: store.OnlyTenants("team-a"), PolicyID: "app"}, store.Page{})
	require.NoError(t, err)
	require.Len(t, reports, 4)
	assert.Equal(t, 4, store.SumUp(reports[0].Summary).Open)
}

func Test_Integration_UploadedFindings(t *testing.T) {
	t.Parallel()
	const bdba = "bdba"
	db := storetest.New(t)
	ctx := t.Context()
	inForce(t, db, policyOf(t, `
- type: finding/sast
  categorisations:
    - {id: NONE, display_name: None, value: 0}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 14}
`))

	// A resource nobody resolved gets an artifact that stands for it; one a policy
	// selected keeps the artifact it is.
	legacy := scan.Resource{ComponentName: "example.org/legacy", ComponentVersion: "0.9.0", Name: "tool", Version: "0.9.0", Type: "executable", Kind: scan.KindSource}
	uploaded, err := db.Store.UpsertUploadResource(ctx, "", legacy, store.OriginUpload)
	require.NoError(t, err)
	require.NotNil(t, uploaded.ArtifactID)
	assert.True(t, uploaded.ArtifactChanged)
	stored, err := db.Store.GetResource(ctx, uploaded.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UploadDigest("", legacy), stored.Digest)
	assert.Empty(t, stored.Tenant)
	assert.Regexp(t, `^upload:[0-9a-f]{64}$`, stored.Digest)
	assert.Equal(t, store.OriginUpload, stored.Origin)
	assert.Equal(t, scan.KindSource, stored.Kind)
	sameAgain, err := db.Store.UpsertUploadResource(ctx, "", legacy, store.OriginUpload)
	require.NoError(t, err)
	assert.Equal(t, uploaded.ID, sameAgain.ID)
	assert.False(t, sameAgain.ArtifactChanged)
	otherVersion := legacy
	otherVersion.Version, otherVersion.ComponentVersion = "1.0.0", "1.0.0"
	assert.NotEqual(t, store.UploadDigest("", legacy), store.UploadDigest("", otherVersion), "versions are part of the identity")
	// The same resource uploaded for a tenant is a usage of that tenant with an artifact
	// of its own: without a digest nothing says the two are the same content.
	ofTenant, err := db.Store.UpsertUploadResource(ctx, "team-a", legacy, store.OriginUpload)
	require.NoError(t, err)
	assert.NotEqual(t, uploaded.ID, ofTenant.ID)
	assert.NotEqual(t, *uploaded.ArtifactID, *ofTenant.ArtifactID)
	storedForTenant, err := db.Store.GetResource(ctx, ofTenant.ID)
	require.NoError(t, err)
	assert.Equal(t, "team-a", storedForTenant.Tenant)
	assert.Equal(t, store.UploadDigest("team-a", legacy), storedForTenant.Digest)
	scanned := upsert(t, db, usage("1.0.0", "img", 1))
	kept, err := db.Store.UpsertUploadResource(ctx, "", usage("1.0.0", "img", 7), store.OriginUpload)
	require.NoError(t, err)
	assert.Equal(t, scanned.ID, kept.ID)
	assert.Equal(t, *scanned.ArtifactID, *kept.ArtifactID, "linked already: the digest of the upload is not looked at")
	_, err = db.Store.UpsertUploadResource(ctx, "", legacy, store.OriginPolicy)
	require.Error(t, err)

	sast := func(status, severity string) store.FindingUpload {
		return store.FindingUpload{
			ArtifactID: *uploaded.ArtifactID, Datasource: "sast-lint", Type: triage.FindingTypeSAST,
			Data: map[string]any{"sast_status": status, "sub_type": "local-linting", "severity": severity},
		}
	}
	vulnerability := store.FindingUpload{
		ArtifactID: *uploaded.ArtifactID, Datasource: bdba, Type: scan.FindingTypeVulnerability,
		Data:        map[string]any{"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_score": 9.8, "severity": "CRITICAL"},
		FirstSeenAt: time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC), LastSeenAt: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC),
		DiscoveredAt: time.Date(2025, 2, 27, 0, 0, 0, 0, time.UTC),
	}
	uncategorisable := store.FindingUpload{
		ArtifactID: *uploaded.ArtifactID, Datasource: "sast-lint", Type: triage.FindingTypeSAST, Data: map[string]any{"sast_status": "x", "sub_type": "y"},
	}

	refs, assessed, err := db.Store.UpsertFindings(ctx, []store.FindingUpload{sast("no-linter", "BLOCKER"), uncategorisable, vulnerability}, store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	require.Len(t, refs, 3)
	assert.True(t, refs[0].Opened)
	assert.NotZero(t, refs[0].ID)
	assert.Equal(t, store.FindingRef{Skipped: true}, refs[1], "nothing can ever categorise it")
	assert.True(t, refs[2].Opened)
	assert.EqualValues(t, 2, assessed.Changed)
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.opened' AND actor = 'uploader' AND scan_id IS NULL`))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'upload'`))

	list := assessments(t, db, uploaded.ID)
	require.Len(t, list, 2)
	assert.Equal(t, "CRITICAL", list[0].EffectiveSeverity)
	assert.Equal(t, time.Date(2025, 2, 27, 0, 0, 0, 0, time.UTC), list[0].DiscoveredAt, "the discovery the source has")
	assert.Equal(t, time.Date(2025, 3, 29, 0, 0, 0, 0, time.UTC), *list[0].DueDate)
	assert.Equal(t, vulnerability.FirstSeenAt, list[0].Finding.FirstSeenAt)
	assert.Equal(t, vulnerability.LastSeenAt, list[0].Finding.LastSeenAt)
	assert.Equal(t, "BLOCKER", list[1].EffectiveSeverity, "categorised by the severity in its data")
	assert.Equal(t, today(t, db).Add(14*day), *list[1].DueDate)
	assert.Equal(t, "no-linter|local-linting", list[1].Finding.Key)
	assert.Equal(t, scan.KindSource, list[1].Resource.Kind)

	// The same again writes nothing; other data is a change; an earlier discovery wins,
	// a later one does not.
	before := written(t, db, "findings") + written(t, db, "events") + written(t, db, "assessments")
	refs, assessed, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{sast("no-linter", "BLOCKER"), vulnerability}, store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	assert.Equal(t, []store.FindingRef{{ID: refs[0].ID}, {ID: refs[1].ID}}, refs)
	assert.Zero(t, assessed.Changed)
	assert.Equal(t, before, written(t, db, "findings")+written(t, db, "events")+written(t, db, "assessments"))

	later := vulnerability
	later.DiscoveredAt = time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	later.Data = map[string]any{"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_score": 5.0, "severity": "MEDIUM"}
	refs, assessed, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{sast("no-linter", "NONE"), later}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	assert.True(t, refs[0].Changed)
	assert.True(t, refs[1].Changed)
	assert.False(t, refs[1].Opened)
	assert.EqualValues(t, 2, assessed.Changed)
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.changed' AND actor = 'system'`))
	list = assessments(t, db, uploaded.ID)
	require.Len(t, list, 2)
	assert.Equal(t, "MEDIUM", list[0].EffectiveSeverity)
	assert.Equal(t, time.Date(2025, 2, 27, 0, 0, 0, 0, time.UTC), list[0].DiscoveredAt, "the earlier discovery stays")
	assert.Equal(t, "NONE", list[1].EffectiveSeverity)
	assert.Nil(t, list[1].DueDate)

	// A resolved finding that is uploaded again is reopened.
	_, err = db.Store.ResolveFinding(ctx, refs[1].ID, "uploader")
	require.NoError(t, err)
	refs, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{later}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	assert.True(t, refs[0].Reopened)
	assert.False(t, refs[0].Changed)

	// An import stores first and assesses everything at the end, batch by batch.
	imported, err := db.Store.UpsertUploadResource(ctx, "", otherVersion, store.OriginImport)
	require.NoError(t, err)
	old := sast("no-linter", "BLOCKER")
	old.ArtifactID = *imported.ArtifactID
	refs, assessed, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{old}, store.UpsertFindingsOptions{DeferAssessment: true})
	require.NoError(t, err)
	assert.True(t, refs[0].Opened)
	assert.Zero(t, assessed.Pairs)
	assert.Empty(t, assessments(t, db, imported.ID))
	var position store.Pair
	pairs := int64(0)
	for {
		last, res, err := db.Store.ReassessAll(ctx, position, 2, store.AssessUpload, "importer")
		require.NoError(t, err)
		pairs += res.Pairs
		if res.Pairs < 2 {
			break
		}
		position = last
	}
	assert.EqualValues(t, 3, pairs)
	assert.Len(t, assessments(t, db, imported.ID), 1)

	// An upload for the datasource of a scanner makes its next report be compared in full.
	commit(t, db, *scanned.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	manual := vulnerability
	manual.ArtifactID, manual.Datasource = *scanned.ArtifactID, trivy
	manual.Data = map[string]any{"package_name": "zlib", "package_version": "1.0.0", "cve": "CVE-2", "cvss_score": 5.0}
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{manual}, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	res := commit(t, db, *scanned.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	assert.False(t, res.Unchanged)
	assert.Equal(t, 1, res.Resolved, "the report does not contain what was uploaded")

	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{ArtifactID: *uploaded.ArtifactID, Type: triage.FindingTypeSAST, Data: map[string]any{"severity": "NONE"}}}, store.UpsertFindingsOptions{})
	require.ErrorContains(t, err, "datasource")
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{ArtifactID: *uploaded.ArtifactID, Datasource: bdba, Data: map[string]any{"severity": "NONE"}}}, store.UpsertFindingsOptions{})
	require.Error(t, err)
	refs, _, err = db.Store.UpsertFindings(ctx, nil, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	assert.Empty(t, refs)
}

func Test_Integration_NothingIsDeleted(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	first := upsertIn(t, db, "team-a", img)
	second := upsertIn(t, db, "team-a", usage("1.1.0", "img", 2))
	selected(t, db, "app", "team-a", first.ID, second.ID)
	for _, ref := range []store.ResourceRef{first, second} {
		report := reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)))
		report.Results[0].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX"}`)}
		_, err := db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindContent, Report: report})
		require.NoError(t, err)
	}
	rescoring := rescore(t, db, triage.ScopeFor(img, triage.ScopeArtefact), "LOW")
	// Everything that can make a row go away happens once.
	commit(t, db, *first.ArtifactID, trivy, reportOf(result(amd64, vuln("zlib", "CVE-2", 5.0))))
	_, _, err := db.Store.RevokeRescoring(ctx, rescoring.ID, "", "tester")
	require.NoError(t, err)
	open := assessments(t, db, second.ID)
	_, err = db.Store.ResolveFinding(ctx, open[0].Finding.ID, "tester")
	require.NoError(t, err)

	tables := []string{"artifacts", "artifact_sboms", "artifact_scans", "resources", "findings", "finding_lineage", "assessments", "rescorings", "scans", "policy_resources", "scan_policies", "triage_policies"}
	counts := func() map[string]int {
		out := map[string]int{}
		for _, table := range tables {
			out[table] = count(t, db, `SELECT count(*) FROM `+table)
		}
		return out
	}
	before := counts()
	events := count(t, db, `SELECT count(*) FROM events`)
	require.Equal(t, 4, before["findings"])
	require.Equal(t, 4, before["assessments"])

	// A resource is no longer selected; then the policy is deleted.
	_, ended := setResources(t, db, "app", second.ID)
	require.Equal(t, []int64{first.ID}, ended)
	_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: ended, Cause: store.AssessLink})
	require.NoError(t, err)
	assert.Equal(t, before, counts())
	_, err = db.Store.DeletePolicy(ctx, "app")
	require.NoError(t, err)
	_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{first.ID, second.ID}, Cause: store.AssessLink})
	require.NoError(t, err)
	assert.Equal(t, before, counts(), "no row of assessment data is gone")
	assert.GreaterOrEqual(t, count(t, db, `SELECT count(*) FROM events`), events)

	// What was found is still there to be read, with its discovery date.
	list, _, err := db.Store.ListAssessments(ctx, store.AssessmentFilter{Visible: store.OnlyTenants("team-a"), ResourceIDs: []int64{first.ID, second.ID}, IncludeResolved: true}, store.Page{})
	require.NoError(t, err)
	assert.Len(t, list, 4)
	for _, a := range list {
		assert.Equal(t, today(t, db), a.DiscoveredAt)
	}
}
