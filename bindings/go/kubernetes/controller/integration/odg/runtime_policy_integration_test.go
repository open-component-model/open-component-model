package odg_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// rtDriver is how a scenario changes what the service is to scan and reads what it
// found. The scenarios of this file drive the store directly (rtStoreDriver); a test of
// the API can run the same scenario with a driver that speaks HTTP.
type rtDriver interface {
	// putPolicy creates or replaces a scan policy.
	putPolicy(t *testing.T, id, tenant string, spec odgv2.ScanPolicySpec)
	// deletePolicy deletes a scan policy.
	deletePolicy(t *testing.T, id string)
	// findings returns the findings a query selects, with their effective state.
	findings(t *testing.T, q rtQuery) []rtFinding
	// rescore creates a rescoring and returns its id.
	rescore(t *testing.T, r rtRescoring) string
	// revoke revokes a rescoring.
	revoke(t *testing.T, id string)
	// events returns the number of events of a kind.
	events(t *testing.T, kind string) int
}

// rtQuery selects findings: those of the usages a policy selects at present, or those of
// the usages of component versions.
type rtQuery struct {
	policy     string
	components []store.ComponentVersion
	types      []scan.FindingType
	// resolved also returns findings that are resolved.
	resolved bool
	// asOf, when set, returns the state at that time.
	asOf time.Time
}

// rtFinding is a rtFinding in one usage, as a scenario looks at it.
type rtFinding struct {
	component, version, resource string
	findingType                  scan.FindingType
	datasource, key              string
	platforms                    []string
	severity, effective          string
	effectiveValue               int
	discovered                   time.Time
	due                          *time.Time
	resolved                     bool
}

// rtRescoring is a rtRescoring to create: for the findings a selector names, in a scope
// around a resource.
type rtRescoring struct {
	resource scan.Resource
	scope    triage.Scope
	selector map[string]any
	severity string
}

// rtStoreDriver drives the store.
type rtStoreDriver struct{ db *storetest.DB }

var _ rtDriver = rtStoreDriver{}

func (d rtStoreDriver) putPolicy(t *testing.T, id, tenant string, spec odgv2.ScanPolicySpec) {
	t.Helper()
	rtPutPolicy(t, d.db, id, tenant, spec, "")
}

func (d rtStoreDriver) deletePolicy(t *testing.T, id string) {
	t.Helper()
	_, err := d.db.Store.DeletePolicy(t.Context(), id)
	require.NoError(t, err)
}

func (d rtStoreDriver) findings(t *testing.T, q rtQuery) []rtFinding {
	t.Helper()
	filter := store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: q.policy, Types: q.types, IncludeResolved: q.resolved}
	if q.components != nil {
		resources, err := d.db.Store.ResourcesOfComponentVersions(t.Context(), q.components, nil, store.AllTenants())
		require.NoError(t, err)
		filter.ResourceIDs = []int64{}
		for i := range resources {
			filter.ResourceIDs = append(filter.ResourceIDs, resources[i].ID)
		}
	}
	var found []rtFinding
	page := store.Page{Size: store.MaxPageSize}
	for {
		var assessments []store.Assessment
		var next string
		var err error
		if q.asOf.IsZero() {
			assessments, next, err = d.db.Store.ListAssessments(t.Context(), filter, page)
		} else {
			assessments, next, err = d.db.Store.ListAssessmentsAsOf(t.Context(), filter, q.asOf, page)
		}
		require.NoError(t, err)
		for i := range assessments {
			a := &assessments[i]
			found = append(found, rtFinding{
				component: a.Resource.ComponentName, version: a.Resource.ComponentVersion, resource: a.Resource.Name,
				findingType: a.Finding.Type, datasource: a.Finding.Datasource, key: a.Finding.Key, platforms: a.Finding.Platforms,
				severity: a.Severity, effective: a.EffectiveSeverity, effectiveValue: a.EffectiveValue,
				discovered: a.DiscoveredAt, due: a.DueDate, resolved: a.State == store.AssessmentResolved,
			})
		}
		if next == "" {
			return found
		}
		page.Token = next
	}
}

func (d rtStoreDriver) rescore(t *testing.T, r rtRescoring) string {
	t.Helper()
	scope := triage.ScopeFor(r.resource, r.scope)
	in := store.NewRescoring{
		FindingType: scan.FindingTypeVulnerability, Selector: r.selector, Scope: scope,
		Severity: r.severity, Comment: "decided in a test",
	}
	if scope.ExtraIdentityKey != "" {
		in.ExtraIdentity = r.resource.ExtraIdentity
	}
	created, err := d.db.Store.CreateRescoring(t.Context(), in)
	require.NoError(t, err)
	return created.ID
}

func (d rtStoreDriver) revoke(t *testing.T, id string) {
	t.Helper()
	_, _, err := d.db.Store.RevokeRescoring(t.Context(), id, "", store.ActorSystem)
	require.NoError(t, err)
}

func (d rtStoreDriver) events(t *testing.T, kind string) int {
	t.Helper()
	n := 0
	page := store.Page{Size: store.MaxPageSize}
	for {
		events, next, err := d.db.Store.ListEvents(t.Context(), store.EventFilter{Visible: store.AllTenants(), Kinds: []string{kind}}, page)
		require.NoError(t, err)
		n += len(events)
		if next == "" {
			return n
		}
		page.Token = next
	}
}

// The component of the scenarios, and the finding its scanner reports.
const (
	rtAppComponent = "example.org/app"
	rtCVE          = "CVE-2024-0001"
)

// rtScanned is the scenario most tests start from: a registry with two versions of a
// component, each with a resource of its own and one they share; a scanner that reports
// one critical vulnerability for everything; and a service that has expanded a policy
// for the two versions and rtScanned what it selects.
type rtScanned struct {
	db        *storetest.DB
	registry  *rtRegistry
	publisher *rtPublisher
	trivy     *rtStub
	service   *service
	drive     rtDriver
	// spec is the spec of the policy "app".
	spec odgv2.ScanPolicySpec
	// digests of the three artifacts.
	img10, img11, base string
}

func rtNewScanned(t *testing.T) *rtScanned {
	t.Helper()
	env := &rtScanned{db: storetest.New(t), registry: rtStartRegistry(t)}
	env.drive = rtStoreDriver{env.db}
	env.publisher = rtNewPublisher(t, env.registry)
	first := env.publisher.component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true).blob("base", "the base both share", true)
	first.publish()
	second := env.publisher.component(rtAppComponent, "1.1.0").blob("img", "the image of 1.1.0", true).blob("base", "the base both share", true)
	second.publish()
	env.img10, env.img11, env.base = first.digestOf("img"), second.digestOf("img"), first.digestOf("base")
	require.Equal(t, env.base, second.digestOf("base"))

	env.trivy = rtNewStub(t, "trivy")
	env.trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.capabilities.DBUpdatedAt = time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)
	})
	env.service = rtStartScanning(t, env.db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", env.trivy.URL, nil)), rtPlainHTTPEntry(env.registry.address))

	latest := 2
	env.spec = rtPolicySpec(env.registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) { spec.Versions.Latest = &latest })
	env.drive.putPolicy(t, "app", "team-a", env.spec)
	env.contentScans(t, 3)
	return env
}

// contentScans waits until the given number of content scans have succeeded and the
// queue is empty.
func (env *rtScanned) contentScans(t *testing.T, want int) {
	t.Helper()
	eventually(t, func(c *assert.CollectT) {
		done, err := rtCountRows(env.db, `SELECT count(*) FROM scans WHERE kind = 'content' AND status = 'succeeded'`)
		require.NoError(c, err)
		assert.Equal(c, want, done)
	}, "the content was not scanned")
	rtQueueIsEmpty(t, env.db)
}

// matchScans waits until the given number of match scans have succeeded and the queue
// is empty.
func (env *rtScanned) matchScans(t *testing.T, want int) {
	t.Helper()
	eventually(t, func(c *assert.CollectT) {
		done, err := rtCountRows(env.db, `SELECT count(*) FROM scans WHERE kind = 'match' AND status = 'succeeded'`)
		require.NoError(c, err)
		assert.Equal(c, want, done)
	}, "the stored sboms were not matched")
	rtQueueIsEmpty(t, env.db)
}

// effective returns the effective severities of the findings of the policy "app" per
// usage, as "<version>/<resource>".
func (env *rtScanned) effective(t *testing.T) map[string]string {
	t.Helper()
	severities := map[string]string{}
	for _, f := range env.drive.findings(t, rtQuery{policy: "app"}) {
		severities[f.version+"/"+f.resource] = f.effective
	}
	return severities
}

// rtUsage returns the resource with a name in a version of the component, as rescorings
// are scoped around it.
func rtUsage(version, name string) scan.Resource {
	return scan.Resource{ComponentName: rtAppComponent, ComponentVersion: version, Name: name, Version: version, Type: "blob"}
}

// Test_Integration_RuntimePolicyToTriage follows a scan policy from the spec to the
// effective state of its findings, driving the store where the API test of the same
// scenario drives HTTP: expansion into resources and artifacts, one content scan per
// artifact however many resources use it, assessment with due dates, rescorings by
// scope, re-matching from stored SBOMs without the registry, and findings that are
// resolved without being deleted.
func Test_Integration_RuntimePolicyToTriage(t *testing.T) {
	env := rtNewScanned(t)
	db, drive := env.db, env.drive
	all := map[string]string{"1.0.0/img": "CRITICAL", "1.1.0/img": "CRITICAL", "1.0.0/base": "CRITICAL", "1.1.0/base": "CRITICAL"}

	t.Run("a policy is expanded into resources, and every artifact is scanned once", func(t *testing.T) {
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM resources`))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM artifacts`))
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'app' AND ended_at IS NULL`))
		for _, artifact := range []string{env.img10, env.img11, env.base} {
			assert.Equal(t, 1, env.trivy.scansOf(artifact), "the artifact two resources share is scanned once")
		}
		assert.Len(t, env.trivy.seen(), 3)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM artifact_sboms WHERE source = 'trivy'`))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM findings`))

		policy, err := db.Store.GetPolicy(t.Context(), "app")
		require.NoError(t, err)
		require.NotNil(t, policy.LastExpandedAt)
		assert.Empty(t, policy.LastError)
	})

	t.Run("the findings are assessed in every usage, with a due date", func(t *testing.T) {
		found := drive.findings(t, rtQuery{policy: "app"})
		require.Len(t, found, 4)
		for _, f := range found {
			assert.Equal(t, "trivy", f.datasource)
			assert.Equal(t, "openssl|1.1.1|"+rtCVE, f.key)
			assert.Equal(t, "CRITICAL", f.effective)
			assert.Equal(t, 8, f.effectiveValue)
			require.NotNil(t, f.due)
			assert.Equal(t, 30*24*time.Hour, f.due.Sub(f.discovered), "a critical finding is due thirty days after it was discovered")
		}
		assert.Equal(t, all, env.effective(t))
	})

	// The point in time the history is asked about later: after the first assessment,
	// before anything else happens.
	before := storetest.Value[time.Time](t, db, `SELECT max(at) FROM events`).Add(time.Second)
	rtAfterClock(t, db, before)

	t.Run("a rescoring applies where its scope says, and the most specific one decides", func(t *testing.T) {
		subject := map[string]any{"package_name": "openssl", "cve": rtCVE}
		artefact := drive.rescore(t, rtRescoring{resource: rtUsage("1.0.0", "img"), scope: triage.ScopeArtefact, selector: subject, severity: "NONE"})
		assert.Equal(t, map[string]string{"1.0.0/img": "NONE", "1.1.0/img": "NONE", "1.0.0/base": "CRITICAL", "1.1.0/base": "CRITICAL"},
			env.effective(t), "the rescoring of the resource applies to every version of it, and to no other resource")

		drive.revoke(t, artefact)
		assert.Equal(t, all, env.effective(t), "a revoked rescoring stops to apply")

		component := drive.rescore(t, rtRescoring{resource: rtUsage("1.0.0", "img"), scope: triage.ScopeComponent, selector: subject, severity: "MEDIUM"})
		global := drive.rescore(t, rtRescoring{resource: rtUsage("1.0.0", "img"), scope: triage.ScopeGlobal, selector: subject, severity: "NONE"})
		for where, severity := range env.effective(t) {
			assert.Equal(t, "MEDIUM", severity, "%s: the scope of the component is more specific than the later global one", where)
		}
		drive.revoke(t, component)
		drive.revoke(t, global)
		assert.Equal(t, all, env.effective(t))
	})

	t.Run("a refreshed vulnerability database is matched against the stored sboms, without the registry", func(t *testing.T) {
		asked := env.registry.requests("")
		env.trivy.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))
		env.matchScans(t, 3)

		requests := env.trivy.seen()
		require.Len(t, requests, 6)
		for _, request := range requests[3:] {
			assert.Equal(t, scan.TargetKindSBOM, request.Target.Kind)
			require.Len(t, request.Target.Parts, 1)
		}
		assert.Equal(t, asked, env.registry.requests(""), "a match needs nothing from the registry")
		assert.Equal(t, all, env.effective(t), "the same report changes nothing")
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans WHERE kind = 'match' AND cause = 'rematch'`))
	})

	t.Run("a finding the scanner no longer reports is resolved, and kept", func(t *testing.T) {
		env.trivy.change(func(s *rtStub) { s.findings = nil })
		env.trivy.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		env.matchScans(t, 6)

		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM findings`), "nothing is deleted")
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL`))
		assert.Empty(t, drive.findings(t, rtQuery{policy: "app"}), "a resolved finding is not open")

		resolved := drive.findings(t, rtQuery{policy: "app", resolved: true})
		require.Len(t, resolved, 4)
		for _, f := range resolved {
			assert.True(t, f.resolved)
		}
		assert.Equal(t, 3, drive.events(t, store.EventFindingResolved), "one event per finding of an artifact")

		then := drive.findings(t, rtQuery{policy: "app", asOf: before})
		require.Len(t, then, 4, "the history still says what was open before")
		for _, f := range then {
			assert.False(t, f.resolved)
			assert.Equal(t, 8, f.effectiveValue)
		}
	})
}

// Test_Integration_RuntimeRetention pins that nothing that was found is lost when what
// asked for it goes away: a policy that is deleted, a version a policy no longer covers.
func Test_Integration_RuntimeRetention(t *testing.T) {
	env := rtNewScanned(t)
	db, drive := env.db, env.drive
	drive.rescore(t, rtRescoring{
		resource: rtUsage("1.0.0", "base"), scope: triage.ScopeSingle,
		selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, severity: "MEDIUM",
	})
	original := drive.findings(t, rtQuery{policy: "app"})
	require.Len(t, original, 4)

	kept := map[string]string{
		"findings":    `SELECT count(*) FROM findings`,
		"assessments": `SELECT count(*) FROM assessments`,
		"scans":       `SELECT count(*) FROM scans`,
		"rescorings":  `SELECT count(*) FROM rescorings`,
		// What happens to a policy is an event as well; what was found is not touched.
		"events": `SELECT count(*) FROM events WHERE kind NOT LIKE 'scan_policy.%'`,
	}
	before := map[string]int{}
	for table, query := range kept {
		before[table] = rtCount(t, db, query)
		require.NotZero(t, before[table], table)
	}

	t.Run("deleting a policy ends its references and keeps everything that was found", func(t *testing.T) {
		drive.deletePolicy(t, "app")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'app' AND ended_at IS NULL`))
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'app' AND ended_at IS NOT NULL`))

		// Another policy of the tenant is expanded meanwhile: the expansion runs, and
		// leaves the deleted policy alone. (A policy of another tenant would record
		// usages of its own; that is the subject of the tenancy tests of the store.)
		expanded := storetest.Value[*time.Time](t, db, `SELECT last_expanded_at FROM scan_policies WHERE id = 'app'`)
		other := rtPolicySpec(env.registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Versions.Exact = []string{"1.0.0"}
			spec.Resources.Names = []string{"base"}
		})
		drive.putPolicy(t, "other", "team-a", other)
		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "other")
			require.NoError(c, err)
			assert.NotNil(c, policy.LastExpandedAt)
		}, "the other policy was not expanded")
		rtQueueIsEmpty(t, db)
		assert.Equal(t, expanded, storetest.Value[*time.Time](t, db, `SELECT last_expanded_at FROM scan_policies WHERE id = 'app'`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`), "nothing is scheduled for a deleted policy")
		assert.Len(t, env.trivy.seen(), 3, "what is scanned already is not scanned again for another policy")

		for table, query := range kept {
			assert.Equal(t, before[table], rtCount(t, db, query), table)
		}
		assert.Len(t, drive.findings(t, rtQuery{components: []store.ComponentVersion{{Name: rtAppComponent}}}), 4,
			"the findings of the component are still there to be asked for")
	})

	t.Run("putting the policy again brings back what it found, with the dates of the first discovery", func(t *testing.T) {
		drive.putPolicy(t, "app", "team-a", env.spec)
		eventually(t, func(c *assert.CollectT) {
			active, err := rtCountRows(db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'app' AND ended_at IS NULL`)
			require.NoError(c, err)
			assert.Equal(c, 4, active)
		}, "the policy was not expanded again")
		rtQueueIsEmpty(t, db)

		assert.ElementsMatch(t, original, drive.findings(t, rtQuery{policy: "app"}))
		assert.Len(t, env.trivy.seen(), 3, "nothing had to be scanned again")
	})

	t.Run("a version the policy no longer covers keeps its findings", func(t *testing.T) {
		env.publisher.component(rtAppComponent, "1.2.0").blob("img", "the image of 1.2.0", true).blob("base", "the base both share", true).publish()
		rtExpandNow(t, db, "app")
		env.contentScans(t, 4)

		assert.Equal(t, 2, rtCount(t, db, `
			SELECT count(DISTINCT pr.resource_id) FROM policy_resources pr JOIN resources r ON r.id = pr.resource_id
			WHERE pr.policy_id = 'app' AND pr.ended_at IS NOT NULL AND r.component_version = '1.0.0'
			  AND NOT EXISTS (SELECT 1 FROM policy_resources again WHERE again.policy_id = pr.policy_id AND again.resource_id = pr.resource_id AND again.ended_at IS NULL)`),
			"the two newest versions are covered: the references to the oldest have ended")
		covered := map[string]bool{}
		for _, f := range drive.findings(t, rtQuery{policy: "app"}) {
			covered[f.version] = true
		}
		assert.Equal(t, map[string]bool{"1.1.0": true, "1.2.0": true}, covered)

		old := drive.findings(t, rtQuery{components: []store.ComponentVersion{{Name: rtAppComponent, Version: "1.0.0"}}})
		require.Len(t, old, 2, "the findings of the version that is no longer covered can still be asked for")
		for _, f := range old {
			assert.Equal(t, "1.0.0", f.version)
			assert.False(t, f.resolved)
		}
	})
}
