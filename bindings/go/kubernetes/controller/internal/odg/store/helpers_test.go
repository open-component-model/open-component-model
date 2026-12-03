package store_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

const (
	trivy = "trivy"
	grype = "grype"
	// lease is long enough that no test loses one by being slow.
	lease = 5 * time.Minute
)

var repository = jsontext.Value(`{"type":"OCIRegistry","baseUrl":"registry.example.org"}`)

// digest returns a digest that is unique per n.
func digest(n int) string {
	hex := strconv.FormatInt(int64(n), 16)
	return "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"[len(hex):] + hex
}

// usage is the resource "name" of component version example.org/app:version with the
// artifact n; n == 0 leaves the digest unknown.
func usage(version, name string, n int) scan.Resource {
	r := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: version,
		Name: name, Version: version, Type: "ociImage",
	}
	if n != 0 {
		r.Digest = digest(n)
	}
	return r
}

// upsert stores a resource a policy of the empty tenant selected and returns its
// reference.
func upsert(t *testing.T, db *storetest.DB, r scan.Resource) store.ResourceRef {
	t.Helper()
	return upsertIn(t, db, "", r)
}

// upsertIn stores a resource a policy of the tenant selected, that is the usage of the
// tenant, and returns its reference.
func upsertIn(t *testing.T, db *storetest.DB, tenant string, r scan.Resource) store.ResourceRef {
	t.Helper()
	ref, err := db.Store.UpsertResource(t.Context(), tenant, r, store.OriginPolicy, repository, jsontext.Value(`[]`))
	require.NoError(t, err)
	return ref
}

// artifact stores a resource that is the artifact n and returns the artifact's id.
func artifact(t *testing.T, db *storetest.DB, n int) int64 {
	t.Helper()
	ref := upsert(t, db, usage("1.0.0", "image-"+strconv.Itoa(n), n))
	require.NotNil(t, ref.ArtifactID)
	return *ref.ArtifactID
}

// putPolicy stores a policy of the tenant.
func putPolicy(t *testing.T, db *storetest.DB, id, tenant string) *store.Policy {
	t.Helper()
	p, _, err := db.Store.PutPolicy(t.Context(), store.PolicyInput{
		ID: id, Tenant: tenant, Spec: jsontext.Value(`{"component":"example.org/app"}`),
	})
	require.NoError(t, err)
	return p
}

// setResources makes the resources the selection of a policy, as an expansion of the
// generation the policy has at present does, and returns the resources whose reference
// started and ended.
func setResources(t *testing.T, db *storetest.DB, policyID string, resourceIDs ...int64) (started, ended []int64) {
	t.Helper()
	policy, err := db.Store.GetPolicy(t.Context(), policyID)
	require.NoError(t, err)
	started, ended, err = db.Store.SetPolicyResources(t.Context(), policyID, policy.Generation, resourceIDs)
	require.NoError(t, err)
	return started, ended
}

// scanned arranges, as of a past time, that a scanner scanned an artifact with the given
// outcome, the way RecordScan keeps the scan state: a scan that did not succeed leaves
// the time of the last success as it is. The rows are arranged directly, because a test
// that looks at ages needs scans of the past.
func scanned(t *testing.T, db *storetest.DB, artifactID int64, scanner, status string, finished time.Time) {
	t.Helper()
	db.Exec(t, `
		INSERT INTO artifact_scans AS s (artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_platforms, last_succeeded_at)
		VALUES ($1, $2, 1, $3, $4, '{linux/amd64}', CASE WHEN $3 = 'succeeded' THEN $4::timestamptz END)
		ON CONFLICT (artifact_id, scanner) DO UPDATE SET
			last_status = EXCLUDED.last_status, last_finished_at = EXCLUDED.last_finished_at,
			last_succeeded_at = COALESCE(EXCLUDED.last_succeeded_at, s.last_succeeded_at)`,
		artifactID, scanner, status, finished)
}

// waitBlocked returns when at least n sessions on the database of the test wait for a
// lock another session holds, and with an error when that is not so within a minute. It
// is how a test makes transactions meet: by waiting until they have, not by sleeping in
// the hope that they will.
func waitBlocked(ctx context.Context, db *storetest.DB, n int) error {
	deadline := time.Now().Add(time.Minute)
	for {
		var waiting int
		err := db.Pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		if err != nil {
			return err
		}
		if waiting >= n {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d session(s) wait for a lock after a minute, not %d", waiting, n)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// dirty returns the policies whose summary is marked out of date, sorted.
func dirty(t *testing.T, db *storetest.DB) []string {
	t.Helper()
	var ids []string
	rows, err := db.Pool.Query(t.Context(), `SELECT policy_id FROM summary_marks WHERE dirty_at IS NOT NULL ORDER BY policy_id`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// clean arranges that no summary is marked out of date and none is claimed, so that a
// test sees what the next thing it does marks.
func clean(t *testing.T, db *storetest.DB) {
	t.Helper()
	db.Exec(t, `UPDATE summary_marks SET dirty_seq = NULL, dirty_at = NULL, claimed_until = NULL`)
}

// agedMarks moves the marks of stale summaries an hour into the past: a claim that
// follows finds them even when the clock of the database stepped back in between.
func agedMarks(t *testing.T, db *storetest.DB) {
	t.Helper()
	db.Exec(t, `UPDATE summary_marks SET dirty_at = dirty_at - interval '1 hour' WHERE dirty_at IS NOT NULL`)
}

// claimDirty claims up to limit dirty summaries, whatever their age, for the lease of
// the tests.
func claimDirty(t *testing.T, db *storetest.DB, limit int) []store.DirtyPolicy {
	t.Helper()
	agedMarks(t, db)
	claimed, err := db.Store.ClaimDirty(t.Context(), 0, limit, lease)
	require.NoError(t, err)
	return claimed
}

// summarise stores a summary for a policy the way a summariser does: the summary is
// marked out of date (arranged directly, as dirty for longer than any other), claimed,
// read (for the digest of its resources, which a summariser saves with the summary it
// computed from the same read) and saved. It returns the revision of the policy and
// whether it is new.
func summarise(t *testing.T, db *storetest.DB, policyID, summary string) (revision int64, changed bool) {
	t.Helper()
	db.Exec(t, `
		INSERT INTO summary_marks AS m (policy_id, dirty_seq, dirty_at)
		VALUES ($1, nextval('summary_mark_seq'), now() - interval '1 year')
		ON CONFLICT (policy_id) DO UPDATE SET dirty_seq = nextval('summary_mark_seq'), dirty_at = EXCLUDED.dirty_at, claimed_until = NULL`,
		policyID)
	claimed, err := db.Store.ClaimDirty(t.Context(), 0, 1, lease)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, policyID, claimed[0].ID)
	data, err := db.Store.PolicySummary(t.Context(), policyID)
	require.NoError(t, err)
	revision, changed, err = db.Store.SaveSummary(t.Context(), policyID, jsontext.Value(summary), data.Resources, claimed[0].Seq)
	require.NoError(t, err)
	return revision, changed
}

// enqueue enqueues a task and returns it.
func enqueue(t *testing.T, db *storetest.DB, task store.NewTask) *store.Task {
	t.Helper()
	if task.Priority == 0 {
		task.Priority = store.PriorityMedium
	}
	queued, err := db.Store.Enqueue(t.Context(), task)
	require.NoError(t, err)
	return queued
}

// contentTask enqueues a content task of trivy for the artifact n.
func contentTask(t *testing.T, db *storetest.DB, n int, priority store.Priority) *store.Task {
	t.Helper()
	return enqueue(t, db, store.NewTask{
		Kind: store.TaskContent, Scanner: trivy, ArtifactID: artifact(t, db, n), Priority: priority, Cause: store.CauseExpansion,
	})
}

// claim claims the next task of trivy for owner and fails the test when there is none.
// What became due a moment ago is settled first: see [storetest.DB.Settle].
func claim(t *testing.T, db *storetest.DB, owner string) *store.Task {
	t.Helper()
	db.Settle(t)
	task, err := db.Store.Claim(t.Context(), trivy, owner, lease, false)
	require.NoError(t, err)
	require.NotNil(t, task, "no task to claim")
	return task
}

// task reads a task and fails the test when it is gone.
func task(t *testing.T, db *storetest.DB, id int64) *store.Task {
	t.Helper()
	got, err := db.Store.GetTask(t.Context(), id)
	require.NoError(t, err)
	return got
}
