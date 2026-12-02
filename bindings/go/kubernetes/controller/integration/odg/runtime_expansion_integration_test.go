package odg_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The component the component of the scenarios references.
const rtBaseComponent = "example.org/base"

// Test_Integration_Expansion pins what the expansion of a scan policy makes of its spec:
// which versions and resources it selects, what it does with a spec it cannot serve and
// with a policy that is suspended, how a resource without digest gets one, and what the
// summary of the policy says afterwards.
func Test_Integration_Expansion(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	publisher := rtNewPublisher(t, registry)
	publisher.component(rtBaseComponent, "3.1.0").blob("os", "the base system", true).publish()
	publisher.component(rtAppComponent, "0.9.0").blob("img", "the image of 0.9.0", true).publish()
	publisher.component(rtAppComponent, "1.0.0").referencing(rtBaseComponent, "3.1.0").
		blob("img", "the image of 1.0.0", true).blob("notes", "release notes", true).publish()
	const undeclared = "content the descriptor names no digest of"
	publisher.component("example.org/loose", "1.0.0").blob("data", undeclared, false).blob("more", "more of it", false).publish()
	publisher.component("example.org/odd", "1.0.0").blob("unscannable", "nothing a scanner reads", true).blob("crashing", "what the tool chokes on", true).publish()

	trivy := rtNewStub(t, "trivy")
	// The scanner does not scan one of the resources and fails on another, until told
	// otherwise.
	var healed bool
	trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.refuse = func(req scan.Request, _ int) error {
			s.mu.Lock()
			done := healed
			s.mu.Unlock()
			switch {
			case done:
				return nil
			case req.Resource.Name == "unscannable":
				return fmt.Errorf("%w: not this kind of content", scan.ErrUnsupported)
			case req.Resource.Name == "crashing":
				return errors.New("the tool crashed")
			}
			return nil
		}
	})
	running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		// One download per registry host at a time, refilled quickly: the second has to wait.
		rtScanEntry(entry{"hostRateLimit": entry{"requestsPerSecond": 20, "burst": 1}}, rtScannerEntry("trivy", trivy.URL, nil)),
		rtPlainHTTPEntry(registry.address))

	// selected returns what a policy selects, as "<component>:<version>/<resource>".
	selected := func(t *testing.T, policy string) []string {
		t.Helper()
		return storetest.Value[[]string](t, db, `
			SELECT COALESCE(array_agg(r.component_name || ':' || r.component_version || '/' || r.name ORDER BY r.component_name, r.component_version, r.name), '{}')
			FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id WHERE pr.policy_id = $1 AND pr.ended_at IS NULL`, policy)
	}
	expanded := func(t *testing.T, id string) *store.Policy {
		t.Helper()
		var policy *store.Policy
		eventually(t, func(c *assert.CollectT) {
			var err error
			policy, err = db.Store.GetPolicy(t.Context(), id)
			require.NoError(c, err)
			assert.NotNil(c, policy.LastExpandedAt)
			assert.Empty(c, policy.LastError)
		}, "the policy was not expanded")
		rtQueueIsEmpty(t, db)
		return policy
	}

	t.Run("without a selection the newest version is covered, with everything it references", func(t *testing.T) {
		drive.putPolicy(t, "newest", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil))
		policy := expanded(t, "newest")
		assert.Equal(t, []string{rtAppComponent + ":1.0.0/img", rtAppComponent + ":1.0.0/notes", rtBaseComponent + ":3.1.0/os"}, selected(t, "newest"))
		assert.True(t, policy.NextExpandAt.After(db.Now(t).Add(50*time.Minute)), "it is due again after the resolve interval of the service")
		assert.Empty(t, policy.Traceparent)
	})

	t.Run("versions and resources are selected as the spec says", func(t *testing.T) {
		recursive := false
		drive.putPolicy(t, "narrow", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Versions.Constraint = "<1.0.0"
			spec.Recursive = &recursive
		}))
		expanded(t, "narrow")
		assert.Equal(t, []string{rtAppComponent + ":0.9.0/img"}, selected(t, "narrow"))

		drive.putPolicy(t, "named", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Versions.Exact = []string{"1.0.0", "0.9.0"}
			spec.Resources.Names = []string{"img", "os"}
		}))
		expanded(t, "named")
		assert.Equal(t, []string{rtAppComponent + ":0.9.0/img", rtAppComponent + ":1.0.0/img", rtBaseComponent + ":3.1.0/os"}, selected(t, "named"))

		// A spec that selects less than before ends what it no longer selects.
		drive.putPolicy(t, "named", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Versions.Exact = []string{"1.0.0"}
			spec.Resources.Identities = []map[string]string{{"name": "img", "version": "1.0.0"}}
		}))
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, []string{rtAppComponent + ":1.0.0/img"}, selected(t, "named"))
		}, "the selection was not narrowed")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'named' AND ended_at IS NOT NULL`))
	})

	t.Run("a spec the service cannot serve is the error of the policy, until it is put right", func(t *testing.T) {
		drive.putPolicy(t, "broken", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Scanners = []string{"nessus"}
		}))
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "broken")
			require.NoError(c, err)
			assert.Contains(c, policy.LastError, `scanner "nessus" is not registered`)
			assert.Positive(c, policy.ExpansionFailures)
			assert.Nil(c, policy.LastExpandedAt)
		}, "the expansion did not fail")
		assert.Empty(t, selected(t, "broken"), "a failed expansion selects nothing")
		failed, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_policy_expansions_total", "outcome", "error")
		assert.Positive(t, failed)

		drive.putPolicy(t, "broken", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Scanners = []string{"trivy"}
		}))
		expanded(t, "broken")
		assert.Len(t, selected(t, "broken"), 3)

		// A component that is not in the repository.
		drive.putPolicy(t, "missing", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Versions.Exact = []string{"7.7.7"}
		}))
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "missing")
			require.NoError(c, err)
			assert.Contains(c, policy.LastError, "7.7.7")
		}, "the expansion of a version that does not exist did not fail")
	})

	t.Run("a suspended policy is kept and not expanded", func(t *testing.T) {
		suspended := true
		spec := rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) { spec.Suspend = &suspended })
		drive.putPolicy(t, "paused", "team-a", spec)
		// Another policy is put after it and expanded: the expansion has passed it by.
		drive.putPolicy(t, "after", "team-a", rtPolicySpec(registry.specification(), rtBaseComponent, nil))
		expanded(t, "after")
		paused, err := db.Store.GetPolicy(t.Context(), "paused")
		require.NoError(t, err)
		assert.Nil(t, paused.LastExpandedAt)
		assert.Empty(t, paused.LastError)
		assert.Empty(t, selected(t, "paused"))
		assert.True(t, paused.NextExpandAt.After(db.Now(t).Add(50*time.Minute)), "it is looked at again after its resolve interval")

		spec.Suspend = nil
		drive.putPolicy(t, "paused", "team-a", spec)
		resumed := expanded(t, "paused")
		assert.Len(t, selected(t, "paused"), 3)
		assert.EqualValues(t, 0, paused.ExpandedGeneration, "a policy that was never expanded says so")
		assert.Equal(t, resumed.Generation, resumed.ExpandedGeneration)

		// Suspended again: what it selected is kept, and so is the generation it was
		// last expanded at, which is no longer its own.
		spec.Suspend = &suspended
		drive.putPolicy(t, "paused", "team-a", spec)
		rtExpandNow(t, db, "after")
		eventually(t, func(c *assert.CollectT) {
			after, err := db.Store.GetPolicy(t.Context(), "after")
			require.NoError(c, err)
			assert.True(c, after.NextExpandAt.After(db.Now(t).Add(time.Minute)))
			again, err := db.Store.GetPolicy(t.Context(), "paused")
			require.NoError(c, err)
			assert.True(c, again.NextExpandAt.After(db.Now(t).Add(50*time.Minute)), "the expansion has looked at it and put it off")
		}, "the expansion did not pass the suspended policy by")
		again, err := db.Store.GetPolicy(t.Context(), "paused")
		require.NoError(t, err)
		assert.Equal(t, resumed.Generation+1, again.Generation)
		assert.Equal(t, resumed.Generation, again.ExpandedGeneration, "nothing was expanded for the spec that suspends it")
		assert.Len(t, selected(t, "paused"), 3)
	})

	t.Run("a scan that was skipped or failed for good is not asked for again at every expansion", func(t *testing.T) {
		drive.putPolicy(t, "odd", "team-a", rtPolicySpec(registry.specification(), "example.org/odd", nil))
		attempts := func(c *assert.CollectT) (skipped, failed int) {
			var err error
			skipped, err = rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'skipped'`)
			require.NoError(c, err)
			failed, err = rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'failed'`)
			require.NoError(c, err)
			return skipped, failed
		}
		eventually(t, func(c *assert.CollectT) {
			skipped, failed := attempts(c)
			assert.Equal(c, 1, skipped)
			assert.Equal(c, 3, failed, "every attempt the service is configured to make")
			stuck, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE state = 'failed' AND attempts = 3`)
			require.NoError(c, err)
			assert.Equal(c, 1, stuck)
		}, "the scans did not end skipped and failed")
		rtQueueIsEmpty(t, db)
		asked := len(trivy.seen())

		// The policy is expanded again and again: neither scan is asked for.
		for range 2 {
			rtExpandNow(t, db, "odd")
			eventually(t, func(c *assert.CollectT) {
				policy, err := db.Store.GetPolicy(t.Context(), "odd")
				require.NoError(c, err)
				assert.True(c, policy.NextExpandAt.After(db.Now(t).Add(time.Minute)))
				assert.Empty(c, policy.LastError)
			}, "the policy was not expanded again")
		}
		rtQueueIsEmpty(t, db)
		assert.Len(t, trivy.seen(), asked, "the scanner was not asked again")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'skipped'`))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'failed'`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE state = 'failed' AND attempts = 3`), "the task that failed stays failed")
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "odd")
			require.NoError(c, err)
			var summary odgv2.PolicySummary
			require.NoError(c, json.Unmarshal(policy.Summary, &summary))
			assert.Equal(c, 2, summary.Resources)
			assert.Zero(c, summary.Scanned)
			assert.Zero(c, summary.Pending)
			assert.Equal(c, 1, summary.Failed)
		}, "the summary does not show the task that failed")

		// A day later (the service has no other interval for it) both are asked for
		// again, once, and the scanner has learned meanwhile.
		trivy.change(func(*rtStub) { healed = true })
		db.Exec(t, `UPDATE artifact_scans SET last_finished_at = now() - interval '25 hours' WHERE last_status <> 'succeeded'`)
		rtExpandNow(t, db, "odd")
		eventually(t, func(c *assert.CollectT) {
			scanned, err := rtCountRows(db, `
				SELECT count(*) FROM artifact_scans s JOIN resources r ON r.artifact_id = s.artifact_id
				WHERE r.component_name = 'example.org/odd' AND s.last_status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, 2, scanned)
		}, "the scans were not asked for again after the interval")
		rtQueueIsEmpty(t, db)
		assert.Len(t, trivy.seen(), asked+2)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`), "the task that had failed was brought back and is done")
	})

	t.Run("a resource without digest is fetched to find out which artifact it is", func(t *testing.T) {
		scans := len(trivy.seen())
		drive.putPolicy(t, "loose", "team-a", rtPolicySpec(registry.specification(), "example.org/loose", nil))
		expanded(t, "loose")
		eventually(t, func(c *assert.CollectT) {
			linked, err := rtCountRows(db, `SELECT count(*) FROM resources WHERE component_name = 'example.org/loose' AND artifact_id IS NOT NULL`)
			require.NoError(c, err)
			assert.Equal(c, 2, linked)
			scanned, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE cause = 'resolve' AND status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, 2, scanned)
		}, "the resources were not resolved and scanned")
		rtQueueIsEmpty(t, db)

		sum := sha256.Sum256([]byte(undeclared))
		assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), storetest.Value[string](t, db, `
			SELECT a.digest FROM resources r JOIN artifacts a ON a.id = r.artifact_id WHERE r.component_name = 'example.org/loose' AND r.name = 'data'`))
		assert.Len(t, trivy.seen(), scans+2)
		assert.Len(t, drive.findings(t, rtQuery{policy: "loose"}), 2, "what is found for the artifact is assessed for the resource")
		denied, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_rate_limit_denied_total", "host", registry.address)
		assert.Positive(t, denied, "the downloads of one registry host share its token bucket")

		// The next expansion fetches the resources again; they are what they were.
		rtExpandNow(t, db, "loose")
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "loose")
			require.NoError(c, err)
			assert.True(c, policy.NextExpandAt.After(db.Now(t).Add(time.Minute)))
		}, "the policy was not expanded again")
		rtQueueIsEmpty(t, db)
		assert.Len(t, trivy.seen(), scans+2, "content that did not change is not scanned again")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM artifacts a WHERE EXISTS (
			SELECT 1 FROM resources r WHERE r.artifact_id = a.id AND r.component_name = 'example.org/loose')`))
	})

	t.Run("the summary of a policy counts its resources", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "newest")
			require.NoError(c, err)
			var summary odgv2.PolicySummary
			require.NoError(c, json.Unmarshal(policy.Summary, &summary))
			assert.Equal(c, 3, summary.Resources)
			assert.Equal(c, 3, summary.Artifacts)
			assert.Equal(c, 3, summary.Scanned)
			assert.Zero(c, summary.Pending)
			assert.Zero(c, summary.Failed)
			assert.NotNil(c, summary.LastScanAt)
			assert.Nil(c, summary.OldestPendingAt)
			assert.Equal(c, []odgv2.FindingSummary{{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 3}}, summary.Findings)
			require.Len(c, summary.Versions, 2)
			assert.Equal(c, rtBaseComponent, summary.Versions[1].Component)
			assert.Equal(c, 1, summary.Versions[1].Resources)
			assert.Positive(c, policy.SummaryRevision)
			assert.Nil(c, policy.SummaryDirtyAt)
		}, "the summary of the policy is not what was found")
	})

	t.Run("a changed spec that changes nothing of the summary still tells those who follow revisions", func(t *testing.T) {
		var before *store.Policy
		eventually(t, func(c *assert.CollectT) {
			var err error
			before, err = db.Store.GetPolicy(t.Context(), "newest")
			require.NoError(c, err)
			assert.Nil(c, before.SummaryDirtyAt)
			assert.Equal(c, before.Generation, before.ExpandedGeneration)
		}, "the policy is not at rest")
		since := before.SummaryRevision
		following := func(c *assert.CollectT) []string {
			changed, _, err := db.Store.ListPolicies(t.Context(), store.PolicyFilter{Visible: store.AllTenants(), SinceRevision: &since}, store.Page{})
			require.NoError(c, err)
			var ids []string
			for i := range changed {
				// Other policies of the test may be summarised meanwhile.
				if changed[i].ID == "newest" {
					ids = append(ids, changed[i].ID)
				}
			}
			return ids
		}

		// No scheduler runs: the spec is put, and nothing is expanded.
		require.NoError(t, running.shutdown())
		drive.putPolicy(t, "newest", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			// How often the policy is expanded says nothing about what it selects.
			spec.Interval = "2h"
		}))
		put, err := db.Store.GetPolicy(t.Context(), "newest")
		require.NoError(t, err)
		assert.Equal(t, before.Generation+1, put.Generation)
		assert.Equal(t, before.Generation, put.ExpandedGeneration, "the summary and the error are still those of the spec before")
		assert.Equal(t, since, put.SummaryRevision, "the put alone is not what a follower waits for")

		// A scheduler expands the spec. What it selects is what was selected, and what
		// was found is what was found: the summary stays to the letter.
		rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
		var after *store.Policy
		eventually(t, func(c *assert.CollectT) {
			require.Equal(c, []string{"newest"}, following(c), "a client that asks what changed since its revision is told")
			var err error
			after, err = db.Store.GetPolicy(t.Context(), "newest")
			require.NoError(c, err)
			assert.Equal(c, put.Generation, after.ExpandedGeneration, "the expansion says which spec it worked on")
			assert.Nil(c, after.SummaryDirtyAt)
		}, "the expansion of the changed spec did not reach those who follow the policy")
		assert.Greater(t, after.SummaryRevision, since)
		assert.JSONEq(t, string(before.Summary), string(after.Summary))
		assert.Empty(t, after.LastError)
		assert.True(t, after.NextExpandAt.After(db.Now(t).Add(100*time.Minute)), "it is due again after the interval of its new spec")
	})
}
