package store_test

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// strictPolicy is the built-in policy with ten days for critical findings.
func strictPolicy(t *testing.T) triage.Policy {
	t.Helper()
	cfgs := triage.DefaultConfig()
	for i := range cfgs[0].Categorisations {
		if cfgs[0].Categorisations[i].ID == "CRITICAL" {
			cfgs[0].Categorisations[i].AllowedProcessingTime = triage.APTSeconds(10 * 24 * 3600)
		}
	}
	policy, err := triage.NewPolicy(cfgs, nil)
	require.NoError(t, err)
	require.NotEqual(t, defaultPolicy(t).Hash, policy.Hash)
	return policy
}

func Test_Integration_TriagePolicies(t *testing.T) {
	t.Parallel()

	t.Run("policies are stored by hash, proposed without effect and listed", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		_, err := db.Store.ActiveTriagePolicy(ctx)
		require.ErrorIs(t, err, store.ErrNotFound)
		policies, err := db.Store.ListTriagePolicies(ctx)
		require.NoError(t, err)
		assert.Empty(t, policies)

		builtIn, strict := defaultPolicy(t), strictPolicy(t)
		created, err := db.Store.ProposeTriagePolicy(ctx, builtIn)
		require.NoError(t, err)
		assert.True(t, created)
		created, err = db.Store.ProposeTriagePolicy(ctx, builtIn)
		require.NoError(t, err)
		assert.False(t, created)
		_, err = db.Store.ActiveTriagePolicy(ctx)
		require.ErrorIs(t, err, store.ErrNotFound, "proposing puts nothing in force")

		// The first policy is put in force where it is proposed first.
		active, err := db.Store.EnsureTriagePolicy(ctx, builtIn, "replica-1")
		require.NoError(t, err)
		assert.Equal(t, builtIn.Hash, active.Hash)
		// A process with another configuration proposes; the policy in force stays.
		active, err = db.Store.EnsureTriagePolicy(ctx, strict, "replica-2")
		require.NoError(t, err)
		assert.Equal(t, builtIn.Hash, active.Hash)
		active, err = db.Store.ActiveTriagePolicy(ctx)
		require.NoError(t, err)
		assert.Equal(t, builtIn.Hash, active.Hash)
		assert.Len(t, active.Findings, 1)

		policies, err = db.Store.ListTriagePolicies(ctx)
		require.NoError(t, err)
		require.Len(t, policies, 2)
		for _, p := range policies {
			assert.Equal(t, p.Hash == builtIn.Hash, p.Active)
			assert.Equal(t, p.Hash == builtIn.Hash, p.ActivatedAt != nil)
		}
		read, err := db.Store.GetTriagePolicy(ctx, strict.Hash)
		require.NoError(t, err)
		assert.Equal(t, strict.Hash, read.Hash)
		_, err = db.Store.GetTriagePolicy(ctx, "0000")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = db.Store.ActivateTriagePolicy(ctx, "0000", "tester", "")
		require.ErrorIs(t, err, store.ErrNotFound)

		wrong := strict
		wrong.Hash = builtIn.Hash
		_, err = db.Store.ProposeTriagePolicy(ctx, wrong)
		require.ErrorContains(t, err, "is not the hash")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'triage_policy.activated'`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM operations WHERE kind = 'triage_policy_activation' AND state = 'succeeded' AND actor = 'system'`))
	})

	t.Run("several processes starting on an empty database agree on one policy", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		proposals := []triage.Policy{defaultPolicy(t), strictPolicy(t), defaultPolicy(t), strictPolicy(t)}
		active := make([]string, len(proposals))
		var wg sync.WaitGroup
		for i, proposal := range proposals {
			wg.Go(func() {
				policy, err := db.Store.EnsureTriagePolicy(ctx, proposal, "replica-"+strconv.Itoa(i))
				if err != nil {
					t.Errorf("replica %d: %v", i, err)
					return
				}
				active[i] = policy.Hash
			})
		}
		wg.Wait()
		for _, hash := range active {
			assert.Equal(t, active[0], hash)
		}
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'triage_policy.activated'`))
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM operations WHERE state IN ('pending', 'running')`))
	})

	t.Run("a stored policy that is not what its hash says is refused", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		strict := strictPolicy(t)
		_, err := db.Store.ProposeTriagePolicy(ctx, strict)
		require.NoError(t, err)
		// Somebody edits the row: critical findings get a year.
		db.Exec(t, `UPDATE triage_policies SET config = replace(config::text, '"864000s"', '"31536000s"')::jsonb WHERE hash = $1`, strict.Hash)
		require.Equal(t, 1, count(t, db, `SELECT count(*) FROM triage_policies WHERE config::text LIKE '%31536000s%'`))

		_, err = db.Store.GetTriagePolicy(ctx, strict.Hash)
		require.ErrorIs(t, err, store.ErrTriagePolicyCorrupt)
		_, err = db.Store.ActivateTriagePolicy(ctx, strict.Hash, "tester", "")
		require.ErrorIs(t, err, store.ErrTriagePolicyCorrupt)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM operations`))

		// Put in force behind the back of the store, it is not assessed with either.
		db.Exec(t, `INSERT INTO settings (key, value) VALUES ('active_triage_policy', jsonb_build_object('hash', $1::text))`, strict.Hash)
		_, err = db.Store.ActiveTriagePolicy(ctx)
		require.ErrorIs(t, err, store.ErrTriagePolicyCorrupt)
		artifactID := artifact(t, db, 1)
		_, err = db.Store.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: reportOf(result("", vuln("openssl", "CVE-1", 9.8))),
		})
		require.ErrorIs(t, err, store.ErrTriagePolicyCorrupt)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM findings`), "nothing of the report is committed")

		// Not even a document that is no policy at all.
		db.Exec(t, `UPDATE triage_policies SET config = '{"findings": 7}' WHERE hash = $1`, strict.Hash)
		_, err = db.Store.GetTriagePolicy(ctx, strict.Hash)
		require.ErrorIs(t, err, store.ErrTriagePolicyCorrupt)
	})
}

func Test_Integration_Activation(t *testing.T) {
	t.Parallel()
	const (
		artifacts = 60
		findings  = 100
		pairs     = artifacts * 2 * findings // two usages of every artifact
	)
	require.Equal(t, 12_000, pairs)
	db := newTriageDB(t)
	ctx := t.Context()

	report := func() *scan.Report {
		vulnerabilities := make([]scan.VulnerabilityFinding, findings)
		for k := range vulnerabilities {
			vulnerabilities[k] = vuln("package-"+strconv.Itoa(k), "CVE-"+strconv.Itoa(k), []float64{9.8, 5.0}[k%2])
		}
		return reportOf(result("", vulnerabilities...))
	}
	var resources []int64
	for n := 1; n <= artifacts; n++ {
		first := upsert(t, db, usage("1.0.0", "img-"+strconv.Itoa(n), n))
		second := upsert(t, db, usage("1.1.0", "img-"+strconv.Itoa(n), n))
		resources = append(resources, first.ID, second.ID)
		commit(t, db, *first.ArtifactID, trivy, report())
	}
	selected(t, db, "app", "team-a", resources...)
	clean(t, db)
	require.Equal(t, pairs, count(t, db, `SELECT count(*) FROM assessments`))
	day0 := today(t, db)
	require.Equal(t, pairs/2, count(t, db, `SELECT count(*) FROM assessments WHERE due_date = $1`, day0.Add(30*day)))
	beforeActivation := chapter(t, db)

	strict := strictPolicy(t)
	_, err := db.Store.ProposeTriagePolicy(ctx, strict)
	require.NoError(t, err)
	assert.Equal(t, pairs/2, count(t, db, `SELECT count(*) FROM assessments WHERE due_date = $1`, day0.Add(30*day)), "proposing changes no due date")

	operation, err := db.Store.ActivateTriagePolicy(ctx, strict.Hash, "admin", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	require.NoError(t, err)
	assert.Equal(t, store.OperationPending, operation.State)
	assert.Equal(t, strict.Hash, operation.Subject)
	require.NotNil(t, operation.Total)
	assert.EqualValues(t, pairs, *operation.Total)
	_, err = db.Store.ActivateTriagePolicy(ctx, strict.Hash, "admin", "")
	require.ErrorIs(t, err, store.ErrOperationActive)
	_, err = db.Store.ActivateTriagePolicy(ctx, defaultPolicy(t).Hash, "admin", "")
	require.ErrorIs(t, err, store.ErrOperationActive, "one activation at a time, whatever the policy")
	active, err := db.Store.ActiveTriagePolicy(ctx)
	require.NoError(t, err)
	assert.Equal(t, defaultPolicy(t).Hash, active.Hash, "asking for it puts nothing in force")

	// The first runner is stopped after its first batch.
	claimed, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "runner-1", lease)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	stopped, stop := context.WithCancel(ctx)
	var progress []int64
	err = db.Store.RunActivation(stopped, claimed, store.ActivationOptions{Lease: lease, Progress: func(processed int64, total *int64) {
		progress = append(progress, processed)
		assert.EqualValues(t, pairs, *total)
		stop()
	}})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []int64{store.ReassessBatchSize}, progress)

	running, err := db.Store.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	assert.Equal(t, store.OperationRunning, running.State)
	assert.EqualValues(t, 5000, running.Processed)
	assert.Equal(t, "runner-1", running.LeaseOwner)
	assert.Equal(t, 5000, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'policy'`))
	assert.Equal(t, 5000, count(t, db, `SELECT count(*) FROM assessments WHERE triage_policy = $1`, strict.Hash))
	active, err = db.Store.ActiveTriagePolicy(ctx)
	require.NoError(t, err)
	assert.Equal(t, strict.Hash, active.Hash, "the policy is in force from the first batch on")
	_, err = db.Store.ActivateTriagePolicy(ctx, defaultPolicy(t).Hash, "admin", "")
	require.ErrorIs(t, err, store.ErrOperationActive)

	// A scan that is committed meanwhile is assessed under the new policy.
	late := upsert(t, db, usage("1.0.0", "late", 999))
	commit(t, db, *late.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-L", 9.8))))
	assert.Equal(t, day0.Add(10*day), *assessments(t, db, late.ID)[0].DueDate)

	// Nobody else can take the operation while its runner holds it; once the lease has
	// passed, another runner continues behind the last committed batch.
	other, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "runner-2", lease)
	require.NoError(t, err)
	require.Nil(t, other)
	db.Exec(t, `UPDATE operations SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, operation.ID)
	resumed, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "runner-2", lease)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.EqualValues(t, 5000, resumed.Processed)
	require.ErrorIs(t, db.Store.RunActivation(ctx, claimed, store.ActivationOptions{}), store.ErrLeaseLost, "the first runner is out")
	progress = nil
	require.NoError(t, db.Store.RunActivation(ctx, resumed, store.ActivationOptions{Progress: func(processed int64, _ *int64) {
		progress = append(progress, processed)
	}}))
	// The pair of the late scan is one more than the operation counted on.
	assert.Equal(t, []int64{10_000, pairs + 1}, progress)

	finished, err := db.Store.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	assert.Equal(t, store.OperationSucceeded, finished.State)
	assert.EqualValues(t, pairs+1, finished.Processed)
	assert.NotNil(t, finished.FinishedAt)
	assert.Equal(t, pairs, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'policy' AND actor = 'admin'`),
		"every pair was assessed once, none twice")
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM (
		SELECT resource_id, finding_id FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'policy'
		GROUP BY resource_id, finding_id HAVING count(*) > 1) twice`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments WHERE triage_policy <> $1`, strict.Hash))
	assert.Equal(t, pairs/2+1, count(t, db, `SELECT count(*) FROM assessments WHERE due_date = $1`, day0.Add(10*day)))
	assert.Equal(t, pairs/2, count(t, db, `SELECT count(*) FROM assessments WHERE due_date = $1`, day0.Add(90*day)))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'triage_policy.activated' AND actor = 'admin' AND data->>'hash' = $1`, strict.Hash))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'operation.finished' AND data->>'state' = 'succeeded' AND actor = 'admin'`))
	assert.Equal(t, []string{"app"}, dirty(t, db))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM triage_policies WHERE hash = $1 AND activated_at IS NOT NULL`, strict.Hash))

	// Before the activation the due dates were the old ones.
	then, _, err := db.Store.ListAssessmentsAsOf(ctx, store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: resources[:1], MinEffectiveValue: 8},
		beforeActivation, store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Len(t, then, findings/2)
	for _, a := range then {
		assert.Equal(t, day0.Add(30*day), *a.DueDate)
		assert.Equal(t, defaultPolicy(t).Hash, a.TriagePolicy)
	}

	// Activating the policy in force again assesses everything again and changes nothing.
	events := count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`)
	inForceAgain, err := db.Store.ActivateTriagePolicy(ctx, strict.Hash, "admin", "")
	require.NoError(t, err)
	claimed, err = db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "runner-3", lease)
	require.NoError(t, err)
	require.Equal(t, inForceAgain.ID, claimed.ID)
	require.NoError(t, db.Store.RunActivation(ctx, claimed, store.ActivationOptions{}))
	assert.Equal(t, events, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'triage_policy.activated' AND data->>'hash' = $1`, strict.Hash))

	// An operation of another kind is not an activation.
	wave, err := db.Store.CreateOperation(ctx, store.NewOperation{Kind: store.OperationRematchWave, Subject: trivy, State: store.OperationRunning})
	require.NoError(t, err)
	require.Error(t, db.Store.RunActivation(ctx, wave, store.ActivationOptions{}))
}
