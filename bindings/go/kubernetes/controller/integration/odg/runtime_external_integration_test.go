package odg_test

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// rtFeedOverlap is how far the change feed of the Black Duck scanner of
// Test_Integration_ExternalSource reads back: ten rounds of the scheduler of the test.
const rtFeedOverlap = time.Second

// Test_Integration_ExternalSource runs the service with a source it does not control,
// end to end: the Black Duck scanner itself, served through the handler of the scanner
// contract as its binary serves it, in front of a Black Duck that speaks the REST API
// of the product (blackducktest). Beside it a scanner that takes the inventory of the
// content.
//
// It pins what the service makes of such a source. Black Duck is given the SBOMs the
// other scanner stored, once, and never the content. Its findings stand beside those of
// the other scanner, each with what Black Duck says about it. What a person decides in
// Black Duck changes the effective state of that finding, and of no other; a rescoring
// made here wins over it. What Black Duck announces is read at once, and for as long
// as its feed returns it, which ends; what it does not announce is found by the resync,
// and counted. What its automation decides is recorded and changes nothing, until a
// triage policy that accepts it is put in force.
func Test_Integration_ExternalSource(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	digest := published.digestOf("img")
	hex := strings.TrimPrefix(digest, "sha256:")
	const project = "odg"
	const ignored, dropped = "CVE-2024-0002", "CVE-2024-0003"

	// The scanner that takes the inventory is busy at first: Black Duck has to wait.
	var mu sync.Mutex
	inventoryReady := false
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.refuse = func(scan.Request, int) error {
			mu.Lock()
			defer mu.Unlock()
			if !inventoryReady {
				return scan.ErrBusy
			}
			return nil
		}
	})

	// What Black Duck knows: the vulnerability the other scanner reports as well, one
	// its automation will silence, and one it will take back.
	nine, high := 9.8, 7.5
	fake := blackducktest.New(t)
	fake.SetFindings(
		blackducktest.Finding{Component: "openssl", Version: "1.1.1", ID: rtCVE, BaseScore: &nine, Severity: "CRITICAL"},
		blackducktest.Finding{Component: "zlib", Version: "1.2.11", ID: ignored, BaseScore: &nine, Severity: "CRITICAL"},
		blackducktest.Finding{Component: "busybox", Version: "1.33.1", ID: dropped, BaseScore: &high, Severity: "HIGH"},
	)
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client, err := blackduck.NewClient(fake.URL, fake.APIToken, &http.Client{Transport: transport, Timeout: time.Minute})
	require.NoError(t, err)
	source := blackduck.New(client, blackduck.WithPollInterval(10*time.Millisecond), blackduck.WithFeedOverlap(rtFeedOverlap))
	require.NoError(t, source.Connect(t.Context()))

	running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil,
			rtScannerEntry("trivy", trivy.URL, nil),
			rtScannerEntry("blackduck", rtServeScanner(t, source), entry{"sbomFrom": "trivy", "resyncInterval": "1h"})),
		rtPlainHTTPEntry(registry.address))

	// read returns how often Black Duck was read for a cause, successfully.
	read := func(cause string) int {
		done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = 'blackduck' AND status = 'succeeded' AND cause = $1`, cause)
		if err != nil {
			return -1
		}
		return done
	}
	// state returns what the service holds of the findings of Black Duck in the usage
	// of the policy, by the id of the vulnerability, the resolved ones included.
	state := func(t *testing.T) map[string]store.Assessment {
		t.Helper()
		assessments, _, err := db.Store.ListAssessments(t.Context(), store.AssessmentFilter{
			Visible: store.AllTenants(), PolicyID: "app", Datasources: []string{"blackduck"}, IncludeResolved: true,
		}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		byID := map[string]store.Assessment{}
		for _, a := range assessments {
			byID[a.Finding.Key[strings.LastIndex(a.Finding.Key, "|")+1:]] = a
		}
		return byID
	}
	ofTrivy := func(t *testing.T) rtFinding {
		t.Helper()
		for _, f := range drive.findings(t, rtQuery{policy: "app"}) {
			if f.datasource == "trivy" {
				return f
			}
		}
		require.FailNow(t, "the finding of the scanner that takes the inventory is gone")
		return rtFinding{}
	}
	// silent waits until the feed has been read past the overlap of everything that was
	// announced before now, and then looks at it for a while: Black Duck is not read
	// for the feed any more.
	silent := func(t *testing.T) {
		t.Helper()
		after := time.Now().Add(rtFeedOverlap + 200*time.Millisecond)
		eventually(t, func(c *assert.CollectT) {
			feed, err := db.Store.GetScannerState(t.Context(), "blackduck")
			require.NoError(c, err)
			at, err := time.Parse(time.RFC3339Nano, feed.Cursor)
			require.NoError(c, err)
			assert.True(c, at.After(after), "the cursor of the feed stays at %s", feed.Cursor)
		}, "the feed was not read past its overlap")
		rtQueueIsEmpty(t, db)
		before := read(store.CauseChangeFeed)
		require.Never(t, func() bool { return read(store.CauseChangeFeed) != before }, rtQuiet, 50*time.Millisecond,
			"a change is announced again although the overlap of the feed has passed")
	}

	t.Run("black duck is given the sboms of the other scanner, once, and never the content", func(t *testing.T) {
		drive.putPolicy(t, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil))
		eventually(t, func(c *assert.CollectT) {
			waited, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", "blackduck", "reason", "sbom_wait")
			assert.GreaterOrEqual(c, waited, 2.0)
		}, "the task of black duck was not put back while there is no sbom")
		assert.Zero(t, fake.Count(http.MethodPost, "/api/scan/data"), "nothing is imported before there is an sbom")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'blackduck' AND attempts > 1`), "waiting uses up no attempt")

		mu.Lock()
		inventoryReady = true
		mu.Unlock()
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, 1, read(store.CauseExpansion))
		}, "black duck was not asked")
		rtQueueIsEmpty(t, db)

		imports := fake.Imports()
		require.Len(t, imports, 1, "the sboms of an artifact are one document")
		assert.Equal(t, project, imports[0].Project)
		assert.Equal(t, hex, imports[0].Version, "the artifact is the version of the project that its digest names")
		assert.Equal(t, len(trivy.seen()), registry.fetched(hex),
			"the content was downloaded every time the scanner that takes the inventory was asked, and not once more")

		found := state(t)
		require.Len(t, found, 3)
		for id, a := range found {
			assert.Equal(t, store.AssessmentOpen, a.State, id)
			require.NotNil(t, a.External, id)
			assert.Equal(t, "NEW", a.External.Status, id)
			assert.False(t, a.ExternalApplied, id)
		}
		assert.Equal(t, 8, found[rtCVE].EffectiveValue)
		assert.Equal(t, 8, ofTrivy(t).effectiveValue)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM external_assessments WHERE source = 'blackduck'`))
	})

	t.Run("what a person decides in black duck decides for its finding once black duck announces a change", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			feed, err := db.Store.GetScannerState(t.Context(), "blackduck")
			require.NoError(c, err)
			assert.NotEmpty(c, feed.Cursor)
		}, "the change feed was not read")

		before := fake.Count(http.MethodGet, "/api/notifications")
		fake.Remediate(project, hex, "openssl", rtCVE, blackducktest.Remediation{Status: "NOT_AFFECTED", Comment: "the code is not reachable", By: "jane"})
		fake.Notify(project, hex)
		// What this run measured, also when it fails: how often the artifact was read
		// again for the one change, in how many rounds of the feed.
		defer func() {
			t.Logf("black duck was read %d times for one announced change, in %d rounds of the feed",
				read(store.CauseChangeFeed), fake.Count(http.MethodGet, "/api/notifications")-before)
		}()
		eventually(t, func(c *assert.CollectT) {
			assert.GreaterOrEqual(c, read(store.CauseChangeFeed), 1)
			found := state(t)[rtCVE]
			require.NotNil(c, found.External)
			assert.Equal(c, "NOT_AFFECTED", found.External.Status)
		}, "what black duck announced was not read")

		found := state(t)[rtCVE]
		assert.False(t, found.External.Automated, "a person decided")
		assert.True(t, found.ExternalApplied)
		assert.Zero(t, found.EffectiveValue)
		assert.Equal(t, 8, ofTrivy(t).effectiveValue, "what black duck says is about its own finding")
		assert.Equal(t, 1, rtCount(t, db, `
			SELECT count(*) FROM events WHERE kind = 'external_assessment.changed' AND finding_id = $1 AND data->>'status' = 'NOT_AFFECTED'`, found.Finding.ID))

		// The feed returns the change with every read within its overlap, and the
		// artifact is read again each time. Then it is over.
		silent(t)
		again, rounds := read(store.CauseChangeFeed), fake.Count(http.MethodGet, "/api/notifications")-before
		assert.LessOrEqual(t, again, int(rtFeedOverlap/rtQuickScheduler.ChangeFeedInterval)+2,
			"about once per round of the feed within the overlap")
		assert.Greater(t, rounds, again+int(rtQuiet/rtQuickScheduler.ChangeFeedInterval)/2, "the feed goes on being read")
	})

	t.Run("a rescoring wins over what black duck says", func(t *testing.T) {
		own := drive.rescore(t, rtRescoring{
			resource: rtUsage("1.0.0", "img"), scope: triage.ScopeArtefact,
			selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, severity: "MEDIUM",
		})
		found := state(t)[rtCVE]
		assert.Equal(t, "MEDIUM", found.EffectiveSeverity)
		assert.False(t, found.ExternalApplied)
		assert.Equal(t, "NOT_AFFECTED", found.External.Status, "still known")
		drive.revoke(t, own)
		assert.Zero(t, state(t)[rtCVE].EffectiveValue)
	})

	t.Run("what black duck does not announce is found by the resync, and what its automation decided changes nothing", func(t *testing.T) {
		fake.AutoRemediate(project, hex, "zlib", ignored)
		before := read(store.CauseChangeFeed)
		require.Never(t, func() bool { return read(store.CauseChangeFeed) != before }, rtQuiet, 50*time.Millisecond,
			"black duck announces no changed remediation")
		assert.Equal(t, "NEW", state(t)[ignored].External.Status)

		// The interval of the scanner has passed twice over since it last read the artifact.
		db.Exec(t, `UPDATE artifact_scans SET last_succeeded_at = now() - interval '3 hours', last_finished_at = now() - interval '3 hours'
			WHERE scanner = 'blackduck'`)
		rtExpandNow(t, db, "app")
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, 1, read(store.CauseResync))
		}, "the artifact was not read again")
		rtQueueIsEmpty(t, db)

		found := state(t)[ignored]
		require.NotNil(t, found.External)
		assert.Equal(t, "IGNORED", found.External.Status)
		assert.True(t, found.External.Automated, "the automation of black duck decided")
		assert.False(t, found.ExternalApplied)
		assert.Equal(t, 8, found.EffectiveValue, "the policy in force accepts no suppression")
		eventually(t, func(c *assert.CollectT) {
			unannounced, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_source_silent_changes_total", "scanner", "blackduck")
			assert.InDelta(c, 1, unannounced, 0)
		}, "the change the feed did not announce was not counted")
	})

	t.Run("a finding black duck takes back is resolved, and kept", func(t *testing.T) {
		gone := state(t)[dropped]
		require.Equal(t, store.AssessmentOpen, gone.State)
		fake.DropFinding(project, hex, "busybox", dropped)
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, store.AssessmentResolved, state(t)[dropped].State)
		}, "the finding black duck no longer has was not resolved")
		assert.Equal(t, 1, rtCount(t, db, `
			SELECT count(*) FROM events WHERE kind = 'finding.resolved' AND finding_id = $1 AND data->>'cause' = 'source_absent'`, gone.Finding.ID))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM findings WHERE datasource = 'blackduck'`), "nothing is deleted")
		assert.Equal(t, 8, state(t)[ignored].EffectiveValue, "the other findings stay as they are")
		silent(t)
	})

	t.Run("a policy that accepts what the automation of black duck decides applies once it is in force", func(t *testing.T) {
		accepting, err := triage.NewPolicy(triage.DefaultConfig(), []triage.ExternalSource{{
			Source: "blackduck",
			Statuses: map[string]triage.ExternalMeaning{
				"NOT_AFFECTED": triage.ExternalNotAffected,
				"IGNORED":      triage.ExternalSuppressed,
			},
			Accept: []triage.ExternalAccept{
				{Meaning: triage.ExternalNotAffected},
				{Meaning: triage.ExternalSuppressed, Automated: true},
			},
		}})
		require.NoError(t, err)
		_, err = db.Store.ProposeTriagePolicy(t.Context(), accepting)
		require.NoError(t, err)
		assert.Equal(t, 8, state(t)[ignored].EffectiveValue, "proposing a policy changes nothing")

		proposed := db.Now(t)
		rtAfterClock(t, db, proposed)
		operation, err := db.Store.ActivateTriagePolicy(t.Context(), accepting.Hash, "a test", "")
		require.NoError(t, err)
		eventually(t, func(c *assert.CollectT) {
			current, err := db.Store.GetOperation(t.Context(), operation.ID)
			require.NoError(c, err)
			assert.Equal(c, store.OperationSucceeded, current.State)
		}, "the policy was not put in force")

		found := state(t)
		assert.Zero(t, found[ignored].EffectiveValue)
		assert.True(t, found[ignored].ExternalApplied)
		assert.Zero(t, found[rtCVE].EffectiveValue, "what a person decided is accepted as before")
		then, _, err := db.Store.ListAssessmentsAsOf(t.Context(), store.AssessmentFilter{
			Visible: store.AllTenants(), FindingIDs: []int64{found[ignored].Finding.ID},
		}, proposed, store.Page{})
		require.NoError(t, err)
		require.Len(t, then, 1)
		assert.Equal(t, 8, then[0].EffectiveValue, "as of before the policy was in force the finding is what it was")
	})

	assert.Len(t, fake.Imports(), 1, "an artifact is imported once, however often black duck is read about it")
	assert.Equal(t, len(trivy.seen()), registry.fetched(hex), "and its content is never downloaded for black duck")
}
