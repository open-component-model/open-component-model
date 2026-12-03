package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// A summary counts. What a reader of the resources of a policy sees can change while
// every count stays as it is: the summary gets a new revision all the same, because the
// revision of one of its resources is another one. What a revision of a resource leaves
// out gives the summary none: a scan that reports what was reported before, a task that
// is pending or running, a change of a resource the policy does not select.
func Test_Integration_SummaryFollowsResourceRevisions(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	img, base := upsert(t, db, usage("1.0.0", "img", 1)), upsert(t, db, usage("1.0.0", "base", 2))
	elsewhere := upsert(t, db, usage("2.0.0", "img", 3))
	selected(t, db, "app", "", img.ID, base.ID)
	selected(t, db, "other", "", elsewhere.ID)
	artifactID := *img.ArtifactID

	// What a summariser saves says the same every time: whatever gives the policy a new
	// revision below, it is not the summary.
	const summary = `{"resources":2}`
	// saved saves that summary for the policy the way a summariser does and returns
	// whether the policy has a new revision. The digest that is saved, the one the
	// summary data came with, is the digest of the revisions the resources of the
	// policy are listed with: one notion of a change.
	saved := func(t *testing.T) bool {
		t.Helper()
		before, err := db.Store.GetPolicy(ctx, "app")
		require.NoError(t, err)
		revision, changed := summarise(t, db, "app", summary)
		assert.Equal(t, changed, revision != before.SummaryRevision)

		digest := storetest.Value[[]byte](t, db, `SELECT summary_resources FROM scan_policies WHERE id = 'app'`)
		require.NotEmpty(t, digest)
		listed, next, err := db.Store.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: store.AllTenants(), PolicyID: "app"}, store.Page{})
		require.NoError(t, err)
		require.Empty(t, next)
		assert.Equal(t, store.ResourcesDigest(func(yield func(int64, string) bool) {
			for i := range listed {
				if !yield(listed[i].ID, listed[i].Revision) {
					return
				}
			}
		}), digest, "the digest of the save is not that of the revisions the resources are listed with")
		return changed
	}
	// counts is what a summary counts of the open assessments of the policy.
	type tally struct {
		resource    int64
		open        int
		worst       string
		earliestDue string
	}
	counts := func(t *testing.T) []tally {
		t.Helper()
		data, err := db.Store.PolicySummary(ctx, "app")
		require.NoError(t, err)
		out := make([]tally, 0, len(data.Findings))
		for _, row := range data.Findings {
			due := ""
			if row.EarliestDue != nil {
				due = row.EarliestDue.Format(time.DateOnly)
			}
			out = append(out, tally{row.ResourceID, row.Open, row.WorstSeverity, due})
		}
		return out
	}

	require.True(t, saved(t), "the first summary of a policy")
	require.False(t, saved(t), "nothing happened")

	// Two critical vulnerabilities of the image.
	report := reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 9.1)))
	require.False(t, commit(t, db, artifactID, trivy, report).Unchanged)
	assert.True(t, saved(t), "a scan found something")
	assert.False(t, saved(t))

	t.Run("a scan that reports what was reported before gives no new revision", func(t *testing.T) {
		again := *report
		again.DBUpdatedAt = report.DBUpdatedAt.Add(6 * time.Hour)
		require.True(t, commit(t, db, artifactID, trivy, &again).Unchanged)
		assert.False(t, saved(t))
	})

	t.Run("a rescoring that changes no count and not the worst severity gives a new revision", func(t *testing.T) {
		before := counts(t)
		lowered := rescore(t, db, scopeOf(usage("1.0.0", "img", 1), triage.ScopeSingle), "HIGH")
		require.Equal(t, before, counts(t), "one of two critical findings is high now: two are open, the worst is critical")
		assert.True(t, saved(t))
		assert.False(t, saved(t))

		// The same decision with a deadline behind the earliest one.
		due := today(t, db).AddDate(1, 0, 0)
		rescore(t, db, scopeOf(usage("1.0.0", "img", 1), triage.ScopeSingle), "HIGH", func(in *store.NewRescoring) { in.DueDate = &due })
		require.Equal(t, before, counts(t))
		assert.True(t, saved(t), "another due date")

		_, revoked, err := db.Store.RevokeRescoring(ctx, lowered.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.False(t, saved(t), "the rescoring that was revoked decided nothing any more")
	})

	t.Run("a task gives a new revision when it fails for good, and when it is no longer failed", func(t *testing.T) {
		queued := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: artifactID, Cause: store.CauseRematch})
		assert.False(t, saved(t), "a task that is pending")
		running := claim(t, db, "worker")
		require.Equal(t, queued.ID, running.ID)
		assert.False(t, saved(t), "a task that is running")
		require.NoError(t, db.Store.Fail(ctx, running.ID, "worker", "the scanner is gone"))
		assert.True(t, saved(t))
		assert.False(t, saved(t))
		_, err := db.Store.Retry(ctx, running.ID)
		require.NoError(t, err)
		assert.True(t, saved(t), "what failed is tried again: nothing has failed for good")
		deleted, err := db.Store.DeleteTasks(ctx, []int64{running.ID})
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
		assert.False(t, saved(t))
	})

	t.Run("a scanner that fails beside one that succeeded gives a new revision", func(t *testing.T) {
		_, err := db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: artifactID, Scanner: "grype", Kind: store.ScanKindContent, Status: store.ScanFailed, Error: "boom"})
		require.NoError(t, err)
		assert.True(t, saved(t))
		assert.False(t, saved(t))
	})

	t.Run("another policy that selects a resource, or no longer does, gives a new revision", func(t *testing.T) {
		setResources(t, db, "other", elsewhere.ID, base.ID)
		assert.Equal(t, []string{"app", "other"}, dirty(t, db), "the resource says which policies select it")
		assert.True(t, saved(t))
		assert.False(t, saved(t))
		_, err := db.Store.DeletePolicy(ctx, "other")
		require.NoError(t, err)
		assert.Contains(t, dirty(t, db), "app")
		assert.True(t, saved(t))
		assert.False(t, saved(t))
	})

	t.Run("a resource the policy does not select gives none", func(t *testing.T) {
		require.False(t, commit(t, db, *elsewhere.ArtifactID, trivy, reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8)))).Unchanged)
		assert.False(t, saved(t))
	})
}
