package store_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// notAllowed is the reason an expansion gives for a usage it may not link.
const notAllowed = `location not allowed for the tenant: resource "img" of example.org/app:1.0.0 is read from registry.example.org/secret`

// refuse records a usage as an expansion does that found that its tenant may not read
// the content: without a link, with the reason, and with the one assessment of the
// transaction that ends what the usage had from the artifact it was linked to.
func refuse(ctx context.Context, db *storetest.DB, tenant string, r scan.Resource) (store.ResourceRef, error) {
	var ref store.ResourceRef
	err := db.Store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if ref, err = tx.UpsertRefusedResource(ctx, tenant, r, repository, nil, notAllowed); err != nil || !ref.Unlinked {
			return err
		}
		_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
		return err
	})
	return ref, err
}

// link records a usage as an expansion does that may link it, and assesses it when that
// changed the link.
func link(ctx context.Context, db *storetest.DB, tenant string, r scan.Resource) (store.ResourceRef, error) {
	var ref store.ResourceRef
	err := db.Store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if ref, err = tx.UpsertResource(ctx, tenant, r, store.OriginPolicy, repository, nil); err != nil || !ref.ArtifactChanged {
			return err
		}
		_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
		return err
	})
	return ref, err
}

// A usage whose tenant may not read where its content is, is a usage without a link: it
// says why, it has nothing of the artifact, and one that had loses it.
func Test_Integration_RefusedUsage(t *testing.T) {
	t.Parallel()

	t.Run("a usage that may not be linked is recorded with the reason and without its artifact", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		img := usage("1.0.0", "img", 1)

		ref, err := refuse(ctx, db, "team-a", img)
		require.NoError(t, err)
		assert.Nil(t, ref.ArtifactID)
		assert.False(t, ref.ArtifactChanged)
		assert.False(t, ref.Unlinked, "there was no link to take away")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM artifacts`), "the digest of its descriptor is not used: not even the artifact is created")

		stored, err := db.Store.GetResource(ctx, ref.ID)
		require.NoError(t, err)
		assert.Equal(t, notAllowed, stored.LinkError)
		assert.Empty(t, stored.Digest)
		assert.Equal(t, store.OriginPolicy, stored.Origin)
		assert.JSONEq(t, string(repository), string(stored.Repository))

		_, err = db.Store.UpsertRefusedResource(ctx, "team-a", img, repository, nil, "")
		require.ErrorContains(t, err, "needs the reason")

		// What an upload does to the usage is not the word of an expansion: the reason
		// stays, and the artifact that stands for the upload is the tenant's own.
		uploaded, err := db.Store.UpsertUploadResource(ctx, "team-a", img, store.OriginUpload)
		require.NoError(t, err)
		require.Equal(t, ref.ID, uploaded.ID)
		require.NotNil(t, uploaded.ArtifactID)
		stored, err = db.Store.GetResource(ctx, ref.ID)
		require.NoError(t, err)
		assert.Equal(t, notAllowed, stored.LinkError, "an upload does not say that the content may be read")
		assert.Equal(t, store.UploadDigest("team-a", img), stored.Digest)
		again, err := refuse(ctx, db, "team-a", img)
		require.NoError(t, err)
		assert.False(t, again.Unlinked, "nothing of that artifact is anybody else's")
		assert.Equal(t, uploaded.ArtifactID, again.ArtifactID)

		// The next expansion that may link it clears the reason.
		linked, err := link(ctx, db, "team-a", img)
		require.NoError(t, err)
		require.True(t, linked.ArtifactChanged)
		stored, err = db.Store.GetResource(ctx, ref.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.LinkError)
		assert.Equal(t, digest(1), stored.Digest)
	})

	t.Run("a usage that loses its link loses the findings of the artifact, and nobody else does", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		img := usage("1.0.0", "img", 1)
		mine, theirs := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		require.Equal(t, *mine.ArtifactID, *theirs.ArtifactID)
		artifactID := *mine.ArtifactID
		selected(t, db, "team-a.app", "team-a", mine.ID)
		selected(t, db, "team-b.app", "team-b", theirs.ID)
		commit(t, db, artifactID, trivy, reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		require.NoError(t, db.Store.PutSBOM(ctx, artifactID, trivy, amd64, scan.SBOM{Format: "cyclonedx", Document: []byte(`{"bomFormat":"CycloneDX"}`)}))
		open := func(resourceID int64) int {
			return count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1 AND state = 'open'`, resourceID)
		}
		require.Equal(t, 2, open(mine.ID))
		require.Equal(t, 2, open(theirs.ID))
		clean(t, db)
		eventsBefore := count(t, db, `SELECT count(*) FROM events`)
		theirAssessments := written(t, db, "assessments WHERE resource_id = "+strconv.FormatInt(theirs.ID, 10))
		theirSummaries := written(t, db, "resource_summaries WHERE resource_id = "+strconv.FormatInt(theirs.ID, 10))

		ref, err := refuse(ctx, db, "team-a", img)
		require.NoError(t, err)
		assert.Equal(t, mine.ID, ref.ID)
		assert.True(t, ref.Unlinked)
		assert.Nil(t, ref.ArtifactID)

		// The assessments are brought to an end, each with its event; nothing is deleted.
		assert.Zero(t, open(mine.ID))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1 AND state = 'resolved'`, mine.ID))
		assert.Equal(t, 2, count(t, db, `
			SELECT count(*) FROM events
			WHERE kind = 'assessment.changed' AND resource_id = $1 AND tenant = 'team-a'
			  AND data->>'state' = 'resolved' AND data->>'cause' = 'link'`, mine.ID))
		assert.Equal(t, eventsBefore+2, count(t, db, `SELECT count(*) FROM events`), "the history stays, and grows by what happened")
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM findings WHERE artifact_id = $1 AND resolved_at IS NULL`, artifactID),
			"the findings are facts about the artifact: they are as open as they were")

		// The summaries follow in the same transaction, and the policy is told.
		rows, err := db.Store.SummaryRows(ctx, []int64{mine.ID})
		require.NoError(t, err)
		assert.Empty(t, rows)
		assert.Equal(t, []string{"team-a.app"}, dirty(t, db), "the summary of the policy that selects the usage is out of date, and no other")
		requireSummaries(t, db, "the unlink")

		// The other tenant's usage of the same artifact is untouched.
		assert.Equal(t, theirAssessments, written(t, db, "assessments WHERE resource_id = "+strconv.FormatInt(theirs.ID, 10)))
		assert.Equal(t, theirSummaries, written(t, db, "resource_summaries WHERE resource_id = "+strconv.FormatInt(theirs.ID, 10)))

		// What the tenant sees: a usage without digest and scan state that says why, no
		// finding, and nothing of the artifact (a usage of it is what makes it visible).
		teamA, teamB := store.OnlyTenants("team-a"), store.OnlyTenants("team-b")
		listed, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: teamA}, store.Page{})
		require.NoError(t, err)
		require.Len(t, listed, 1)
		assert.Empty(t, listed[0].Digest)
		assert.Nil(t, listed[0].ArtifactID)
		assert.Equal(t, notAllowed, listed[0].LinkError)
		assert.Empty(t, listed[0].LastScans)
		assert.Empty(t, listed[0].Summary)
		report, err := db.Store.GetPolicyResource(ctx, "team-a.app", mine.ID, teamA)
		require.NoError(t, err)
		assert.Equal(t, notAllowed, report.LinkError)
		assert.Empty(t, report.Tasks)
		byDigest, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: teamA, Digest: digest(1)}, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, byDigest)
		seen, err := db.Store.VisibleUsages(ctx, []int64{artifactID}, teamA)
		require.NoError(t, err)
		assert.Empty(t, seen, "no usage of the artifact is the tenant's: its scans, tasks and SBOMs are not shown to it")
		tenants, err := db.Store.ArtifactTenants(ctx, artifactID)
		require.NoError(t, err)
		assert.Equal(t, []string{"team-b"}, tenants)
		data, err := db.Store.PolicySummary(ctx, "team-a.app")
		require.NoError(t, err)
		require.Len(t, data.Usages, 1)
		assert.Nil(t, data.Usages[0].ArtifactID)
		assert.Empty(t, data.Findings)
		others, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: teamB}, store.Page{})
		require.NoError(t, err)
		require.Len(t, others, 1)
		assert.Equal(t, digest(1), others[0].Digest)
		assert.Empty(t, others[0].LinkError)
		assert.Len(t, others[0].LastScans, 1)

		// A later report is assessed for the usages the artifact has, and not for this one.
		commit(t, db, artifactID, trivy, reportOf(result(amd64, vuln("openssl", "CVE-1", 9.8), vuln("musl", "CVE-3", 7.5))))
		assert.Zero(t, open(mine.ID))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1`, mine.ID), "nor is one added")
		assert.Equal(t, 2, open(theirs.ID))

		// Refusing it again changes nothing and assesses nothing.
		assessments := written(t, db, "assessments")
		again, err := refuse(ctx, db, "team-a", img)
		require.NoError(t, err)
		assert.False(t, again.Unlinked)
		assert.Equal(t, assessments, written(t, db, "assessments"))

		// Once the tenant may read the content again, the usage is linked and assessed
		// anew: the assessments it had are opened again, with what is reported now.
		relinked, err := link(ctx, db, "team-a", img)
		require.NoError(t, err)
		require.True(t, relinked.ArtifactChanged)
		assert.Equal(t, 2, open(mine.ID))
		stored, err := db.Store.GetResource(ctx, mine.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.LinkError)
		requireSummaries(t, db, "the link that came back")
		assert.Zero(t, db.Store.Retried())
	})

	// The usage loses its link in one transaction while a report for the artifact is
	// committed in another. The report assesses every usage of the artifact it can see;
	// it must not leave an open assessment for the usage that is unlinked, whichever of
	// the two is first, and neither may be the victim of a deadlock.
	t.Run("while a report for the artifact is committed", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		img := usage("1.0.0", "img", 1)
		mine, theirs := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		artifactID := *mine.ArtifactID
		selected(t, db, "team-a.app", "team-a", mine.ID)
		selected(t, db, "team-b.app", "team-b", theirs.ID)
		// changing differs from the report before it in every round, and adds a finding
		// the usage has no assessment of yet in every second one.
		changing := func(round int) *scan.Report {
			found := []scan.VulnerabilityFinding{vuln("openssl", "CVE-1", []float64{9.8, 7.5}[round%2])}
			if round%2 == 0 {
				found = append(found, vuln("pkg", "CVE-"+strconv.Itoa(100+round), 5.0))
			}
			return reportOf(result("", found...))
		}

		for round := range lockOrderRounds {
			require.NoError(t, race(
				func() error {
					ref, err := refuse(ctx, db, "team-a", img)
					if err == nil && !ref.Unlinked {
						err = assert.AnError
					}
					return err
				},
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: changing(round),
						FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
					})
					return err
				},
			), "round %d", round)
			require.Zero(t, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1 AND state = 'open'`, mine.ID),
				"round %d: the unlinked usage was assessed by the report", round)
			require.Positive(t, count(t, db, `SELECT count(*) FROM assessments WHERE resource_id = $1 AND state = 'open'`, theirs.ID), "round %d", round)
			requireSummaries(t, db, "the round")

			relinked, err := link(ctx, db, "team-a", img)
			require.NoError(t, err)
			require.True(t, relinked.ArtifactChanged)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	})

	// Two expansions of two tenants take the links of their usages of the same two
	// artifacts away at the same time, each in the order of its own resources: the
	// artifacts are locked in the order of their ids by both.
	t.Run("two tenants that lose their links to the same artifacts do not wait for each other in a circle", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		// Of team-a "a" is artifact 1 and "b" artifact 2; of team-b it is the other way
		// round, so that the two meet the artifacts in opposite order of their resources.
		usagesOf := map[string][]scan.Resource{
			"team-a": {usage("1.0.0", "a", 1), usage("1.0.0", "b", 2)},
			"team-b": {usage("1.0.0", "a", 2), usage("1.0.0", "b", 1)},
		}
		for _, n := range []int{1, 2} {
			commit(t, db, artifact(t, db, n), trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
		}
		all := func(tenant string, refused bool) error {
			return db.Store.InTx(ctx, func(tx *store.Tx) error {
				var changed []int64
				for _, r := range usagesOf[tenant] {
					var ref store.ResourceRef
					var err error
					if refused {
						ref, err = tx.UpsertRefusedResource(ctx, tenant, r, repository, nil, notAllowed)
					} else {
						ref, err = tx.UpsertResource(ctx, tenant, r, store.OriginPolicy, repository, nil)
					}
					if err != nil {
						return err
					}
					if ref.ArtifactChanged || ref.Unlinked {
						changed = append(changed, ref.ID)
					}
				}
				if len(changed) == 0 {
					return nil
				}
				_, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: changed, Cause: store.AssessLink})
				return err
			})
		}
		for round := range lockOrderRounds {
			require.NoError(t, all("team-a", false))
			require.NoError(t, all("team-b", false))
			require.Equal(t, 4, count(t, db, `SELECT count(*) FROM assessments a JOIN resources r ON r.id = a.resource_id WHERE r.tenant <> '' AND a.state = 'open'`), "round %d", round)
			require.NoError(t, race(
				func() error { return all("team-a", true) },
				func() error { return all("team-b", true) },
			), "round %d", round)
			require.Zero(t, count(t, db, `SELECT count(*) FROM assessments a JOIN resources r ON r.id = a.resource_id WHERE r.tenant <> '' AND a.state = 'open'`), "round %d", round)
		}
		requireSummaries(t, db, "the rounds")
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	})
}

// A content task that had failed is revived in the mode of the policy that asks for it
// again, and in no other case does a request change the mode of a content task.
func Test_Integration_EnqueueModeOfPolicy(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	id := artifact(t, db, 1)
	content := func(mode scan.Mode, ofPolicy bool) *store.Task {
		return enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: id, Mode: mode, ModeOfPolicy: ofPolicy})
	}
	fail := func(task *store.Task) {
		t.Helper()
		claimed := claim(t, db, "worker")
		require.Equal(t, task.ID, claimed.ID)
		require.NoError(t, db.Store.Fail(t.Context(), claimed.ID, "worker", "no sbom for linux/arm64"))
	}

	queued := content(scan.ModeSBOM, true)
	require.Equal(t, scan.ModeSBOM, queued.Mode)
	assert.Equal(t, scan.ModeSBOM, content(scan.ModeBinary, true).Mode, "a task that is queued keeps the mode it was queued with")

	fail(queued)
	// Somebody asks for a scan: that is no word on what the policy wants.
	triggered := content(scan.ModeBinary, false)
	assert.Equal(t, store.TaskPending, triggered.State)
	assert.Equal(t, scan.ModeSBOM, triggered.Mode, "a request that does not speak for a policy revives the task as it was")

	fail(triggered)
	// The policy was changed from sbom to binary: its next expansion asks again.
	revived := content(scan.ModeBinary, true)
	assert.Equal(t, queued.ID, revived.ID)
	assert.Equal(t, store.TaskPending, revived.State)
	assert.Equal(t, scan.ModeBinary, revived.Mode, "the task that had failed runs in the mode the policy has now")
	assert.Zero(t, revived.Attempts)

	// A match request never brings a mode.
	fail(revived)
	matched := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: id, Mode: scan.ModeSBOM, ModeOfPolicy: true})
	assert.Equal(t, store.TaskContent, matched.Kind)
	assert.Equal(t, scan.ModeBinary, matched.Mode)
}

// The scan state of an artifact says which version of the scanner made the last scan,
// whatever it came to.
func Test_Integration_ScannerVersionOfTheLastScan(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	artifactID := artifact(t, db, 1)
	version := func() string {
		t.Helper()
		states, err := db.Store.ArtifactScans(ctx, []int64{artifactID})
		require.NoError(t, err)
		require.Len(t, states, 1)
		return states[0].ScannerVersion
	}

	_, err := db.Store.RecordScan(ctx, store.ScanRecord{
		ArtifactID: artifactID, Scanner: trivy, ScannerVersion: "0.75.0", Kind: store.ScanKindContent, Status: store.ScanSkipped, Error: "no sbom available",
	})
	require.NoError(t, err)
	assert.Equal(t, "0.75.0", version(), "a skipped scan says which version skipped")

	_, err = db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindContent, Status: store.ScanFailed, Error: "boom"})
	require.NoError(t, err)
	assert.Empty(t, version(), "a scan that names no version has none: the one of the scan before is not it")

	commit(t, db, artifactID, trivy, reportOf(result(amd64)))
	assert.Equal(t, "0.76.2", version(), "the version of the report")

	_, err = db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: artifactID, Scanner: trivy, ScannerVersion: "0.77.0", Kind: store.ScanKindMatch,
		Report: &scan.Report{Target: scan.TargetKindSBOM, Results: []scan.PlatformResult{result(amd64)}}, FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	})
	require.NoError(t, err)
	assert.Equal(t, "0.77.0", version(), "a report without version has the one the caller knows the scanner by")
}
