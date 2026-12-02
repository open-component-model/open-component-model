package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func Test_Integration_RescoringExtraIdentity(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()

	// Two resources of one name that differ in their extra identity. The values of the
	// first contain the separators of the normalised key, which cannot be split back.
	x86 := usage("1.0.0", "img", 1)
	x86.ExtraIdentity = map[string]string{"architecture": "x86_64", "variant": "a:b_c", "version": "1.0.0"}
	arm := usage("1.0.0", "img", 2)
	arm.ExtraIdentity = map[string]string{"architecture": "arm64"}
	plain := usage("1.0.0", "plain", 3)
	plain.ExtraIdentity = map[string]string{"version": "1.0.0"}
	refs := []store.ResourceRef{upsert(t, db, x86), upsert(t, db, arm), upsert(t, db, plain)}
	selected(t, db, "app", "team-a", refs[0].ID, refs[1].ID, refs[2].ID)
	for _, ref := range refs {
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	}
	cve1 := func(t *testing.T) [3]string {
		t.Helper()
		var out [3]string
		for i, ref := range refs {
			out[i] = effective(t, assessments(t, db, ref.ID))["CVE-1"]
		}
		return out
	}
	versionless := map[string]string{"architecture": "x86_64", "variant": "a:b_c"}

	t.Run("it is kept as submitted, without the version, and comes back from every read", func(t *testing.T) {
		scope := triage.ScopeFor(x86, triage.ScopeArtefact)
		require.Equal(t, "architecture:x86_64_variant:a:b_c", scope.ExtraIdentityKey)
		created := rescore(t, db, scope, "LOW", func(in *store.NewRescoring) { in.ExtraIdentity = x86.ExtraIdentity })
		assert.Equal(t, versionless, created.ExtraIdentity)
		assert.Equal(t, scope.ExtraIdentityKey, created.Scope.ExtraIdentityKey)
		assert.Equal(t, scan.NormaliseExtraIdentity(created.ExtraIdentity, true), created.Scope.ExtraIdentityKey,
			"the key matching uses is the normalised form of what is kept")
		assert.Contains(t, x86.ExtraIdentity, "version", "what the caller passed is not touched")
		assert.Equal(t, [3]string{"LOW", "CRITICAL", "CRITICAL"}, cve1(t), "it binds the one extra identity")

		got, err := db.Store.GetRescoring(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, versionless, got.ExtraIdentity)
		listed, _, err := db.Store.ListRescorings(ctx, store.RescoringFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, listed, 1)
		assert.Equal(t, versionless, listed[0].ExtraIdentity)
		applicable, err := db.Store.ApplicableRescorings(ctx, refs[0].ID, nil)
		require.NoError(t, err)
		require.Len(t, applicable, 1)
		require.Len(t, applicable[0].Rescorings, 1)
		assert.Equal(t, versionless, applicable[0].Rescorings[0].ExtraIdentity)
		revoked, did, err := db.Store.RevokeRescoring(ctx, created.ID, "", "tester")
		require.NoError(t, err)
		assert.True(t, did)
		assert.Equal(t, versionless, revoked.ExtraIdentity)
		assert.Equal(t, [3]string{"CRITICAL", "CRITICAL", "CRITICAL"}, cve1(t))
	})

	t.Run("a rescoring that binds no extra identity keeps none", func(t *testing.T) {
		for name, in := range map[string]struct {
			scope triage.RescoringScope
			extra map[string]string
		}{
			"a scope that binds no resource":             {scope: triage.ScopeFor(x86, triage.ScopeComponent)},
			"a resource without extra identity":          {scope: triage.ScopeFor(usage("1.0.0", "img", 0), triage.ScopeArtefact)},
			"a resource whose extra identity is version": {scope: triage.ScopeFor(plain, triage.ScopeSingle), extra: plain.ExtraIdentity},
		} {
			created := rescore(t, db, in.scope, "MEDIUM", func(n *store.NewRescoring) { n.ExtraIdentity = in.extra })
			assert.Nil(t, created.ExtraIdentity, name)
			assert.Empty(t, created.Scope.ExtraIdentityKey, name)
			assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM rescorings WHERE id = $1::uuid AND extra_identity IS NULL`, created.ID), name)
			got, err := db.Store.GetRescoring(ctx, created.ID)
			require.NoError(t, err)
			assert.Nil(t, got.ExtraIdentity, name)
		}
	})

	t.Run("a scope and an extra identity that do not say the same are refused", func(t *testing.T) {
		before := count(t, db, `SELECT count(*) FROM rescorings`)
		for name, in := range map[string]struct {
			scope triage.RescoringScope
			extra map[string]string
		}{
			"the scope is bound, no extra identity is given": {scope: triage.ScopeFor(x86, triage.ScopeArtefact)},
			"an extra identity for a scope that binds none":  {scope: triage.ScopeFor(x86, triage.ScopeGlobal), extra: x86.ExtraIdentity},
			"another extra identity":                         {scope: triage.ScopeFor(x86, triage.ScopeArtefact), extra: arm.ExtraIdentity},
			"a key that only looks the same":                 {scope: triage.ScopeFor(x86, triage.ScopeSingle), extra: map[string]string{"architecture": "x86_64_variant:a", "b_c": ""}},
		} {
			_, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
				FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
				Scope: in.scope, ExtraIdentity: in.extra, Severity: "LOW", Comment: "because",
			})
			require.ErrorContains(t, err, "extra identity", name)
		}
		assert.Equal(t, before, count(t, db, `SELECT count(*) FROM rescorings`))
	})
}
