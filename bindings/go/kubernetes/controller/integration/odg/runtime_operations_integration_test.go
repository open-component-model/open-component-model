package odg_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Test_Integration_Operations pins that long work survives the process that does it: a
// triage policy activation that a scheduler leaves unfinished is continued by the next
// one behind the last batch that was committed, and while it runs no other activation
// is accepted.
func Test_Integration_Operations(t *testing.T) {
	db := storetest.New(t)
	ctx := t.Context()
	rtBuiltinPolicy(t, db)

	// 12 000 pairs of a usage and a finding: one artifact with 120 findings that 100
	// resources are.
	const (
		usages   = 100
		findings = 120
		pairs    = usages * findings
	)
	var artifact int64
	for n := range usages {
		ref, err := db.Store.UpsertResource(ctx, "", scan.Resource{
			ComponentName: rtAppComponent, ComponentVersion: "1.0.0", Name: fmt.Sprintf("img-%03d", n), Version: "1.0.0", Type: "ociImage",
			Digest: fmt.Sprintf("sha256:%064x", 1),
		}, store.OriginPolicy, []byte(rtAnyRepository), nil)
		require.NoError(t, err)
		artifact = *ref.ArtifactID
	}
	report := &scan.Report{Target: scan.TargetKindOCILayout, Results: []scan.PlatformResult{{}}}
	for k := range findings {
		report.Results[0].Vulnerabilities = append(report.Results[0].Vulnerabilities, rtCritical(fmt.Sprintf("CVE-2024-%04d", k+1)))
	}
	_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: artifact, Scanner: "trivy", Kind: store.ScanKindContent, Report: report,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	})
	require.NoError(t, err)
	require.Equal(t, pairs, rtCount(t, db, `SELECT count(*) FROM assessments`))

	// The policy to put in force: a critical finding is due after ten days, so every
	// assessment changes.
	stricterPolicy, err := server.ProposedTriagePolicy(loadConfig(t, configFile(t, triageEntry(t, stricter))))
	require.NoError(t, err)
	_, err = db.Store.ProposeTriagePolicy(ctx, stricterPolicy)
	require.NoError(t, err)
	operation, err := db.Store.ActivateTriagePolicy(ctx, stricterPolicy.Hash, "a test", "")
	require.NoError(t, err)
	require.NotNil(t, operation.Total)
	require.EqualValues(t, pairs, *operation.Total)

	changed := func() int {
		return rtCount(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'policy'`)
	}

	t.Run("a scheduler that stops leaves the activation where its last batch ended", func(t *testing.T) {
		// The first process is stopped as soon as it has committed a batch, by itself:
		// nothing else could stop it between two batches.
		started := make(chan *service, 1)
		options := rtQuickScheduler
		options.OperationLease = 2 * time.Second
		options.Progress = func(int64, int64, *int64) {
			first := <-started
			first.stop()
			started <- first
		}
		first := rtStartScanning(t, db, options, rtQuickDispatcher, []string{"scheduler"}, rtScanEntry(nil))
		started <- first
		_ = first.ended()

		current, err := db.Store.GetOperation(ctx, operation.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OperationRunning, current.State)
		assert.EqualValues(t, store.ReassessBatchSize, current.Processed, "one batch was committed before the process stopped")
		assert.Equal(t, store.ReassessBatchSize, changed())

		active, err := db.Store.ActiveTriagePolicy(ctx)
		require.NoError(t, err)
		assert.Equal(t, stricterPolicy.Hash, active.Hash, "the policy is in force from the first transaction on")

		_, err = db.Store.ActivateTriagePolicy(ctx, stricterPolicy.Hash, "a test", "")
		require.ErrorIs(t, err, store.ErrOperationActive, "while an activation runs no other is accepted")

		// What the API says of the activation meanwhile. A process that serves the API
		// runs no operation: the activation stays where it is.
		api := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"api"}, rtScanEntry(nil))
		client, err := odgv2.NewClientWithResponses(api.URL, odgv2.WithHTTPClient(&http.Client{Timeout: wait}))
		require.NoError(t, err)
		shown, err := client.GetOperationWithResponse(ctx, operation.ID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, shown.StatusCode(), "%s", shown.Body)
		assert.Equal(t, odgv2.OperationStateRunning, shown.JSON200.Operation.State)
		assert.EqualValues(t, store.ReassessBatchSize, shown.JSON200.Operation.Processed, "the API shows how far the activation is")
		require.NotNil(t, shown.JSON200.Operation.Total)
		assert.EqualValues(t, pairs, *shown.JSON200.Operation.Total)
		refused, err := client.ActivateTriagePolicyWithResponse(ctx, stricterPolicy.Hash)
		require.NoError(t, err)
		require.Equal(t, http.StatusConflict, refused.StatusCode(), "%s", refused.Body)
		assert.Equal(t, odgv2.ErrorCodeConflict, refused.JSON409.Error.Code)
		require.NoError(t, api.shutdown())
	})

	t.Run("the next scheduler continues it, and no pair is assessed twice", func(t *testing.T) {
		options := rtQuickScheduler
		options.OperationLease = 2 * time.Second
		rtStartScanning(t, db, options, rtQuickDispatcher, []string{"scheduler"}, rtScanEntry(nil))

		eventually(t, func(c *assert.CollectT) {
			current, err := db.Store.GetOperation(ctx, operation.ID)
			require.NoError(c, err)
			assert.Equal(c, store.OperationSucceeded, current.State)
			assert.EqualValues(c, pairs, current.Processed)
		}, "the activation was not finished by the second process")
		assert.Equal(t, pairs, changed(), "every pair changed once")
		assert.Equal(t, pairs, rtCount(t, db, `SELECT count(*) FROM assessments WHERE triage_policy = $1 AND due_date = discovered_at + 10`, stricterPolicy.Hash))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM events WHERE kind = 'operation.finished' AND data->>'kind' = 'triage_policy_activation' AND data->>'subject' = $1`,
			stricterPolicy.Hash))
	})
}
