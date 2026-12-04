package odg_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Test_Integration_APIContentRescan pins what triggerScans asks for with `content`: a
// content task of every scanner that takes content, also for an artifact the scanner
// has scanned, and nothing of the scanners that read SBOMs. Without it, and for
// everything else about the request, the operation is what it was.
func Test_Integration_APIContentRescan(t *testing.T) {
	env := startAPI(t, apiWithScanners(
		apiScanner{name: "trivy", types: []scan.FindingType{scan.FindingTypeVulnerability}},
		// Reads what trivy stores, by configuration.
		apiScanner{name: "grype", types: []scan.FindingType{scan.FindingTypeVulnerability}, sbomFrom: "trivy"},
		// Says itself that SBOMs are all it takes; none is configured for it.
		apiScanner{name: "bom-reader", types: []scan.FindingType{scan.FindingTypeVulnerability}, sbomOnly: true},
	))
	env.putPolicy(apiPolicyA, apiTenantA, apiComponentA, odgv2.Origin{Cluster: "a", Namespace: "x", Name: "app"})
	env.putPolicy(apiPolicyB, apiTenantB, apiComponentB, odgv2.Origin{Cluster: "b", Namespace: "y", Name: "app"})
	a := env.expand(apiPolicyA, "", apiResource(apiComponentA, "1.0.0", "img", "1.0.0", 1), apiResource(apiComponentA, "1.0.0", "late", "1.0.0", 0))
	env.expand(apiPolicyB, "", apiResource(apiComponentB, "1.0.0", "img", "1.0.0", 2))
	// Every scanner has scanned the image of a/x once.
	env.commit("trivy", 1, store.ScanKindContent, env.apiReport(scan.PlatformResult{}))
	env.commit("grype", 1, store.ScanKindMatch, env.apiReport(scan.PlatformResult{}))
	env.commit("bom-reader", 1, store.ScanKindMatch, env.apiReport(scan.PlatformResult{}))
	env.as("reader-a", "reader:a/.*")
	env.as("writer-a", "writer:a/.*")
	// What the scanners declare is known to the service before anything is asked of it.
	eventually(t, func(c *assert.CollectT) {
		answer := env.do("", http.MethodGet, "/api/v2/scanners", "")
		require.Equal(c, http.StatusOK, answer.Status)
		var listed odgv2.ScannerList
		require.NoError(c, json.Unmarshal(answer.Body, &listed))
		require.Len(c, listed.Scanners, 3)
		for _, scanner := range listed.Scanners {
			assert.NotEmpty(c, scanner.FindingTypes, scanner.Name)
		}
	}, "the scanners did not declare what they scan")

	// trigger asks for scans of the image of a/x and returns the tasks by scanner.
	trigger := func(t *testing.T, principal, more string) map[string]odgv2.ScanTask {
		t.Helper()
		answer := env.do(principal, http.MethodPost, "/api/v2/scan-tasks", fmt.Sprintf(`{"resource_ids":[%d]%s}`, a[0], more))
		require.Equal(t, http.StatusCreated, answer.Status, "%s", answer.Body)
		var batch odgv2.ScanTaskBatch
		require.NoError(t, json.Unmarshal(answer.Body, &batch))
		tasks := map[string]odgv2.ScanTask{}
		for _, task := range batch.Tasks {
			tasks[task.Scanner] = task
		}
		return tasks
	}
	emptyQueue := func(t *testing.T) {
		t.Helper()
		env.db.Exec(t, `TRUNCATE scan_tasks`)
	}
	contentEvents := func(t *testing.T) int {
		t.Helper()
		return storetest.Value[int](t, env.db, `SELECT count(*) FROM events WHERE kind = 'scan_task.triggered' AND (data->>'content')::boolean`)
	}

	t.Run("without content every scanner matches what it has, as before", func(t *testing.T) {
		for _, body := range []string{``, `,"content":false`} {
			tasks := trigger(t, "writer-a", body)
			require.Len(t, tasks, 3, body)
			for scanner, task := range tasks {
				assert.Equal(t, odgv2.TaskKindMatch, task.Kind, scanner)
				assert.Equal(t, odgv2.TaskCauseTrigger, task.Cause, scanner)
			}
		}
		assert.Zero(t, contentEvents(t))
		emptyQueue(t)
	})

	t.Run("with content the scanners that take content scan it again, and the others are not asked", func(t *testing.T) {
		tasks := trigger(t, "writer-a", `,"content":true`)
		require.Len(t, tasks, 1, "the scanners that read sboms follow the scan that brings new ones")
		task := tasks["trivy"]
		assert.Equal(t, odgv2.TaskKindContent, task.Kind)
		assert.Equal(t, odgv2.TaskStatePending, task.State)
		assert.Equal(t, odgv2.TaskCauseTrigger, task.Cause)
		assert.Equal(t, odgv2.PriorityCritical, task.Priority)
		assert.Equal(t, apiDigest(1), task.Digest)
		assert.Equal(t, 1, contentEvents(t), "the event of the request says that the content was asked for")

		// Asked for again while it is queued: the same task, and the event of the request.
		again := trigger(t, "writer-a", `,"content":true,"scanners":["trivy"]`)
		require.Len(t, again, 1)
		assert.Equal(t, task.ID, again["trivy"].ID, "one task per scanner and artifact")
		assert.Equal(t, 2, contentEvents(t))
		assert.Equal(t, 1, storetest.Value[int](t, env.db, `SELECT count(*) FROM scan_tasks`))
		emptyQueue(t)
	})

	t.Run("a match task that is queued becomes the content task", func(t *testing.T) {
		matching := trigger(t, "writer-a", `,"scanners":["trivy"],"priority":"low"`)["trivy"]
		require.Equal(t, odgv2.TaskKindMatch, matching.Kind)
		content := trigger(t, "writer-a", `,"scanners":["trivy"],"content":true,"priority":"medium","mode":"sbom_with_binary_fallback"`)["trivy"]
		assert.Equal(t, matching.ID, content.ID)
		assert.Equal(t, odgv2.TaskKindContent, content.Kind)
		assert.Equal(t, odgv2.PriorityMedium, content.Priority, "the higher priority wins")
		assert.Equal(t, odgv2.ScanModeSbomWithBinaryFallback, content.Mode, "with the mode the content was asked for with")

		// And it stays one: a request to match does not take the content scan back.
		kept := trigger(t, "writer-a", `,"scanners":["trivy"]`)["trivy"]
		assert.Equal(t, content.ID, kept.ID)
		assert.Equal(t, odgv2.TaskKindContent, kept.Kind)
		emptyQueue(t)
	})

	t.Run("content cannot be asked of a scanner that reads sboms only", func(t *testing.T) {
		before := storetest.Value[int](t, env.db, `SELECT count(*) FROM events WHERE kind = 'scan_task.triggered'`)
		for scanner, reads := range map[string]string{
			"grype":      `the SBOMs scanner \"trivy\" stores`,
			"bom-reader": `the SBOMs that come with an artifact`,
		} {
			for _, named := range []string{`["` + scanner + `"]`, `["trivy","` + scanner + `"]`} {
				answer := env.do("writer-a", http.MethodPost, "/api/v2/scan-tasks",
					fmt.Sprintf(`{"resource_ids":[%d],"content":true,"scanners":%s}`, a[0], named))
				require.Equal(t, http.StatusBadRequest, answer.Status, "%s: %s", named, answer.Body)
				assert.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.code(t))
				assert.Contains(t, string(answer.Body), `scanner \"`+scanner+`\" is given no content`, "the answer names the scanner")
				assert.Contains(t, string(answer.Body), reads, "and says what it reads instead")
			}
		}
		assert.Zero(t, storetest.Value[int](t, env.db, `SELECT count(*) FROM scan_tasks`), "a request that is refused asks for nothing")
		assert.Equal(t, before, storetest.Value[int](t, env.db, `SELECT count(*) FROM events WHERE kind = 'scan_task.triggered'`))

		// Without content the same scanners are asked as ever.
		assert.Equal(t, odgv2.TaskKindMatch, trigger(t, "writer-a", `,"scanners":["grype"]`)["grype"].Kind)
		emptyQueue(t)
	})

	t.Run("who may ask, and for what, is what it is for every request for scans", func(t *testing.T) {
		body := fmt.Sprintf(`{"resource_ids":[%d],"content":true}`, a[0])
		refused := env.do("reader-a", http.MethodPost, "/api/v2/scan-tasks", body)
		assert.Equal(t, http.StatusForbidden, refused.Status, "a reader asks for no scans: %s", refused.Body)

		other := env.do("writer-a", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+apiSelector(apiComponentB)+`],"content":true}`)
		assert.Equal(t, http.StatusConflict, other.Status, "the resource of another tenant does not exist for the writer: %s", other.Body)

		unknown := env.do("writer-a", http.MethodPost, "/api/v2/scan-tasks", fmt.Sprintf(`{"resource_ids":[%d],"content":true,"scanners":["nessus"]}`, a[0]))
		assert.Equal(t, http.StatusBadRequest, unknown.Status, "%s", unknown.Body)
		assert.Contains(t, string(unknown.Body), "nessus")

		mistyped := env.do("writer-a", http.MethodPost, "/api/v2/scan-tasks", fmt.Sprintf(`{"resource_ids":[%d],"content":"yes"}`, a[0]))
		assert.Equal(t, http.StatusBadRequest, mistyped.Status, "%s", mistyped.Body)

		// A resource whose digest is not known is resolved either way: its content is
		// fetched for that, and scanned by whoever has not scanned the artifact it is.
		answer := env.do("writer-a", http.MethodPost, "/api/v2/scan-tasks", fmt.Sprintf(`{"resource_ids":[%d],"content":true}`, a[1]))
		require.Equal(t, http.StatusCreated, answer.Status, "%s", answer.Body)
		var batch odgv2.ScanTaskBatch
		require.NoError(t, json.Unmarshal(answer.Body, &batch))
		require.Len(t, batch.Tasks, 1)
		assert.Equal(t, odgv2.TaskKindResolve, batch.Tasks[0].Kind)
		assert.Zero(t, storetest.Value[int](t, env.db, `SELECT count(*) FROM scan_tasks WHERE kind <> 'resolve'`), "nothing that was refused left a task")
		emptyQueue(t)
	})
}
