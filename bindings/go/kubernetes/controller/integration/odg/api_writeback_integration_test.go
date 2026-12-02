package odg_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Test_Integration_APISourceWriteback pins what the API shows of triage decisions that
// are written back to the source of a scanner: which scanners write back, what the
// source of a finding is to hold and what was written there, the task of the write-back
// lane and the scan that follows a write, and the event of a write. What a dispatcher
// does for a write-back task is done through the store here.
func Test_Integration_APISourceWriteback(t *testing.T) {
	vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}
	env := startAPI(t,
		apiWithScanners(
			apiScanner{name: "trivy", types: vulnerabilities},
			apiScanner{name: "blackduck", types: vulnerabilities, sbomFrom: "trivy", writeback: true},
		),
		// The policy of the first start is the proposed one: the built-in finding
		// configurations, and a decision NONE is NOT_AFFECTED at Black Duck.
		apiWithEntries(entry{"type": "triage.config.ocm.software/v1alpha1", "writeback": []any{entry{
			"source": "blackduck", "open": "NEW", "statuses": entry{"NONE": "NOT_AFFECTED"},
		}}}),
	)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	report := func() *scan.Report {
		return env.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8)}})
	}
	env.commit("trivy", 1, store.ScanKindContent, report())
	env.commit("blackduck", 1, store.ScanKindMatch, report())
	// The service records that Black Duck writes back when the scanner answered it.
	require.Eventually(t, func() bool {
		enabled, err := env.store.ScannerWriteback(ctx, "blackduck")
		return err == nil && enabled
	}, wait, 20*time.Millisecond)

	find := func(datasource string) odgv2.Finding {
		t.Helper()
		findings := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{datasource}})
		require.Len(t, findings, 1)
		return findings[0]
	}
	tasks := func(kind odgv2.TaskKind) []odgv2.ScanTask {
		t.Helper()
		scanner := "blackduck"
		listed, err := env.admin.ListScanTasksWithResponse(ctx, &odgv2.ListScanTasksParams{Kind: &kind, Scanner: &scanner})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
		return listed.JSON200.Tasks
	}
	// write does for the write-back task what a dispatcher does, and says that the
	// source answered with the given outcome.
	write := func(outcome scan.AssessmentOutcome, message string) (store.PendingWriteback, store.RecordWritebacksResult) {
		t.Helper()
		task, err := env.store.ClaimWriteback(ctx, "blackduck", "test", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, task, "no write-back task is due")
		pending, err := env.store.PendingWritebacks(ctx, *task.ArtifactID, "blackduck")
		require.NoError(t, err)
		require.Len(t, pending, 1)
		result, err := env.store.RecordWritebacks(ctx, store.RecordWritebacksParams{
			ArtifactID: *task.ArtifactID, Scanner: "blackduck", Task: &store.TaskLease{ID: task.ID, Owner: "test"},
			Outcomes: []store.WritebackOutcome{{
				FindingID: pending[0].FindingID, Status: pending[0].Status, Comment: pending[0].Comment, Outcome: outcome, Message: message,
			}},
		})
		require.NoError(t, err)
		return pending[0], result
	}

	t.Run("the scanners say through which of them decisions are written back", func(t *testing.T) {
		listed, err := env.admin.ListScannersWithResponse(ctx)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
		require.Len(t, listed.JSON200.Scanners, 2)
		assert.False(t, listed.JSON200.Scanners[0].Writeback, "trivy")
		assert.True(t, listed.JSON200.Scanners[1].Writeback, "blackduck")
		assert.Contains(t, string(listed.Body), `"writeback":false`, "a required member is written when it is false")
	})

	t.Run("a finding nobody decided about is to hold the literal of its source for that", func(t *testing.T) {
		undecided := find("blackduck")
		require.NotNil(t, undecided.SourceWriteback)
		assert.Equal(t, odgv2.SourceWriteback{DesiredStatus: "NEW"}, *undecided.SourceWriteback)
		assert.Empty(t, tasks(odgv2.TaskKindWriteback), "nothing is written for it")

		assert.Nil(t, find("trivy").SourceWriteback, "the policy writes nothing back to trivy")
		raw := env.do("", http.MethodPost, "/api/v2/findings/query", `{"policy_id":"app"}`)
		require.Equal(t, http.StatusOK, raw.Status)
		assert.Contains(t, string(raw.Body), `"source_writeback":null`, "a required member that is absent is null")
		assert.Contains(t, string(raw.Body), `"source_writeback":{"desired_status":"NEW","written_at":null,"written_status":null}`)
	})

	var rescoring odgv2.Rescoring
	t.Run("a decision for every usage is what the source is to hold, and a task writes it", func(t *testing.T) {
		rescoring = env.rescore(env.admin, "", odgv2.RescoringScopeGlobal, odgv2.RescoringResource{}, "NONE")
		decided := find("blackduck")
		require.NotNil(t, decided.SourceWriteback)
		assert.Equal(t, odgv2.SourceWriteback{DesiredStatus: "NOT_AFFECTED"}, *decided.SourceWriteback)
		assert.Nil(t, find("trivy").SourceWriteback)

		queued := tasks(odgv2.TaskKindWriteback)
		require.Len(t, queued, 1)
		assert.Equal(t, "blackduck", queued[0].Scanner)
		assert.Equal(t, apiDigest(1), queued[0].Digest)
		assert.Equal(t, odgv2.TaskCauseWriteback, queued[0].Cause)
		assert.Equal(t, odgv2.TaskStatePending, queued[0].State)
		assert.Empty(t, tasks(odgv2.TaskKindMatch), "nothing is read again before something was written")
	})

	t.Run("what was written is shown, is in the history, and the artifact is read again", func(t *testing.T) {
		sent, result := write(scan.AssessmentWritten, "")
		assert.Equal(t, "NOT_AFFECTED", sent.Status)
		assert.True(t, strings.HasPrefix(sent.Comment, scan.WrittenAssessmentPrefix+" rescoring "+rescoring.ID), sent.Comment)
		assert.Equal(t, store.RecordWritebacksResult{Written: 1, Reread: true, TaskEnded: true}, result)

		written := find("blackduck")
		require.NotNil(t, written.SourceWriteback)
		assert.Equal(t, "NOT_AFFECTED", written.SourceWriteback.DesiredStatus)
		require.NotNil(t, written.SourceWriteback.WrittenStatus)
		assert.Equal(t, "NOT_AFFECTED", *written.SourceWriteback.WrittenStatus)
		require.NotNil(t, written.SourceWriteback.WrittenAt)
		assert.Empty(t, written.SourceWriteback.Error)

		assert.Empty(t, tasks(odgv2.TaskKindWriteback), "the task ended")
		reread := tasks(odgv2.TaskKindMatch)
		require.Len(t, reread, 1)
		assert.Equal(t, odgv2.TaskCauseWriteback, reread[0].Cause)

		events, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventSourceWritebackWritten}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, events.StatusCode(), "%s", events.Body)
		require.Len(t, events.JSON200.Events, 1)
		event := events.JSON200.Events[0]
		require.NotNil(t, event.FindingID)
		assert.Equal(t, written.ID, *event.FindingID)
		assert.Equal(t, apiDigest(1), event.Digest)
		assert.JSONEq(t, `{"source":"blackduck","status":"NOT_AFFECTED","comment":"`+sent.Comment+`","previous_status":null}`, string(event.Data))
	})

	t.Run("an answer about a past instant says nothing of it", func(t *testing.T) {
		now := env.db.Now(t)
		past := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{"blackduck"}, AsOf: &now})
		require.Len(t, past, 1)
		assert.Nil(t, past[0].SourceWriteback)
	})

	t.Run("a decision that is taken back is to be undone at the source, and a failure is shown", func(t *testing.T) {
		env.revoke(rescoring.ID)
		undone := find("blackduck")
		require.NotNil(t, undone.SourceWriteback)
		assert.Equal(t, "NEW", undone.SourceWriteback.DesiredStatus)
		require.NotNil(t, undone.SourceWriteback.WrittenStatus)
		assert.Equal(t, "NOT_AFFECTED", *undone.SourceWriteback.WrittenStatus)
		require.Len(t, tasks(odgv2.TaskKindWriteback), 1)

		sent, result := write(scan.AssessmentFailed, "the source refused the status")
		assert.Equal(t, "NEW", sent.Status)
		assert.Empty(t, sent.Comment)
		assert.Equal(t, store.RecordWritebacksResult{Failed: 1}, result, "the task stays with the worker that failed")

		failed := find("blackduck")
		require.NotNil(t, failed.SourceWriteback)
		assert.Equal(t, "the source refused the status", failed.SourceWriteback.Error)
		assert.Equal(t, "NOT_AFFECTED", *failed.SourceWriteback.WrittenStatus, "what the source holds is what was written last")
		running := tasks(odgv2.TaskKindWriteback)
		require.Len(t, running, 1)
		assert.Equal(t, odgv2.TaskStateRunning, running[0].State)
	})
}
