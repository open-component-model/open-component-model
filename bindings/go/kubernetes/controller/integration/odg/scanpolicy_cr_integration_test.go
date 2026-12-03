package odg_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Test_Integration_ScanPolicyCR runs the ScanPolicy controller of the manager against
// the service: a control plane (envtest), the reconciler, its poller and what publishes
// its reports, the service in the test process with the roles api, scheduler and
// dispatcher on a PostgreSQL, a scanner that answers what the test tells it to, and a
// registry with a component.
//
// It follows one ScanPolicy object from its creation to its deletion: the policy the
// controller stores for it, the expansion and the scans of the service arriving in its
// status, a change of its spec, findings showing up in its status and as reports in its
// namespace, and what its deletion leaves behind. Nothing between the object and the
// database is replaced by a test double.
//
// The test needs the control plane binaries of envtest and is skipped without them; the
// message of the skip says how to run it.
func Test_Integration_ScanPolicyCR(t *testing.T) {
	crRequireControlPlane(t)

	const (
		namespace = "team-a"
		name      = "app-scan"
	)
	key := client.ObjectKey{Namespace: namespace, Name: name}
	id := odgv2.PolicyID(crCluster, namespace, name)
	require.Equal(t, "kind.team-a.app-scan", id)

	db := storetest.New(t)
	registry := rtStartRegistry(t)
	publisher := rtNewPublisher(t, registry)
	publisher.component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true).blob("base", "the base both share", true).publish()
	publisher.component(rtAppComponent, "1.1.0").blob("img", "the image of 1.1.0", true).blob("base", "the base both share", true).publish()

	// The scanner finds nothing at first.
	trivy := rtNewStub(t, "trivy")
	trivy.refresh(time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC))

	running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"api", "scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
	env := crStartController(t, running.URL)
	env.namespace(namespace)
	env.follow(namespace)

	// The Component resolved version 1.0.0 from the repository of the registry. Its
	// status carries the specification of its Repository object, which names the
	// repository with the type Repository objects usually have: a legacy name of the
	// type, which the controller passes on as it is and the service knows.
	repository := fmt.Appendf(nil, `{"type":"OCIRegistry","baseUrl":"http://%s","subPath":"components"}`, registry.address)
	component := env.component(namespace, "app", repository, rtAppComponent, "1.0.0")

	require.NoError(t, env.cluster.Create(t.Context(), &v1alpha1.ScanPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}},
	}))

	// ready waits until the object is ready with the given number of resources.
	ready := func(t *testing.T, resources int32) *v1alpha1.ScanPolicy {
		t.Helper()
		return env.until(key, "the object did not become ready", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
			isReady, reason, message := crReady(policy)
			require.True(c, isReady, "%s: %s", reason, message)
			require.Equal(c, resources, policy.Status.Resources)
			require.Equal(c, resources, policy.Status.Scanned)
		})
	}
	critical := func(open int32) []v1alpha1.FindingSummary {
		return []v1alpha1.FindingSummary{{Type: "finding/vulnerability", Severity: "CRITICAL", Open: open}}
	}

	t.Run("the object is mirrored as a scan policy with its id, tenant and origin", func(t *testing.T) {
		var stored *odgv2.ScanPolicy
		eventually(t, func(c *assert.CollectT) {
			response, err := env.api.GetScanPolicyWithResponse(t.Context(), id)
			require.NoError(c, err)
			require.Equal(c, http.StatusOK, response.StatusCode(), "%s", response.Body)
			stored = response.JSON200
		}, "the policy was not put")

		assert.Equal(t, id, stored.ID)
		assert.Equal(t, "kind/team-a", stored.Tenant)
		assert.Equal(t, odgv2.Origin{Cluster: crCluster, ClusterUID: env.uid, Namespace: namespace, Name: name}, stored.Origin)
		assert.NotEmpty(t, env.uid, "the UID of the kube-system namespace tells the cluster from another with the same id")
		assert.Nil(t, stored.DeletedAt)
		assert.Equal(t, rtAppComponent, stored.Spec.Component)
		assert.Equal(t, []string{"1.0.0"}, stored.Spec.Versions.Exact, "the policy follows the version the Component resolved")
		assert.JSONEq(t, string(registry.specification()), string(stored.Spec.Repository),
			"the repository was put under a legacy name of its type, and is stored under the canonical one")
		require.Contains(t, string(repository), `"type":"OCIRegistry"`, "the Component of this test spells the legacy name")

		policy, err := env.get(key)
		require.NoError(t, err)
		assert.Contains(t, policy.Finalizers, v1alpha1.ScanPolicyFinalizer)
		assert.Equal(t, v1alpha1.ScanModeBinary, policy.Spec.Mode)
	})

	t.Run("expansion, scans and summary of the service arrive in the status", func(t *testing.T) {
		policy := ready(t, 2)
		assert.Equal(t, id, policy.Status.PolicyID)
		assert.Zero(t, policy.Status.Pending)
		assert.Zero(t, policy.Status.Failed)
		assert.Equal(t, policy.Generation, policy.Status.ObservedGeneration)
		assert.Positive(t, policy.Status.SummaryRevision)
		require.NotNil(t, policy.Status.LastExpandedAt)
		require.NotNil(t, policy.Status.LastScanAt)
		assert.Nil(t, policy.Status.OldestPendingSince)
		for _, finding := range policy.Status.Findings {
			assert.Zero(t, finding.Open, "the scanner found nothing")
		}
		require.Len(t, policy.Status.Versions, 1)
		assert.Equal(t, rtAppComponent, policy.Status.Versions[0].Component)
		assert.Equal(t, "1.0.0", policy.Status.Versions[0].Version)
		assert.Equal(t, int32(2), policy.Status.Versions[0].Resources)

		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scans WHERE kind = 'content' AND status = 'succeeded'`))
		assert.Len(t, trivy.seen(), 2, "every artifact was scanned once")

		// The object went through pending before it was ready, and was never shown ready
		// for a generation the service had not resolved.
		states := env.seen()
		pending := false
		for _, state := range states {
			pending = pending || (!state.ready && state.reason == v1alpha1.ScanPendingReason)
			if state.ready {
				assert.True(t, pending, "ready before it was pending: %+v", states)
				assert.Equal(t, state.generation, state.observed)
			}
		}
		// One put stores the policy; the status then follows what the poller lists. A
		// second put is what the controller does when the first one overlapped a poll,
		// rather than trust what that poll listed. More would mean that it puts for every
		// change in the service.
		assert.LessOrEqual(t, env.requests.of(http.MethodPut), 2, "the status follows what the poller lists, without a put per change")
	})

	t.Run("reconciliations that change nothing write nothing and emit no event", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, 1, env.events.of(v1alpha1.ScanSucceededReason))
		}, "the object did not say that it is ready")
		before, err := env.get(key)
		require.NoError(t, err)
		generation := env.policy(id).Generation

		// Three reconciliations caused by the Component, each of which puts what is
		// stored already.
		puts := env.requests.of(http.MethodPut)
		for i := range 3 {
			env.touch(component, i)
			eventually(t, func(c *assert.CollectT) {
				assert.Equal(c, puts+i+1, env.requests.of(http.MethodPut))
			}, "the change of the Component did not have the object reconciled")
		}
		env.polls()

		after, err := env.get(key)
		require.NoError(t, err)
		assert.Equal(t, before.ResourceVersion, after.ResourceVersion, "the object was written although nothing changed")
		assert.Equal(t, 1, env.events.of(v1alpha1.ScanSucceededReason), "ready all along is one event")
		assert.Equal(t, puts+3, env.requests.of(http.MethodPut))
		stored := env.policy(id)
		assert.Equal(t, generation, stored.Generation, "putting what is stored changes nothing")
		assert.Equal(t, stored.Generation, stored.ExpandedGeneration)
		assert.Equal(t, stored.Generation, stored.SummaryGeneration, "the summary the status shows is that of this generation")
	})

	t.Run("findings show up in the status without the policy being put", func(t *testing.T) {
		puts := env.requests.of(http.MethodPut)
		trivy.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
		trivy.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))

		policy := env.until(key, "the findings did not arrive", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
			isReady, reason, message := crReady(policy)
			require.True(c, isReady, "%s: %s", reason, message)
			require.Equal(c, critical(2), policy.Status.Findings)
		})
		require.Len(t, policy.Status.Versions, 1)
		assert.Equal(t, critical(2), policy.Status.Versions[0].Worst)
		assert.Equal(t, int32(2), policy.Status.Scanned)
		// The stored specification is not the one the controller sends (the service
		// writes the canonical name of the repository type): the controller knows from the
		// answer to its put that the two are the same, and does not put again.
		assert.Equal(t, puts, env.requests.of(http.MethodPut), "what the poller listed was enough")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings`))
	})

	t.Run("the findings are published as reports in the namespace of the object", func(t *testing.T) {
		// The service reports the two resources the policy selects, each with the one
		// vulnerability the scanner found in its artifact: the controller reads that
		// through the API and writes a report per resource.
		reports := &openreportsv1alpha1.ReportList{}
		policy := env.until(key, "the reports were not published", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
			published := crCondition(policy, v1alpha1.ReportsPublishedCondition)
			require.NotNil(c, published)
			require.Equal(c, v1alpha1.PublishedReason, published.Reason, published.Message)
			require.Equal(c, policy.Status.SummaryRevision, policy.Status.ReportsRevision)
			require.NoError(c, env.cluster.List(t.Context(), reports,
				client.InNamespace(namespace), client.MatchingLabels{"reports.delivery.ocm.software/policy": name}))
			require.Len(c, reports.Items, 2)
			for _, report := range reports.Items {
				require.Len(c, report.Results, 1, report.Name)
			}
		})
		assert.Equal(t, "2 result(s) of 2 resource(s) in 2 report(s)", crCondition(policy, v1alpha1.ReportsPublishedCondition).Message)

		resources := map[string]bool{}
		for _, report := range reports.Items {
			require.Len(t, report.OwnerReferences, 1)
			assert.Equal(t, policy.UID, report.OwnerReferences[0].UID, "the report goes with its ScanPolicy")
			assert.Equal(t, rtAppComponent, report.Annotations["reports.delivery.ocm.software/component"])
			assert.Equal(t, "1.0.0", report.Annotations["reports.delivery.ocm.software/component-version"])
			resources[report.Annotations["reports.delivery.ocm.software/resource"]] = true
			require.NotNil(t, report.Scope)
			assert.Equal(t, v1alpha1.KindComponent, report.Scope.Kind)
			assert.Equal(t, "app", report.Scope.Name)
			assert.Equal(t, openreportsv1alpha1.ReportSummary{Fail: 1}, report.Summary)

			result := report.Results[0]
			assert.Equal(t, "trivy", result.Source)
			assert.Equal(t, rtCVE, result.Policy)
			assert.Equal(t, "finding/vulnerability", result.Category)
			assert.Equal(t, openreportsv1alpha1.Result("fail"), result.Result)
			assert.Equal(t, openreportsv1alpha1.ResultSeverity("critical"), result.Severity)
			assert.Equal(t, "kind/team-a", result.Properties["tenant"])
			assert.Equal(t, "CRITICAL", result.Properties["effective_severity"])
			assert.NotEmpty(t, result.Properties["digest"])
			assert.NotEmpty(t, result.Properties["due_date"])
		}
		assert.Equal(t, map[string]bool{"img": true, "base": true}, resources)
	})

	t.Run("a decision the summary does not count is published, and a scan that finds the same is not", func(t *testing.T) {
		const (
			findingsQuery   = "/api/v2/findings/query"
			resourceReports = "/api/v2/resource-reports"
		)
		// reports returns the reports of the policy by the name of the resource each is
		// about.
		reports := func(c require.TestingT) map[string]openreportsv1alpha1.Report {
			list := &openreportsv1alpha1.ReportList{}
			require.NoError(c, env.cluster.List(t.Context(), list,
				client.InNamespace(namespace), client.MatchingLabels{"reports.delivery.ocm.software/policy": name}))
			out := make(map[string]openreportsv1alpha1.Report, len(list.Items))
			for _, report := range list.Items {
				out[report.Annotations["reports.delivery.ocm.software/resource"]] = report
			}
			return out
		}
		// published waits until the object says that its reports are those of the
		// summary the service has now, and the report of the image says what is expected.
		published := func(t *testing.T, expected func(c *assert.CollectT, img *openreportsv1alpha1.ReportResult)) *v1alpha1.ScanPolicy {
			t.Helper()
			return env.until(key, "the reports did not follow the service", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
				response, err := env.api.GetScanPolicyWithResponse(t.Context(), id)
				require.NoError(c, err)
				require.NotNil(c, response.JSON200, "%s", response.Body)
				require.Equal(c, response.JSON200.SummaryRevision, policy.Status.SummaryRevision)
				require.Equal(c, policy.Status.SummaryRevision, policy.Status.ReportsRevision)
				img := reports(c)["img"]
				require.Len(c, img.Results, 1)
				expected(c, &img.Results[0])
			})
		}

		drive := rtStoreDriver{db}
		before, stored := reports(t), env.policy(id)
		require.Len(t, before, 2)
		queries, listed := env.requests.asked(http.MethodPost, findingsQuery), env.requests.asked(http.MethodGet, resourceReports)

		// The vulnerability of the image is decided to be high. The base still has it as
		// critical: the policy counts two open findings, the worst of them critical, as
		// before. Nothing of its summary changes.
		lowered := drive.rescore(t, rtRescoring{
			resource: rtUsage("1.0.0", "img"), scope: triage.ScopeSingle,
			selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, severity: "HIGH",
		})
		policy := published(t, func(c *assert.CollectT, img *openreportsv1alpha1.ReportResult) {
			require.Equal(c, "HIGH", img.Properties["effective_severity"])
		})
		after := env.policy(id)
		assert.Equal(t, stored.Summary, after.Summary, "the summary of the policy says what it said before")
		assert.Equal(t, critical(2), policy.Status.Findings)
		assert.Greater(t, after.SummaryRevision, stored.SummaryRevision,
			"the policy has a new revision for the resource that changed: that is what the controller is told")
		now := reports(t)
		assert.Equal(t, before["base"].ResourceVersion, now["base"].ResourceVersion, "the report of the resource that did not change was written")
		assert.NotEqual(t, before["img"].ResourceVersion, now["img"].ResourceVersion)
		result := now["img"].Results[0]
		assert.Equal(t, openreportsv1alpha1.Result("fail"), result.Result)
		assert.Equal(t, openreportsv1alpha1.ResultSeverity("high"), result.Severity)
		assert.Equal(t, "CRITICAL", result.Properties["severity"])
		assert.Equal(t, lowered, result.Properties["rescoring_id"])
		assert.NotContains(t, result.Properties, "justification")
		// A publication that is repeated (the write of the status met another one) lists
		// the resources again and reads no finding: the mark is written with the report.
		assert.Equal(t, queries+1, env.requests.asked(http.MethodPost, findingsQuery), "the findings of the one resource that changed are one page")
		assert.Greater(t, env.requests.asked(http.MethodGet, resourceReports), listed)

		// The same finding is decided not to affect the image at all, and why.
		dismissed, err := db.Store.CreateRescoring(t.Context(), store.NewRescoring{
			FindingType: "finding/vulnerability", Selector: map[string]any{"package_name": "openssl", "cve": rtCVE},
			Scope:    triage.ScopeFor(rtUsage("1.0.0", "img"), triage.ScopeSingle),
			Severity: "NONE", Justification: triage.JustificationVulnerableCodeNotInExecutePath, Comment: "decided in a test",
		})
		require.NoError(t, err)
		published(t, func(c *assert.CollectT, img *openreportsv1alpha1.ReportResult) {
			require.Equal(c, openreportsv1alpha1.Result("skip"), img.Result)
			require.Equal(c, dismissed.ID, img.Properties["rescoring_id"])
			require.Equal(c, "vulnerable_code_not_in_execute_path", img.Properties["justification"])
		})
		assert.Equal(t, before["base"].ResourceVersion, reports(t)["base"].ResourceVersion)

		// Both decisions are taken back: the reports say what they said at first.
		drive.revoke(t, dismissed.ID)
		drive.revoke(t, lowered)
		policy = published(t, func(c *assert.CollectT, img *openreportsv1alpha1.ReportResult) {
			require.Equal(c, "CRITICAL", img.Properties["effective_severity"])
			require.NotContains(c, img.Properties, "rescoring_id")
		})
		assert.Equal(t, critical(2), policy.Status.Findings)

		// The scanner gets a newer database and finds what it found before in both
		// artifacts. The summary of the policy has a new revision for that (it says when
		// the last scan was), and the controller looks: no resource has a new one, so
		// that it reads no finding and writes no report.
		before, stored = reports(t), env.policy(id)
		queries, listed = env.requests.asked(http.MethodPost, findingsQuery), env.requests.asked(http.MethodGet, resourceReports)
		matched := rtCount(t, db, `SELECT count(*) FROM scans WHERE kind = 'match'`)
		trivy.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		eventually(t, func(c *assert.CollectT) {
			scans, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE kind = 'match' AND status = 'succeeded'`)
			require.NoError(c, err)
			require.Equal(c, matched+2, scans)
			open, err := rtCountRows(db, `SELECT (SELECT count(*) FROM scan_tasks) + (SELECT count(*) FROM summary_marks WHERE dirty_at IS NOT NULL)`)
			require.NoError(c, err)
			require.Zero(c, open, "the wave is not over, or its summary not saved")
		}, "the artifacts were not matched again")
		policy = published(t, func(*assert.CollectT, *openreportsv1alpha1.ReportResult) {})
		after = env.policy(id)
		assert.Greater(t, after.SummaryRevision, stored.SummaryRevision)
		assert.Equal(t, after.SummaryRevision, policy.Status.ReportsRevision, "the controller looked at the resources for the new revision")
		assert.Greater(t, env.requests.asked(http.MethodGet, resourceReports), listed, "the controller did not look")
		assert.Equal(t, queries, env.requests.asked(http.MethodPost, findingsQuery), "a finding was read although no resource changed")
		now = reports(t)
		for resource, report := range before {
			assert.Equal(t, report.ResourceVersion, now[resource].ResourceVersion, "the report of %s was written", resource)
		}
	})

	t.Run("many decisions at once are few writes of the status", func(t *testing.T) {
		// Five hundred changes of what the findings of the policy count as, one after
		// the other as fast as the service takes them: a rescoring for every tenant that
		// lowers the vulnerability, and its revocation, 250 times. Each of them changes
		// the summary of the policy.
		const decisions = 500
		drive := rtStoreDriver{db}
		from, listed, started := len(env.seen()), env.requests.polled(), time.Now()
		// The decisions of the step before, all of them revoked.
		earlier := rtCount(t, db, `SELECT count(*) FROM rescorings`)
		for range decisions / 2 {
			lowered := drive.rescore(t, rtRescoring{
				resource: rtUsage("1.0.0", "img"), scope: triage.ScopeGlobal,
				selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, severity: "MEDIUM",
			})
			drive.revoke(t, lowered)
		}
		env.polls()
		policy := env.until(key, "the object does not show the findings as they are in the end", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
			isReady, reason, message := crReady(policy)
			require.True(c, isReady, "%s: %s", reason, message)
			require.Equal(c, critical(2), policy.Status.Findings)
		})
		assert.Equal(t, earlier+decisions/2, rtCount(t, db, `SELECT count(*) FROM rescorings`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM rescorings WHERE revoked_at IS NULL`), "none is in force any more")

		// The object is written when the controller asked the service what changed and
		// was told of the policy: at most once per question, however much changed between
		// two of them. And the controller asks at its interval, however many decisions
		// are made meanwhile: how often the object is written follows from how long the
		// decisions took, never from how many they were. (How long they take is the
		// database's affair: a fixed number of writes would measure the machine.)
		writes, asked, took := len(env.seen())-from, env.requests.polled()-listed, time.Since(started)
		t.Logf("%d decisions in %s: the object was written %d times, the controller asked the service %d times",
			decisions, took.Round(time.Millisecond), writes, asked)
		assert.LessOrEqual(t, writes, asked, "the object was written more often than the controller asked for changes")
		assert.LessOrEqual(t, asked, int(took/crPollInterval)+2, "the controller asked more often than at its interval: once per decision?")
		assert.Equal(t, policy.Status.SummaryRevision, env.policy(id).SummaryRevision, "the status is that of the last summary")
	})

	t.Run("a changed spec is pending until the service resolved it", func(t *testing.T) {
		from := len(env.seen())
		puts := env.requests.of(http.MethodPut)
		eventually(t, func(c *assert.CollectT) {
			policy, err := env.get(key)
			require.NoError(c, err)
			policy.Spec.Versions = &v1alpha1.ScanVersionSelector{Latest: 2}
			require.NoError(c, env.cluster.Update(t.Context(), policy))
		}, "the object could not be changed")

		policy := env.until(key, "the object did not become ready for its new spec", func(c *assert.CollectT, policy *v1alpha1.ScanPolicy) {
			isReady, reason, message := crReady(policy)
			require.True(c, isReady, "%s: %s", reason, message)
			require.Equal(c, int64(2), policy.Status.ObservedGeneration)
			require.Equal(c, int32(4), policy.Status.Resources)
			require.Equal(c, int32(4), policy.Status.Scanned)
			require.Equal(c, critical(4), policy.Status.Findings)
		})
		assert.Equal(t, int64(2), policy.Generation)
		assert.Len(t, policy.Status.Versions, 2)
		assert.GreaterOrEqual(t, env.requests.of(http.MethodPut), puts+1)

		stored := env.policy(id)
		require.NotNil(t, stored.Spec.Versions.Latest)
		assert.Equal(t, 2, *stored.Spec.Versions.Latest)
		assert.Empty(t, stored.Spec.Versions.Exact)
		assert.Equal(t, stored.Generation, stored.ExpandedGeneration)
		assert.Equal(t, stored.Generation, stored.SummaryGeneration)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans WHERE kind = 'content' AND status = 'succeeded'`),
			"the one artifact the new version brought was scanned; the one both versions share was not scanned again")

		// Between the change and the expansion of the service the object was pending, and
		// its status did not claim the new generation before that.
		states := env.seen()[from:]
		pendingAt, observedAt := -1, -1
		for i, state := range states {
			if state.generation != 2 {
				continue
			}
			if pendingAt < 0 && !state.ready && state.reason == v1alpha1.ScanPendingReason && state.observed == 1 {
				pendingAt = i
			}
			if observedAt < 0 && state.observed == 2 {
				observedAt = i
			}
		}
		require.GreaterOrEqual(t, pendingAt, 0, "the object was never pending for its changed spec: %+v", states)
		require.Greater(t, observedAt, pendingAt, "the status described the new generation before the service had resolved it: %+v", states)
		// And once it described the new generation it was never ready with the counts of
		// the spec before: between the end of the expansion and the summary of what it
		// selected, the service still returns the old summary, and says for which
		// generation it is.
		for _, state := range states {
			if state.observed == 2 && state.ready {
				assert.Equal(t, int32(4), state.resources, "ready for the changed spec with the counts of the spec before: %+v", states)
			}
		}
	})

	t.Run("deleting the object ends the policy and keeps what was found", func(t *testing.T) {
		findings := rtCount(t, db, `SELECT count(*) FROM findings`)
		assessments := rtCount(t, db, `SELECT count(*) FROM assessments`)
		scans := rtCount(t, db, `SELECT count(*) FROM scans`)
		require.Positive(t, findings)

		policy, err := env.get(key)
		require.NoError(t, err)
		require.NoError(t, env.cluster.Delete(t.Context(), policy))
		eventually(t, func(c *assert.CollectT) {
			_, err := env.get(key)
			assert.True(c, apierrors.IsNotFound(err), "the object is still there: %v", err)
		}, "the finalizer was not removed")

		stored := env.policy(id)
		require.NotNil(t, stored.DeletedAt, "the policy is deleted in the service, and kept")
		assert.Equal(t, env.uid, stored.Origin.ClusterUID)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = $1 AND ended_at IS NULL`, id))
		assert.Equal(t, findings, rtCount(t, db, `SELECT count(*) FROM findings`))
		assert.Equal(t, assessments, rtCount(t, db, `SELECT count(*) FROM assessments`))
		assert.Equal(t, scans, rtCount(t, db, `SELECT count(*) FROM scans`))

		// The controller mirrors objects and creates none but the reports: no Job and no
		// Pod per scan, and no other object of any kind besides the Component the test
		// made.
		pods, jobs, policies := &corev1.PodList{}, &batchv1.JobList{}, &v1alpha1.ScanPolicyList{}
		require.NoError(t, env.cluster.List(t.Context(), pods))
		require.NoError(t, env.cluster.List(t.Context(), jobs))
		require.NoError(t, env.cluster.List(t.Context(), policies))
		assert.Empty(t, pods.Items)
		assert.Empty(t, jobs.Items)
		assert.Empty(t, policies.Items)
		components, resources, deployers := &v1alpha1.ComponentList{}, &v1alpha1.ResourceList{}, &v1alpha1.DeployerList{}
		repositories, replications := &v1alpha1.RepositoryList{}, &v1alpha1.ReplicationList{}
		for _, list := range []client.ObjectList{components, resources, deployers, repositories, replications} {
			require.NoError(t, env.cluster.List(t.Context(), list))
		}
		assert.Len(t, components.Items, 1)
		assert.Empty(t, resources.Items)
		assert.Empty(t, deployers.Items)
		assert.Empty(t, repositories.Items)
		assert.Empty(t, replications.Items)

		// The reports of the four resources went with the ScanPolicy. They named it as
		// their owner (checked above), and the controller deleted them itself before it
		// let the object go: this control plane runs no garbage collector, and the one of
		// a cluster need not know of an aggregated server that stores the reports.
		reports := &openreportsv1alpha1.ReportList{}
		require.NoError(t, env.cluster.List(t.Context(), reports, client.InNamespace(namespace)))
		assert.Empty(t, reports.Items)
	})
}
