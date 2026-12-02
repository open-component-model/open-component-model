package store_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// ofTenant makes a rescoring one of the tenant.
func ofTenant(tenant string) func(*store.NewRescoring) {
	return func(in *store.NewRescoring) { in.Tenant = tenant }
}

// Policies of two tenants select the same resource of the same component version: each
// tenant has a usage of its own, with assessments and summaries of its own, of the one
// artifact that is scanned once.
func Test_Integration_TenantUsages(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	putPolicy(t, db, "a.app", "team-a")
	putPolicy(t, db, "b.app", "team-b")

	// expand does for one resource what the expansion of a policy does: the usage of the
	// tenant of the policy is recorded and selected, assessed when it is new to its
	// artifact, and a content scan is asked for unless the scanner has scanned the artifact.
	expand := func(t *testing.T, policyID, tenant string, r scan.Resource) store.ResourceRef {
		t.Helper()
		ref := upsertIn(t, db, tenant, r)
		setResources(t, db, policyID, ref.ID)
		if ref.ArtifactChanged {
			_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
			require.NoError(t, err)
		}
		scans, err := db.Store.ArtifactScans(ctx, []int64{*ref.ArtifactID})
		require.NoError(t, err)
		if len(scans) == 0 {
			enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: trivy, ArtifactID: *ref.ArtifactID, Cause: store.CauseExpansion})
		}
		return ref
	}
	severities := func(t *testing.T, ref store.ResourceRef) map[string]string {
		t.Helper()
		return effective(t, assessments(t, db, ref.ID))
	}
	summary := func(t *testing.T, ref store.ResourceRef) store.SummaryTotals {
		t.Helper()
		rows, err := db.Store.SummaryRows(ctx, []int64{ref.ID})
		require.NoError(t, err)
		return store.SumUp(rows)
	}

	a := expand(t, "a.app", "team-a", img)
	b := expand(t, "b.app", "team-b", img)
	require.NotEqual(t, a.ID, b.ID, "two usages")
	require.Equal(t, *a.ArtifactID, *b.ArtifactID, "of one artifact")
	assert.True(t, b.ArtifactChanged, "the usage of the second tenant is new to the artifact")
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM resources`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM artifacts`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scan_tasks`), "the artifact is scanned once, however many tenants use it")
	for ref, tenant := range map[store.ResourceRef]string{a: "team-a", b: "team-b"} {
		stored, err := db.Store.GetResource(ctx, ref.ID)
		require.NoError(t, err)
		assert.Equal(t, tenant, stored.Tenant)
		assert.Equal(t, img.Name, stored.Name)
	}

	// The one scan: its report is assessed for the usages of both tenants.
	clean(t, db)
	task := claim(t, db, "worker")
	committed, err := db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: *a.ArtifactID, Scanner: trivy, Kind: store.ScanKindContent, Cause: task.Cause,
		Report:       reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		Task:         &store.TaskLease{ID: task.ID, Owner: "worker"},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, committed.Opened)
	assert.EqualValues(t, 4, committed.Assessed.Changed, "two findings in two usages")
	assert.Equal(t, []int64{a.ID, b.ID}, committed.Assessed.Resources)
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM findings`), "findings are facts about the artifact")
	assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM assessments`), "assessments are of the usage")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans`))
	assert.Equal(t, []string{"a.app", "b.app"}, dirty(t, db), "the summaries of the policies of both tenants are out of date")
	for _, ref := range []store.ResourceRef{a, b} {
		assert.Equal(t, map[string]string{"CVE-1": "CRITICAL", "CVE-2": "MEDIUM"}, severities(t, ref))
		assert.Equal(t, store.SummaryTotals{Open: 2, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: summary(t, ref).EarliestDue}, summary(t, ref))
	}
	// Nothing is scanned again for the second tenant.
	expand(t, "b.app", "team-b", img)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM scan_tasks`))

	t.Run("a rescoring of one tenant changes the usage of that tenant only", func(t *testing.T) {
		clean(t, db)
		ofA := rescore(t, db, scopeOf(img, triage.ScopeGlobal), "NONE", ofTenant("team-a"))
		assert.Equal(t, map[string]string{"CVE-1": "NONE", "CVE-2": "MEDIUM"}, severities(t, a))
		assert.Equal(t, map[string]string{"CVE-1": "CRITICAL", "CVE-2": "MEDIUM"}, severities(t, b))
		assert.Equal(t, []string{"a.app"}, dirty(t, db), "and the summary of its policies only")
		assert.Equal(t, 1, summary(t, a).Open)
		assert.Equal(t, "MEDIUM", summary(t, a).WorstSeverity)
		assert.Equal(t, 2, summary(t, b).Open)
		assert.Equal(t, "CRITICAL", summary(t, b).WorstSeverity)

		// What the summariser reads for each policy is the usage of its tenant.
		for policyID, want := range map[string]struct {
			usage int64
			open  int
		}{"a.app": {a.ID, 1}, "b.app": {b.ID, 2}} {
			data, err := db.Store.PolicySummary(ctx, policyID)
			require.NoError(t, err)
			require.Len(t, data.Usages, 1, policyID)
			assert.Equal(t, want.usage, data.Usages[0].ResourceID, policyID)
			assert.Equal(t, 1, data.Usages[0].ScansSucceeded, "the scan of the artifact counts for the usage of %s", policyID)
			require.Len(t, data.Findings, 1, policyID)
			assert.Equal(t, want.open, data.Findings[0].Open, policyID)
		}

		// A rescoring of the empty tenant applies to the usages of every tenant. It is the
		// more specific one here and decides for both.
		clean(t, db)
		ofAll := rescore(t, db, scopeOf(img, triage.ScopeSingle), "LOW")
		assert.Equal(t, "LOW", severities(t, a)["CVE-1"])
		assert.Equal(t, "LOW", severities(t, b)["CVE-1"])
		assert.Equal(t, []string{"a.app", "b.app"}, dirty(t, db))

		// Revoking gives each usage back what applies to it.
		_, revoked, err := db.Store.RevokeRescoring(ctx, ofAll.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.Equal(t, "NONE", severities(t, a)["CVE-1"], "the rescoring of its tenant decides again")
		assert.Equal(t, "CRITICAL", severities(t, b)["CVE-1"], "nothing applies any more")
		clean(t, db)
		_, revoked, err = db.Store.RevokeRescoring(ctx, ofA.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.Equal(t, "CRITICAL", severities(t, a)["CVE-1"])
		assert.Equal(t, []string{"a.app"}, dirty(t, db))
		requireSummaries(t, db, "the rescorings")
	})

	t.Run("two policies of one tenant share the usage", func(t *testing.T) {
		putPolicy(t, db, "a.tools", "team-a")
		again := expand(t, "a.tools", "team-a", img)
		assert.Equal(t, a.ID, again.ID)
		assert.False(t, again.ArtifactChanged)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM resources`))
		teamA := "team-a"
		listed, _, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: store.AllTenants(), Tenant: &teamA}, store.Page{})
		require.NoError(t, err)
		require.Len(t, listed, 1)
		assert.Equal(t, []string{"a.app", "a.tools"}, listed[0].Policies)
		assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM assessments`), "and its assessments")
	})

	t.Run("a policy cannot select the usage of another tenant", func(t *testing.T) {
		policy, err := db.Store.GetPolicy(ctx, "a.app")
		require.NoError(t, err)
		references := func() int {
			return count(t, db, `SELECT count(*) FROM policy_resources WHERE policy_id = 'a.app' AND ended_at IS NULL`)
		}
		clean(t, db)
		_, _, err = db.Store.SetPolicyResources(ctx, "a.app", policy.Generation, []int64{a.ID, b.ID})
		require.ErrorIs(t, err, store.ErrOtherTenant)
		require.ErrorContains(t, err, `tenant "team-b"`)
		_, _, err = db.Store.SetPolicyResources(ctx, "a.app", policy.Generation, []int64{b.ID})
		require.ErrorIs(t, err, store.ErrOtherTenant)
		assert.Equal(t, 1, references(), "nothing was started and nothing ended")
		assert.Empty(t, dirty(t, db))

		// In a transaction the refusal leaves the transaction usable.
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			if _, _, err := tx.SetPolicyResources(ctx, "a.app", policy.Generation, []int64{b.ID}); !errors.Is(err, store.ErrOtherTenant) {
				return fmt.Errorf("selecting the usage of another tenant: %w", err)
			}
			_, _, err := tx.SetPolicyResources(ctx, "a.app", policy.Generation, []int64{a.ID})
			return err
		}))
		assert.Equal(t, 1, references())
		// A usage of the empty tenant is another tenant's as well.
		upload, err := db.Store.UpsertUploadResource(ctx, "", usage("1.0.0", "uploaded", 0), store.OriginUpload)
		require.NoError(t, err)
		_, _, err = db.Store.SetPolicyResources(ctx, "a.app", policy.Generation, []int64{upload.ID})
		require.ErrorIs(t, err, store.ErrOtherTenant)
	})

	t.Run("the history of each usage is its own", func(t *testing.T) {
		// The scanner stops reporting one finding: it is resolved once, for the artifact,
		// and each usage has an event of its own about its assessment.
		commit(t, db, *a.ArtifactID, trivy, reportOf(result("", vuln("zlib", "CVE-2", 5.0))))
		for _, ref := range []store.ResourceRef{a, b} {
			assert.Equal(t, map[string]string{"CVE-2": "MEDIUM"}, severities(t, ref))
		}
		assert.Zero(t, count(t, db, `
			SELECT count(*) FROM events e JOIN resources r ON r.id = e.resource_id WHERE e.tenant <> r.tenant`),
			"an event about a usage carries the tenant of the usage")
		for ref, tenant := range map[store.ResourceRef]string{a: "team-a", b: "team-b"} {
			events, _, err := db.Store.ListEvents(ctx, store.EventFilter{
				Visible: store.OnlyTenants(tenant), Kinds: []string{store.EventAssessmentChanged},
			}, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			require.NotEmpty(t, events)
			for _, e := range events {
				assert.Equal(t, ref.ID, *e.ResourceID, "tenant %s", tenant)
				assert.Equal(t, tenant, e.Tenant)
			}
		}
		requireSummaries(t, db, "the second report")
	})
	assert.Zero(t, db.Store.Retried())
}

// Who sees what: usages by their tenant, what belongs to an artifact with a usage of
// it, rescorings by their tenant and those of the empty tenant with any.
func Test_Integration_TenantVisibility(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	// Team a has an image of its own (artifact 1), team b has one (artifact 2) and a chart
	// without digest, and both use the same base image: the same resource, two usages of
	// artifact 3. Findings were uploaded for a tool that names no tenant.
	base := usage("1.0.0", "base", 3)
	imageA, baseA := upsertIn(t, db, "team-a", usage("1.0.0", "image-a", 1)), upsertIn(t, db, "team-a", base)
	imageB, baseB := upsertIn(t, db, "team-b", usage("1.0.0", "image-b", 2)), upsertIn(t, db, "team-b", base)
	chartB := upsertIn(t, db, "team-b", usage("1.0.0", "chart", 0))
	tool := scan.Resource{ComponentName: "example.org/legacy", ComponentVersion: "1.0.0", Name: "tool", Version: "1.0.0", Type: "blob"}
	upload, err := db.Store.UpsertUploadResource(ctx, "", tool, store.OriginUpload)
	require.NoError(t, err)
	selected(t, db, "a.app", "team-a", imageA.ID, baseA.ID)
	selected(t, db, "b.app", "team-b", imageB.ID, baseB.ID, chartB.ID)

	for _, ref := range []store.ResourceRef{imageA, imageB, baseA} {
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	}
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{
		ArtifactID: *upload.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability,
		Data: map[string]any{"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_score": 9.8, "severity": "CRITICAL"},
	}}, store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	taskOfA := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: *imageA.ArtifactID})
	taskOfBase := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: *baseA.ArtifactID})
	resolveOfB := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: chartB.ID})
	taskOfUpload := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: grype, ArtifactID: *upload.ArtifactID})
	rescoringOfA := rescore(t, db, scopeOf(base, triage.ScopeGlobal), "LOW", ofTenant("team-a"))
	rescoringOfB := rescore(t, db, scopeOf(base, triage.ScopeGlobal), "MEDIUM", ofTenant("team-b"))
	rescoringOfAll := rescore(t, db, scopeOf(tool, triage.ScopeSingle), "NONE")

	usages := func(t *testing.T, visible store.Tenants) []int64 {
		t.Helper()
		listed, next, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: visible}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		ids := []int64{}
		for _, r := range listed {
			ids = append(ids, r.ID)
		}
		return ids
	}
	findings := func(t *testing.T, visible store.Tenants) []int64 {
		t.Helper()
		listed, next, err := db.Store.ListAssessments(ctx, store.AssessmentFilter{Visible: visible}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		ids := []int64{}
		for _, assessment := range listed {
			ids = append(ids, assessment.ResourceID)
			resource, err := db.Store.GetResource(ctx, assessment.ResourceID)
			require.NoError(t, err)
			assert.Equal(t, resource.Tenant, assessment.Tenant, "an assessment names the tenant of its usage")
		}
		slices.Sort(ids)
		return ids
	}
	tasks := func(t *testing.T, visible store.Tenants) []int64 {
		t.Helper()
		listed, next, err := db.Store.ListTasks(ctx, store.TaskFilter{Visible: visible}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		ids := []int64{}
		for _, task := range listed {
			ids = append(ids, task.ID)
		}
		return ids
	}
	scans := func(t *testing.T, visible store.Tenants) []int64 {
		t.Helper()
		listed, next, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: visible}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		artifacts := []int64{}
		for _, s := range listed {
			artifacts = append(artifacts, s.ArtifactID)
		}
		slices.Sort(artifacts)
		return artifacts
	}
	rescorings := func(t *testing.T, visible store.Tenants) []string {
		t.Helper()
		listed, next, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: visible}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		ids := []string{}
		for _, r := range listed {
			ids = append(ids, r.ID)
		}
		slices.Sort(ids)
		return ids
	}
	// events returns, per kind, what the events a principal sees are about: the artifact
	// for findings, the usage for assessments, the rescoring for rescorings.
	events := func(t *testing.T, visible store.Tenants) (opened, assessed []int64, created []string) {
		t.Helper()
		listed, next, err := db.Store.ListEvents(ctx, store.EventFilter{
			Visible: visible, Kinds: []string{store.EventFindingOpened, store.EventAssessmentChanged, store.EventRescoringCreated},
		}, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		opened, assessed, created = []int64{}, []int64{}, []string{}
		for _, e := range listed {
			switch e.Kind {
			case store.EventFindingOpened:
				opened = append(opened, *e.ArtifactID)
			case store.EventAssessmentChanged:
				if !slices.Contains(assessed, *e.ResourceID) {
					assessed = append(assessed, *e.ResourceID)
				}
			case store.EventRescoringCreated:
				created = append(created, e.RescoringID)
			}
		}
		slices.Sort(opened)
		slices.Sort(assessed)
		slices.Sort(created)
		return opened, assessed, created
	}
	sorted := func(ids ...string) []string {
		slices.Sort(ids)
		return ids
	}
	artifact1, artifact2, artifact3, uploaded := *imageA.ArtifactID, *imageB.ArtifactID, *baseA.ArtifactID, *upload.ArtifactID

	for name, c := range map[string]struct {
		visible    store.Tenants
		usages     []int64
		findings   []int64 // the usages the listed findings are assessed in
		tasks      []int64
		scans      []int64 // the artifacts of the listed scans
		rescorings []string
		opened     []int64 // the artifacts of the finding.opened events
		created    []string
	}{
		"a principal of team-a": {
			visible: store.OnlyTenants("team-a"),
			usages:  []int64{imageA.ID, baseA.ID}, findings: []int64{imageA.ID, baseA.ID},
			tasks: []int64{taskOfA.ID, taskOfBase.ID}, scans: []int64{artifact1, artifact3},
			rescorings: sorted(rescoringOfA.ID, rescoringOfAll.ID),
			opened:     []int64{artifact1, artifact3}, created: []string{rescoringOfA.ID},
		},
		"a principal of team-b": {
			visible: store.OnlyTenants("team-b"),
			usages:  []int64{imageB.ID, baseB.ID, chartB.ID}, findings: []int64{imageB.ID, baseB.ID},
			tasks: []int64{taskOfBase.ID, resolveOfB.ID}, scans: []int64{artifact2, artifact3},
			rescorings: sorted(rescoringOfB.ID, rescoringOfAll.ID),
			opened:     []int64{artifact2, artifact3}, created: []string{rescoringOfB.ID},
		},
		"a principal of both": {
			visible: store.OnlyTenants("team-a", "team-b"),
			usages:  []int64{imageA.ID, baseA.ID, imageB.ID, baseB.ID, chartB.ID}, findings: []int64{imageA.ID, baseA.ID, imageB.ID, baseB.ID},
			tasks: []int64{taskOfA.ID, taskOfBase.ID, resolveOfB.ID}, scans: []int64{artifact1, artifact2, artifact3},
			rescorings: sorted(rescoringOfA.ID, rescoringOfB.ID, rescoringOfAll.ID),
			opened:     []int64{artifact1, artifact2, artifact3}, created: sorted(rescoringOfA.ID, rescoringOfB.ID),
		},
		"a principal of every tenant": {
			visible:  store.AllTenants(),
			usages:   []int64{imageA.ID, baseA.ID, imageB.ID, baseB.ID, chartB.ID, upload.ID},
			findings: []int64{imageA.ID, baseA.ID, imageB.ID, baseB.ID, upload.ID},
			tasks:    []int64{taskOfA.ID, taskOfBase.ID, resolveOfB.ID, taskOfUpload.ID}, scans: []int64{artifact1, artifact2, artifact3},
			rescorings: sorted(rescoringOfA.ID, rescoringOfB.ID, rescoringOfAll.ID),
			opened:     []int64{artifact1, artifact2, artifact3, uploaded}, created: sorted(rescoringOfA.ID, rescoringOfB.ID, rescoringOfAll.ID),
		},
		"a principal of the empty tenant": {
			visible: store.OnlyTenants(""),
			usages:  []int64{upload.ID}, findings: []int64{upload.ID},
			tasks: []int64{taskOfUpload.ID}, scans: []int64{},
			rescorings: []string{rescoringOfAll.ID},
			opened:     []int64{uploaded}, created: []string{rescoringOfAll.ID},
		},
		"a principal of a tenant that has nothing": {
			visible: store.OnlyTenants("team-z"),
			usages:  []int64{}, findings: []int64{}, tasks: []int64{}, scans: []int64{},
			// The rescoring of the empty tenant would decide its findings: it is listed.
			rescorings: []string{rescoringOfAll.ID},
			opened:     []int64{}, created: []string{},
		},
		"a principal of no tenant": {
			visible: store.OnlyTenants(),
			usages:  []int64{}, findings: []int64{}, tasks: []int64{}, scans: []int64{}, rescorings: []string{},
			opened: []int64{}, created: []string{},
		},
		"the zero value": {
			usages: []int64{}, findings: []int64{}, tasks: []int64{}, scans: []int64{}, rescorings: []string{},
			opened: []int64{}, created: []string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The lists are compared in the order of the ids, whatever order the case names them in.
			inOrder := func(ids []int64) []int64 {
				ids = slices.Clone(ids)
				slices.Sort(ids)
				return ids
			}
			wantFindings := inOrder(c.findings)
			assert.Equal(t, inOrder(c.usages), usages(t, c.visible), "usages")
			assert.Equal(t, wantFindings, findings(t, c.visible), "findings")
			assert.Equal(t, inOrder(c.tasks), tasks(t, c.visible), "tasks")
			assert.Equal(t, inOrder(c.scans), scans(t, c.visible), "scans")
			assert.Equal(t, c.rescorings, rescorings(t, c.visible), "rescorings")
			opened, assessed, created := events(t, c.visible)
			assert.Equal(t, inOrder(c.opened), opened, "the findings that were opened")
			assert.Equal(t, wantFindings, assessed, "the usages whose assessments have a history")
			assert.Equal(t, c.created, created, "the rescorings that were created")
		})
	}

	t.Run("what decides for every tenant is read by every reader that asks for it", func(t *testing.T) {
		// A caller that reads for a principal with a reading role asks for the rescorings
		// of the empty tenant and their history, whatever tenants the principal sees.
		for name, c := range map[string]struct {
			visible    store.Tenants
			everything bool
			rescorings []string
			created    []string
		}{
			"a principal of team-a":    {store.OnlyTenants("team-a"), false, sorted(rescoringOfA.ID, rescoringOfAll.ID), sorted(rescoringOfA.ID, rescoringOfAll.ID)},
			"a principal of no tenant": {store.OnlyTenants(), false, []string{rescoringOfAll.ID}, []string{rescoringOfAll.ID}},
			"a principal of every tenant": {
				store.AllTenants(), true,
				sorted(rescoringOfA.ID, rescoringOfB.ID, rescoringOfAll.ID), sorted(rescoringOfA.ID, rescoringOfB.ID, rescoringOfAll.ID),
			},
		} {
			listed, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: c.visible, ServiceWide: true}, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			ids := []string{}
			for _, r := range listed {
				ids = append(ids, r.ID)
			}
			assert.Equal(t, c.rescorings, sorted(ids...), "rescorings: %s", name)

			history, _, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: c.visible, ServiceWide: true}, store.Page{Size: store.MaxPageSize})
			require.NoError(t, err)
			created := []string{}
			for _, e := range history {
				if e.Kind == store.EventRescoringCreated {
					created = append(created, e.RescoringID)
				}
				// What names an artifact or a usage is seen with it, whatever tenant it carries.
				if !c.everything && e.Tenant == "" && e.ArtifactID == nil && e.ResourceID == nil {
					assert.Equal(t, store.EventRescoringCreated, e.Kind, "%s: nothing else of the empty tenant is shown", name)
				}
			}
			assert.Equal(t, c.created, sorted(created...), "events: %s", name)
		}
	})

	t.Run("an artifact two tenants use: who is concerned, and whom each sees", func(t *testing.T) {
		tenants, err := db.Store.ArtifactTenants(ctx, artifact3)
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a", "team-b"}, tenants)
		for tenant, want := range map[string]int64{"team-a": baseA.ID, "team-b": baseB.ID} {
			seen, err := db.Store.VisibleUsages(ctx, []int64{artifact3}, store.OnlyTenants(tenant))
			require.NoError(t, err)
			require.Len(t, seen, 1)
			assert.Equal(t, want, seen[0].ID)
			assert.Equal(t, tenant, seen[0].Tenant)
		}
		// The rescorings of the two tenants decided for their own usage of it.
		assert.Equal(t, "LOW", effective(t, assessments(t, db, baseA.ID))["CVE-1"])
		assert.Equal(t, "MEDIUM", effective(t, assessments(t, db, baseB.ID))["CVE-1"])
	})

	t.Run("the tenants there are", func(t *testing.T) {
		tenants, err := db.Store.ListTenants(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "team-a", "team-b"}, tenants)
		// A usage can be of a tenant that has no policy and no rescoring: an upload names it.
		_, err = db.Store.UpsertUploadResource(ctx, "team-u", tool, store.OriginUpload)
		require.NoError(t, err)
		tenants, err = db.Store.ListTenants(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "team-a", "team-b", "team-u"}, tenants)
	})
}

func Test_Integration_ListTenantsOfManyUsages(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	// Many usages of few tenants, and tenants whose names sort around each other: every
	// tenant is found, once.
	db.Exec(t, `
		INSERT INTO resources (tenant, component_name, name, type, lineage_key, origin)
		SELECT (ARRAY['', 'a', 'a/b', 'a.b', 'A', 'b', 'ä', 'a b'])[1 + n % 8], 'example.org/c' || n, 'r', 'blob', 'l' || n, 'policy'
		FROM generate_series(1, 4000) AS n`)
	tenants, err := db.Store.ListTenants(t.Context())
	require.NoError(t, err)
	assert.Len(t, tenants, 8)
	assert.ElementsMatch(t, []string{"", "a", "a/b", "a.b", "A", "b", "ä", "a b"}, tenants)
	assert.True(t, slices.IsSortedFunc(tenants, func(x, y string) int {
		return storetest.Value[int](t, db, `SELECT CASE WHEN $1::text < $2::text THEN -1 WHEN $1::text > $2::text THEN 1 ELSE 0 END`, x, y)
	}), "in the order of the database: %q", tenants)
}
