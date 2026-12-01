package store_test

import (
	"encoding/json/jsontext"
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
	return "sha256:" + strconv.FormatInt(int64(n), 16) + "0000000000000000000000000000000000000000000000000000000000000000"[len(strconv.FormatInt(int64(n), 16)):]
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

// upsert stores a resource a policy selected and returns its reference.
func upsert(t *testing.T, db *storetest.DB, r scan.Resource) store.ResourceRef {
	t.Helper()
	ref, err := db.Store.UpsertResource(t.Context(), r, store.OriginPolicy, repository, jsontext.Value(`[]`))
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

// scanned records that a scanner scanned an artifact with the given outcome. Writing
// that state is not part of the store yet; the rows are arranged directly.
func scanned(t *testing.T, db *storetest.DB, artifactID int64, scanner, status string, finished time.Time) {
	t.Helper()
	db.Exec(t, `
		INSERT INTO artifact_scans (artifact_id, scanner, last_scan_id, last_status, last_finished_at, last_platforms)
		VALUES ($1, $2, 1, $3, $4, '{linux/amd64}')
		ON CONFLICT (artifact_id, scanner) DO UPDATE SET last_status = EXCLUDED.last_status, last_finished_at = EXCLUDED.last_finished_at`,
		artifactID, scanner, status, finished)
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
func claim(t *testing.T, db *storetest.DB, owner string) *store.Task {
	t.Helper()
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
