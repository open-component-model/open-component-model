package store_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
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

const (
	blackduck = "blackduck"
	// The key of the finding the tests decide about, and of the one they leave alone.
	cve1 = "openssl|1.0.0|CVE-1"
	cve2 = "zlib|1.0.0|CVE-2"
)

// toBlackDuck is the entry of a triage policy that writes decisions back to Black Duck.
func toBlackDuck(statuses map[string]string) triage.WritebackSource {
	return triage.WritebackSource{Source: blackduck, Open: "NEW", Statuses: statuses}
}

// writebackPolicy is the built-in policy with decisions written back to the sources.
func writebackPolicy(t *testing.T, sources ...triage.WritebackSource) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil, triage.WithWriteback(sources...))
	require.NoError(t, err)
	return policy
}

// notAffected is the policy most tests run under: a finding that is rescored to NONE in
// every usage of its artifact is NOT_AFFECTED at Black Duck.
func notAffected(t *testing.T) triage.Policy {
	t.Helper()
	return writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "NOT_AFFECTED"}))
}

// newWritebackDB returns a database with that policy in force and write-back switched
// on for Black Duck.
func newWritebackDB(t *testing.T) *storetest.DB {
	t.Helper()
	db := storetest.New(t)
	inForce(t, db, notAffected(t))
	enableWriteback(t, db, blackduck, true)
	return db
}

func enableWriteback(t *testing.T, db *storetest.DB, scanner string, enabled bool) bool {
	t.Helper()
	changed, err := db.Store.SetScannerWriteback(t.Context(), scanner, enabled)
	require.NoError(t, err)
	return changed
}

// twoFindings is what Black Duck reports for an artifact in these tests: CVE-1 in
// openssl and CVE-2 in zlib.
func twoFindings() *scan.Report {
	return reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0)))
}

// findingOf returns the finding Black Duck reported for the artifact under the key.
func findingOf(t *testing.T, db *storetest.DB, artifactID int64, key string) *store.Finding {
	t.Helper()
	finding, err := db.Store.FindFinding(t.Context(), artifactID, blackduck, scan.FindingTypeVulnerability, key)
	require.NoError(t, err)
	return finding
}

// writebackOf returns what the source of a finding is to hold; nil when nothing is kept.
func writebackOf(t *testing.T, db *storetest.DB, findingID int64) *store.SourceWriteback {
	t.Helper()
	kept, err := db.Store.Writebacks(t.Context(), []int64{findingID})
	require.NoError(t, err)
	if len(kept) == 0 {
		return nil
	}
	require.Len(t, kept, 1)
	require.Equal(t, findingID, kept[0].FindingID)
	return &kept[0]
}

// desired is the state a source is to hold, in short: the status, whether it is to be
// written, and the comment.
type desired struct {
	Status  string
	Pending bool
	Comment string
}

func desiredOf(t *testing.T, db *storetest.DB, findingID int64) desired {
	t.Helper()
	kept := writebackOf(t, db, findingID)
	require.NotNil(t, kept, "nothing is kept for finding %d", findingID)
	return desired{Status: kept.DesiredStatus, Pending: kept.Pending, Comment: kept.DesiredComment}
}

// writebackTasks returns the tasks of the write-back lane, in the order of their ids.
func writebackTasks(t *testing.T, db *storetest.DB) []store.Task {
	t.Helper()
	tasks, next, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants(), Kind: store.TaskWriteback}, store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Empty(t, next)
	return tasks
}

// byTenant creates a rescoring of CVE-1 in openssl for the usages of one tenant.
func byTenant(tenant, comment string) func(*store.NewRescoring) {
	return func(in *store.NewRescoring) {
		in.Tenant, in.Comment = tenant, comment
	}
}

// assessmentOf returns the open assessment of a vulnerability in a usage.
func assessmentOf(t *testing.T, db *storetest.DB, resourceID int64, cve string) store.Assessment {
	t.Helper()
	for _, a := range assessments(t, db, resourceID) {
		if cveOf(t, a.Finding) == cve {
			return a
		}
	}
	require.FailNow(t, "no open assessment", "of %s in resource %d", cve, resourceID)
	return store.Assessment{}
}

// writtenBack writes what is pending for the artifact through Black Duck the way a
// worker does, every state with the given outcome, and returns what recording it did.
func writtenBack(t *testing.T, db *storetest.DB, artifactID int64, outcome scan.AssessmentOutcome) store.RecordWritebacksResult {
	t.Helper()
	ctx := t.Context()
	db.Settle(t)
	task, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
	require.NoError(t, err)
	require.NotNil(t, task, "no write-back task to claim")
	require.Equal(t, artifactID, *task.ArtifactID)
	pending, err := db.Store.PendingWritebacks(ctx, artifactID, blackduck)
	require.NoError(t, err)
	outcomes := make([]store.WritebackOutcome, len(pending))
	for i, p := range pending {
		outcomes[i] = store.WritebackOutcome{FindingID: p.FindingID, Status: p.Status, Comment: p.Comment, Outcome: outcome, Message: "says the source"}
	}
	recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
		ArtifactID: artifactID, Scanner: blackduck, Outcomes: outcomes, Task: &store.TaskLease{ID: task.ID, Owner: "writer"},
	})
	require.NoError(t, err)
	return recorded
}

// What a source is to hold for a finding is decided over every usage of the artifact,
// of every tenant: the decision of one tenant reaches the source only when every other
// usage is decided the same way.
func Test_Integration_WritebackNeedsEveryUsage(t *testing.T) {
	t.Parallel()

	t.Run("two tenants use the artifact: one decides, both decide, one takes its decision back", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		img := usage("1.0.0", "img", 1)
		a, b := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		require.Equal(t, *a.ArtifactID, *b.ArtifactID)
		commit(t, db, *a.ArtifactID, blackduck, twoFindings())
		decided, other := findingOf(t, db, *a.ArtifactID, cve1), findingOf(t, db, *a.ArtifactID, cve2)

		undecided := desired{Status: "NEW"}
		assert.Equal(t, undecided, desiredOf(t, db, decided.ID), "a finding nobody decided about: the source is left alone")
		assert.Equal(t, undecided, desiredOf(t, db, other.ID))
		assert.Empty(t, writebackTasks(t, db), "nothing is written for it")
		kept := written(t, db, "source_writebacks")

		first := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "team-a: not reachable"))
		assert.Equal(t, "NONE", effective(t, assessments(t, db, a.ID))["CVE-1"])
		assert.Equal(t, "CRITICAL", effective(t, assessments(t, db, b.ID))["CVE-1"], "the other tenant has not decided")
		assert.Equal(t, undecided, desiredOf(t, db, decided.ID), "one tenant's decision does not reach the source")
		assert.Equal(t, kept, written(t, db, "source_writebacks"), "and no row is written for it")
		assert.Empty(t, writebackTasks(t, db))

		second := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-b", "team-b: no network"))
		assert.Equal(t, desired{Status: "NOT_AFFECTED", Pending: true, Comment: "[ODG] decided in Open Delivery Gear"}, desiredOf(t, db, decided.ID),
			"every usage decided the same way: that is what the source is to hold, and nothing of what either tenant wrote")
		assert.Equal(t, undecided, desiredOf(t, db, other.ID), "the finding nobody rescored stays as it is")
		tasks := writebackTasks(t, db)
		require.Len(t, tasks, 1)
		assert.Equal(t, blackduck, tasks[0].Scanner)
		assert.Equal(t, *a.ArtifactID, *tasks[0].ArtifactID)
		assert.Equal(t, store.TaskPending, tasks[0].State)
		assert.Equal(t, store.CauseWriteback, tasks[0].Cause)

		_, revoked, err := db.Store.RevokeRescoring(t.Context(), second.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.Equal(t, undecided, desiredOf(t, db, decided.ID),
			"one tenant takes its decision back: undecided again, and as nothing was written yet, there is nothing to take back at the source")

		// Decided again and written this time: taking it back afterwards is written too.
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-b", "team-b: still no network"))
		recorded := writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
		assert.Equal(t, 1, recorded.Written)
		assert.Equal(t, desired{Status: "NOT_AFFECTED", Comment: "[ODG] decided in Open Delivery Gear"}, desiredOf(t, db, decided.ID))
		_, _, err = db.Store.RevokeRescoring(t.Context(), first.ID, "", "tester")
		require.NoError(t, err)
		assert.Equal(t, desired{Status: "NEW", Pending: true}, desiredOf(t, db, decided.ID), "what was written is taken back at the source")
		assert.Len(t, writebackTasks(t, db), 1)
		assert.Zero(t, db.Store.Retried())
	})

	t.Run("one rescoring that decides every usage is named with what it says", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		img := usage("1.0.0", "img", 1)
		a, b := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		commit(t, db, *a.ArtifactID, blackduck, twoFindings())
		decided := findingOf(t, db, *a.ArtifactID, cve1)

		// A rescoring of the empty tenant applies to the usages of every tenant.
		wide := rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", byTenant("", "not exploitable anywhere"))
		assert.Equal(t, desired{Status: "NOT_AFFECTED", Pending: true, Comment: "[ODG] rescoring " + wide.ID + ": not exploitable anywhere"},
			desiredOf(t, db, decided.ID))

		// A tenant that decides for itself, even the same: two rescorings decide now.
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-b", "team-b agrees"))
		assert.Equal(t, desired{Status: "NOT_AFFECTED", Pending: true, Comment: "[ODG] decided in Open Delivery Gear"}, desiredOf(t, db, decided.ID))
		assert.Equal(t, wide.ID, assessmentOf(t, db, a.ID, "CVE-1").RescoringID)
		assert.NotEqual(t, wide.ID, assessmentOf(t, db, b.ID, "CVE-1").RescoringID)
	})

	t.Run("decisions that do not come to the same status, or to none", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		inForce(t, db, writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "NOT_AFFECTED", "LOW": "MITIGATED"})))
		enableWriteback(t, db, blackduck, true)
		img := usage("1.0.0", "img", 1)
		a, _ := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		commit(t, db, *a.ArtifactID, blackduck, twoFindings())
		decided := findingOf(t, db, *a.ArtifactID, cve1)

		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "a"))
		low := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "LOW", byTenant("team-b", "b"))
		assert.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, decided.ID), "two decisions, two statuses: neither is written")

		_, _, err := db.Store.RevokeRescoring(t.Context(), low.ID, "", "tester")
		require.NoError(t, err)
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "MEDIUM", byTenant("team-b", "b"))
		assert.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, decided.ID), "a decision the policy maps to no status is none to write")
		assert.Empty(t, writebackTasks(t, db))
	})

	t.Run("a usage that is decided by what the source itself says is not decided here", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		img := usage("1.0.0", "img", 1)
		a := upsertIn(t, db, "team-a", img)
		// A person set the finding to not affected at Black Duck: the policy accepts that.
		report := twoFindings()
		report.Results[0].Vulnerabilities[0].Assessment = &scan.SourceAssessment{Status: "NOT_AFFECTED", Comment: "checked by hand"}
		commit(t, db, *a.ArtifactID, blackduck, report)
		decided := findingOf(t, db, *a.ArtifactID, cve1)
		require.Equal(t, "NONE", assessmentOf(t, db, a.ID, "CVE-1").EffectiveSeverity)
		require.True(t, assessmentOf(t, db, a.ID, "CVE-1").ExternalApplied)

		assert.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, decided.ID), "nothing the source said is written back to it")
		assert.Empty(t, writebackTasks(t, db))
	})
}

// What changes which usages an artifact has changes what its source is to hold.
func Test_Integration_WritebackFollowsUsages(t *testing.T) {
	t.Parallel()

	t.Run("a new usage of the artifact sets a decision back", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		ctx := t.Context()
		img := usage("1.0.0", "img", 1)
		a := upsertIn(t, db, "team-a", img)
		commit(t, db, *a.ArtifactID, blackduck, twoFindings())
		decided := findingOf(t, db, *a.ArtifactID, cve1)
		only := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		require.Equal(t, desired{Status: "NOT_AFFECTED", Pending: true, Comment: "[ODG] rescoring " + only.ID + ": not reachable"}, desiredOf(t, db, decided.ID),
			"the one tenant that uses the artifact decided")
		writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
		require.Empty(t, writebackTasks(t, db))

		// Another tenant begins to use the artifact, as an expansion links it.
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			b, err := tx.UpsertResource(ctx, "team-b", img, store.OriginPolicy, repository, nil)
			if err != nil {
				return err
			}
			_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{b.ID}, Cause: store.AssessLink})
			return err
		}))
		assert.Equal(t, desired{Status: "NEW", Pending: true}, desiredOf(t, db, decided.ID),
			"the new usage is undecided: what the first tenant decided is taken back at the source")
		assert.Len(t, writebackTasks(t, db), 1)
	})

	t.Run("a usage that loses its link no longer counts, and an artifact nobody uses is undecided", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		ctx := t.Context()
		img := usage("1.0.0", "img", 1)
		a, b := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		commit(t, db, *a.ArtifactID, blackduck, twoFindings())
		decided := findingOf(t, db, *a.ArtifactID, cve1)
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		require.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, decided.ID))

		unlink := func(tenant string) {
			require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
				ref, err := tx.UpsertRefusedResource(ctx, tenant, img, nil, nil, "location not allowed for the tenant")
				if err != nil {
					return err
				}
				require.True(t, ref.Unlinked)
				_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
				return err
			}))
		}
		unlink("team-b")
		require.Empty(t, assessments(t, db, b.ID))
		assert.Equal(t, "NOT_AFFECTED", desiredOf(t, db, decided.ID).Status, "the undecided usage is gone: every usage that is left is decided")
		assert.True(t, desiredOf(t, db, decided.ID).Pending)
		writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)

		unlink("team-a")
		assert.Equal(t, desired{Status: "NEW", Pending: true}, desiredOf(t, db, decided.ID), "no usage at all: undecided, and what was written is taken back")
		pending, err := db.Store.PendingWritebacks(ctx, *a.ArtifactID, blackduck)
		require.NoError(t, err)
		require.Len(t, pending, 1, "a state can be written for an artifact without usage")
		assert.Equal(t, "NEW", pending[0].Status)
	})
}

// A state is written when it changes, and only then.
func Test_Integration_WritebackOnlyOnChange(t *testing.T) {
	t.Parallel()
	db := newWritebackDB(t)
	img := usage("1.0.0", "img", 1)
	a := upsertIn(t, db, "team-a", img)
	selected(t, db, "team-a.app", "team-a", a.ID)
	commit(t, db, *a.ArtifactID, blackduck, twoFindings())
	decided := findingOf(t, db, *a.ArtifactID, cve1)
	rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
	writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
	// The task that reads the artifact again is not what this test is about.
	db.Exec(t, `DELETE FROM scan_tasks`)
	kept := written(t, db, "source_writebacks")
	settled := desiredOf(t, db, decided.ID)
	require.False(t, settled.Pending)

	unchanged := func(t *testing.T, after string) {
		t.Helper()
		assert.Equal(t, settled, desiredOf(t, db, decided.ID), after)
		assert.Equal(t, kept, written(t, db, "source_writebacks"), "%s: no state is written again", after)
		assert.Empty(t, writebackTasks(t, db), "%s: nothing is queued", after)
	}

	t.Run("the source reports what was written", func(t *testing.T) {
		report := twoFindings()
		report.Results[0].Vulnerabilities[0].Assessment = &scan.SourceAssessment{
			Status: "NOT_AFFECTED", Comment: settled.Comment, Automated: true, UpdatedAt: db.Now(t).Add(-time.Minute),
		}
		res := commit(t, db, *a.ArtifactID, blackduck, report)
		require.Len(t, res.ExternalChanges, 1)
		require.EqualValues(t, 1, res.Assessed.Pairs, "the finding was assessed again")
		assert.Zero(t, res.Assessed.Writebacks)
		unchanged(t, "the source said what was written")
	})

	t.Run("a person changes the state at the source", func(t *testing.T) {
		report := twoFindings()
		report.Results[0].Vulnerabilities[0].Assessment = &scan.SourceAssessment{
			Status: "IGNORED", Comment: "we do not care", UpdatedAt: db.Now(t),
		}
		res := commit(t, db, *a.ArtifactID, blackduck, report)
		require.Len(t, res.ExternalChanges, 1)
		assert.Equal(t, "IGNORED", res.ExternalChanges[0].Status)
		unchanged(t, "a person set another state at the source")
		// The difference is there to be seen: what is desired, what was written, and
		// what the source says now.
		kept := writebackOf(t, db, decided.ID)
		assert.Equal(t, "NOT_AFFECTED", kept.DesiredStatus)
		assert.Equal(t, "NOT_AFFECTED", kept.WrittenStatus)
		list := assessments(t, db, a.ID)
		assert.Equal(t, "IGNORED", list[len(list)-1].External.Status)
	})

	t.Run("the finding changes without the decision changing", func(t *testing.T) {
		res := commit(t, db, *a.ArtifactID, blackduck, reportOf(result("", vuln("openssl", "CVE-1", 7.5), vuln("zlib", "CVE-2", 5.0))))
		require.Equal(t, 1, res.Changed)
		unchanged(t, "another score")
	})

	t.Run("a decision about another usage and another finding", func(t *testing.T) {
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "LOW", func(in *store.NewRescoring) {
			in.Tenant, in.Selector = "team-a", map[string]any{"package_name": "zlib", "cve": "CVE-2"}
		})
		assert.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, findingOf(t, db, *a.ArtifactID, cve2).ID), "the policy maps LOW to nothing")
		assert.Equal(t, settled, desiredOf(t, db, decided.ID))
		assert.Empty(t, writebackTasks(t, db))
	})

	t.Run("the same decision again by another rescoring is another comment to write", func(t *testing.T) {
		again := rescore(t, db, scopeOf(img, triage.ScopeSingle), "NONE", byTenant("team-a", "still not reachable"))
		assert.Equal(t, desired{Status: "NOT_AFFECTED", Pending: true, Comment: "[ODG] rescoring " + again.ID + ": still not reachable"},
			desiredOf(t, db, decided.ID))
		assert.Len(t, writebackTasks(t, db), 1)
	})
	assert.Zero(t, db.Store.Retried())
}

// Which decisions are written to which source is part of the triage policy: another
// policy in force is another state to hold.
func Test_Integration_WritebackFollowsThePolicy(t *testing.T) {
	t.Parallel()
	db := newWritebackDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	a := upsertIn(t, db, "team-a", img)
	commit(t, db, *a.ArtifactID, blackduck, twoFindings())
	decided := findingOf(t, db, *a.ArtifactID, cve1)
	only := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
	comment := "[ODG] rescoring " + only.ID + ": not reachable"
	writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
	db.Exec(t, `DELETE FROM scan_tasks`)

	t.Run("another status for the decision", func(t *testing.T) {
		inForce(t, db, writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "MITIGATED"})))
		assert.Equal(t, desired{Status: "MITIGATED", Pending: true, Comment: comment}, desiredOf(t, db, decided.ID))
		kept := writebackOf(t, db, decided.ID)
		assert.Equal(t, "NOT_AFFECTED", kept.WrittenStatus, "what was written under the policy before")
		require.Len(t, writebackTasks(t, db), 1)
	})

	t.Run("a policy that writes nothing to the source", func(t *testing.T) {
		inForce(t, db, defaultPolicy(t))
		assert.Nil(t, writebackOf(t, db, decided.ID), "nothing is said about the source of the finding")
		pending, err := db.Store.PendingWritebacks(ctx, *a.ArtifactID, blackduck)
		require.NoError(t, err)
		assert.Empty(t, pending, "and nothing is written to it, whatever was pending")
		counts, err := db.Store.PendingWritebackCounts(ctx)
		require.NoError(t, err)
		assert.Empty(t, counts)

		// A worker that holds the task finds nothing to write and ends it.
		recorded := writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
		assert.Equal(t, store.RecordWritebacksResult{TaskEnded: true}, recorded)
		assert.Empty(t, writebackTasks(t, db))

		// Decisions change nothing about it either.
		_, _, err = db.Store.RevokeRescoring(ctx, only.ID, "", "tester")
		require.NoError(t, err)
		assert.Empty(t, writebackTasks(t, db))
		assert.True(t, storetest.Value[bool](t, db, `SELECT pending AND desired_status = 'MITIGATED' FROM source_writebacks WHERE finding_id = $1`, decided.ID),
			"the row keeps what it said under the policy that wrote to the source")
	})

	t.Run("a policy that writes to the source again", func(t *testing.T) {
		again := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable after all"))
		inForce(t, db, writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "MITIGATED"})))
		assert.Equal(t, desired{Status: "MITIGATED", Pending: true, Comment: "[ODG] rescoring " + again.ID + ": not reachable after all"},
			desiredOf(t, db, decided.ID), "the state is worked out under the policy in force")
		require.Len(t, writebackTasks(t, db), 1, "and queued to be written")
		counts, err := db.Store.PendingWritebackCounts(ctx)
		require.NoError(t, err)
		assert.Equal(t, []store.WritebackCount{{Scanner: blackduck, Pending: 1}}, counts)
	})

	t.Run("a state that stayed pending while no policy wrote to the source is queued when one does again", func(t *testing.T) {
		// The state is what the next policy asks for as well; its task was worked off
		// while the source was not written to.
		inForce(t, db, defaultPolicy(t))
		writtenBack(t, db, *a.ArtifactID, scan.AssessmentWritten)
		require.Empty(t, writebackTasks(t, db))
		unchanged := written(t, db, "source_writebacks")

		inForce(t, db, writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "MITIGATED"})))
		assert.Equal(t, unchanged, written(t, db, "source_writebacks"), "the state is what it was")
		assert.Len(t, writebackTasks(t, db), 1, "and is written now")
	})
	assert.Zero(t, db.Store.Retried())
}

// Decisions are written through a scanner only while that is switched on for it. What a
// source is to hold is kept either way.
func Test_Integration_ScannerWriteback(t *testing.T) {
	t.Parallel()

	t.Run("switched off, states are kept and nothing is queued; switched on, what is pending is", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		inForce(t, db, notAffected(t))
		enabled, err := db.Store.ScannerWriteback(ctx, blackduck)
		require.NoError(t, err)
		require.False(t, enabled, "nothing is recorded: off")
		assert.False(t, enableWriteback(t, db, blackduck, false), "recording what is recorded changes nothing")

		var artifactIDs []int64
		for n := 1; n <= 3; n++ {
			img := usage("1.0.0", "img-"+strconv.Itoa(n), n)
			ref := upsertIn(t, db, "team-a", img)
			commit(t, db, *ref.ArtifactID, blackduck, twoFindings())
			if n < 3 {
				rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
			}
			artifactIDs = append(artifactIDs, *ref.ArtifactID)
		}
		assert.Equal(t, "NOT_AFFECTED", desiredOf(t, db, findingOf(t, db, artifactIDs[0], cve1).ID).Status)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM source_writebacks WHERE pending`))
		assert.Empty(t, writebackTasks(t, db), "nothing is written through a scanner that is not switched on")

		assert.True(t, enableWriteback(t, db, blackduck, true))
		assert.False(t, enableWriteback(t, db, blackduck, true), "once")
		enabled, err = db.Store.ScannerWriteback(ctx, blackduck)
		require.NoError(t, err)
		assert.True(t, enabled)
		tasks := writebackTasks(t, db)
		require.Len(t, tasks, 2, "one task per artifact with a state to write")
		assert.Equal(t, []int64{*tasks[0].ArtifactID, *tasks[1].ArtifactID}, artifactIDs[:2])

		// One of them is being worked on when it is switched off again.
		db.Settle(t)
		running, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, running)
		assert.True(t, enableWriteback(t, db, blackduck, false))
		tasks = writebackTasks(t, db)
		require.Len(t, tasks, 1, "the tasks nobody works on are removed")
		assert.Equal(t, running.ID, tasks[0].ID)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM source_writebacks WHERE pending`), "the states stay as they are")

		// A decision while it is off queues nothing.
		rescore(t, db, scopeOf(usage("1.0.0", "img-3", 3), triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		assert.Len(t, writebackTasks(t, db), 1)
		assert.True(t, enableWriteback(t, db, blackduck, true))
		assert.Len(t, writebackTasks(t, db), 3)
		assert.Equal(t, store.TaskRunning, task(t, db, running.ID).State)
		assert.True(t, task(t, db, running.ID).Rerun, "the task that is running reads what is pending once more")
	})

	t.Run("another scanner is not written through", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		inForce(t, db, writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "NOT_AFFECTED"}),
			triage.WritebackSource{Source: "bdba", Statuses: map[string]string{"NONE": "not_affected"}}))
		enableWriteback(t, db, blackduck, true)
		img := usage("1.0.0", "img", 1)
		ref := upsertIn(t, db, "", img)
		commit(t, db, *ref.ArtifactID, blackduck, twoFindings())
		commit(t, db, *ref.ArtifactID, "bdba", twoFindings())
		commit(t, db, *ref.ArtifactID, trivy, twoFindings())
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE")

		assert.Equal(t, []string{"bdba|not_affected|true", "blackduck|NOT_AFFECTED|true"},
			lines(t, db, `SELECT source || '|' || desired_status || '|' || pending FROM source_writebacks WHERE desired_comment <> '' ORDER BY source`),
			"one rescoring decides the finding of every scanner; each source the policy writes to is to hold its own status")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM source_writebacks WHERE source = $1`, trivy), "a source the policy does not write to has no state")
		tasks := writebackTasks(t, db)
		require.Len(t, tasks, 1, "only the scanner that is switched on gets a task")
		assert.Equal(t, blackduck, tasks[0].Scanner)

		counts, err := db.Store.PendingWritebackCounts(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []store.WritebackCount{{Scanner: "bdba", Pending: 1}, {Scanner: blackduck, Pending: 1}}, counts)
	})

	t.Run("several processes record the same at once: one of them changed it", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		inForce(t, db, notAffected(t))
		for round := range 20 {
			enable := round%2 == 0
			changes := make([]bool, 6)
			fns := make([]func() error, len(changes))
			for i := range fns {
				fns[i] = func() error {
					var err error
					changes[i], err = db.Store.SetScannerWriteback(t.Context(), blackduck, enable)
					return err
				}
			}
			require.NoError(t, race(fns...))
			n := 0
			for _, changed := range changes {
				if changed {
					n++
				}
			}
			require.Equal(t, 1, n, "round %d", round)
		}
	})
}

// Without a policy that writes decisions back nothing of it exists: no state is kept
// and no statement is run for it.
func Test_Integration_WritebackNotInEffect(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	enableWriteback(t, db, blackduck, true)
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "", img)
	res := commit(t, db, *ref.ArtifactID, blackduck, twoFindings())
	rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE")
	assert.Zero(t, res.Assessed.Writebacks)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM source_writebacks`))
	assert.Empty(t, writebackTasks(t, db))
	assert.Nil(t, writebackOf(t, db, findingOf(t, db, *ref.ArtifactID, cve1).ID))
	pending, err := db.Store.PendingWritebacks(t.Context(), *ref.ArtifactID, blackduck)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// The write-back lane of a scanner: its tasks are beside the scans of the scanner, never
// in their way, and counted with none of them.
func Test_Integration_WritebackLane(t *testing.T) {
	t.Parallel()
	db := newWritebackDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	selected(t, db, "team-a.app", "team-a", ref.ID)
	artifactID := *ref.ArtifactID
	commit(t, db, artifactID, blackduck, twoFindings())
	rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
	queued := writebackTasks(t, db)
	require.Len(t, queued, 1)
	writeback := queued[0]

	_, err := db.Store.Enqueue(ctx, store.NewTask{Kind: store.TaskWriteback, Scanner: blackduck, ArtifactID: artifactID, Priority: store.PriorityHigh})
	require.ErrorContains(t, err, "the store enqueues it itself")

	t.Run("a scan of the same scanner and artifact is another task", func(t *testing.T) {
		match := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: blackduck, ArtifactID: artifactID, Cause: store.CauseResync})
		assert.NotEqual(t, writeback.ID, match.ID)
		assert.Equal(t, store.TaskMatch, match.Kind)
		content := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: blackduck, ArtifactID: artifactID, Cause: store.CauseExpansion})
		assert.Equal(t, match.ID, content.ID, "the scan task is merged with scan tasks only")
		assert.Equal(t, store.TaskWriteback, task(t, db, writeback.ID).Kind)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("each lane is claimed by itself", func(t *testing.T) {
		db.Settle(t)
		scan, err := db.Store.Claim(ctx, blackduck, "scanner", lease, false)
		require.NoError(t, err)
		require.NotNil(t, scan)
		assert.Equal(t, store.TaskContent, scan.Kind)
		for _, oldestFirst := range []bool{false, true} {
			none, err := db.Store.Claim(ctx, blackduck, "scanner", lease, oldestFirst)
			require.NoError(t, err)
			assert.Nil(t, none, "a worker that scans is never handed a write-back")
		}

		claimed, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, writeback.ID, claimed.ID)
		assert.Equal(t, store.TaskRunning, claimed.State)
		assert.Equal(t, 1, claimed.Attempts)
		assert.Equal(t, digest(1), claimed.Digest)
		none, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		assert.Nil(t, none)
		none, err = db.Store.ClaimWriteback(ctx, trivy, "writer", lease)
		require.NoError(t, err)
		assert.Nil(t, none, "the lane of another scanner")

		require.NoError(t, db.Store.Heartbeat(ctx, claimed.ID, "writer", lease))
		require.NoError(t, db.Store.Release(ctx, scan.ID, "scanner", 0, false, ""))
	})

	t.Run("it counts with no scan", func(t *testing.T) {
		remaining, err := db.Store.WaveRemaining(ctx, blackduck, db.Now(t).Add(time.Hour))
		require.NoError(t, err)
		assert.EqualValues(t, 1, remaining, "a wave waits for scans only")

		summary, err := db.Store.PolicySummary(ctx, "team-a.app")
		require.NoError(t, err)
		require.Len(t, summary.Usages, 1)
		assert.Equal(t, 1, summary.Usages[0].TasksPending, "the scan task")
		assert.Zero(t, summary.Usages[0].TasksRunning, "the write-back task, which is running, is no task of the resource")

		report, err := db.Store.GetPolicyResource(ctx, "team-a.app", ref.ID, store.AllTenants())
		require.NoError(t, err)
		require.Len(t, report.Tasks, 1)
		assert.Equal(t, store.TaskContent, report.Tasks[0].Kind)

		// It is a task of the scanner and of its lane all the same.
		counts, err := db.Store.CountByState(ctx)
		require.NoError(t, err)
		assert.Contains(t, counts, store.TaskCount{Kind: store.TaskWriteback, Scanner: blackduck, State: store.TaskRunning, Count: 1})

		woken, err := db.Store.WakeTasks(ctx, artifactID, []string{blackduck})
		require.NoError(t, err)
		assert.Zero(t, woken)
	})

	t.Run("a state that becomes pending while the task runs makes it run once more", func(t *testing.T) {
		rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", func(in *store.NewRescoring) {
			in.Tenant, in.Selector = "team-a", map[string]any{"package_name": "zlib", "cve": "CVE-2"}
		})
		running := task(t, db, writeback.ID)
		assert.Equal(t, store.TaskRunning, running.State)
		assert.True(t, running.Rerun)

		recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
			ArtifactID: artifactID, Scanner: blackduck, Task: &store.TaskLease{ID: writeback.ID, Owner: "writer"},
		})
		require.NoError(t, err)
		assert.True(t, recorded.TaskEnded)
		again := task(t, db, writeback.ID)
		assert.Equal(t, store.TaskPending, again.State)
		assert.Equal(t, store.TaskWriteback, again.Kind, "it stays what it is")
		assert.False(t, again.Rerun)
	})

	t.Run("a task that waits out a delay is due at once when a state becomes pending, with its attempts counted", func(t *testing.T) {
		// Two attempts fail, as the attempts of a worker that could not write do: each
		// goes back to the queue with an hour to wait, and stays counted.
		const maxAttempts = 3
		var closer *store.Rescoring
		for attempt := 1; attempt < maxAttempts; attempt++ {
			db.Settle(t)
			claimed, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
			require.NoError(t, err)
			require.NotNil(t, claimed, "attempt %d", attempt)
			require.Equal(t, attempt, claimed.Attempts)
			require.NoError(t, db.Store.Release(ctx, claimed.ID, "writer", time.Hour, true, "the source did not take it"))
			none, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
			require.NoError(t, err)
			require.Nil(t, none, "the task waits out its delay")

			// A decision by another rescoring, and that one taken back again, are each
			// another comment to write.
			if attempt == 1 {
				closer = rescore(t, db, scopeOf(img, triage.ScopeSingle), "NONE", byTenant("team-a", "not reachable in this version"))
			} else {
				_, revoked, err := db.Store.RevokeRescoring(ctx, closer.ID, "", "tester")
				require.NoError(t, err)
				require.True(t, revoked)
			}
			waiting := task(t, db, writeback.ID)
			assert.Equal(t, store.TaskPending, waiting.State)
			assert.Equal(t, attempt, waiting.Attempts, "the attempt stays counted")
			assert.Equal(t, "the source did not take it", waiting.LastError)
			assert.True(t, waiting.NotBefore.Before(db.Now(t).Add(time.Minute)), "it is due at once, and not in an hour")
		}

		// The last attempt: a worker that fails again ends the task as failed, however
		// often the states changed meanwhile.
		db.Settle(t)
		last, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, last)
		assert.Equal(t, maxAttempts, last.Attempts, "the attempts bound the retries")
		require.NoError(t, db.Store.Release(ctx, last.ID, "writer", 0, true, ""))

		// A state that becomes pending leaves a task that is due as it is.
		db.Settle(t)
		before := task(t, db, writeback.ID)
		rescore(t, db, scopeOf(img, triage.ScopeSingle), "NONE", func(in *store.NewRescoring) {
			in.Tenant, in.Selector, in.Comment = "team-a", map[string]any{"package_name": "zlib", "cve": "CVE-2"}, "not used in this version"
		})
		assert.Equal(t, before, task(t, db, writeback.ID))
	})

	t.Run("it fails, is retried and deleted like every task", func(t *testing.T) {
		db.Settle(t)
		claimed, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.NoError(t, db.Store.Fail(ctx, claimed.ID, "writer", "the source is gone"))
		assert.Equal(t, store.TaskFailed, task(t, db, claimed.ID).State)
		none, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		assert.Nil(t, none)

		// A state that changes revives it.
		rescore(t, db, scopeOf(img, triage.ScopeSingle), "NONE", byTenant("team-a", "really not reachable"))
		revived := task(t, db, claimed.ID)
		assert.Equal(t, store.TaskPending, revived.State)
		assert.Zero(t, revived.Attempts)
		assert.Empty(t, revived.LastError)

		deleted, err := db.Store.DeleteTasks(ctx, []int64{claimed.ID})
		require.NoError(t, err)
		assert.EqualValues(t, 1, deleted)
	})
	assert.Zero(t, db.Store.Retried())
}

// A write-back task that failed for good stays in the queue as failed while what it
// could not write is still to be written. When the states of its artifact go back to
// what the source holds, nothing would ever revive it: the transaction that changes the
// last of them removes it.
func Test_Integration_WritebackTaskThatFailedForNothingLeftToWrite(t *testing.T) {
	t.Parallel()
	db := newWritebackDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	selected(t, db, "team-a.app", "team-a", ref.ID)
	artifactID := *ref.ArtifactID
	commit(t, db, artifactID, blackduck, twoFindings())
	first, second := findingOf(t, db, artifactID, cve1), findingOf(t, db, artifactID, cve2)
	zlib := func(in *store.NewRescoring) {
		in.Tenant, in.Selector = "team-a", map[string]any{"package_name": "zlib", "cve": "CVE-2"}
	}
	// failed fails the write-back task of the artifact for good, as the worker does
	// whose last attempt to write did not succeed.
	failed := func(t *testing.T) int64 {
		t.Helper()
		db.Settle(t)
		claimed, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, claimed, "no write-back task to claim")
		require.NoError(t, db.Store.Fail(ctx, claimed.ID, "writer", "the source refuses"))
		require.Equal(t, store.TaskFailed, task(t, db, claimed.ID).State)
		return claimed.ID
	}
	revoke := func(t *testing.T, rescoring *store.Rescoring) {
		t.Helper()
		_, revoked, err := db.Store.RevokeRescoring(ctx, rescoring.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
	}

	t.Run("decisions nothing was written of are taken back: the task goes with the last of them", func(t *testing.T) {
		one := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		two := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", zlib)
		id := failed(t)

		revoke(t, one)
		require.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, first.ID), "nothing was written for the finding: it is not set back")
		require.True(t, desiredOf(t, db, second.ID).Pending)
		left := task(t, db, id)
		assert.Equal(t, store.TaskFailed, left.State, "the other state is still to be written: the task stays failed")
		assert.Equal(t, "the source refuses", left.LastError)

		revoke(t, two)
		require.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, second.ID))
		assert.Empty(t, writebackTasks(t, db), "nothing is left to write: the task that failed is gone")
		_, err := db.Store.GetTask(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("a state goes back to what was written", func(t *testing.T) {
		decided := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		require.Equal(t, 1, writtenBack(t, db, artifactID, scan.AssessmentWritten).Written)
		revoke(t, decided)
		require.Equal(t, 1, writtenBack(t, db, artifactID, scan.AssessmentWritten).Written, "the decision that was taken back is written as well")
		require.Equal(t, "NEW", writebackOf(t, db, first.ID).WrittenStatus)

		again := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "still not reachable"))
		require.True(t, desiredOf(t, db, first.ID).Pending)
		id := failed(t)
		revoke(t, again)
		require.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, first.ID), "what the source holds already")
		assert.Empty(t, writebackTasks(t, db))
		_, err := db.Store.GetTask(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("a task that has not failed is left to find out itself", func(t *testing.T) {
		// A task that waits for its next attempt.
		decided := rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		db.Settle(t)
		waiting, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, waiting)
		require.NoError(t, db.Store.Release(ctx, waiting.ID, "writer", time.Hour, true, "the source did not take it"))
		revoke(t, decided)
		left := task(t, db, waiting.ID)
		assert.Equal(t, store.TaskPending, left.State)
		assert.Equal(t, 1, left.Attempts)
		assert.True(t, left.NotBefore.After(db.Now(t).Add(30*time.Minute)), "nothing is to be written: nothing makes it due")

		// When it runs, it finds nothing to write and ends.
		db.Exec(t, `UPDATE scan_tasks SET not_before = now() - interval '1 minute' WHERE id = $1`, waiting.ID)
		db.Settle(t)
		running, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, running)
		pending, err := db.Store.PendingWritebacks(ctx, artifactID, blackduck)
		require.NoError(t, err)
		require.Empty(t, pending)

		// A task that is running, likewise: the state goes back while it runs.
		decided = rescore(t, db, scopeOf(img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		revoke(t, decided)
		assert.Equal(t, store.TaskRunning, task(t, db, running.ID).State)
		recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
			ArtifactID: artifactID, Scanner: blackduck, Task: &store.TaskLease{ID: running.ID, Owner: "writer"},
		})
		require.NoError(t, err)
		assert.True(t, recorded.TaskEnded)
		// The decision made it run once more; that run finds nothing either.
		db.Settle(t)
		if once, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease); assert.NoError(t, err) && once != nil {
			recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
				ArtifactID: artifactID, Scanner: blackduck, Task: &store.TaskLease{ID: once.ID, Owner: "writer"},
			})
			require.NoError(t, err)
			assert.True(t, recorded.TaskEnded)
		}
		assert.Empty(t, writebackTasks(t, db))
	})
	assert.Zero(t, db.Store.Retried())
}

// What a worker of the write-back lane does with the store: read what is pending,
// record what became of it.
func Test_Integration_RecordWritebacks(t *testing.T) {
	t.Parallel()

	type fixture struct {
		db         *storetest.DB
		img        scan.Resource
		artifactID int64
		decided    *store.Finding
		rescoring  *store.Rescoring
		task       *store.Task
		pending    []store.PendingWriteback
	}
	// setup leaves one state pending, NOT_AFFECTED for CVE-1, with its task claimed.
	setup := func(t *testing.T) fixture {
		t.Helper()
		f := fixture{db: newWritebackDB(t), img: usage("1.0.0", "img", 1)}
		ref := upsertIn(t, f.db, "team-a", f.img)
		selected(t, f.db, "team-a.app", "team-a", ref.ID)
		f.artifactID = *ref.ArtifactID
		commit(t, f.db, f.artifactID, blackduck, twoFindings())
		f.decided = findingOf(t, f.db, f.artifactID, cve1)
		f.rescoring = rescore(t, f.db, scopeOf(f.img, triage.ScopeArtefact), "NONE", byTenant("team-a", "not reachable"))
		f.db.Settle(t)
		var err error
		f.task, err = f.db.Store.ClaimWriteback(t.Context(), blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, f.task)
		f.pending, err = f.db.Store.PendingWritebacks(t.Context(), f.artifactID, blackduck)
		require.NoError(t, err)
		require.Len(t, f.pending, 1)
		return f
	}
	record := func(t *testing.T, f fixture, outcome scan.AssessmentOutcome, message string) store.RecordWritebacksResult {
		t.Helper()
		p := f.pending[0]
		recorded, err := f.db.Store.RecordWritebacks(t.Context(), store.RecordWritebacksParams{
			ArtifactID: f.artifactID, Scanner: blackduck, Task: &store.TaskLease{ID: f.task.ID, Owner: "writer"}, Actor: "scanner/" + blackduck,
			Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
			Outcomes:    []store.WritebackOutcome{{FindingID: p.FindingID, Status: p.Status, Comment: p.Comment, Outcome: outcome, Message: message}},
		})
		require.NoError(t, err)
		return recorded
	}

	t.Run("what is pending is what the scanner is sent", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		p := f.pending[0]
		assert.Equal(t, f.decided.ID, p.FindingID)
		assert.Equal(t, scan.FindingTypeVulnerability, p.Type)
		assert.Equal(t, cve1, p.Key)
		assert.Equal(t, "NOT_AFFECTED", p.Status)
		assert.Equal(t, "[ODG] rescoring "+f.rescoring.ID+": not reachable", p.Comment)
		assert.Zero(t, p.Attempts)
		var data map[string]any
		require.NoError(t, json.Unmarshal(p.Data, &data))
		assert.Equal(t, "openssl", data["package_name"], "the data the scanner finds the finding by")
		assert.Equal(t, "1.0.0", data["package_version"])
		assert.Equal(t, "CVE-1", data["cve"])
		assert.Equal(t, scan.AssessmentDecision{Type: p.Type, Data: p.Data, Status: p.Status, Comment: p.Comment}, p.Decision())

		other, err := f.db.Store.PendingWritebacks(t.Context(), f.artifactID, trivy)
		require.NoError(t, err)
		assert.Empty(t, other, "nothing is pending for a scanner the policy does not write through")
	})

	t.Run("written: recorded, told, and the artifact is read again", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		clean(t, f.db)
		recorded := record(t, f, scan.AssessmentWritten, "")
		assert.Equal(t, store.RecordWritebacksResult{Written: 1, Reread: true, TaskEnded: true}, recorded)

		kept := writebackOf(t, f.db, f.decided.ID)
		assert.False(t, kept.Pending)
		assert.Equal(t, "NOT_AFFECTED", kept.WrittenStatus)
		assert.Equal(t, kept.DesiredComment, kept.WrittenComment)
		require.NotNil(t, kept.WrittenAt)
		assert.Equal(t, scan.AssessmentWritten, kept.Result)
		assert.Empty(t, kept.LastError)

		assert.Empty(t, writebackTasks(t, f.db), "the task is done")
		reread, _, err := f.db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants(), Scanner: blackduck}, store.Page{})
		require.NoError(t, err)
		require.Len(t, reread, 1)
		assert.Equal(t, store.TaskMatch, reread[0].Kind)
		assert.Equal(t, store.CauseWriteback, reread[0].Cause)
		assert.Equal(t, store.PriorityMedium, reread[0].Priority)
		assert.Equal(t, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", reread[0].Traceparent)
		assert.Equal(t, []string{"team-a.app"}, dirty(t, f.db), "a scan is pending for the resources of the policy")

		events, _, err := f.db.Store.ListEvents(t.Context(), store.EventFilter{Visible: store.OnlyTenants("team-a"), Kinds: []string{store.EventSourceWritebackWritten}}, store.Page{})
		require.NoError(t, err)
		require.Len(t, events, 1, "the tenants that use the artifact see what was written to its source")
		assert.Equal(t, "scanner/"+blackduck, events[0].Actor)
		assert.Equal(t, f.artifactID, *events[0].ArtifactID)
		assert.Equal(t, f.decided.ID, *events[0].FindingID)
		assert.Nil(t, events[0].ResourceID)
		assert.JSONEq(t, `{"source":"blackduck","status":"NOT_AFFECTED","comment":"[ODG] rescoring `+f.rescoring.ID+`: not reachable","previous_status":null}`,
			string(events[0].Data))
		hidden, _, err := f.db.Store.ListEvents(t.Context(), store.EventFilter{Visible: store.OnlyTenants("team-b"), Kinds: []string{store.EventSourceWritebackWritten}}, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, hidden)

		// The decision is taken back: that is written as well, and says what was there.
		_, _, err = f.db.Store.RevokeRescoring(t.Context(), f.rescoring.ID, "", "tester")
		require.NoError(t, err)
		back := writtenBack(t, f.db, f.artifactID, scan.AssessmentWritten)
		assert.Equal(t, 1, back.Written)
		kept = writebackOf(t, f.db, f.decided.ID)
		assert.Equal(t, "NEW", kept.WrittenStatus)
		assert.Empty(t, kept.WrittenComment)
		assert.Equal(t, "NOT_AFFECTED", storetest.Value[string](t, f.db,
			`SELECT data->>'previous_status' FROM events WHERE kind = $1 ORDER BY id DESC LIMIT 1`, store.EventSourceWritebackWritten))
	})

	t.Run("unchanged: the source held it already, nothing is read again", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		recorded := record(t, f, scan.AssessmentUnchanged, "")
		assert.Equal(t, store.RecordWritebacksResult{Unchanged: 1, TaskEnded: true}, recorded)
		kept := writebackOf(t, f.db, f.decided.ID)
		assert.False(t, kept.Pending)
		assert.Equal(t, "NOT_AFFECTED", kept.WrittenStatus, "it is what the source holds from here")
		assert.NotNil(t, kept.WrittenAt)
		assert.Equal(t, scan.AssessmentUnchanged, kept.Result)
		assert.Zero(t, count(t, f.db, `SELECT count(*) FROM scan_tasks`))
		assert.Zero(t, count(t, f.db, `SELECT count(*) FROM events WHERE kind = $1`, store.EventSourceWritebackWritten))
	})

	t.Run("not found: recorded and not tried again until the state changes", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		recorded := record(t, f, scan.AssessmentNotFound, "black duck has no such vulnerability for the version")
		assert.Equal(t, store.RecordWritebacksResult{NotFound: 1, TaskEnded: true}, recorded)
		kept := writebackOf(t, f.db, f.decided.ID)
		assert.False(t, kept.Pending, "final for this state")
		assert.Equal(t, scan.AssessmentNotFound, kept.Result)
		assert.Equal(t, "black duck has no such vulnerability for the version", kept.LastError)
		assert.Empty(t, kept.WrittenStatus)
		assert.Nil(t, kept.WrittenAt, "nothing was written")
		assert.Empty(t, writebackTasks(t, f.db))

		// Assessed again without the state changing: still not tried.
		commit(t, f.db, f.artifactID, blackduck, reportOf(result("", vuln("openssl", "CVE-1", 7.5), vuln("zlib", "CVE-2", 5.0))))
		assert.False(t, writebackOf(t, f.db, f.decided.ID).Pending)
		assert.Empty(t, writebackTasks(t, f.db))

		// Another state is another try.
		again := rescore(t, f.db, scopeOf(f.img, triage.ScopeSingle), "NONE", byTenant("team-a", "really"))
		kept = writebackOf(t, f.db, f.decided.ID)
		assert.True(t, kept.Pending)
		assert.Empty(t, kept.Result)
		assert.Empty(t, kept.LastError)
		assert.Contains(t, kept.DesiredComment, again.ID)
		assert.Len(t, writebackTasks(t, f.db), 1)
	})

	t.Run("failed: it stays pending and the task stays with the worker", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		recorded := record(t, f, scan.AssessmentFailed, "black duck answered 500")
		assert.Equal(t, store.RecordWritebacksResult{Failed: 1}, recorded)
		kept := writebackOf(t, f.db, f.decided.ID)
		assert.True(t, kept.Pending)
		assert.Equal(t, scan.AssessmentFailed, kept.Result)
		assert.Equal(t, 1, kept.Attempts)
		assert.Equal(t, "black duck answered 500", kept.LastError)
		assert.Equal(t, store.TaskRunning, task(t, f.db, f.task.ID).State)

		// The worker gives the task back with the delay of the queue; the next attempt
		// sees how often it failed.
		require.NoError(t, f.db.Store.Release(t.Context(), f.task.ID, "writer", 0, true, "1 of 1 failed"))
		f.db.Settle(t)
		next, err := f.db.Store.ClaimWriteback(t.Context(), blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, next)
		assert.Equal(t, 2, next.Attempts)
		pending, err := f.db.Store.PendingWritebacks(t.Context(), f.artifactID, blackduck)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, 1, pending[0].Attempts)

		recorded = record(t, f, scan.AssessmentWritten, "")
		assert.Equal(t, 1, recorded.Written)
		assert.True(t, recorded.TaskEnded)
		kept = writebackOf(t, f.db, f.decided.ID)
		assert.Zero(t, kept.Attempts)
		assert.Empty(t, kept.LastError)
	})

	t.Run("the state changed while it was being written", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		_, _, err := f.db.Store.RevokeRescoring(t.Context(), f.rescoring.ID, "", "tester")
		require.NoError(t, err)
		require.Equal(t, desired{Status: "NEW"}, desiredOf(t, f.db, f.decided.ID), "nothing was written yet: nothing to take back")
		require.False(t, task(t, f.db, f.task.ID).Rerun, "and nothing more to do for the task")

		recorded := record(t, f, scan.AssessmentWritten, "")
		assert.Equal(t, 1, recorded.Written)
		kept := writebackOf(t, f.db, f.decided.ID)
		assert.Equal(t, "NOT_AFFECTED", kept.WrittenStatus, "what was written was written")
		assert.Equal(t, "NEW", kept.DesiredStatus)
		assert.True(t, kept.Pending, "and is not what is desired any more: it is to be taken back")
		assert.True(t, recorded.TaskEnded)
		again := task(t, f.db, f.task.ID)
		assert.Equal(t, store.TaskPending, again.State, "by the next run of the task")
		assert.Equal(t, store.TaskWriteback, again.Kind)
	})

	t.Run("a worker that lost its task still records what it wrote", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		f.db.Exec(t, `UPDATE scan_tasks SET state = 'pending', lease_owner = NULL, lease_expires_at = NULL WHERE id = $1`, f.task.ID)
		recorded := record(t, f, scan.AssessmentWritten, "")
		assert.Equal(t, store.RecordWritebacksResult{Written: 1, Reread: true}, recorded)
		assert.False(t, writebackOf(t, f.db, f.decided.ID).Pending)
		assert.Equal(t, store.TaskPending, task(t, f.db, f.task.ID).State, "the task is whoever claims it next's")
	})

	t.Run("outcomes of other findings and other artifacts are not recorded", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		other := upsertIn(t, f.db, "team-a", usage("1.0.0", "other", 2))
		commit(t, f.db, *other.ArtifactID, blackduck, twoFindings())
		foreign := findingOf(t, f.db, *other.ArtifactID, cve1)
		kept := written(t, f.db, "source_writebacks")
		recorded, err := f.db.Store.RecordWritebacks(t.Context(), store.RecordWritebacksParams{
			ArtifactID: f.artifactID, Scanner: blackduck,
			Outcomes: []store.WritebackOutcome{
				{FindingID: foreign.ID, Status: "NOT_AFFECTED", Outcome: scan.AssessmentWritten},
				{FindingID: 987654, Status: "NOT_AFFECTED", Outcome: scan.AssessmentWritten},
			},
		})
		require.NoError(t, err)
		assert.Zero(t, recorded)
		assert.Equal(t, kept, written(t, f.db, "source_writebacks"))

		_, err = f.db.Store.RecordWritebacks(t.Context(), store.RecordWritebacksParams{
			ArtifactID: f.artifactID, Scanner: blackduck, Outcomes: []store.WritebackOutcome{{FindingID: f.decided.ID, Outcome: "skipped"}},
		})
		require.ErrorContains(t, err, `unknown outcome "skipped"`)
	})

	t.Run("an artifact the scanner never scanned is not read again", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		f.db.Exec(t, `UPDATE artifact_scans SET last_succeeded_at = NULL`)
		recorded := record(t, f, scan.AssessmentWritten, "")
		assert.Equal(t, store.RecordWritebacksResult{Written: 1, TaskEnded: true}, recorded)
		assert.Zero(t, count(t, f.db, `SELECT count(*) FROM scan_tasks`))
	})
}

// What a scanner declares about writing back is kept with its declaration, for the
// processes it has not answered.
func Test_Integration_ScannerDeclaresWriteback(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	declared := scan.Capabilities{Version: "2026.1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, TargetKinds: []scan.TargetKind{scan.TargetKindSBOM}}

	news, err := db.Store.RecordScannerDeclaration(ctx, blackduck, declared)
	require.NoError(t, err)
	require.True(t, news)
	plain := storetest.Value[string](t, db, `SELECT (value->'declared')::text FROM settings WHERE key = 'scanner/blackduck'`)
	assert.NotContains(t, plain, "writeback", "the record of a scanner that writes nothing back is what it always was")

	declared.Writeback = true
	news, err = db.Store.RecordScannerDeclaration(ctx, blackduck, declared)
	require.NoError(t, err)
	assert.False(t, news, "that a scanner writes back changes nothing about which scans are needed")
	state, err := db.Store.GetScannerState(ctx, blackduck)
	require.NoError(t, err)
	require.NotNil(t, state.Declared)
	assert.True(t, state.Declared.Writeback)
	recalled, _, err := db.Store.ScannerDeclarations(ctx, []string{blackduck, trivy})
	require.NoError(t, err)
	assert.True(t, recalled[blackduck].Writeback)

	declared.Writeback = false
	_, err = db.Store.RecordScannerDeclaration(ctx, blackduck, declared)
	require.NoError(t, err)
	recalled, _, err = db.Store.ScannerDeclarations(ctx, []string{blackduck})
	require.NoError(t, err)
	assert.False(t, recalled[blackduck].Writeback)
	assert.Equal(t, plain, storetest.Value[string](t, db, `SELECT (value->'declared')::text FROM settings WHERE key = 'scanner/blackduck'`))

	enabled, err := db.Store.ScannerWriteback(ctx, blackduck)
	require.NoError(t, err)
	assert.False(t, enabled, "what a scanner declares does not switch write-back on")
}

// usagesOfFindings reads, for every finding of the given sources, what is kept as the
// state its source is to hold and what the usages of its artifact say, written
// independently of the statements of the store: one line per finding.
const usagesOfFindings = `
SELECT f.id, f.datasource, w.finding_id IS NOT NULL, COALESCE(w.desired_status, ''), COALESCE(w.desired_comment, ''),
       COALESCE(w.pending, false), w.written_at IS NOT NULL, COALESCE(w.written_status, ''), COALESCE(w.written_comment, ''), COALESCE(w.result, ''),
       COALESCE((
           SELECT json_agg(json_build_object(
               'severity', COALESCE(a.effective_severity, ''), 'rescoring', COALESCE(a.rescoring_id::text, ''), 'comment', COALESCE(rs.comment, '')))
           FROM resources r
           LEFT JOIN assessments a ON a.resource_id = r.id AND a.finding_id = f.id AND a.state = 'open'
           LEFT JOIN rescorings rs ON rs.id = a.rescoring_id
           WHERE r.artifact_id = f.artifact_id), '[]')::text
FROM findings f LEFT JOIN source_writebacks w ON w.finding_id = f.id
WHERE f.datasource = ANY($1::text[])
ORDER BY f.id`

// requireWritebacks fails the test unless what the store keeps as the states sources are
// to hold is exactly what the triage policy makes of the assessments as they are, every
// state says rightly whether it is to be written, and whatever is to be written through
// a scanner that is switched on has its task.
func requireWritebacks(t *testing.T, db *storetest.DB, policy triage.Policy, after string) {
	t.Helper()
	sources := make([]string, len(policy.Writeback))
	for i, source := range policy.Writeback {
		sources[i] = source.Source
	}
	rows, err := db.Pool.Query(t.Context(), usagesOfFindings, sources)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var (
			findingID                                                                  int64
			source, status, comment, writtenStatus, writtenComment, result, usagesJSON string
			kept, pending, everWritten                                                 bool
		)
		require.NoError(t, rows.Scan(&findingID, &source, &kept, &status, &comment, &pending, &everWritten, &writtenStatus, &writtenComment, &result, &usagesJSON))
		var usages []struct {
			Severity  string `json:"severity"`
			Rescoring string `json:"rescoring"`
			Comment   string `json:"comment"`
		}
		require.NoError(t, json.Unmarshal([]byte(usagesJSON), &usages))
		said := make([]triage.WritebackUsage, len(usages))
		for i, u := range usages {
			said[i] = triage.WritebackUsage{EffectiveSeverity: u.Severity, RescoringID: u.Rescoring, RescoringComment: u.Comment}
		}
		want, ok := policy.WritebackFor(source, said)
		require.True(t, ok)
		entry, _ := policy.WritebackSourceFor(source)
		if !kept {
			// A finding nobody ever looked at under a policy that writes to its source:
			// nothing is decided about it.
			require.Equal(t, triage.WritebackState{Status: entry.Open}, want, "after %s: nothing is kept for finding %d", after, findingID)
			continue
		}
		require.Equal(t, want.Status+"|"+want.Comment, status+"|"+comment, "after %s: finding %d with the usages %s", after, findingID, usagesJSON)
		switch {
		case pending && everWritten:
			require.NotEqual(t, writtenStatus+"|"+writtenComment, status+"|"+comment, "after %s: finding %d is pending though it is written", after, findingID)
		case pending:
			require.NotEqual(t, entry.Open, status, "after %s: finding %d is to be set back though nothing was written for it", after, findingID)
		case everWritten:
			require.True(t, result == string(scan.AssessmentNotFound) || writtenStatus+"|"+writtenComment == status+"|"+comment,
				"after %s: finding %d is not pending though %q is written and %q desired", after, findingID, writtenStatus, status)
		default:
			require.True(t, result == string(scan.AssessmentNotFound) || status == entry.Open,
				"after %s: finding %d is not pending though %q was never written", after, findingID, status)
		}
	}
	require.NoError(t, rows.Err())

	require.Zero(t, count(t, db, `
		SELECT count(*) FROM source_writebacks w
		WHERE w.pending AND w.source = ANY($1::text[])
		  AND COALESCE((SELECT (s.value->>'enabled')::boolean FROM settings s WHERE s.key = 'writeback/' || w.source), false)
		  AND NOT EXISTS (SELECT 1 FROM scan_tasks t WHERE t.kind = 'writeback' AND t.scanner = w.source AND t.artifact_id = w.artifact_id)`, sources),
		"after %s: a state is to be written and has no task", after)
	require.Zero(t, count(t, db, `SELECT count(*) FROM (
			SELECT 1 FROM scan_tasks WHERE artifact_id IS NOT NULL GROUP BY scanner, artifact_id, kind = 'writeback' HAVING count(*) > 1) twice`),
		"after %s: more than one task of a lane for a scanner and an artifact", after)
}

// The states sources are to hold are kept wherever assessments are written. Whatever
// happens, in whatever order, they say exactly what the triage policy in force makes of
// the assessments of every usage: reports of two scanners with states of their own,
// rescorings of every scope and tenant that are created and revoked, findings that are
// resolved, usages that move to another artifact or lose their link, triage policies
// that map decisions differently or not at all, write-back that is switched off and on,
// and workers that write what is pending with every outcome. The sequences are made up
// from numbers that are the same in every run.
func Test_Integration_WritebacksFollowAssessments(t *testing.T) {
	t.Parallel()
	const (
		steps     = 160
		artifacts = 4
	)
	packages := [...][2]string{{"openssl", "CVE-1"}, {"zlib", "CVE-2"}, {"musl", "CVE-3"}}
	// Decisions that hold for every usage are what there is to write: most rescorings
	// are wide ones to the categorisation the policies map.
	severities := [...]string{"NONE", "NONE", "NONE", "LOW", "MEDIUM"}
	scopes := [...]triage.Scope{triage.ScopeGlobal, triage.ScopeGlobal, triage.ScopeComponent, triage.ScopeArtefact, triage.ScopeSingle}
	scanners := [...]string{blackduck, "bdba", trivy}
	outcomes := [...]scan.AssessmentOutcome{scan.AssessmentWritten, scan.AssessmentWritten, scan.AssessmentUnchanged, scan.AssessmentNotFound, scan.AssessmentFailed}
	bdba := func(statuses map[string]string) triage.WritebackSource {
		return triage.WritebackSource{Source: "bdba", Statuses: statuses}
	}

	for _, start := range []dice{11, 12, 13} {
		t.Run("sequence "+strconv.FormatUint(uint64(start), 10), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := start
			db := storetest.New(t)
			// Policies that write to both sources, map differently, and to one source only.
			policies := []triage.Policy{
				writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "NOT_AFFECTED"}), bdba(map[string]string{"NONE": "not_affected", "LOW": "not_affected"})),
				writebackPolicy(t, toBlackDuck(map[string]string{"NONE": "MITIGATED", "LOW": "IGNORED"}), bdba(map[string]string{"NONE": "not_affected"})),
				writebackPolicy(t, bdba(map[string]string{"NONE": "not_affected", "LOW": "accepted"})),
			}
			active := policies[0]
			inForce(t, db, active)
			enableWriteback(t, db, blackduck, true)
			enableWriteback(t, db, "bdba", true)

			// Three resources, each used by two tenants, and one used by one.
			var (
				usages  []scan.Resource
				tenants []string
			)
			for i := range 7 {
				usages = append(usages, usage("1.0.0", "img-"+strconv.Itoa(i/2), 1+d.roll(artifacts)))
				tenants = append(tenants, []string{"team-a", "team-b"}[i%2])
			}
			for i := range usages {
				if i%2 == 1 {
					usages[i].Digest = usages[i-1].Digest
				}
				upsertIn(t, db, tenants[i], usages[i])
			}
			artifactIDs := make([]int64, artifacts)
			for n := range artifactIDs {
				artifactIDs[n] = storetest.Value[int64](t, db,
					`INSERT INTO artifacts (digest) VALUES ($1) ON CONFLICT (digest) DO UPDATE SET digest = EXCLUDED.digest RETURNING id`, digest(n+1))
			}
			report := func() *scan.Report {
				var found []scan.VulnerabilityFinding
				for _, p := range packages {
					if d.roll(4) == 0 {
						continue
					}
					v := vuln(p[0], p[1], []float64{5.0, 9.8}[d.roll(2)])
					if d.roll(3) == 0 {
						v.Assessment = &scan.SourceAssessment{Status: []string{"NOT_AFFECTED", "IGNORED", "NEW"}[d.roll(3)], Comment: "at the source", Automated: d.roll(2) == 0}
					}
					found = append(found, v)
				}
				return reportOf(result("", found...))
			}
			var rescorings []string
			wrote, taken := 0, 0
			for step := range steps {
				var did string
				switch action := d.roll(24); {
				case step > 0 && step%(steps/4) == 0:
					active = policies[(step/(steps/4))%len(policies)]
					did = "putting triage policy " + active.Hash[:8] + " in force"
					inForce(t, db, active)
				case action < 4:
					n, scanner := d.roll(artifacts), scanners[d.roll(len(scanners))]
					did = fmt.Sprintf("a report of %s for artifact %d", scanner, n+1)
					commit(t, db, artifactIDs[n], scanner, report())
				case action < 10:
					p, u := packages[d.roll(len(packages))], d.roll(len(usages))
					scope, severity := scopes[d.roll(len(scopes))], severities[d.roll(len(severities))]
					tenant := []string{"", "", "", "team-a", "team-b"}[d.roll(5)]
					did = fmt.Sprintf("rescoring %s to %s in scope %s of usage %d for tenant %q", p[1], severity, scope, u, tenant)
					created := rescore(t, db, scopeOf(usages[u], scope), severity, func(in *store.NewRescoring) {
						in.Selector = map[string]any{"package_name": p[0], "cve": p[1]}
						in.Tenant, in.Comment = tenant, fmt.Sprintf("step %d", step)
					})
					rescorings = append(rescorings, created.ID)
				case action < 12:
					if len(rescorings) == 0 {
						continue
					}
					i := d.roll(len(rescorings))
					did = "revoking rescoring " + rescorings[i]
					_, _, err := db.Store.RevokeRescoring(ctx, rescorings[i], "", "tester")
					require.NoError(t, err)
					rescorings = slices.Delete(rescorings, i, i+1)
				case action < 13:
					open := lines(t, db, `SELECT id::text FROM findings WHERE resolved_at IS NULL ORDER BY id`)
					if len(open) == 0 {
						continue
					}
					id, err := strconv.ParseInt(open[d.roll(len(open))], 10, 64)
					require.NoError(t, err)
					did = fmt.Sprintf("resolving finding %d", id)
					_, err = db.Store.ResolveFinding(ctx, id, "tester")
					require.NoError(t, err)
				case action < 15:
					u, n := d.roll(len(usages)), d.roll(artifacts)
					did = fmt.Sprintf("usage %d becoming artifact %d", u, n+1)
					usages[u].Digest = digest(n + 1)
					require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
						ref, err := tx.UpsertResource(ctx, tenants[u], usages[u], store.OriginPolicy, repository, nil)
						if err != nil || !ref.ArtifactChanged {
							return err
						}
						_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
						return err
					}))
				case action < 16:
					u := d.roll(len(usages))
					did = fmt.Sprintf("usage %d losing its link", u)
					require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
						ref, err := tx.UpsertRefusedResource(ctx, tenants[u], usages[u], nil, nil, "location not allowed for the tenant")
						if err != nil || !ref.Unlinked {
							return err
						}
						_, err = tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
						return err
					}))
				case action < 17:
					scanner, enabled := scanners[d.roll(2)], d.roll(4) > 0
					did = fmt.Sprintf("write-back through %s being switched to %t", scanner, enabled)
					enableWriteback(t, db, scanner, enabled)
				default:
					scanner := scanners[d.roll(2)]
					db.Settle(t)
					claimed, err := db.Store.ClaimWriteback(ctx, scanner, "writer", lease)
					require.NoError(t, err)
					if claimed == nil {
						continue
					}
					taken++
					pending, err := db.Store.PendingWritebacks(ctx, *claimed.ArtifactID, scanner)
					require.NoError(t, err)
					results := make([]store.WritebackOutcome, len(pending))
					for i, p := range pending {
						results[i] = store.WritebackOutcome{FindingID: p.FindingID, Status: p.Status, Comment: p.Comment, Outcome: outcomes[d.roll(len(outcomes))], Message: "said the source"}
					}
					did = fmt.Sprintf("a worker writing %d state(s) of artifact %d through %s", len(pending), *claimed.ArtifactID, scanner)
					recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
						ArtifactID: *claimed.ArtifactID, Scanner: scanner, Outcomes: results, Task: &store.TaskLease{ID: claimed.ID, Owner: "writer"},
					})
					require.NoError(t, err)
					wrote += recorded.Written
					if recorded.Failed > 0 {
						require.False(t, recorded.TaskEnded)
						require.NoError(t, db.Store.Release(ctx, claimed.ID, "writer", 0, true, "failed"))
					} else {
						require.True(t, recorded.TaskEnded)
					}
				}
				requireWritebacks(t, db, active, fmt.Sprintf("step %d: %s", step, did))
				requireSummaries(t, db, fmt.Sprintf("step %d: %s", step, did))
			}

			// The sequence had something to keep.
			t.Logf("%d task(s) were taken and %d state(s) written; %d state(s) are kept, %d of them decisions",
				taken, wrote, count(t, db, `SELECT count(*) FROM source_writebacks`),
				count(t, db, `SELECT count(*) FROM source_writebacks WHERE desired_comment <> ''`))
			assert.Positive(t, count(t, db, `SELECT count(*) FROM source_writebacks WHERE desired_comment <> ''`), "decisions to write")
			assert.Positive(t, wrote, "states that were written")
			assert.Positive(t, taken)
			assert.Positive(t, count(t, db, `SELECT count(*) FROM events WHERE kind = $1`, store.EventSourceWritebackWritten))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM source_writebacks WHERE source = $1`, trivy))
			assert.Zero(t, db.Store.Retried())
		})
	}
}

// Transactions that meet on the states of one artifact and on the two tasks of its
// scanner, in the shapes the service runs them in. Nobody may have been the victim of a
// deadlock, and afterwards the states say what the assessments say.
func Test_Integration_WritebackLockOrder(t *testing.T) {
	t.Parallel()
	vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}
	changing := func(round int) *scan.Report {
		return reportOf(result("", vuln("openssl", "CVE-1", []float64{9.8, 7.5}[round%2]), vuln("zlib", "CVE-2", 5.0)))
	}
	// comingAndGoing is a report in which CVE-1 is there in every other round: a commit
	// of it reopens or resolves a finding that is decided, which changes what its
	// source is to hold.
	comingAndGoing := func(round int) *scan.Report {
		found := []scan.VulnerabilityFinding{vuln("zlib", "CVE-2", 5.0)}
		if round%2 == 1 {
			found = append(found, vuln("openssl", "CVE-1", 9.8))
		}
		return reportOf(result("", found...))
	}

	t.Run("a report is committed, decisions are made and taken back, and a worker records what it wrote", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		img := usage("1.0.0", "img", 1)
		a, b := upsertIn(t, db, "team-a", img), upsertIn(t, db, "team-b", img)
		selected(t, db, "team-a.app", "team-a", a.ID)
		selected(t, db, "team-b.app", "team-b", b.ID)
		artifactID := *a.ArtifactID
		commit(t, db, artifactID, blackduck, comingAndGoing(1))
		decided := findingOf(t, db, artifactID, cve1)
		// CVE-1 is decided for every usage throughout, and comes and goes with the
		// reports. CVE-2 is decided by another rescoring in every round. So the commit
		// of a round and the worker of a round each have a state of their own to write,
		// and both have the two tasks of the scanner and the artifact to deal with.
		rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", byTenant("", "not exploitable"))
		scanTask := store.NewTask{Kind: store.TaskMatch, Scanner: blackduck, ArtifactID: artifactID, Priority: store.PriorityLow, Cause: store.CauseResync}

		previous := ""
		for round := range lockOrderRounds {
			_, err := db.Store.Enqueue(ctx, scanTask)
			require.NoError(t, err)
			db.Settle(t)
			scanning, err := db.Store.Claim(ctx, blackduck, "scanner", lease, false)
			require.NoError(t, err)
			require.NotNil(t, scanning)
			writing, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
			require.NoError(t, err)
			require.NotNil(t, writing, "round %d: something is to be written", round)
			pending, err := db.Store.PendingWritebacks(ctx, artifactID, blackduck)
			require.NoError(t, err)
			var outcomes []store.WritebackOutcome
			for _, p := range pending {
				outcome := store.WritebackOutcome{FindingID: p.FindingID, Status: p.Status, Comment: p.Comment, Outcome: scan.AssessmentWritten}
				if p.FindingID != decided.ID {
					outcomes = append(outcomes, outcome)
					continue
				}
				// The state of CVE-1 is written before the race, as the first of two
				// requests of the worker: the commit changes it without waiting for the
				// worker, which holds the rows of the states it records.
				_, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
					ArtifactID: artifactID, Scanner: blackduck, Outcomes: []store.WritebackOutcome{outcome},
				})
				require.NoError(t, err)
			}

			require.NoError(t, race(
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: artifactID, Scanner: blackduck, Kind: store.ScanKindMatch, Report: comingAndGoing(round), FindingTypes: vulnerabilities,
						Task: &store.TaskLease{ID: scanning.ID, Owner: "scanner"},
					})
					return err
				},
				func() error {
					_, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
						ArtifactID: artifactID, Scanner: blackduck, Outcomes: outcomes, Task: &store.TaskLease{ID: writing.ID, Owner: "writer"},
					})
					return err
				},
				func() error {
					created, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
						FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "zlib", "cve": "CVE-2"},
						Scope: triage.ScopeFor(img, triage.ScopeGlobal), Severity: "NONE", Comment: "round " + strconv.Itoa(round),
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
				// A usage of another artifact is linked and assessed, and a scan is asked
				// for: a transaction that enqueues for the write-back lane and for scans.
				func() error {
					return db.Store.InTx(ctx, func(tx *store.Tx) error {
						linked, err := tx.UpsertResource(ctx, "team-a", usage("2."+strconv.Itoa(round)+".0", "img", 1), store.OriginPolicy, repository, nil)
						if err != nil {
							return err
						}
						if _, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{linked.ID}, Cause: store.AssessLink}); err != nil {
							return err
						}
						again := scanTask
						again.RerunIfRunning = true
						_, err = tx.Enqueue(ctx, again)
						return err
					})
				},
			), "round %d", round)
			// Every usage that was linked is of team-a and decided by the one rescoring of
			// CVE-1: its state is what the last report makes of it, and to be written.
			require.Equal(t, desired{Status: []string{"NEW", "NOT_AFFECTED"}[round%2], Pending: true},
				desired{Status: desiredOf(t, db, decided.ID).Status, Pending: desiredOf(t, db, decided.ID).Pending}, "round %d", round)
			require.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks WHERE state = 'running'`), "round %d", round)
			db.Exec(t, `DELETE FROM scan_tasks WHERE kind <> 'writeback'`)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		requireWritebacks(t, db, notAffected(t), "the races")
		requireSummaries(t, db, "the races")
	})

	// Of the two tasks of a scanner and an artifact, whoever deals with both takes the
	// write-back task first. The window between the two is two statements wide, too
	// narrow for a race to meet in it: a transaction of the test holds the write-back
	// task until the one under test waits for it, and takes the scan task then. That
	// succeeds at once when the transaction under test holds nothing of the scan task
	// yet; in the other order the two would wait for each other.
	inOrder := func(t *testing.T, db *storetest.DB, writebackTask, scanTask int64, under func(ctx context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		holder, err := db.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
		_, err = holder.Exec(ctx, `SELECT id FROM scan_tasks WHERE id = $1 FOR UPDATE`, writebackTask)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- under(ctx) }()
		require.NoError(t, waitBlocked(ctx, db, 1), "the transaction under test never asked for the write-back task")
		_, err = holder.Exec(ctx, `SET LOCAL lock_timeout = '10s'`)
		require.NoError(t, err)
		_, err = holder.Exec(ctx, `SELECT id FROM scan_tasks WHERE id = $1 FOR UPDATE`, scanTask)
		require.NoError(t, err, "the transaction under test holds the scan task while it waits for the write-back task")
		require.NoError(t, holder.Commit(ctx))
		require.NoError(t, <-done)
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	}
	// tasks leaves the artifact with both tasks of Black Duck running: the write-back
	// task for the state of CVE-2, which is decided, and a scan.
	tasks := func(t *testing.T, db *storetest.DB, img scan.Resource, artifactID int64) (writing, scanning *store.Task, pending []store.PendingWriteback) {
		t.Helper()
		ctx := t.Context()
		rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", func(in *store.NewRescoring) {
			in.Selector = map[string]any{"package_name": "zlib", "cve": "CVE-2"}
		})
		enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: blackduck, ArtifactID: artifactID, Cause: store.CauseResync})
		db.Settle(t)
		scanning, err := db.Store.Claim(ctx, blackduck, "scanner", lease, false)
		require.NoError(t, err)
		require.NotNil(t, scanning)
		writing, err = db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
		require.NoError(t, err)
		require.NotNil(t, writing)
		pending, err = db.Store.PendingWritebacks(ctx, artifactID, blackduck)
		require.NoError(t, err)
		require.NotEmpty(t, pending)
		return writing, scanning, pending
	}

	t.Run("a worker that records what it wrote ends its task before it asks for the scan", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		img := usage("1.0.0", "img", 1)
		ref := upsertIn(t, db, "team-a", img)
		commit(t, db, *ref.ArtifactID, blackduck, comingAndGoing(1))
		writing, scanning, pending := tasks(t, db, img, *ref.ArtifactID)
		outcomes := make([]store.WritebackOutcome, len(pending))
		for i, p := range pending {
			outcomes[i] = store.WritebackOutcome{FindingID: p.FindingID, Status: p.Status, Comment: p.Comment, Outcome: scan.AssessmentWritten}
		}

		var recorded store.RecordWritebacksResult
		inOrder(t, db, writing.ID, scanning.ID, func(ctx context.Context) error {
			var err error
			recorded, err = db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
				ArtifactID: *ref.ArtifactID, Scanner: blackduck, Outcomes: outcomes, Task: &store.TaskLease{ID: writing.ID, Owner: "writer"},
			})
			return err
		})
		assert.Equal(t, store.RecordWritebacksResult{Written: 1, Reread: true, TaskEnded: true}, recorded)
		assert.True(t, task(t, db, scanning.ID).Rerun, "the scan that is running reads the artifact once more")
	})

	t.Run("a report whose commit changes a state asks for the write-back before it ends its scan", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		img := usage("1.0.0", "img", 1)
		ref := upsertIn(t, db, "team-a", img)
		commit(t, db, *ref.ArtifactID, blackduck, comingAndGoing(1))
		// CVE-1 is decided and written; the report that follows no longer has it.
		rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE")
		require.Equal(t, 1, writtenBack(t, db, *ref.ArtifactID, scan.AssessmentWritten).Written)
		db.Exec(t, `DELETE FROM scan_tasks`)
		writing, scanning, _ := tasks(t, db, img, *ref.ArtifactID)

		var committed store.CommitScanResult
		inOrder(t, db, writing.ID, scanning.ID, func(ctx context.Context) error {
			var err error
			committed, err = db.Store.CommitScan(ctx, store.CommitScanParams{
				ArtifactID: *ref.ArtifactID, Scanner: blackduck, Kind: store.ScanKindMatch, Report: comingAndGoing(2), FindingTypes: vulnerabilities,
				Task: &store.TaskLease{ID: scanning.ID, Owner: "scanner"},
			})
			return err
		})
		assert.Equal(t, 1, committed.Resolved)
		assert.EqualValues(t, 1, committed.Assessed.Writebacks)
		assert.Equal(t, desired{Status: "NEW", Pending: true}, desiredOf(t, db, findingOf(t, db, *ref.ArtifactID, cve1).ID))
		assert.True(t, task(t, db, writing.ID).Rerun, "the write-back that is running writes what became pending")
	})

	t.Run("write-back is switched off and on while decisions are made", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		var imgs []scan.Resource
		for n := 1; n <= 4; n++ {
			img := usage("1.0.0", "img-"+strconv.Itoa(n), n)
			ref := upsertIn(t, db, "team-a", img)
			commit(t, db, *ref.ArtifactID, blackduck, changing(1))
			imgs = append(imgs, img)
		}
		created := make([]string, len(imgs))
		for round := range lockOrderRounds {
			fns := []func() error{
				func() error {
					_, err := db.Store.SetScannerWriteback(ctx, blackduck, round%2 == 1)
					return err
				},
			}
			for i, img := range imgs {
				fns = append(fns, func() error {
					if created[i] != "" {
						_, _, err := db.Store.RevokeRescoring(ctx, created[i], "", "")
						created[i] = ""
						return err
					}
					rescoring, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
						FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
						Tenant: "team-a", Scope: triage.ScopeFor(img, triage.ScopeArtefact), Severity: "NONE", Comment: "round " + strconv.Itoa(round),
					})
					if err == nil {
						created[i] = rescoring.ID
					}
					return err
				})
			}
			require.NoError(t, race(fns...), "round %d", round)
			// Whichever came first: when it is on, nothing that is to be written is
			// without its task; when it is off, there is no task.
			if round%2 == 1 {
				requireWritebacks(t, db, notAffected(t), "round "+strconv.Itoa(round))
			} else {
				require.Empty(t, writebackTasks(t, db), "round %d", round)
			}
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
	})

	t.Run("a task that failed is removed, tried again, and its lane switched off and on, while the state it could not write goes back", func(t *testing.T) {
		t.Parallel()
		db := newWritebackDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		img := usage("1.0.0", "img", 1)
		ref := upsertIn(t, db, "team-a", img)
		selected(t, db, "team-a.app", "team-a", ref.ID)
		artifactID := *ref.ArtifactID
		commit(t, db, artifactID, blackduck, comingAndGoing(1))
		decided := findingOf(t, db, artifactID, cve1)
		// CVE-1 is decided for every usage. Nothing is ever written for it: its task
		// fails for good in every round, and then the report of the round no longer
		// has the vulnerability, which leaves the task with nothing to write.
		rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", byTenant("", "not exploitable"))
		scanTask := store.NewTask{Kind: store.TaskMatch, Scanner: blackduck, ArtifactID: artifactID, Priority: store.PriorityLow, Cause: store.CauseResync}
		ended := func(t *testing.T, round int, held *store.Task) {
			t.Helper()
			pending, err := db.Store.PendingWritebacks(ctx, artifactID, blackduck)
			require.NoError(t, err)
			require.Empty(t, pending, "round %d", round)
			recorded, err := db.Store.RecordWritebacks(ctx, store.RecordWritebacksParams{
				ArtifactID: artifactID, Scanner: blackduck, Task: &store.TaskLease{ID: held.ID, Owner: "writer"},
			})
			require.NoError(t, err)
			require.True(t, recorded.TaskEnded, "round %d", round)
		}

		for round := range lockOrderRounds {
			db.Settle(t)
			failing, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
			require.NoError(t, err)
			require.NotNil(t, failing, "round %d: the state of CVE-1 is to be written", round)
			require.NoError(t, db.Store.Fail(ctx, failing.ID, "writer", "the source refuses"))
			_, err = db.Store.Enqueue(ctx, scanTask)
			require.NoError(t, err)
			db.Settle(t)
			scanning, err := db.Store.Claim(ctx, blackduck, "scanner", lease, false)
			require.NoError(t, err)
			require.NotNil(t, scanning)

			require.NoError(t, race(
				func() error {
					_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
						ArtifactID: artifactID, Scanner: blackduck, Kind: store.ScanKindMatch, Report: comingAndGoing(0), FindingTypes: vulnerabilities,
						Task: &store.TaskLease{ID: scanning.ID, Owner: "scanner"},
					})
					return err
				},
				// Somebody asks for the failed task to be tried again.
				func() error {
					_, err := db.Store.Retry(ctx, failing.ID)
					if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNotFailed) {
						return nil
					}
					return err
				},
				func() error {
					if _, err := db.Store.SetScannerWriteback(ctx, blackduck, false); err != nil {
						return err
					}
					_, err := db.Store.SetScannerWriteback(ctx, blackduck, true)
					return err
				},
			), "round %d", round)

			// Whichever came first: the vulnerability is gone, nothing is to be written
			// for it, and no task is left behind as failed.
			require.Equal(t, desired{Status: "NEW"}, desiredOf(t, db, decided.ID), "round %d", round)
			left := writebackTasks(t, db)
			require.LessOrEqual(t, len(left), 1, "round %d", round)
			for _, queued := range left {
				require.Equal(t, store.TaskPending, queued.State, "round %d: a task that was tried again, or asked for when the lane was switched on", round)
			}
			// Such a task finds nothing to write when it runs, and ends.
			db.Settle(t)
			again, err := db.Store.ClaimWriteback(ctx, blackduck, "writer", lease)
			require.NoError(t, err)
			if again != nil {
				ended(t, round, again)
			}
			require.Empty(t, writebackTasks(t, db), "round %d", round)

			// The next report has the vulnerability again.
			commit(t, db, artifactID, blackduck, comingAndGoing(1))
			db.Exec(t, `DELETE FROM scan_tasks WHERE kind <> 'writeback'`)
		}
		assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
		requireWritebacks(t, db, notAffected(t), "the races")
		requireSummaries(t, db, "the races")
	})
}
