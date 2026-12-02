package store_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

func Test_Integration_CommitScan(t *testing.T) {
	t.Parallel()

	t.Run("the first report opens findings, records discoveries and assesses them", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
		selected(t, db, "app", "team-a", ref.ID)
		clean(t, db)

		res := commit(t, db, *ref.ArtifactID, trivy, reportOf(result("",
			vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0), unscored("busybox", "CVE-3", "HIGH"))))
		assert.False(t, res.Unchanged)
		assert.Equal(t, 3, res.Observations)
		assert.Equal(t, 3, res.Opened)
		assert.Zero(t, res.Changed+res.Reopened+res.Resolved)
		assert.EqualValues(t, 3, res.Assessed.Pairs)
		assert.EqualValues(t, 3, res.Assessed.Changed)
		assert.Equal(t, []int64{ref.ID}, res.Assessed.Resources)
		assert.Equal(t, defaultPolicy(t).Hash, res.Assessed.TriagePolicy)

		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 3, store.EventAssessmentChanged: 3,
			// From putting the first policy in force.
			store.EventTriagePolicyActivated: 1, store.EventOperationCreated: 1, store.EventOperationFinished: 1,
		}, eventKinds(t, db))
		assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM finding_lineage WHERE first_discovered_at = (now() AT TIME ZONE 'utc')::date`))
		assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'scan' AND actor = 'scanner/trivy'`))
		assert.Equal(t, []string{"app"}, dirty(t, db), "the summary is out of date")

		// What is due first comes first; among equals the higher value.
		list := assessments(t, db, ref.ID)
		require.Len(t, list, 3)
		day0 := today(t, db)
		for i, want := range []struct {
			cve, severity string
			value         int
			due           time.Time
		}{
			{"CVE-1", "CRITICAL", 8, day0.Add(30 * day)},
			{"CVE-3", "HIGH", 4, day0.Add(30 * day)}, // categorised by the severity literal: it has no score
			{"CVE-2", "MEDIUM", 2, day0.Add(90 * day)},
		} {
			a := list[i]
			assert.Equal(t, want.cve, cveOf(t, a.Finding))
			assert.Equal(t, want.severity, a.Severity)
			assert.Equal(t, want.severity, a.EffectiveSeverity)
			assert.Equal(t, want.value, a.EffectiveValue)
			assert.Equal(t, store.AssessmentOpen, a.State)
			assert.Equal(t, day0, a.DiscoveredAt)
			require.NotNil(t, a.DueDate)
			assert.Equal(t, want.due, *a.DueDate, "the due date is the discovery plus the allowed processing time, stored")
			assert.Equal(t, trivy, a.Finding.Datasource)
			assert.Equal(t, "img", a.Resource.Name)
			assert.Equal(t, digest(1), a.Resource.Digest)
			assert.Nil(t, a.External)
			assert.Empty(t, a.RescoringID)
		}
		var data map[string]any
		require.NoError(t, json.Unmarshal(list[1].Finding.Data, &data))
		assert.Equal(t, "HIGH", data["severity"], "the severity stays in the data")
		assert.Nil(t, data["cvss_score"])

		state, err := db.Store.ArtifactScans(ctx, []int64{*ref.ArtifactID})
		require.NoError(t, err)
		require.Len(t, state, 1)
		assert.Equal(t, store.ScanSucceeded, state[0].Status)
		assert.Equal(t, res.ScanID, state[0].ScanID)
		require.NotNil(t, state[0].ChangedScanID)
		assert.Equal(t, res.ScanID, *state[0].ChangedScanID)
		assert.Len(t, state[0].ReportHash, 32)
		require.NotNil(t, state[0].SucceededAt)
	})

	t.Run("the same report again writes a scan and nothing else", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		selected(t, db, "app", "", ref.ID)
		report := func() *scan.Report {
			return reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)), result(arm64, vuln("openssl", "CVE-1", 9.8)))
		}
		first := commit(t, db, *ref.ArtifactID, trivy, report())
		chapter(t, db)
		clean(t, db)
		before := map[string]string{}
		for _, table := range []string{"findings", "events", "assessments", "finding_lineage", "external_assessments", "scan_policies"} {
			before[table] = written(t, db, table)
		}
		lastSeen := assessments(t, db, ref.ID)[0].Finding.LastSeenAt

		// The second scan is an hour later than the first.
		second := commit(t, db, *ref.ArtifactID, trivy, report())
		assert.True(t, second.Unchanged)
		assert.Equal(t, 2, second.Observations)
		assert.Zero(t, second.Opened+second.Changed+second.Reopened+second.Resolved)
		assert.Zero(t, second.Assessed.Pairs)
		assert.NotEqual(t, first.ScanID, second.ScanID)
		for table, fingerprint := range before {
			assert.Equal(t, fingerprint, written(t, db, table), "no row of %s is written", table)
		}
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM scans`), "the scan is history all the same")
		assert.Equal(t, []string{"app"}, dirty(t, db), "and the summary, which says when the last scan was, is out of date")

		state, err := db.Store.ArtifactScans(ctx, []int64{*ref.ArtifactID})
		require.NoError(t, err)
		assert.Equal(t, second.ScanID, state[0].ScanID)
		assert.Equal(t, first.ScanID, *state[0].ChangedScanID, "the findings are unchanged since the first scan")
		assert.Equal(t, []string{amd64, arm64}, state[0].Platforms)
		// An open finding was seen with the last succeeded scan, though its row was not written.
		assert.True(t, assessments(t, db, ref.ID)[0].Finding.LastSeenAt.After(lastSeen))

		// The same findings in another order and split differently over the results are the same report.
		third := commit(t, db, *ref.ArtifactID, trivy,
			reportOf(result(arm64, vuln("openssl", "CVE-1", 9.8)), result(amd64, vuln("zlib", "CVE-2", 5.0), vuln("openssl", "CVE-1", 9.8))))
		assert.True(t, third.Unchanged)
	})

	t.Run("a finding that is no longer reported is resolved and kept, and reopened when it is back", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		selected(t, db, "app", "", ref.ID)
		both := func() *scan.Report {
			return reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)))
		}
		commit(t, db, *ref.ArtifactID, trivy, both())

		res := commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("zlib", "CVE-2", 5.0))))
		assert.False(t, res.Unchanged)
		assert.Equal(t, 1, res.Resolved)
		assert.Zero(t, res.Opened+res.Changed+res.Reopened)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM findings`), "the row stays")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL AND resolved_by_scan_id = $1`, res.ScanID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.resolved' AND data->>'cause' = 'source_absent' AND scan_id = $1`, res.ScanID))
		assert.Equal(t, map[string]string{"CVE-2": "MEDIUM"}, effective(t, assessments(t, db, ref.ID)))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'resolved'`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'state' = 'resolved'`))

		all, _, err := db.Store.ListAssessments(t.Context(), store.AssessmentFilter{
			Visible: store.AllTenants(), ResourceIDs: []int64{ref.ID}, IncludeResolved: true,
		}, store.Page{})
		require.NoError(t, err)
		require.Len(t, all, 2)
		for _, a := range all {
			if cveOf(t, a.Finding) == "CVE-1" {
				assert.Equal(t, store.AssessmentResolved, a.State)
				assert.NotNil(t, a.Finding.ResolvedAt)
			}
		}

		// A finding of another type than the scanner declares is none of its business.
		db.Exec(t, `INSERT INTO findings (artifact_id, type, datasource, key, subject_keys, subject_ids, lineage_subject, data)
			VALUES ($1, 'finding/license', $2, 'k', '{}', '{}', 'k', '{}')`, *ref.ArtifactID, trivy)

		res = commit(t, db, *ref.ArtifactID, trivy, both())
		assert.Equal(t, 1, res.Reopened)
		assert.Zero(t, res.Opened+res.Changed+res.Resolved)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL OR resolved_by_scan_id IS NOT NULL`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'finding.reopened'`))
		assert.Equal(t, map[string]string{"CVE-1": "CRITICAL", "CVE-2": "MEDIUM"}, effective(t, assessments(t, db, ref.ID)))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM finding_lineage WHERE subject = 'openssl|CVE-1'`), "the discovery is the first one")
	})

	t.Run("a change of the platforms or the data of a finding keeps the previous values", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		commit(t, db, *ref.ArtifactID, trivy, reportOf(
			result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)),
			result(arm64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		assessed := written(t, db, "assessments")

		// arm64 no longer has CVE-1.
		res := commit(t, db, *ref.ArtifactID, trivy, reportOf(
			result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)),
			result(arm64, vuln("zlib", "CVE-2", 5.0))))
		assert.Equal(t, 1, res.Changed, "rows written are the changed findings")
		assert.Zero(t, res.Opened+res.Reopened+res.Resolved)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM findings WHERE platforms = '{linux/amd64}' AND resolved_at IS NULL AND last_scan_id = $1`, res.ScanID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM findings WHERE platforms = '{linux/amd64,linux/arm64}' AND last_scan_id <> $1`, res.ScanID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events
			WHERE kind = 'finding.changed' AND data->'platforms' = '["linux/amd64","linux/arm64"]' AND data->'data'->>'cve' = 'CVE-1'`))
		assert.EqualValues(t, 1, res.Assessed.Pairs)
		assert.Zero(t, res.Assessed.Changed, "the assessment is what it was")
		assert.Equal(t, assessed, written(t, db, "assessments"))

		// The score changes: the data and the assessment follow.
		res = commit(t, db, *ref.ArtifactID, trivy, reportOf(
			result(amd64, vuln("openssl", "CVE-1", 7.5), vuln("zlib", "CVE-2", 5.0)),
			result(arm64, vuln("zlib", "CVE-2", 5.0))))
		assert.Equal(t, 1, res.Changed)
		assert.EqualValues(t, 1, res.Assessed.Changed)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events
			WHERE kind = 'finding.changed' AND (data->'data'->>'cvss_score')::float = 9.8 AND data->'platforms' = '["linux/amd64"]'`))
		assert.Equal(t, map[string]string{"CVE-1": "HIGH", "CVE-2": "MEDIUM"}, effective(t, assessments(t, db, ref.ID)))
	})

	t.Run("the sboms of a report are stored per platform, also when the report says nothing new", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		artifactID := artifact(t, db, 1)
		report := func() *scan.Report {
			r := reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8)), result(arm64, vuln("openssl", "CVE-1", 9.8)))
			r.Target = scan.TargetKindOCILayout
			r.Results[0].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","components":[{"name":"amd"}]}`)}
			r.Results[1].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","components":[{"name":"arm"}]}`)}
			return r
		}
		commitContent := func() store.CommitScanResult {
			res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindContent, Cause: store.CauseExpansion, Report: report(),
			})
			require.NoError(t, err)
			return res
		}
		commitContent()
		parts, err := db.Store.SBOMParts(ctx, artifactID, trivy)
		require.NoError(t, err)
		require.Len(t, parts, 2)
		assert.Equal(t, amd64, parts[0].Platform)
		assert.Contains(t, string(parts[0].Document), `"amd"`)
		assert.Equal(t, arm64, parts[1].Platform)
		assert.Contains(t, string(parts[1].Document), `"arm"`)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans WHERE kind = 'content' AND target = 'oci_layout' AND cause = 'expansion'
			AND platforms = '{linux/amd64,linux/arm64}' AND scanner_version = '0.76.2' AND db_updated_at IS NOT NULL`))

		// The SBOMs were lost; the content is scanned again and gives the same findings.
		db.Exec(t, `TRUNCATE artifact_sboms`)
		assert.True(t, commitContent().Unchanged)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM artifact_sboms`))
	})

	t.Run("a partial pushed report resolves nothing and equals no later report", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		artifactID := artifact(t, db, 1)
		full := func() *scan.Report {
			return reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)))
		}
		commit(t, db, artifactID, trivy, full())

		push := func(partial bool, report *scan.Report) store.CommitScanResult {
			res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: artifactID, Scanner: trivy, ScannerVersion: "fallback", Kind: store.ScanKindPush, Partial: partial, Report: report,
			})
			require.NoError(t, err)
			return res
		}
		late := reportOf(result(arm64, vuln("curl", "CVE-9", 8.0)))
		late.ScannerVersion = ""
		res := push(true, late)
		assert.Equal(t, 1, res.Opened)
		assert.Zero(t, res.Resolved, "what a partial report leaves out stays")
		assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM findings WHERE resolved_at IS NULL`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans WHERE kind = 'push' AND scanner_version = 'fallback' AND platforms = '{linux/arm64}'`))
		state, err := db.Store.ArtifactScans(ctx, []int64{artifactID})
		require.NoError(t, err)
		assert.Nil(t, state[0].ReportHash)
		assert.Equal(t, []string{amd64}, state[0].Platforms, "the platforms are those of the last full report")

		// The full report from before is compared finding by finding now: it resolves the late one.
		res = commit(t, db, artifactID, trivy, full())
		assert.False(t, res.Unchanged)
		assert.Equal(t, 1, res.Resolved)

		// A full pushed report resolves like a report of a task.
		res = push(false, reportOf(result(amd64, vuln("zlib", "CVE-2", 5.0))))
		assert.Equal(t, 1, res.Resolved)

		_, err = db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Partial: true, Report: full()})
		require.ErrorContains(t, err, "only a pushed report can be partial")
		_, err = db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: 4711, Scanner: trivy, Kind: store.ScanKindPush, Report: full()})
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM scans WHERE artifact_id = 4711`))
	})

	t.Run("committing ends the task of its worker and nothing is committed without the lease", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		queued := contentTask(t, db, 1, store.PriorityHigh)
		claimed := claim(t, db, "worker-1")
		require.Equal(t, queued.ID, claimed.ID)
		params := store.CommitScanParams{
			ArtifactID: *claimed.ArtifactID, Scanner: trivy, Kind: store.ScanKind(claimed.Kind), Cause: claimed.Cause,
			Report: reportOf(result("", vuln("openssl", "CVE-1", 9.8))),
			Task:   &store.TaskLease{ID: claimed.ID, Owner: "worker-2"},
		}
		_, err := db.Store.CommitScan(ctx, params)
		require.ErrorIs(t, err, store.ErrLeaseLost)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM scans`))
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM findings`))
		assert.Equal(t, store.TaskRunning, task(t, db, claimed.ID).State)

		// Asked for again while it runs: the commit leaves a pending match task behind.
		enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *claimed.ArtifactID, Cause: store.CauseRematch, RerunIfRunning: true})
		params.Task.Owner = "worker-1"
		res, err := db.Store.CommitScan(ctx, params)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Opened)
		again := task(t, db, claimed.ID)
		assert.Equal(t, store.TaskPending, again.State)
		assert.Equal(t, store.TaskMatch, again.Kind)

		// The unchanged path ends the task as well.
		claimed = claim(t, db, "worker-1")
		params.Kind, params.Task = store.ScanKindMatch, &store.TaskLease{ID: claimed.ID, Owner: "worker-1"}
		res, err = db.Store.CommitScan(ctx, params)
		require.NoError(t, err)
		assert.True(t, res.Unchanged)
		_, err = db.Store.GetTask(ctx, claimed.ID)
		require.ErrorIs(t, err, store.ErrNotFound)

		// In a transaction of the caller a lost lease leaves the transaction usable.
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			_, err := tx.CommitScan(ctx, params)
			require.ErrorIs(t, err, store.ErrLeaseLost)
			_, err = tx.GetArtifactByID(ctx, params.ArtifactID)
			return err
		})
		require.NoError(t, err)
	})

	t.Run("findings that no policy can categorise are counted, not stored", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		artifactID := artifact(t, db, 1)
		res := commit(t, db, artifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), unscored("zlib", "CVE-2", ""))))
		assert.Equal(t, 1, res.Skipped)
		assert.Equal(t, 1, res.Opened)

		_, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch,
			Report: reportOf(result("", scan.VulnerabilityFinding{PackageVersion: "1", CVE: "CVE-1", CVSSScore: new(1.0)})),
		})
		require.ErrorContains(t, err, "has no key")
	})
}

func Test_Integration_RecordScan(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	ref := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
	selected(t, db, "app", "team-a", ref.ID)
	artifactID := *ref.ArtifactID
	report := func() *scan.Report { return reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8))) }
	first := commit(t, db, artifactID, trivy, report())
	// Every scan of this test is an hour later than the one before: the history has an
	// order no step of the database clock can change.
	next := func() { age(t, db, "scans", "artifact_scans") }
	next()
	findings := written(t, db, "findings")

	failedID, err := db.Store.RecordScan(ctx, store.ScanRecord{
		ArtifactID: artifactID, Scanner: trivy, ScannerVersion: "0.76.2", Kind: store.ScanKindMatch, Status: store.ScanFailed,
		Cause: store.CauseRematch, Target: "sbom", Error: "exit status 1",
	})
	require.NoError(t, err)
	state, err := db.Store.ArtifactScans(ctx, []int64{artifactID})
	require.NoError(t, err)
	require.Len(t, state, 1)
	assert.Equal(t, store.ScanFailed, state[0].Status)
	assert.Equal(t, failedID, state[0].ScanID)
	assert.Equal(t, []string{amd64}, state[0].Platforms, "what the last succeeded scan covered stays")
	assert.Len(t, state[0].ReportHash, 32)
	require.NotNil(t, state[0].SucceededAt)
	assert.True(t, state[0].SucceededAt.Before(state[0].FinishedAt) || state[0].SucceededAt.Equal(state[0].FinishedAt))
	assert.Equal(t, findings, written(t, db, "findings"))
	next()

	// After a failure the same report is compared finding by finding, and changes nothing.
	again := commit(t, db, artifactID, trivy, report())
	assert.False(t, again.Unchanged)
	assert.Zero(t, again.Opened+again.Changed+again.Reopened+again.Resolved)
	assert.Equal(t, findings, written(t, db, "findings"))
	next()

	skippedID, err := db.Store.RecordScan(ctx, store.ScanRecord{
		ArtifactID: artifactID, Scanner: grype, Kind: store.ScanKindContent, Status: store.ScanSkipped, Error: "no resolvable usage",
	})
	require.NoError(t, err)
	next()
	_, err = db.Store.RecordScan(ctx, store.ScanRecord{
		ArtifactID: artifactID, Scanner: "bdba", Kind: store.ScanKindUpload, Status: store.ScanSucceeded, Details: []byte(`{"report_url":"x"}`),
	})
	require.NoError(t, err)
	_, err = db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: 4711, Scanner: trivy, Kind: store.ScanKindMatch, Status: store.ScanFailed})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Status: "running"})
	require.Error(t, err)

	// The history, newest first, in pages.
	var listed []store.Scan
	token := ""
	for {
		page, next, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.OnlyTenants("team-a")}, store.Page{Size: 2, Token: token})
		require.NoError(t, err)
		listed = append(listed, page...)
		if token = next; token == "" {
			break
		}
	}
	require.Len(t, listed, 5)
	assert.Equal(t, "bdba", listed[0].Scanner)
	assert.Equal(t, store.ScanKindUpload, listed[0].Kind)
	assert.JSONEq(t, `{"report_url":"x"}`, string(listed[0].Details))
	assert.Equal(t, skippedID, listed[1].ID)
	assert.Equal(t, "no resolvable usage", listed[1].Error)
	assert.Equal(t, first.ScanID, listed[4].ID)
	assert.Equal(t, digest(1), listed[4].Digest)
	for i := 1; i < len(listed); i++ {
		assert.False(t, listed[i].FinishedAt.After(listed[i-1].FinishedAt))
	}

	byScanner, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.AllTenants(), Scanner: grype, Digest: digest(1)}, store.Page{})
	require.NoError(t, err)
	assert.Len(t, byScanner, 1)
	none, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.OnlyTenants("team-b")}, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, none, "scans are visible with the resources that are the artifact")
	// Another tenant begins to use the artifact: its scans are the scans of that usage too.
	upsertIn(t, db, "team-b", usage("2.0.0", "copy", 1))
	shared, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.OnlyTenants("team-b")}, store.Page{})
	require.NoError(t, err)
	assert.Len(t, shared, 5, "the history of an artifact is seen by every tenant that uses it")
	none, _, err = db.Store.ListScans(ctx, store.ScanFilter{}, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, none)
	window, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.AllTenants(), From: db.Now(t).Add(time.Hour)}, store.Page{})
	require.NoError(t, err)
	assert.Empty(t, window)
	_, _, err = db.Store.ListScans(ctx, store.ScanFilter{Visible: store.AllTenants()}, store.Page{Token: "nonsense"})
	require.ErrorIs(t, err, store.ErrInvalidPageToken)
}

func Test_Integration_ScanTimes(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	ref := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
	selected(t, db, "app", "team-a", ref.ID)
	now := db.Now(t).Truncate(time.Microsecond)
	history := func() map[int64]store.Scan {
		scans, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		byID := make(map[int64]store.Scan, len(scans))
		for _, s := range scans {
			byID[s.ID] = s
		}
		return byID
	}

	// The times a scanner reports are kept.
	past := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
	past.StartedAt, past.FinishedAt = now.Add(-3*time.Hour), now.Add(-2*time.Hour)
	committed := commit(t, db, *ref.ArtifactID, trivy, past)
	kept := history()[committed.ScanID]
	assert.True(t, past.StartedAt.Equal(kept.StartedAt), "started %s", kept.StartedAt)
	assert.True(t, past.FinishedAt.Equal(kept.FinishedAt), "finished %s", kept.FinishedAt)

	// A scanner whose clock is ahead does not put its scan into the future.
	ahead := reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)))
	ahead.StartedAt, ahead.FinishedAt = now.Add(2*time.Hour), now.Add(3*time.Hour)
	committed = commit(t, db, *ref.ArtifactID, trivy, ahead)
	capped := history()[committed.ScanID]
	assert.WithinDuration(t, db.Now(t), capped.FinishedAt, time.Minute)
	assert.False(t, capped.StartedAt.After(capped.FinishedAt))

	// A scan without times happened now.
	id, err := db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: *ref.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Status: store.ScanFailed})
	require.NoError(t, err)
	stamped := history()[id]
	assert.WithinDuration(t, db.Now(t), stamped.FinishedAt, time.Minute)
	assert.True(t, stamped.StartedAt.Equal(stamped.FinishedAt))
}
