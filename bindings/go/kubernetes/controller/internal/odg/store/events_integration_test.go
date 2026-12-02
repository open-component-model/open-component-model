package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Who sees an event is decided by what the event is about: a resource, an artifact, or
// neither. The events here are the ones the store writes itself, for two tenants that
// share a base image and for an upload nobody's policy selects.
func Test_Integration_EventVisibility(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	image := func(component, name string, n int) scan.Resource {
		return scan.Resource{ComponentName: component, ComponentVersion: "1.0.0", Name: name, Version: "1.0.0", Type: "ociImage", Digest: digest(n)}
	}
	// Team a has an image of its own (artifact 1), team b has one (artifact 2), and both
	// use the same base image (artifact 3).
	resA, baseResA := image("example.org/a", "image", 1), image("example.org/a", "base", 3)
	imageA, baseA := upsertIn(t, db, "team-a", resA), upsertIn(t, db, "team-a", baseResA)
	imageB, baseB := upsertIn(t, db, "team-b", image("example.org/b", "image", 2)), upsertIn(t, db, "team-b", image("example.org/b", "base", 3))
	require.Equal(t, *baseA.ArtifactID, *baseB.ArtifactID)
	selected(t, db, "a.app", "team-a", imageA.ID, baseA.ID)
	selected(t, db, "b.app", "team-b", imageB.ID, baseB.ID)
	// Findings are uploaded for a resource no policy selects: it belongs to no tenant.
	legacy := scan.Resource{ComponentName: "example.org/legacy", ComponentVersion: "1.0.0", Name: "tool", Version: "1.0.0", Type: "blob"}
	uploaded, err := db.Store.UpsertUploadResource(ctx, "", legacy, store.OriginUpload)
	require.NoError(t, err)

	// What happens: scans open findings (events about artifacts) and assess them (events
	// about resources); a later scan of team a's image resolves one.
	commit(t, db, *imageA.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
	commit(t, db, *imageB.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	commit(t, db, *baseA.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	commit(t, db, *imageA.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	_, _, err = db.Store.UpsertFindings(ctx, []store.FindingUpload{{
		ArtifactID: *uploaded.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability,
		Data: map[string]any{"package_name": "openssl", "package_version": "1.0.0", "cve": "CVE-1", "cvss_score": 9.8, "severity": "CRITICAL"},
	}}, store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	// Team a decides about the finding for itself; somebody decides about the upload.
	ofTeamA := rescore(t, db, scopeOf(resA, triage.ScopeGlobal), "LOW", func(in *store.NewRescoring) { in.Tenant = "team-a" })
	ofNobody := rescore(t, db, scopeOf(legacy, triage.ScopeSingle), "NONE")
	// And what a service writes about policies.
	require.NoError(t, db.Store.AppendEvents(ctx, []store.Event{
		{Kind: store.EventScanPolicyPut, Actor: "user-a", Tenant: "team-a", PolicyID: "a.app"},
		{Kind: store.EventScanPolicyPut, Actor: "user-b", Tenant: "team-b", PolicyID: "b.app"},
	}))

	// every lists what a filter selects, page by page, and checks the order on the way.
	every := func(t *testing.T, f store.EventFilter) []store.Event {
		t.Helper()
		var all []store.Event
		page := store.Page{Size: 3}
		for {
			events, next, err := db.Store.ListEvents(ctx, f, page)
			require.NoError(t, err)
			all = append(all, events...)
			if next == "" {
				break
			}
			page.Token = next
		}
		seen := map[int64]bool{}
		for i, e := range all {
			require.False(t, seen[e.ID], "event %d is listed twice", e.ID)
			seen[e.ID] = true
			if i > 0 {
				previous := all[i-1]
				require.False(t, e.At.After(previous.At) || (e.At.Equal(previous.At) && e.ID > previous.ID), "newest first")
			}
		}
		return all
	}
	kinds := func(t *testing.T, f store.EventFilter) map[string]int {
		t.Helper()
		out := map[string]int{}
		for _, e := range every(t, f) {
			out[e.Kind]++
		}
		return out
	}
	teamA, teamB, nobody := store.OnlyTenants("team-a"), store.OnlyTenants("team-b"), store.OnlyTenants("")

	t.Run("a reader of everything", func(t *testing.T) {
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 5, store.EventFindingResolved: 1, store.EventAssessmentChanged: 10,
			store.EventRescoringCreated: 2, store.EventScanPolicyPut: 2,
			store.EventTriagePolicyActivated: 1, store.EventOperationCreated: 1, store.EventOperationFinished: 1,
		}, kinds(t, store.EventFilter{Visible: store.AllTenants()}))
	})

	t.Run("a tenant sees what happened to its resources and to the artifacts they are", func(t *testing.T) {
		assert.Equal(t, map[string]int{
			// The findings of its own image and of the base image it shares.
			store.EventFindingOpened: 3, store.EventFindingResolved: 1,
			// Its own usages only: four of the image, two of the base image.
			store.EventAssessmentChanged: 6,
			store.EventRescoringCreated:  1, store.EventScanPolicyPut: 1,
		}, kinds(t, store.EventFilter{Visible: teamA}))
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 2, store.EventAssessmentChanged: 2, store.EventScanPolicyPut: 1,
		}, kinds(t, store.EventFilter{Visible: teamB}))

		for _, e := range every(t, store.EventFilter{Visible: teamB}) {
			if e.ResourceID != nil {
				assert.Contains(t, []int64{imageB.ID, baseB.ID}, *e.ResourceID, "an event about another tenant's usage")
				assert.Equal(t, "team-b", e.Tenant, "an event about a usage carries the tenant of the usage")
			}
			if e.ArtifactID != nil {
				assert.Contains(t, []int64{*imageB.ArtifactID, *baseB.ArtifactID}, *e.ArtifactID, "an event about another tenant's artifact")
			}
			assert.NotEqual(t, ofTeamA.ID, e.RescoringID)
		}
	})

	t.Run("a tenant can list the findings of its resources that were resolved", func(t *testing.T) {
		// These events name an artifact and carry no tenant: a filter on the tenant of
		// the event would hide them from everyone whose policies they are about.
		resolved := every(t, store.EventFilter{Visible: teamA, Kinds: []string{store.EventFindingResolved}})
		require.Len(t, resolved, 1)
		assert.Equal(t, *imageA.ArtifactID, *resolved[0].ArtifactID)
		assert.Empty(t, resolved[0].Tenant)
		assert.Nil(t, resolved[0].ResourceID)
		assert.JSONEq(t, `{"cause":"source_absent"}`, string(resolved[0].Data))
		assert.Empty(t, every(t, store.EventFilter{Visible: teamB, Kinds: []string{store.EventFindingResolved}}))
	})

	t.Run("seeing what belongs to no tenant does not show the history of the tenants", func(t *testing.T) {
		// Finding and assessment events carry the empty tenant, whichever tenant they are
		// about: a filter on the tenant of the event would show them all to a principal
		// that may see uploads.
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 1, store.EventAssessmentChanged: 2, store.EventRescoringCreated: 1,
			// What concerns the service as a whole.
			store.EventTriagePolicyActivated: 1, store.EventOperationCreated: 1, store.EventOperationFinished: 1,
		}, kinds(t, store.EventFilter{Visible: nobody}))
		for _, e := range every(t, store.EventFilter{Visible: nobody}) {
			if e.ResourceID != nil {
				assert.Equal(t, uploaded.ID, *e.ResourceID)
			}
			if e.ArtifactID != nil {
				assert.Equal(t, *uploaded.ArtifactID, *e.ArtifactID)
			}
			if e.RescoringID != "" {
				assert.Equal(t, ofNobody.ID, e.RescoringID)
			}
		}
	})

	t.Run("several tenants see the union, and no tenant sees nothing", func(t *testing.T) {
		both := kinds(t, store.EventFilter{Visible: store.OnlyTenants("team-a", "")})
		assert.Equal(t, 4, both[store.EventFindingOpened])
		assert.Equal(t, 8, both[store.EventAssessmentChanged])
		assert.Equal(t, 2, both[store.EventRescoringCreated])
		assert.Equal(t, 1, both[store.EventScanPolicyPut])
		assert.Empty(t, every(t, store.EventFilter{}))
		assert.Empty(t, every(t, store.EventFilter{Visible: store.OnlyTenants("team-c")}))
	})

	t.Run("the history of a usage is that of its assessments and of the findings of its artifact", func(t *testing.T) {
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 2, store.EventFindingResolved: 1, store.EventAssessmentChanged: 4,
		}, kinds(t, store.EventFilter{Visible: store.AllTenants(), ResourceIDs: []int64{imageA.ID}}))
		// The base image is one artifact in two usages: its findings are in the history
		// of both, its assessments in that of each.
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 1, store.EventAssessmentChanged: 1,
		}, kinds(t, store.EventFilter{Visible: store.AllTenants(), ResourceIDs: []int64{baseB.ID}}))
		assert.Equal(t, map[string]int{
			store.EventFindingOpened: 1, store.EventAssessmentChanged: 3,
		}, kinds(t, store.EventFilter{Visible: store.AllTenants(), ResourceIDs: []int64{baseA.ID, baseB.ID}}))
		assert.Equal(t, map[string]int{store.EventAssessmentChanged: 2},
			kinds(t, store.EventFilter{Visible: teamA, ResourceIDs: []int64{baseA.ID, baseB.ID}, Kinds: []string{store.EventAssessmentChanged}}))
		// Asking for the usage of another tenant shows nothing of it.
		assert.Empty(t, every(t, store.EventFilter{Visible: teamB, ResourceIDs: []int64{imageA.ID}}))
		assert.Empty(t, every(t, store.EventFilter{Visible: nobody, ResourceIDs: []int64{imageA.ID, imageB.ID, baseA.ID}}))
	})

	t.Run("a usage a policy once selected stays visible to its tenant", func(t *testing.T) {
		setResources(t, db, "b.app", baseB.ID)
		assert.Equal(t, 2, kinds(t, store.EventFilter{Visible: teamB})[store.EventFindingOpened])
		assert.Equal(t, 2, kinds(t, store.EventFilter{Visible: teamB})[store.EventAssessmentChanged])
	})

	t.Run("an event that names a usage gets the tenant of the usage, whatever it is given", func(t *testing.T) {
		require.NoError(t, db.Store.AppendEvents(ctx, []store.Event{
			{Kind: store.EventMetadataPut, Actor: "user-b", ResourceID: &imageB.ID},
			{Kind: store.EventMetadataPut, Actor: "user-x", Tenant: "team-a", ResourceID: &imageB.ID},
			{Kind: store.EventMetadataPut, Actor: "user-u", Tenant: "team-a", ResourceID: &uploaded.ID},
		}))
		put := []string{store.EventMetadataPut}
		ofB := every(t, store.EventFilter{Visible: teamB, Kinds: put})
		require.Len(t, ofB, 2)
		for _, e := range ofB {
			assert.Equal(t, "team-b", e.Tenant)
			assert.Equal(t, imageB.ID, *e.ResourceID)
		}
		assert.Empty(t, every(t, store.EventFilter{Visible: teamA, Kinds: put}), "naming another tenant does not show the event to it")
		ofNobody := every(t, store.EventFilter{Visible: nobody, Kinds: put})
		require.Len(t, ofNobody, 1)
		assert.Empty(t, ofNobody[0].Tenant)
		assert.Equal(t, "user-u", ofNobody[0].Actor)
	})
}
