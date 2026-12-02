package store_test

import (
	"encoding/json/jsontext"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func Test_Integration_Reassess(t *testing.T) {
	t.Parallel()

	t.Run("a usage that is linked to an artifact gets its findings and inherits the discovery of its lineage", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		first := upsert(t, db, usage("1.0.0", "img", 1))
		commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		// The findings were discovered ten days ago.
		db.Exec(t, `UPDATE finding_lineage SET first_discovered_at = first_discovered_at - 10`)

		// The next version of the resource is the same artifact; another resource is too.
		second := upsert(t, db, usage("1.1.0", "img", 1))
		other := upsert(t, db, usage("1.0.0", "sidecar", 1))
		require.True(t, second.ArtifactChanged)
		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{second.ID, other.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 4, res.Pairs)
		assert.EqualValues(t, 4, res.Changed)
		assert.Equal(t, []int64{second.ID, other.ID}, res.Resources)
		assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'link' AND actor = 'system'`))

		day0 := today(t, db)
		for _, a := range assessments(t, db, second.ID) {
			assert.Equal(t, day0.Add(-10*day), a.DiscoveredAt, "the lineage of the resource knows the finding")
			if a.Severity == "CRITICAL" {
				assert.Equal(t, day0.Add(20*day), *a.DueDate)
			}
		}
		for _, a := range assessments(t, db, other.ID) {
			assert.Equal(t, day0, a.DiscoveredAt, "another resource is another lineage: discovered today")
		}
		assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM finding_lineage`))

		// The first usage learns of the earlier discovery when it is assessed again; then
		// there is nothing left to do, and nothing is written.
		res, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{first.ID, second.ID, other.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 6, res.Pairs)
		assert.EqualValues(t, 2, res.Changed)
		assert.Equal(t, []int64{first.ID}, res.Resources)
		before := written(t, db, "assessments")
		res, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{first.ID, second.ID, other.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 6, res.Pairs)
		assert.Zero(t, res.Changed)
		assert.Empty(t, res.Resources)
		assert.Equal(t, before, written(t, db, "assessments"))

		// A new finding of the artifact reaches every usage.
		commit(t, db, *first.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0), vuln("curl", "CVE-3", 7.5))))
		assert.Equal(t, 9, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'open'`))
	})

	t.Run("a resource that becomes another artifact leaves the findings of the old one behind", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		oldArtifact := *ref.ArtifactID
		commit(t, db, oldArtifact, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))

		newArtifact, changed, err := db.Store.LinkArtifact(ctx, ref.ID, digest(2), "")
		require.NoError(t, err)
		require.True(t, changed)
		commit(t, db, newArtifact, trivy, reportOf(result("", vuln("zlib", "CVE-2", 5.0))))
		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 2, res.Pairs)
		assert.EqualValues(t, 1, res.Changed, "the assessment of the old artifact's finding is brought to an end")
		assert.Equal(t, map[string]string{"CVE-2": "MEDIUM"}, effective(t, assessments(t, db, ref.ID)))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM assessments`), "nothing is deleted")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'resolved'`))

		// And back again.
		_, _, err = db.Store.LinkArtifact(ctx, ref.ID, digest(1), "")
		require.NoError(t, err)
		_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"CVE-1": "CRITICAL"}, effective(t, assessments(t, db, ref.ID)))
	})

	t.Run("a scope names exactly one thing and needs a cause and a policy in force", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{1}, Cause: store.AssessLink})
		require.ErrorIs(t, err, store.ErrNotFound, "no policy is in force")
		inForce(t, db, defaultPolicy(t))
		_, err = db.Store.Reassess(ctx, store.AssessScope{Cause: store.AssessLink})
		require.Error(t, err)
		_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{1}, FindingIDs: []int64{1}, Cause: store.AssessLink})
		require.Error(t, err)
		_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{1}})
		require.ErrorContains(t, err, "cause")
		res, err := db.Store.Reassess(ctx, store.AssessScope{FindingIDs: []int64{}, Cause: store.AssessScan})
		require.NoError(t, err)
		assert.Zero(t, res.Pairs)
		assert.Equal(t, defaultPolicy(t).Hash, res.TriagePolicy)
	})

	t.Run("a finding type without configuration is stored as a fact and assessed once a policy knows it", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		licence := func(name string) scan.Finding {
			return scan.Finding{Type: scan.FindingTypeLicense, Data: jsontext.Value(`{"package_name":"lib","package_version":"1","license":{"name":"` + name + `"}}`)}
		}
		report := reportOf(scan.PlatformResult{Other: []scan.Finding{licence("GPL-2.0-only"), licence("MIT")}})
		res, err := db.Store.CommitScan(ctx, store.CommitScanParams{ArtifactID: *ref.ArtifactID, Scanner: "license", Kind: store.ScanKindMatch, Report: report})
		require.NoError(t, err)
		assert.Equal(t, 2, res.Opened)
		assert.EqualValues(t, 2, res.Assessed.Pairs)
		assert.Zero(t, res.Assessed.Changed, "the built-in policy says nothing about licences")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments`))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM finding_lineage`), "the discovery is recorded all the same")
		db.Exec(t, `UPDATE finding_lineage SET first_discovered_at = first_discovered_at - 40`)

		inForce(t, db, policyOf(t, `
- type: finding/license
  categorisations:
    - {id: CLEAN, display_name: Clean, value: 0}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 7, selector: {license_names: ["GPL-.*"]}}
`))
		list := assessments(t, db, ref.ID)
		require.Len(t, list, 1, "MIT fits no categorisation and is not reported")
		assert.Equal(t, "BLOCKER", list[0].EffectiveSeverity)
		assert.Equal(t, today(t, db).Add(-40*day), list[0].DiscoveredAt, "discovered when it was first scanned, not when the policy came")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'policy'`))

		// Back under the built-in policy the assessment ends; the row stays.
		inForce(t, db, defaultPolicy(t))
		assert.Empty(t, assessments(t, db, ref.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM assessments WHERE state = 'resolved'`))
	})
}

// scopeOf is the scope of a rescoring bound to a usage.
func scopeOf(r scan.Resource, s triage.Scope) triage.RescoringScope {
	return triage.ScopeFor(r, s)
}

// rescorings counts the rescorings the tests created.
var rescorings atomic.Int64

// rescore creates a rescoring of CVE-1 in openssl. Each is a minute newer than the one
// created before it, whatever the clock of the database does: which of two rescorings
// is the newer one decides between them.
func rescore(t *testing.T, db *storetest.DB, scope triage.RescoringScope, severity string, mutate ...func(*store.NewRescoring)) *store.Rescoring {
	t.Helper()
	in := store.NewRescoring{
		FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
		Scope: scope, Severity: severity, Comment: "because", MatchingRules: []string{"custom-rescoring"}, Actor: "tester",
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(rescorings.Add(1)) * time.Minute),
	}
	for _, m := range mutate {
		m(&in)
	}
	created, err := db.Store.CreateRescoring(t.Context(), in)
	require.NoError(t, err)
	return created
}

func Test_Integration_Rescorings(t *testing.T) {
	t.Parallel()

	// Three usages with CVE-1 in openssl (and CVE-2 in zlib): two versions of "img", which
	// are usages of team-a, and one "sidecar" of another component, a usage of team-b.
	type fixture struct {
		db                *storetest.DB
		v1, v2, sidecar   store.ResourceRef
		img1, img2, other scan.Resource
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		f := fixture{db: newTriageDB(t)}
		f.img1, f.img2 = usage("1.0.0", "img", 1), usage("1.1.0", "img", 2)
		f.other = scan.Resource{ComponentName: "example.org/other", ComponentVersion: "2.0.0", Name: "sidecar", Version: "2.0.0", Type: "ociImage", Digest: digest(3)}
		f.v1, f.v2, f.sidecar = upsertIn(t, f.db, "team-a", f.img1), upsertIn(t, f.db, "team-a", f.img2), upsertIn(t, f.db, "team-b", f.other)
		selected(t, f.db, "app", "team-a", f.v1.ID, f.v2.ID)
		selected(t, f.db, "other", "team-b", f.sidecar.ID)
		for _, ref := range []store.ResourceRef{f.v1, f.v2, f.sidecar} {
			commit(t, f.db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
		}
		clean(t, f.db)
		return f
	}
	cve1 := func(t *testing.T, f fixture) [3]string {
		t.Helper()
		var out [3]string
		for i, ref := range []store.ResourceRef{f.v1, f.v2, f.sidecar} {
			severities := effective(t, assessments(t, f.db, ref.ID))
			assert.Equal(t, "MEDIUM", severities["CVE-2"], "the other finding is not touched")
			out[i] = severities["CVE-1"]
		}
		return out
	}

	t.Run("the most specific scope decides, then the newest; revoking gives way to the next", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db, ctx := f.db, t.Context()
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "CRITICAL"}, cve1(t, f))

		global := rescore(t, db, scopeOf(f.img1, triage.ScopeGlobal), "LOW")
		assert.Equal(t, [3]string{"LOW", "LOW", "LOW"}, cve1(t, f))
		assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'rescoring' AND rescoring_id = $1::uuid AND actor = 'tester'`, global.ID))
		assert.Equal(t, []string{"app", "other"}, dirty(t, db))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'rescoring.created' AND rescoring_id = $1::uuid`, global.ID))
		assert.Equal(t, defaultPolicy(t).Hash, global.TriagePolicy)
		assert.JSONEq(t, `{"package_name":"openssl","cve":"CVE-1"}`, string(global.Selector))
		assert.Contains(t, string(global.Evidence), `"cvss_score": 9.8`, "the finding the decision was made on")
		assert.Equal(t, []string{"CVE-1"}, global.Subject.IDs)

		component := rescore(t, db, scopeOf(f.img1, triage.ScopeComponent), "MEDIUM")
		assert.Equal(t, [3]string{"MEDIUM", "MEDIUM", "LOW"}, cve1(t, f))
		// A newer global one does not overrule the component.
		newer := rescore(t, db, scopeOf(f.img1, triage.ScopeGlobal), "NONE")
		assert.Equal(t, [3]string{"MEDIUM", "MEDIUM", "NONE"}, cve1(t, f))
		artefact := rescore(t, db, scopeOf(f.img1, triage.ScopeArtefact), "HIGH")
		assert.Equal(t, [3]string{"HIGH", "HIGH", "NONE"}, cve1(t, f))
		before := written(t, db, "assessments")
		single := rescore(t, db, scopeOf(f.img2, triage.ScopeSingle), "NONE")
		assert.Equal(t, [3]string{"HIGH", "NONE", "NONE"}, cve1(t, f))
		assert.NotEqual(t, before, written(t, db, "assessments"))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND rescoring_id = $1::uuid`, single.ID),
			"exactly the pair it decides is written")

		// An effective value of 0 has no due date; a rescored one counts from the discovery.
		for _, a := range assessments(t, db, f.v2.ID, f.v1.ID) {
			if cveOf(t, a.Finding) != "CVE-1" {
				continue
			}
			if a.ResourceID == f.v2.ID {
				assert.Nil(t, a.DueDate)
				assert.Equal(t, single.ID, a.RescoringID)
				assert.Equal(t, "CRITICAL", a.Severity, "what the scanner said stays")
			} else {
				assert.Equal(t, today(t, db).Add(30*day), *a.DueDate)
				assert.Equal(t, artefact.ID, a.RescoringID)
			}
		}

		// The rescorings that apply to a finding in a usage, in the order of precedence.
		applicable, err := db.Store.ApplicableRescorings(ctx, f.v2.ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 1, "one finding of the usage has rescorings")
		var ids []string
		for _, r := range applicable[0].Rescorings {
			ids = append(ids, r.ID)
		}
		assert.Equal(t, []string{single.ID, artefact.ID, component.ID, newer.ID, global.ID}, ids)
		applicable, err = db.Store.ApplicableRescorings(ctx, f.sidecar.ID, []scan.FindingType{scan.FindingTypeVulnerability})
		require.NoError(t, err)
		require.Len(t, applicable, 1)
		assert.Len(t, applicable[0].Rescorings, 2)
		applicable, err = db.Store.ApplicableRescorings(ctx, f.sidecar.ID, []scan.FindingType{scan.FindingTypeLicense})
		require.NoError(t, err)
		assert.Empty(t, applicable)
		_, err = db.Store.ApplicableRescorings(ctx, 4711, nil)
		require.ErrorIs(t, err, store.ErrNotFound)

		// Revoking the one that decides gives way to the next; revoking one that does not
		// decide writes no assessment.
		clean(t, db)
		revoked, did, err := db.Store.RevokeRescoring(ctx, single.ID, "", "tester")
		require.NoError(t, err)
		assert.True(t, did)
		assert.NotNil(t, revoked.RevokedAt)
		assert.Equal(t, [3]string{"HIGH", "HIGH", "NONE"}, cve1(t, f))
		assert.Equal(t, []string{"app"}, dirty(t, db))
		before = written(t, db, "assessments")
		_, did, err = db.Store.RevokeRescoring(ctx, global.ID, "", "tester")
		require.NoError(t, err)
		assert.True(t, did)
		assert.Equal(t, before, written(t, db, "assessments"))
		again, did, err := db.Store.RevokeRescoring(ctx, global.ID, "", "tester")
		require.NoError(t, err)
		assert.False(t, did, "revoked before: unchanged")
		assert.Equal(t, global.ID, again.ID)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'rescoring.revoked'`))
		_, _, err = db.Store.RevokeRescoring(ctx, "00000000-0000-4000-8000-000000000000", "", "")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, _, err = db.Store.RevokeRescoring(ctx, "not-an-id", "", "")
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, 5, count(t, db, `SELECT count(*) FROM rescorings`), "revoked, never deleted")

		// The list: newest first, without the revoked ones unless asked for.
		listed, next, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.AllTenants()}, store.Page{Size: 2})
		require.NoError(t, err)
		require.Len(t, listed, 2)
		assert.Equal(t, []string{artefact.ID, newer.ID}, []string{listed[0].ID, listed[1].ID})
		rest, end, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.AllTenants()}, store.Page{Size: 2, Token: next})
		require.NoError(t, err)
		require.Len(t, rest, 1)
		assert.Equal(t, component.ID, rest[0].ID)
		assert.Empty(t, end)
		all, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.AllTenants(), IncludeRevoked: true}, store.Page{})
		require.NoError(t, err)
		assert.Len(t, all, 5)
		byComponent, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{
			Visible: store.OnlyTenants(""), ComponentName: "example.org/app", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		}, store.Page{})
		require.NoError(t, err)
		assert.Len(t, byComponent, 2)
		forTenant, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.OnlyTenants("team-a")}, store.Page{})
		require.NoError(t, err)
		assert.Len(t, forTenant, 3, "rescorings of the empty tenant decide the findings of every tenant and are listed for each")
		nobody, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.OnlyTenants()}, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, nobody, "who sees no tenant sees none")
		got, err := db.Store.GetRescoring(ctx, single.ID)
		require.NoError(t, err)
		assert.Equal(t, triage.ScopeSingle, got.Scope.Scope)
		assert.Equal(t, "1.1.0", got.Scope.ResourceVersion)
		assert.Equal(t, "1.1.0", got.Scope.ComponentVersion)
		assert.Equal(t, scan.KindResource, got.Scope.Kind)
		assert.Equal(t, "because", got.Comment)
	})

	t.Run("a scope binds the kind and the component version it names", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db := f.db
		// The same resource name as a source: another kind of artefact.
		source := f.img1
		source.Kind = scan.KindSource
		rescore(t, db, scopeOf(source, triage.ScopeArtefact), "LOW")
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "CRITICAL"}, cve1(t, f), "a rescoring of the source does not apply to the resource")

		// The resource version 1.1.0, but in another component version.
		elsewhere := f.img2
		elsewhere.ComponentVersion = "9.9.9"
		rescore(t, db, scopeOf(elsewhere, triage.ScopeSingle), "LOW")
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "CRITICAL"}, cve1(t, f))

		// Any kind when the scope names none.
		anyKind := scopeOf(f.img1, triage.ScopeArtefact)
		anyKind.Kind = ""
		rescore(t, db, anyKind, "MEDIUM")
		assert.Equal(t, [3]string{"MEDIUM", "MEDIUM", "CRITICAL"}, cve1(t, f))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE artefact_kind IS NULL AND scope = 'artefact'`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE artefact_kind = 'source' AND component_version IS NULL`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE scope = 'single' AND component_version = '9.9.9' AND resource_version = '1.1.0'`))
	})

	t.Run("a rescoring of a tenant applies to the usages of that tenant, one of the empty tenant to all", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db, ctx := f.db, t.Context()
		ofTenant := func(tenant string) func(*store.NewRescoring) {
			return func(in *store.NewRescoring) { in.Tenant = tenant }
		}
		mine := rescore(t, db, scopeOf(f.img1, triage.ScopeGlobal), "LOW", ofTenant("team-b"))
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "LOW"}, cve1(t, f), "only the usage of team-b")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'rescoring.created' AND tenant = 'team-b'`))

		// A report that changes the finding does not let the rescoring leak to the others.
		for _, ref := range []store.ResourceRef{f.v1, f.sidecar} {
			commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.9), vuln("zlib", "CVE-2", 5.0))))
		}
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "LOW"}, cve1(t, f))

		// A policy of team-b selects what a policy of team-a selects: the same resource and
		// the same artifact, and a usage of its own, with an assessment of its own.
		v1B := upsertIn(t, db, "team-b", f.img1)
		require.True(t, v1B.ArtifactChanged)
		require.NotEqual(t, f.v1.ID, v1B.ID)
		require.Equal(t, *f.v1.ArtifactID, *v1B.ArtifactID)
		selected(t, db, "more", "team-b", v1B.ID)
		_, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{v1B.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		ofB := func() string {
			return effective(t, assessments(t, db, v1B.ID))["CVE-1"]
		}
		assert.Equal(t, "LOW", ofB(), "the rescoring of its tenant applies to it")
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "LOW"}, cve1(t, f), "and not to the usage of team-a, which is assessed as before")

		// The other way round: a more specific rescoring of team-a changes nothing for team-b.
		theirs := rescore(t, db, scopeOf(f.img1, triage.ScopeComponent), "MEDIUM", ofTenant("team-a"))
		assert.Equal(t, [3]string{"MEDIUM", "MEDIUM", "LOW"}, cve1(t, f))
		assert.Equal(t, "LOW", ofB())
		applicable, err := db.Store.ApplicableRescorings(ctx, f.v1.ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 1)
		require.Len(t, applicable[0].Rescorings, 1, "the rescoring of team-b is no candidate for a usage of team-a")
		assert.Equal(t, theirs.ID, applicable[0].Rescorings[0].ID)

		// A rescoring of the empty tenant applies to the usages of both, and revoking it
		// gives each back what its own tenant decided.
		everyone := rescore(t, db, scopeOf(f.img1, triage.ScopeSingle), "NONE")
		assert.Equal(t, [3]string{"NONE", "MEDIUM", "LOW"}, cve1(t, f))
		assert.Equal(t, "NONE", ofB())
		applicable, err = db.Store.ApplicableRescorings(ctx, v1B.ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 1)
		require.Len(t, applicable[0].Rescorings, 2)
		assert.Equal(t, []string{everyone.ID, mine.ID}, []string{applicable[0].Rescorings[0].ID, applicable[0].Rescorings[1].ID},
			"the one of every tenant and the one of its own, the more specific first")
		_, revoked, err := db.Store.RevokeRescoring(ctx, everyone.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.Equal(t, [3]string{"MEDIUM", "MEDIUM", "LOW"}, cve1(t, f))
		assert.Equal(t, "LOW", ofB())
		_, revoked, err = db.Store.RevokeRescoring(ctx, theirs.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, revoked)
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "LOW"}, cve1(t, f))
		assert.Equal(t, "LOW", ofB(), "revoking the rescoring of team-a changes nothing for team-b")

		applicable, err = db.Store.ApplicableRescorings(ctx, f.v2.ID, nil)
		require.NoError(t, err)
		assert.Empty(t, applicable)
		applicable, err = db.Store.ApplicableRescorings(ctx, f.v1.ID, nil)
		require.NoError(t, err)
		assert.Empty(t, applicable, "the same resource in team-a has none any more")
		applicable, err = db.Store.ApplicableRescorings(ctx, v1B.ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 1)
		assert.Equal(t, mine.ID, applicable[0].Rescorings[0].ID)

		ids := func(visible store.Tenants, revoked bool) []string {
			listed, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: visible, IncludeRevoked: revoked}, store.Page{})
			require.NoError(t, err)
			out := []string{}
			for _, r := range listed {
				out = append(out, r.ID)
			}
			return out
		}
		assert.Equal(t, []string{mine.ID}, ids(store.OnlyTenants("team-b"), false))
		assert.Equal(t, []string{everyone.ID, mine.ID}, ids(store.OnlyTenants("team-b"), true),
			"its own and the one of the empty tenant, not the one of team-a")
		assert.Equal(t, []string{everyone.ID, theirs.ID}, ids(store.OnlyTenants("team-a"), true))
		assert.Equal(t, []string{everyone.ID}, ids(store.OnlyTenants("team-c"), true), "a tenant with no rescoring of its own")
		assert.Equal(t, []string{everyone.ID}, ids(store.OnlyTenants(""), true))
		assert.Empty(t, ids(store.OnlyTenants(), true))
		assert.Empty(t, ids(store.Tenants{}, true))
		assert.Len(t, ids(store.AllTenants(), true), 3)
	})

	t.Run("a rescoring matches by package url and alias, and carries its own deadline", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db := f.db
		due := time.Date(2031, 5, 17, 13, 0, 0, 0, time.UTC)
		rescore(t, db, scopeOf(f.img1, triage.ScopeSingle), "postpone", func(in *store.NewRescoring) {
			in.Selector = map[string]any{"package_name": "openssl", "purl": "pkg:apk/alpine/openssl@3.0.0", "cve": "CVE-1"}
			in.DueDate = &due
		})
		rescore(t, db, scopeOf(f.img2, triage.ScopeSingle), "MEDIUM", func(in *store.NewRescoring) {
			in.AllowedProcessingTime = new(5 * day)
		})
		for _, a := range assessments(t, db, f.v1.ID, f.v2.ID) {
			if cveOf(t, a.Finding) != "CVE-1" {
				continue
			}
			if a.ResourceID == f.v1.ID {
				assert.Equal(t, "postpone", a.EffectiveSeverity)
				assert.Equal(t, time.Date(2031, 5, 17, 0, 0, 0, 0, time.UTC), *a.DueDate, "the due date of the rescoring")
			} else {
				assert.Equal(t, today(t, db).Add(5*day), *a.DueDate, "the processing time of the rescoring")
			}
		}
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE subject_key = 'pkg:apk/alpine/openssl' AND due_date = '2031-05-17'`))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE allowed_processing_time_seconds = 432000`))
	})

	t.Run("a severity the policy does not have keeps the assessment as it was", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db, ctx := f.db, t.Context()
		before := written(t, db, "assessments")
		events := count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`)
		rescore(t, db, scopeOf(f.img1, triage.ScopeSingle), "APOCALYPTIC")
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "CRITICAL"}, cve1(t, f), "never silently nothing")
		assert.Equal(t, before, written(t, db, "assessments"))
		assert.Equal(t, events, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed'`))

		res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{f.v1.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 2, res.Pairs)
		assert.EqualValues(t, 1, res.Kept)
		assert.Zero(t, res.Changed)
	})

	t.Run("rescorings are found for the findings of a big report as for those of a small one", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		db, ctx := f.db, t.Context()
		rescore(t, db, scopeOf(f.img1, triage.ScopeGlobal), "LOW")
		rescore(t, db, scopeOf(f.img1, triage.ScopeGlobal), "NONE", func(in *store.NewRescoring) {
			in.Selector = map[string]any{"package_name": "package-50", "cve": "CVE-150", "aliases": []any{"GHSA-150"}}
		})
		// Hundreds of findings in one report: more ids than are looked up one by one.
		findings := []scan.VulnerabilityFinding{vuln("openssl", "CVE-1", 9.8)}
		for k := range 300 {
			v := vuln("package-"+strconv.Itoa(k), "CVE-"+strconv.Itoa(100+k), 7.5)
			if k == 50 {
				// Known by another id here; the rescoring names it as an alias.
				v.CVE, v.Aliases = "GHSA-150", []string{"CVE-150"}
			}
			findings = append(findings, v)
		}
		big := upsert(t, db, usage("3.0.0", "big", 9))
		res := commit(t, db, *big.ArtifactID, trivy, reportOf(result("", findings...)))
		require.Equal(t, 301, res.Opened)
		severities := map[string]int{}
		for _, a := range assessments(t, db, big.ID) {
			severities[a.EffectiveSeverity]++
		}
		assert.Equal(t, map[string]int{"LOW": 1, "NONE": 1, "HIGH": 299}, severities)

		// The same again, asked for the usage: nothing differs.
		again, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{big.ID}, Cause: store.AssessLink})
		require.NoError(t, err)
		assert.EqualValues(t, 301, again.Pairs)
		assert.Zero(t, again.Changed)
		applicable, err := db.Store.ApplicableRescorings(ctx, big.ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 2)
		assert.Contains(t, string(applicable[1].Rescorings[0].Selector), "GHSA-150", "read in full")
	})

	t.Run("what cannot be a rescoring is refused", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		ctx := t.Context()
		for name, in := range map[string]store.NewRescoring{
			"no severity":       {FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "a", "cve": "b"}, Scope: scopeOf(f.img1, triage.ScopeGlobal)},
			"no type":           {Severity: "LOW", Selector: map[string]any{"package_name": "a", "cve": "b"}, Scope: scopeOf(f.img1, triage.ScopeGlobal)},
			"selector":          {FindingType: scan.FindingTypeVulnerability, Severity: "LOW", Selector: map[string]any{"package_name": "a"}, Scope: scopeOf(f.img1, triage.ScopeGlobal)},
			"unbound scope":     {FindingType: scan.FindingTypeVulnerability, Severity: "LOW", Selector: map[string]any{"package_name": "a", "cve": "b"}, Scope: triage.RescoringScope{Scope: triage.ScopeArtefact, ComponentName: "c"}},
			"unknown scope":     {FindingType: scan.FindingTypeVulnerability, Severity: "LOW", Selector: map[string]any{"package_name": "a", "cve": "b"}, Scope: triage.RescoringScope{Scope: "galaxy"}},
			"author is no uuid": {FindingType: scan.FindingTypeVulnerability, Severity: "LOW", Selector: map[string]any{"package_name": "a", "cve": "b"}, Scope: scopeOf(f.img1, triage.ScopeGlobal), AuthorID: "me"},
		} {
			_, err := f.db.Store.CreateRescoring(ctx, in)
			require.Error(t, err, name)
		}
		assert.Equal(t, 0, count(t, f.db, `SELECT count(*) FROM rescorings`))
	})
}

func Test_Integration_ExternalAssessments(t *testing.T) {
	t.Parallel()
	const blackduck = "blackduck"
	// A Black Duck finding with the remediation state its report carries.
	remediated := func(id, status, comment string, automated bool, at time.Time) scan.VulnerabilityFinding {
		v := vuln("openssl", id, 9.8)
		v.Assessment = &scan.SourceAssessment{Status: status, Comment: comment, Automated: automated, UpdatedAt: at, Raw: jsontext.Value(`{"remediationStatus":"` + status + `"}`)}
		return v
	}
	commitBD := func(t *testing.T, db *storetest.DB, artifactID int64, findings ...scan.VulnerabilityFinding) store.CommitScanResult {
		t.Helper()
		return commit(t, db, artifactID, blackduck, reportOf(result("", findings...)))
	}
	t0 := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)

	db := newTriageDB(t)
	ctx := t.Context()
	ref := upsert(t, db, usage("1.0.0", "img", 1))
	artifactID := *ref.ArtifactID
	// Trivy reports the same vulnerabilities.
	commit(t, db, artifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("openssl", "CVE-2", 9.8), vuln("openssl", "CVE-3", 9.8))))

	res := commitBD(t, db, artifactID,
		remediated("CVE-1", "NEW", "", false, t0),
		remediated("CVE-2", "NOT_AFFECTED", "not reachable", false, t0),
		remediated("CVE-3", "IGNORED", "BDSA Auto-remediated: noise", true, t0))
	assert.Len(t, res.ExternalChanges, 3)
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM external_assessments WHERE source = 'blackduck' AND raw ? 'remediationStatus'`))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM events WHERE kind = 'external_assessment.changed' AND data->'previous' = 'null'`))
	afterFirstReport := chapter(t, db)

	byDatasource := func() map[string]store.Assessment {
		out := map[string]store.Assessment{}
		for _, a := range assessments(t, db, ref.ID) {
			out[a.Finding.Datasource+"/"+cveOf(t, a.Finding)] = a
		}
		return out
	}
	state := byDatasource()
	require.Len(t, state, 6)
	// A person said "not affected": the policy accepts that.
	accepted := state["blackduck/CVE-2"]
	assert.Equal(t, "NONE", accepted.EffectiveSeverity)
	assert.Equal(t, "CRITICAL", accepted.Severity)
	assert.True(t, accepted.ExternalApplied)
	assert.Nil(t, accepted.DueDate)
	require.NotNil(t, accepted.External)
	assert.Equal(t, "NOT_AFFECTED", accepted.External.Status)
	assert.Equal(t, "not reachable", accepted.External.Comment)
	assert.Equal(t, t0, *accepted.External.SourceUpdatedAt)
	assert.Equal(t, triage.ExternalNotAffected, defaultPolicy(t).ExternalFor(blackduck, accepted.External.SourceAssessment()).Meaning)
	// An open state and an automated suppression are recorded and change nothing.
	for _, key := range []string{"blackduck/CVE-1", "blackduck/CVE-3"} {
		assert.Equal(t, "CRITICAL", state[key].EffectiveSeverity, key)
		assert.False(t, state[key].ExternalApplied, key)
		assert.NotNil(t, state[key].External, key)
	}
	assert.True(t, state["blackduck/CVE-3"].External.Automated)
	// It applies to the datasource that reported it only.
	for _, key := range []string{"trivy/CVE-1", "trivy/CVE-2", "trivy/CVE-3"} {
		assert.Equal(t, "CRITICAL", state[key].EffectiveSeverity, key)
		assert.Nil(t, state[key].External, key)
	}
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'external'`))

	// The same report: nothing is written.
	before := written(t, db, "external_assessments") + written(t, db, "events")
	res = commitBD(t, db, artifactID,
		remediated("CVE-1", "NEW", "", false, t0),
		remediated("CVE-2", "NOT_AFFECTED", "not reachable", false, t0),
		remediated("CVE-3", "IGNORED", "BDSA Auto-remediated: noise", true, t0))
	assert.True(t, res.Unchanged)
	assert.Equal(t, before, written(t, db, "external_assessments")+written(t, db, "events"))

	// One state changes; a finding without state in the report keeps what is stored.
	t1 := t0.Add(48 * time.Hour)
	noState := vuln("openssl", "CVE-3", 9.8)
	res = commitBD(t, db, artifactID,
		remediated("CVE-1", "PATCHED", "fixed in 1.0.1", false, t1),
		remediated("CVE-2", "NOT_AFFECTED", "not reachable", false, t0),
		noState)
	assert.False(t, res.Unchanged)
	assert.Zero(t, res.Changed, "the findings are what they were")
	require.Len(t, res.ExternalChanges, 1)
	assert.Equal(t, "PATCHED", res.ExternalChanges[0].Status)
	assert.False(t, res.ExternalChanges[0].Automated)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM events WHERE kind = 'external_assessment.changed'
		AND data->'previous'->>'status' = 'NEW' AND data->>'status' = 'PATCHED' AND data->>'source' = 'blackduck'`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM external_assessments WHERE status = 'IGNORED'`))
	state = byDatasource()
	assert.Equal(t, "NONE", state["blackduck/CVE-1"].EffectiveSeverity)
	assert.True(t, state["blackduck/CVE-1"].ExternalApplied)
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM events WHERE kind = 'assessment.changed' AND data->>'cause' = 'external'`))

	// An own rescoring wins over what the source says.
	own, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
		FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-2"},
		Scope: triage.ScopeFor(usage("1.0.0", "img", 1), triage.ScopeArtefact), Severity: "MEDIUM",
	})
	require.NoError(t, err)
	state = byDatasource()
	assert.Equal(t, "MEDIUM", state["blackduck/CVE-2"].EffectiveSeverity)
	assert.False(t, state["blackduck/CVE-2"].ExternalApplied)
	assert.Equal(t, own.ID, state["blackduck/CVE-2"].RescoringID)
	assert.Equal(t, "MEDIUM", state["trivy/CVE-2"].EffectiveSeverity, "a rescoring is about the issue, whoever reports it")
	assert.Equal(t, "NOT_AFFECTED", state["blackduck/CVE-2"].External.Status, "still shown")

	// As it was before the source changed its mind.
	then, _, err := db.Store.ListAssessmentsAsOf(ctx, store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: []int64{ref.ID}, Datasources: []string{blackduck}},
		afterFirstReport, store.Page{})
	require.NoError(t, err)
	require.Len(t, then, 3)
	for _, a := range then {
		require.NotNil(t, a.External)
		if cveOf(t, a.Finding) == "CVE-1" {
			assert.Equal(t, "NEW", a.External.Status)
			assert.Equal(t, "CRITICAL", a.EffectiveSeverity)
		}
	}

	// A policy that accepts automated suppressions applies only once it is in force.
	accepting := policyOf(t, "", triage.ExternalSource{
		Source:   blackduck,
		Statuses: map[string]triage.ExternalMeaning{"IGNORED": triage.ExternalSuppressed, "NOT_AFFECTED": triage.ExternalNotAffected},
		Accept:   []triage.ExternalAccept{{Meaning: triage.ExternalSuppressed, Automated: true}},
	})
	_, err = db.Store.ProposeTriagePolicy(ctx, accepting)
	require.NoError(t, err)
	assert.Equal(t, "CRITICAL", byDatasource()["blackduck/CVE-3"].EffectiveSeverity, "proposing changes nothing")
	inForce(t, db, accepting)
	state = byDatasource()
	assert.Equal(t, "NONE", state["blackduck/CVE-3"].EffectiveSeverity)
	assert.True(t, state["blackduck/CVE-3"].ExternalApplied)
	assert.Equal(t, "CRITICAL", state["blackduck/CVE-1"].EffectiveSeverity, "PATCHED means nothing to this policy")
	assert.False(t, state["blackduck/CVE-1"].ExternalApplied)
}
