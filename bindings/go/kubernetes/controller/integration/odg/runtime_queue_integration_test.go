package odg_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// The scanner of the queue tests.
const rtQueueScanner = "stub"

// rtAnyRepository is the repository specification of usages whose content no test fetches:
// a match task needs a usage to name, and nothing of its registry.
const rtAnyRepository = `{"type":"OCIRepository/v1","baseUrl":"registry.invalid","subPath":"components"}`

// rtStored is an artifact a test put into the store: a usage of it, and the SBOM a scanner
// took of it earlier.
type rtStored struct {
	resource, artifact int64
	digest             string
}

// rtTenant is the tenant of the usages and the policies of the scenarios that write to
// the store themselves.
const rtTenant = "team-a"

// rtStoreArtifact records the usage number n of the component of the scenarios and the
// SBOM the scanner has of its artifact, so that a match task for it can be worked on.
func rtStoreArtifact(t *testing.T, db *storetest.DB, scanner string, n int) rtStored {
	t.Helper()
	res := scan.Resource{
		ComponentName: rtAppComponent, ComponentVersion: "1.0.0", Name: fmt.Sprintf("img-%03d", n), Version: "1.0.0", Type: "ociImage",
		Digest: fmt.Sprintf("sha256:%064x", n),
	}
	ref, err := db.Store.UpsertResource(t.Context(), rtTenant, res, store.OriginPolicy, []byte(rtAnyRepository), nil)
	require.NoError(t, err)
	require.NotNil(t, ref.ArtifactID)
	require.NoError(t, db.Store.PutSBOM(t.Context(), *ref.ArtifactID, scanner, "", scan.SBOM{
		Format: scan.SBOMFormatCycloneDX, Document: rtInventoryOf(res, ""),
	}))
	return rtStored{resource: ref.ID, artifact: *ref.ArtifactID, digest: res.Digest}
}

// rtMatch enqueues a rtMatch task for an artifact and returns it.
func rtMatch(t *testing.T, db *storetest.DB, scanner string, artifact int64, priority store.Priority) *store.Task {
	t.Helper()
	task, err := db.Store.Enqueue(t.Context(), store.NewTask{
		Kind: store.TaskMatch, Scanner: scanner, ArtifactID: artifact, Priority: priority, Cause: store.CauseTrigger,
	})
	require.NoError(t, err)
	return task
}

// rtTrack makes a suspended policy select resources: their artifacts are followed, and
// nothing expands the policy.
func rtTrack(t *testing.T, db *storetest.DB, id string, resources ...int64) {
	t.Helper()
	suspended := true
	policy := rtPutPolicy(t, db, id, rtTenant, rtPolicySpec([]byte(rtAnyRepository), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
		spec.Suspend = &suspended
	}), "")
	_, _, err := db.Store.SetPolicyResources(t.Context(), id, policy.Generation, resources)
	require.NoError(t, err)
}

// rtTrackScanned puts the given number of artifacts into the store that the scanner of
// the queue tests has scanned once, with one finding each, and that a policy follows:
// what a re-match wave reaches.
func rtTrackScanned(t *testing.T, db *storetest.DB, count int) {
	t.Helper()
	var resources []int64
	for n := range count {
		artifact := rtStoreArtifact(t, db, rtQueueScanner, n+1)
		resources = append(resources, artifact.resource)
		_, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
			ArtifactID: artifact.artifact, Scanner: rtQueueScanner, Kind: store.ScanKindContent,
			Report: &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{{
				Vulnerabilities: []scan.VulnerabilityFinding{rtCritical(rtCVE)},
			}}},
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		})
		require.NoError(t, err)
	}
	rtTrack(t, db, "tracked", resources...)
}

// rtWaves returns the re-match waves of the scanner of the queue tests, oldest first.
func rtWaves(c *assert.CollectT, db *storetest.DB) []store.Operation {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	operations, _, err := db.Store.ListOperations(ctx, store.OperationFilter{
		Kinds: []store.OperationKind{store.OperationRematchWave}, Subject: rtQueueScanner,
	}, store.Page{})
	require.NoError(c, err)
	slices.Reverse(operations)
	return operations
}

// rtDispatcherOnly runs a process with the dispatcher role and the stub scanner.
func rtDispatcherOnly(t *testing.T, db *storetest.DB, scanner *rtStub, concurrency int, more entry) *service {
	t.Helper()
	return rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"dispatcher"},
		rtScanEntry(more, rtScannerEntry(scanner.capabilities.Name, scanner.URL, entry{"concurrency": concurrency})))
}

// Test_Integration_Queue pins what the dispatcher makes of the tasks of the work queue
// and what the scheduler keeps of it: every outcome of a scan, fairness between
// priorities, leases of workers that died, and the waves of re-matching.
func Test_Integration_Queue(t *testing.T) {
	t.Run("two dispatchers work off a queue, and every task is scanned exactly once", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		// A scan takes a moment, as a real one does: the workers overlap.
		scanner.change(func(s *rtStub) {
			s.refuse = func(scan.Request, int) error {
				time.Sleep(5 * time.Millisecond)
				return nil
			}
		})
		const tasks = 50
		artifacts := make([]rtStored, tasks)
		for n := range tasks {
			artifacts[n] = rtStoreArtifact(t, db, rtQueueScanner, n+1)
			rtMatch(t, db, rtQueueScanner, artifacts[n].artifact, store.PriorityLow)
		}

		rtDispatcherOnly(t, db, scanner, 4, nil)
		rtDispatcherOnly(t, db, scanner, 4, nil)
		rtQueueIsEmpty(t, db)

		for _, artifact := range artifacts {
			assert.Equal(t, 1, scanner.scansOf(artifact.digest), "artifact %s", artifact.digest)
		}
		assert.Len(t, scanner.seen(), tasks)
		assert.Equal(t, tasks, rtCount(t, db, `SELECT count(*) FROM scans WHERE kind = 'match' AND status = 'succeeded'`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("the task of a worker that died is taken back and scanned by another", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		task := rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)
		// A worker claims the task and is never heard of again; its lease runs out.
		db.Settle(t)
		claimed, err := db.Store.Claim(t.Context(), rtQueueScanner, "a worker that died", time.Hour, false)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, task.ID, claimed.ID)
		db.Exec(t, `UPDATE scan_tasks SET lease_expires_at = now() - interval '1 hour' WHERE id = $1`, task.ID)

		running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, nil)))
		rtQueueIsEmpty(t, db)

		assert.Equal(t, 1, scanner.scansOf(artifact.digest))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`))
		require.ErrorIs(t, db.Store.Heartbeat(t.Context(), task.ID, "a worker that died", time.Minute), store.ErrLeaseLost,
			"the worker that died has nothing to say about the task any more")
		eventually(t, func(c *assert.CollectT) {
			reaped, ok := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_tasks_reaped_total")
			assert.True(c, ok)
			assert.InDelta(c, 1, reaped, 0)
		}, "the task that was taken back was not counted")
		for _, task := range []string{"reap", "sweep_auth", "ensure_partitions", "drop_partitions", "sweep_evidence"} {
			at, ok := running.rtMetric("ocm_system_ocm_k8s_toolkit_maintenance_last_success_timestamp_seconds", "task", task)
			assert.True(t, ok, task)
			assert.Greater(t, at, float64(time.Now().Add(-time.Hour).Unix()), task)
		}
	})

	t.Run("a scanner that is busy does not cost an attempt", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		var mu sync.Mutex
		busy := true
		scanner.change(func(s *rtStub) {
			s.refuse = func(scan.Request, int) error {
				mu.Lock()
				defer mu.Unlock()
				if busy {
					return fmt.Errorf("%w: every slot is taken", scan.ErrBusy)
				}
				return nil
			}
		})
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		task := rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)

		running := rtDispatcherOnly(t, db, scanner, 1, nil)
		eventually(t, func(c *assert.CollectT) {
			releases, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", rtQueueScanner, "reason", "busy")
			assert.GreaterOrEqual(c, releases, 2.0)
		}, "the task was not given back")
		eventually(t, func(c *assert.CollectT) {
			current, err := db.Store.GetTask(t.Context(), task.ID)
			require.NoError(c, err)
			// Between two attempts the task is pending with no attempt counted.
			if current.State == store.TaskPending {
				assert.Zero(c, current.Attempts)
				assert.Contains(c, current.LastError, "429")
			} else {
				assert.Fail(c, "the task is being tried")
			}
		}, "the task was not seen pending")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`), "a scan that was not taken is no scan")

		mu.Lock()
		busy = false
		mu.Unlock()
		rtQueueIsEmpty(t, db)
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	})

	t.Run("what a scanner does not scan is recorded as skipped, and the task ends", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		scanner.change(func(s *rtStub) {
			s.refuse = func(scan.Request, int) error { return fmt.Errorf("%w: not this kind of resource", scan.ErrUnsupported) }
		})
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)

		rtDispatcherOnly(t, db, scanner, 1, nil)
		eventually(t, func(c *assert.CollectT) {
			skipped, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'skipped'`)
			require.NoError(c, err)
			assert.Equal(c, 1, skipped)
		}, "no skipped scan was recorded")
		rtQueueIsEmpty(t, db)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
		assert.Len(t, scanner.seen(), 1)
		assert.Equal(t, "skipped", storetest.Value[string](t, db, `SELECT last_status FROM artifact_scans WHERE artifact_id = $1`, artifact.artifact))
		assert.Contains(t, storetest.Value[string](t, db, `SELECT error FROM scans`), "422")
	})

	t.Run("a scan that keeps failing is tried as often as configured, then the task stays failed until it is retried", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		var mu sync.Mutex
		broken := true
		scanner.change(func(s *rtStub) {
			s.refuse = func(scan.Request, int) error {
				mu.Lock()
				defer mu.Unlock()
				if broken {
					return errors.New("the tool crashed")
				}
				return nil
			}
		})
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		task := rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)

		running := rtDispatcherOnly(t, db, scanner, 1, entry{"maxAttempts": 3})
		eventually(t, func(c *assert.CollectT) {
			current, err := db.Store.GetTask(t.Context(), task.ID)
			require.NoError(c, err)
			assert.Equal(c, store.TaskFailed, current.State)
		}, "the task did not end as failed")

		failed, err := db.Store.GetTask(t.Context(), task.ID)
		require.NoError(t, err)
		assert.Equal(t, 3, failed.Attempts)
		assert.Contains(t, failed.LastError, "the tool crashed")
		assert.Len(t, scanner.seen(), 3)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'failed'`))
		assert.Equal(t, "failed", storetest.Value[string](t, db, `SELECT last_status FROM artifact_scans WHERE artifact_id = $1`, artifact.artifact))
		retried, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", rtQueueScanner, "reason", "error")
		assert.InDelta(t, 2, retried, 0, "two attempts were followed by another")
		scans, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scans_total", "scanner", rtQueueScanner, "kind", "match", "status", "failed")
		assert.InDelta(t, 3, scans, 0)

		// Retried, as the API does it, with the scanner repaired.
		mu.Lock()
		broken = false
		mu.Unlock()
		_, err = db.Store.Retry(t.Context(), task.ID)
		require.NoError(t, err)
		rtQueueIsEmpty(t, db)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
		assert.Equal(t, "succeeded", storetest.Value[string](t, db, `SELECT last_status FROM artifact_scans WHERE artifact_id = $1`, artifact.artifact))
	})

	t.Run("a report the store refuses for what it says fails the task at once", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		// A licence finding that does not say which licence: the contract has nothing
		// against it, and the store cannot key it.
		scanner.change(func(s *rtStub) {
			s.capabilities.FindingTypes = append(s.capabilities.FindingTypes, scan.FindingTypeLicense)
			s.findings = rtEverywhere(rtCVE)
			s.other = func(scan.Request, string) []scan.Finding {
				return []scan.Finding{{Type: scan.FindingTypeLicense, Data: []byte(`{"package_name":"openssl","package_version":"1.1.1","severity":"BLOCKER"}`)}}
			}
		})
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		task := rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)

		running := rtDispatcherOnly(t, db, scanner, 1, entry{"maxAttempts": 3})
		eventually(t, func(c *assert.CollectT) {
			current, err := db.Store.GetTask(t.Context(), task.ID)
			require.NoError(c, err)
			assert.Equal(c, store.TaskFailed, current.State)
		}, "the task did not end as failed")

		failed, err := db.Store.GetTask(t.Context(), task.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, failed.Attempts, "the scanner would say the same again: it is not asked again")
		assert.Contains(t, failed.LastError, "the report is refused")
		assert.Len(t, scanner.seen(), 1)
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'failed' AND error LIKE '%the report is refused%'`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM findings`), "nothing of the report was stored")
		retried, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", rtQueueScanner, "reason", "error")
		assert.Zero(t, retried)
	})

	t.Run("a scanner that asks for more than half a minute is given the time, up to ten minutes", func(t *testing.T) {
		db := storetest.New(t)
		patient := rtNewOut(t, "patient", 2*time.Minute)
		greedy := rtNewOut(t, "greedy", 6*time.Hour)
		tasks := map[string]*store.Task{
			"patient": rtMatch(t, db, "patient", rtStoreArtifact(t, db, "patient", 1).artifact, store.PriorityLow),
			"greedy":  rtMatch(t, db, "greedy", rtStoreArtifact(t, db, "greedy", 2).artifact, store.PriorityLow),
		}

		// The dispatcher's own delay is a tenth of a second: what delays the tasks is
		// what their scanners asked for.
		rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"dispatcher"},
			rtScanEntry(nil, rtScannerEntry("patient", patient.URL, nil), rtScannerEntry("greedy", greedy.URL, nil)))
		for name, bounds := range map[string][2]float64{"patient": {100, 125}, "greedy": {580, 605}} {
			eventually(t, func(c *assert.CollectT) {
				current, err := db.Store.GetTask(t.Context(), tasks[name].ID)
				require.NoError(c, err)
				assert.Equal(c, store.TaskPending, current.State)
				assert.Contains(c, current.LastError, "429")
			}, "the task of the scanner "+name+" was not given back")
			current, err := db.Store.GetTask(t.Context(), tasks[name].ID)
			require.NoError(t, err)
			assert.Zero(t, current.Attempts, "a scanner that is out costs no attempt")
			delay := storetest.Value[float64](t, db, `SELECT extract(epoch FROM not_before - now())::float8 FROM scan_tasks WHERE id = $1`, current.ID)
			assert.Greater(t, delay, bounds[0], name)
			assert.Less(t, delay, bounds[1], name)
		}
		assert.Equal(t, 1, patient.asked(), "and it is not asked again before")
		assert.Equal(t, 1, greedy.asked())
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`))
	})

	t.Run("a task of low priority is not starved: every fourth claim of a worker takes the oldest", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		low := rtStoreArtifact(t, db, rtQueueScanner, 1000)
		lowTask := rtMatch(t, db, rtQueueScanner, low.artifact, store.PriorityLow)
		for n := range 40 {
			rtMatch(t, db, rtQueueScanner, rtStoreArtifact(t, db, rtQueueScanner, n+1).artifact, store.PriorityHigh)
		}
		// Everything has been due for a while; the task of low priority the longest.
		db.Exec(t, `UPDATE scan_tasks SET enqueued_at = now() - interval '1 hour', not_before = now() - interval '1 hour'`)
		db.Exec(t, `UPDATE scan_tasks SET enqueued_at = now() - interval '2 hours' WHERE id = $1`, lowTask.ID)

		rtDispatcherOnly(t, db, scanner, 1, nil)
		rtQueueIsEmpty(t, db)

		order := scanner.seen()
		require.Len(t, order, 41)
		position := slices.IndexFunc(order, func(r scan.Request) bool { return r.Resource.Digest == low.digest })
		assert.Equal(t, 3, position, "three claims by priority, the fourth by age")
	})

	t.Run("a scan the scanner accepts for later is polled, and committed once", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewLater(t, rtQueueScanner)
		artifact := rtStoreArtifact(t, db, rtQueueScanner, 1)
		rtMatch(t, db, rtQueueScanner, artifact.artifact, store.PriorityLow)

		rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"dispatcher"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, nil)))
		rtQueueIsEmpty(t, db)

		created, polled := scanner.asked()
		assert.Equal(t, 1, created, "the scan is started once")
		assert.Equal(t, 3, polled, "and asked for until the report is there")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'succeeded' AND kind = 'match'`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM findings WHERE datasource = $1`, rtQueueScanner))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("a dispatcher that stops gives its task back, and the attempt does not count", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewHeld(t, rtQueueScanner)
		task := rtMatch(t, db, rtQueueScanner, rtStoreArtifact(t, db, rtQueueScanner, 1).artifact, store.PriorityLow)

		running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"dispatcher"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, entry{"concurrency": 1})))
		scanner.await(t, scanner.started, "the scan did not start")
		require.NoError(t, running.shutdown())
		scanner.await(t, scanner.givenUp, "the scan was not given up")

		current, err := db.Store.GetTask(t.Context(), task.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TaskPending, current.State)
		assert.Zero(t, current.Attempts, "a scan that was stopped is no attempt")
		assert.Empty(t, current.LeaseOwner)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`))
	})

	t.Run("a worker that lost its lease stops, and writes nothing", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewHeld(t, rtQueueScanner)
		task := rtMatch(t, db, rtQueueScanner, rtStoreArtifact(t, db, rtQueueScanner, 1).artifact, store.PriorityLow)

		running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"dispatcher"},
			rtScanEntry(entry{"leaseDuration": "1500ms"}, rtScannerEntry(rtQueueScanner, scanner.URL, entry{"concurrency": 1})))
		scanner.await(t, scanner.started, "the scan did not start")
		// The task goes to another worker, as it does when a lease ran out and was reaped.
		db.Exec(t, `UPDATE scan_tasks SET lease_owner = 'another worker', lease_expires_at = now() + interval '1 hour' WHERE id = $1`, task.ID)
		scanner.await(t, scanner.givenUp, "the worker did not stop the scan of a task it lost")
		require.NoError(t, running.shutdown())

		current, err := db.Store.GetTask(t.Context(), task.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TaskRunning, current.State, "the task is as its new worker has it")
		assert.Equal(t, "another worker", current.LeaseOwner)
		assert.Equal(t, 1, current.Attempts)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`))
	})

	t.Run("the age of the oldest pending task is a metric of its lane", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		task := rtMatch(t, db, rtQueueScanner, rtStoreArtifact(t, db, rtQueueScanner, 1).artifact, store.PriorityLow)
		db.Exec(t, `UPDATE scan_tasks SET enqueued_at = now() - interval '10 minutes', not_before = now() - interval '10 minutes' WHERE id = $1`, task.ID)

		// No dispatcher: the task stays where it is.
		running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, nil)))
		eventually(t, func(c *assert.CollectT) {
			age, ok := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_tasks_oldest_pending_age_seconds", "kind", "match", "scanner", rtQueueScanner)
			assert.True(c, ok)
			assert.GreaterOrEqual(c, age, 590.0)
			assert.Less(c, age, 700.0)
		}, "the age of the lane is not scraped")
	})

	t.Run("a refreshed vulnerability database starts a wave; the next one supersedes it; a wave that is worked off completes", func(t *testing.T) {
		db := storetest.New(t)
		scanner := rtNewStub(t, rtQueueScanner)
		scanner.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
		rtBuiltinPolicy(t, db)
		rtTrackScanned(t, db, 3)
		findingEvents := rtCount(t, db, `SELECT count(*) FROM events WHERE kind LIKE 'finding.%'`)
		waves := func(c *assert.CollectT) []store.Operation { return rtWaves(c, db) }

		// Only a scheduler: nothing works the queue off.
		scanner.refresh(time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC))
		scheduling := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, nil)))
		eventually(t, func(c *assert.CollectT) {
			started := waves(c)
			require.Len(c, started, 1)
			assert.Equal(c, store.OperationRunning, started[0].State)
			require.NotNil(c, started[0].Total)
			assert.EqualValues(c, 3, *started[0].Total)
		}, "the first wave was not started")
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'match' AND cause = 'rematch' AND trace_link AND priority = 1`))
		eventually(t, func(c *assert.CollectT) {
			_, ok := scheduling.rtMetric("ocm_system_ocm_k8s_toolkit_rematch_wave_age_seconds", "scanner", rtQueueScanner)
			assert.True(c, ok)
		}, "the age of the wave is not scraped")

		scanner.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))
		eventually(t, func(c *assert.CollectT) {
			started := waves(c)
			require.Len(c, started, 2)
			assert.Equal(c, store.OperationSuperseded, started[0].State, "the wave that was not done when the database was refreshed again")
			assert.Equal(c, store.OperationRunning, started[1].State)
		}, "the second wave did not supersede the first")
		superseded, ok := scheduling.rtMetric("ocm_system_ocm_k8s_toolkit_rematch_wave_duration_seconds_count", "scanner", rtQueueScanner, "outcome", "superseded")
		assert.True(t, ok)
		assert.InDelta(t, 1, superseded, 0)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scan_tasks`), "the tasks that were queued stand for the new wave as well")

		// A dispatcher works the queue off: the wave completes.
		rtDispatcherOnly(t, db, scanner, 2, nil)
		eventually(t, func(c *assert.CollectT) {
			started := waves(c)
			require.Len(c, started, 2)
			assert.Equal(c, store.OperationSucceeded, started[1].State)
			require.NotNil(c, started[1].Total)
			assert.Equal(c, *started[1].Total, started[1].Processed)
		}, "the second wave did not complete")

		scanner.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		eventually(t, func(c *assert.CollectT) {
			started := waves(c)
			require.Len(c, started, 3)
			assert.Equal(c, store.OperationSucceeded, started[2].State)
			require.NotNil(c, started[2].Total)
			assert.EqualValues(c, 3, *started[2].Total)
			assert.EqualValues(c, 3, started[2].Processed, "a wave that is worked off has processed all of its tasks")
			assert.NotNil(c, started[2].FinishedAt)
		}, "the third wave did not complete")
		rtQueueIsEmpty(t, db)
		assert.Len(t, scanner.seen(), 6, "every artifact was matched once per wave that was worked off")
		assert.Equal(t, findingEvents, rtCount(t, db, `SELECT count(*) FROM events WHERE kind LIKE 'finding.%'`),
			"reports that say what was said before change nothing")
		completed, _ := scheduling.rtMetric("ocm_system_ocm_k8s_toolkit_rematch_wave_duration_seconds_count", "scanner", rtQueueScanner, "outcome", "completed")
		assert.InDelta(t, 2, completed, 0)
		superseded, _ = scheduling.rtMetric("ocm_system_ocm_k8s_toolkit_rematch_wave_duration_seconds_count", "scanner", rtQueueScanner, "outcome", "superseded")
		assert.InDelta(t, 1, superseded, 0)
	})
}

// Test_Integration_WaveRecovery pins that a refreshed vulnerability database is not lost
// with the scheduler that noticed it. Recording the time of the database is what elects
// the process that starts the wave; one that dies after it recorded the time and before
// it enqueued the wave leaves a time that is no news to anybody. The schedulers that
// run afterwards find the time without a wave and start it, once between them.
func Test_Integration_WaveRecovery(t *testing.T) {
	db := storetest.New(t)
	scanner := rtNewStub(t, rtQueueScanner)
	scanner.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
	rtBuiltinPolicy(t, db)
	rtTrackScanned(t, db, 3)

	// What the scheduler that died left behind: the time of the database is recorded,
	// and nothing else happened.
	refreshed := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)
	scanner.refresh(refreshed)
	news, err := db.Store.AdvanceScannerDB(t.Context(), rtQueueScanner, refreshed)
	require.NoError(t, err)
	require.True(t, news)
	require.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
	require.Zero(t, rtCount(t, db, `SELECT count(*) FROM operations WHERE kind = 'rematch_wave'`))

	// Two schedulers take over. To both the database of the scanner is the one that is
	// recorded: neither is elected by it.
	recovering := rtQuickScheduler
	recovering.WaveRecovery = 300 * time.Millisecond
	for range 2 {
		rtStartScanning(t, db, recovering, rtQuickDispatcher, []string{"scheduler"},
			rtScanEntry(nil, rtScannerEntry(rtQueueScanner, scanner.URL, nil)))
	}
	eventually(t, func(c *assert.CollectT) {
		started := rtWaves(c, db)
		require.Len(c, started, 1)
		assert.Equal(c, store.OperationRunning, started[0].State)
		require.NotNil(c, started[0].Total)
		assert.EqualValues(c, 3, *started[0].Total, "whichever of them enqueued the tasks, the wave counts them")
		assert.JSONEq(c, `{"db_updated_at":"2026-11-01T06:00:00Z"}`, string(started[0].Cursor))
	}, "the wave of the recorded database was not started")
	assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'match' AND cause = 'rematch' AND trace_link`))

	// The wave is an ordinary one: a dispatcher works it off, and it completes.
	rtDispatcherOnly(t, db, scanner, 2, nil)
	eventually(t, func(c *assert.CollectT) {
		started := rtWaves(c, db)
		require.Len(c, started, 1)
		assert.Equal(c, store.OperationSucceeded, started[0].State)
		assert.EqualValues(c, 3, started[0].Processed)
	}, "the recovered wave did not complete")
	rtQueueIsEmpty(t, db)
	assert.Len(t, scanner.seen(), 3, "every artifact was matched once")

	// The time has its wave now: nobody starts another one for it, however long it is
	// looked at.
	require.Never(t, func() bool {
		waves, err := rtCountRows(db, `SELECT count(*) FROM operations WHERE kind = 'rematch_wave'`)
		return err != nil || waves != 1
	}, 4*recovering.WaveRecovery, 50*time.Millisecond, "a second wave was started for the same database")
	assert.Len(t, scanner.seen(), 3)
}

// rtHeld is a scanner whose scans do not end by themselves: one ends when whoever asked
// for it gives up, or when the test is over.
type rtHeld struct {
	name string
	URL  string
	// started and givenUp get an entry per scan that started and per scan that was
	// given up.
	started chan struct{}
	givenUp chan struct{}
	over    chan struct{}
}

var _ scan.Scanner = (*rtHeld)(nil)

func rtNewHeld(t *testing.T, name string) *rtHeld {
	t.Helper()
	h := &rtHeld{name: name, started: make(chan struct{}, 64), givenUp: make(chan struct{}, 64), over: make(chan struct{})}
	h.URL = rtServeScanner(t, h)
	// Before the server is closed: a scan that is still held must not keep it open.
	t.Cleanup(func() { close(h.over) })
	return h
}

func (h *rtHeld) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{Name: h.name, Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, nil
}

func (h *rtHeld) Scan(ctx context.Context, _ scan.Request) (*scan.Report, error) {
	h.started <- struct{}{}
	select {
	case <-ctx.Done():
		h.givenUp <- struct{}{}
		return nil, ctx.Err()
	case <-h.over:
		return nil, errors.New("the test is over")
	}
}

// await waits for an entry of one of the channels of the scanner.
func (h *rtHeld) await(t *testing.T, events <-chan struct{}, otherwise string) {
	t.Helper()
	select {
	case <-events:
	case <-time.After(wait):
		require.FailNow(t, otherwise)
	}
}

// rtOut is a scanner service that cannot take scans for a while, and says for how long.
type rtOut struct {
	t          *testing.T
	name       string
	retryAfter time.Duration
	URL        string

	mu      sync.Mutex
	created int
}

var _ servicev1.ServerInterface = (*rtOut)(nil)

func rtNewOut(t *testing.T, name string, retryAfter time.Duration) *rtOut {
	t.Helper()
	o := &rtOut{t: t, name: name, retryAfter: retryAfter}
	served := httptest.NewServer(servicev1.Handler(o))
	t.Cleanup(served.Close)
	o.URL = served.URL
	return o
}

// asked returns how often the scanner was asked to scan.
func (o *rtOut) asked() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.created
}

func (o *rtOut) answer(w http.ResponseWriter, status int, body any) {
	raw, err := json.Marshal(body, ocmruntime.JSONOptions)
	if err != nil {
		o.t.Errorf("encoding the answer of the scanner: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (o *rtOut) GetCapabilities(w http.ResponseWriter, _ *http.Request) {
	o.answer(w, http.StatusOK, servicev1.Capabilities{
		Name: o.name, Version: "1.0.0", FindingTypes: []string{string(scan.FindingTypeVulnerability)},
	})
}

func (o *rtOut) GetChanges(w http.ResponseWriter, _ *http.Request, _ servicev1.GetChangesParams) {
	o.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no change feed"}})
}

func (o *rtOut) PutAssessments(w http.ResponseWriter, _ *http.Request) {
	o.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no write-back"}})
}

func (o *rtOut) CreateScan(w http.ResponseWriter, r *http.Request) {
	// The upload is read to its end before the answer, as the contract asks.
	_, _ = io.Copy(io.Discard, r.Body)
	o.mu.Lock()
	o.created++
	o.mu.Unlock()
	w.Header().Set("Retry-After", strconv.Itoa(int(o.retryAfter.Seconds())))
	o.answer(w, http.StatusTooManyRequests, servicev1.Error{Error: servicev1.ErrorDetail{Code: "busy", Message: "out for maintenance"}})
}

func (o *rtOut) GetScan(w http.ResponseWriter, _ *http.Request, _ string) {
	o.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no such scan"}})
}

// rtLater is a scanner service that works on its own time: it accepts a scan, says twice
// that it is still at it, and then hands out the report.
type rtLater struct {
	t    *testing.T
	name string
	URL  string

	mu      sync.Mutex
	created int
	polled  int
}

var _ servicev1.ServerInterface = (*rtLater)(nil)

func rtNewLater(t *testing.T, name string) *rtLater {
	t.Helper()
	l := &rtLater{t: t, name: name}
	served := httptest.NewServer(servicev1.Handler(l))
	t.Cleanup(served.Close)
	l.URL = served.URL
	return l
}

func (l *rtLater) asked() (created, polled int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.created, l.polled
}

func (l *rtLater) answer(w http.ResponseWriter, status int, body any) {
	raw, err := json.Marshal(body, ocmruntime.JSONOptions)
	if err != nil {
		l.t.Errorf("encoding the answer of the scanner: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (l *rtLater) GetCapabilities(w http.ResponseWriter, _ *http.Request) {
	l.answer(w, http.StatusOK, servicev1.Capabilities{
		Name: l.name, Version: "2.0.0", FindingTypes: []string{string(scan.FindingTypeVulnerability)},
	})
}

func (l *rtLater) GetChanges(w http.ResponseWriter, _ *http.Request, _ servicev1.GetChangesParams) {
	l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no change feed"}})
}

func (l *rtLater) PutAssessments(w http.ResponseWriter, _ *http.Request) {
	l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no write-back"}})
}

func (l *rtLater) CreateScan(w http.ResponseWriter, r *http.Request) {
	// The upload is read to its end before the answer, as the contract asks.
	_, _ = io.Copy(io.Discard, r.Body)
	l.mu.Lock()
	l.created++
	l.mu.Unlock()
	l.answer(w, http.StatusAccepted, servicev1.ScanAccepted{ID: "scan-1", RetryAfterSeconds: 0})
}

func (l *rtLater) GetScan(w http.ResponseWriter, _ *http.Request, id string) {
	l.mu.Lock()
	l.polled++
	polled := l.polled
	l.mu.Unlock()
	if id != "scan-1" {
		l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no such scan"}})
		return
	}
	if polled < 3 {
		l.answer(w, http.StatusAccepted, servicev1.ScanAccepted{ID: id, RetryAfterSeconds: 0})
		return
	}
	now := time.Now().UTC()
	report, err := scanservice.ReportToWire(&scan.Report{
		Target: scan.TargetKindSBOM, ScannerVersion: "2.0.0", StartedAt: now, FinishedAt: now,
		Results: []scan.PlatformResult{{Vulnerabilities: []scan.VulnerabilityFinding{rtCritical(rtCVE)}}},
	})
	if err != nil {
		l.t.Errorf("the report of the scanner: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	l.answer(w, http.StatusOK, report)
}
