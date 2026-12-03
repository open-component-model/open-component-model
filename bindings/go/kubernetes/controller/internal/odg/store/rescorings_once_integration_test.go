package store_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// A decision that is sent again is in force once: CreateRescoringOnce returns the
// rescoring that says the same and writes nothing. What makes two rescorings say the
// same, and what does not, is pinned member by member.
func Test_Integration_CreateRescoringOnce(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	img.ExtraIdentity = map[string]string{"architecture": "amd64"}
	ref := upsertIn(t, db, "team-a", img)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))

	decision := func(mutate ...func(*store.NewRescoring)) store.NewRescoring {
		in := store.NewRescoring{
			Tenant: "team-a", FindingType: scan.FindingTypeVulnerability,
			Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1", "aliases": []any{"GHSA-1"}},
			Scope:    triage.ScopeFor(img, triage.ScopeSingle), ExtraIdentity: img.ExtraIdentity,
			Severity: "NONE", Comment: "not reachable", Justification: triage.JustificationVulnerableCodeNotInExecutePath,
			MatchingRules: []string{"custom-rescoring"}, Actor: "tester",
		}
		for _, m := range mutate {
			m(&in)
		}
		return in
	}
	once := func(t *testing.T, in store.NewRescoring) (*store.Rescoring, bool) {
		t.Helper()
		rescoring, created, err := db.Store.CreateRescoringOnce(ctx, in)
		require.NoError(t, err)
		require.NotNil(t, rescoring)
		return rescoring, created
	}

	first, created := once(t, decision())
	require.True(t, created)
	assert.Equal(t, "NONE", effective(t, assessments(t, db, ref.ID))["CVE-1"])
	events, rows := eventKinds(t, db), count(t, db, `SELECT count(*) FROM rescorings`)
	fingerprint := written(t, db, "assessments")

	t.Run("the same decision again is the one in force, and nothing is written", func(t *testing.T) {
		for name, mutate := range map[string]func(*store.NewRescoring){
			"as it was":          func(*store.NewRescoring) {},
			"by somebody else":   func(in *store.NewRescoring) { in.Actor, in.Author = "another", []byte(`{"id":"another"}`) },
			"naming other rules": func(in *store.NewRescoring) { in.MatchingRules = []string{"a-rule-set"} },
			"dated otherwise":    func(in *store.NewRescoring) { in.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
			"its ids in another order": func(in *store.NewRescoring) {
				in.Selector = map[string]any{"package_name": "openssl", "cve": "GHSA-1", "aliases": []any{"CVE-1"}}
			},
			"origin spelled out": func(in *store.NewRescoring) { in.Origin = store.RescoringManual },
		} {
			again, created := once(t, decision(mutate))
			assert.False(t, created, name)
			assert.Equal(t, first.ID, again.ID, name)
			assert.Equal(t, first.CreatedAt, again.CreatedAt, name)
			assert.JSONEq(t, string(first.Author), string(again.Author), name)
			assert.Equal(t, first.MatchingRules, again.MatchingRules, name)
		}
		assert.Equal(t, rows, count(t, db, `SELECT count(*) FROM rescorings`))
		assert.Equal(t, events, eventKinds(t, db), "no event either")
		assert.Equal(t, fingerprint, written(t, db, "assessments"), "and nothing is assessed")

		// In a transaction of the caller too, also for what the transaction itself created.
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			again, created, err := tx.CreateRescoringOnce(ctx, decision())
			if err != nil {
				return err
			}
			assert.False(t, created)
			assert.Equal(t, first.ID, again.ID)
			other := decision(func(in *store.NewRescoring) { in.Comment = "created and asked for again in one transaction" })
			fresh, created, err := tx.CreateRescoringOnce(ctx, other)
			if err != nil {
				return err
			}
			assert.True(t, created)
			same, created, err := tx.CreateRescoringOnce(ctx, other)
			if err != nil {
				return err
			}
			assert.False(t, created)
			assert.Equal(t, fresh.ID, same.ID)
			return nil
		}))
		assert.Equal(t, rows+1, count(t, db, `SELECT count(*) FROM rescorings`))
	})

	t.Run("a decision that differs in what it says is another rescoring", func(t *testing.T) {
		due := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
		wider := func(scope triage.Scope) func(*store.NewRescoring) {
			return func(in *store.NewRescoring) {
				in.Scope = triage.ScopeFor(img, scope)
				if triage.Rank(scope) < triage.Rank(triage.ScopeArtefact) {
					in.ExtraIdentity = nil
				}
			}
		}
		other := func(resource scan.Resource) func(*store.NewRescoring) {
			return func(in *store.NewRescoring) {
				in.Scope, in.ExtraIdentity = triage.ScopeFor(resource, triage.ScopeSingle), resource.ExtraIdentity
			}
		}
		arm, sidecar, next, source := img, img, img, img
		arm.ExtraIdentity = map[string]string{"architecture": "arm64"}
		sidecar.Name = "sidecar"
		next.Version, next.ComponentVersion = "1.1.0", "1.1.0"
		source.Kind = scan.KindSource
		differing := map[string]func(*store.NewRescoring){
			"another tenant":             func(in *store.NewRescoring) { in.Tenant = "team-b" },
			"no tenant":                  func(in *store.NewRescoring) { in.Tenant = "" },
			"another origin":             func(in *store.NewRescoring) { in.Origin = store.RescoringVEX },
			"another severity":           func(in *store.NewRescoring) { in.Severity, in.Justification = "LOW", "" },
			"another comment":            func(in *store.NewRescoring) { in.Comment = "mitigated" },
			"another justification":      func(in *store.NewRescoring) { in.Justification = triage.JustificationComponentNotPresent },
			"no justification":           func(in *store.NewRescoring) { in.Justification = "" },
			"a processing time":          func(in *store.NewRescoring) { in.AllowedProcessingTime = new(240 * time.Hour) },
			"another processing time":    func(in *store.NewRescoring) { in.AllowedProcessingTime = new(48 * time.Hour) },
			"a due date":                 func(in *store.NewRescoring) { in.DueDate = &due },
			"another due date":           func(in *store.NewRescoring) { in.DueDate = new(due.AddDate(0, 0, 1)) },
			"another vulnerability":      func(in *store.NewRescoring) { in.Selector = map[string]any{"package_name": "openssl", "cve": "CVE-2"} },
			"fewer ids":                  func(in *store.NewRescoring) { in.Selector = map[string]any{"package_name": "openssl", "cve": "CVE-1"} },
			"more ids":                   func(in *store.NewRescoring) { in.Selector["aliases"] = []any{"GHSA-1", "GHSA-2"} },
			"another package":            func(in *store.NewRescoring) { in.Selector["package_name"] = "zlib" },
			"the scope of the artefact":  wider(triage.ScopeArtefact),
			"the scope of the component": wider(triage.ScopeComponent),
			"the global scope":           wider(triage.ScopeGlobal),
			"another extra identity":     other(arm),
			"another resource":           other(sidecar),
			"another version":            other(next),
			"another kind of artefact":   other(source),
		}
		before := count(t, db, `SELECT count(*) FROM rescorings`)
		ids := map[string]string{first.ID: "the first"}
		for name, mutate := range differing {
			rescoring, created := once(t, decision(mutate))
			assert.True(t, created, name)
			if known, twice := ids[rescoring.ID]; twice {
				t.Errorf("%s is the rescoring of %s", name, known)
			}
			ids[rescoring.ID] = name
		}
		assert.Equal(t, before+len(differing), count(t, db, `SELECT count(*) FROM rescorings`))
		// Each of them is in force once as well.
		for name, mutate := range differing {
			rescoring, created := once(t, decision(mutate))
			assert.False(t, created, name)
			assert.Equal(t, name, ids[rescoring.ID], name)
		}
		assert.Equal(t, before+len(differing), count(t, db, `SELECT count(*) FROM rescorings`))
	})

	t.Run("a revoked rescoring is not in force: the decision is made anew", func(t *testing.T) {
		in := decision(func(in *store.NewRescoring) { in.Comment = "revoked and decided again" })
		revoked, created := once(t, in)
		require.True(t, created)
		_, done, err := db.Store.RevokeRescoring(ctx, revoked.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, done)
		anew, created := once(t, in)
		assert.True(t, created)
		assert.NotEqual(t, revoked.ID, anew.ID)
		same, created := once(t, in)
		assert.False(t, created)
		assert.Equal(t, anew.ID, same.ID)
	})

	t.Run("of several that say the same, the newest is the one in force", func(t *testing.T) {
		// CreateRescoring stores a decision whatever is stored: an import keeps history.
		in := decision(func(in *store.NewRescoring) { in.Comment = "imported twice" })
		in.CreatedAt = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		older, err := db.Store.CreateRescoring(ctx, in)
		require.NoError(t, err)
		in.CreatedAt = in.CreatedAt.Add(time.Hour)
		newer, err := db.Store.CreateRescoring(ctx, in)
		require.NoError(t, err)
		require.NotEqual(t, older.ID, newer.ID)
		found, created := once(t, in)
		assert.False(t, created)
		assert.Equal(t, newer.ID, found.ID)
	})

	t.Run("what cannot be a rescoring is refused as before", func(t *testing.T) {
		_, _, err := db.Store.CreateRescoringOnce(ctx, decision(func(in *store.NewRescoring) { in.Origin = "guessed" }))
		require.ErrorContains(t, err, `creating a rescoring: unknown origin "guessed"`)
		_, _, err = db.Store.CreateRescoringOnce(ctx, decision(func(in *store.NewRescoring) { in.Selector = map[string]any{} }))
		require.Error(t, err)
	})
}

// The same decision is asked for by several callers at once, alone and as part of a
// larger transaction: one of them creates the rescoring, the others are handed it, and
// nobody waits for anybody in a circle.
func Test_Integration_CreateRescoringOnceAtOnce(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	const callers, rounds = 6, 25
	decision := func(round int, pkg, cve string) store.NewRescoring {
		return store.NewRescoring{
			Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": pkg, "cve": cve},
			Scope: triage.ScopeFor(img, triage.ScopeArtefact), Severity: "LOW", Comment: "round " + strconv.Itoa(round), Actor: "tester",
		}
	}
	for round := range rounds {
		ids := make([][2]string, callers)
		made := make([]int, callers)
		fns := make([]func() error, callers)
		for caller := range callers {
			fns[caller] = func() error {
				// Half of the callers ask for one decision, the others for two in one
				// transaction, in either order.
				if caller%2 == 0 {
					rescoring, created, err := db.Store.CreateRescoringOnce(ctx, decision(round, "openssl", "CVE-1"))
					if err != nil {
						return err
					}
					ids[caller][0] = rescoring.ID
					if created {
						made[caller]++
					}
					return nil
				}
				return db.Store.InTx(ctx, func(tx *store.Tx) error {
					made[caller] = 0
					order := []int{0, 1}
					if caller%4 == 1 {
						order = []int{1, 0}
					}
					for _, which := range order {
						in := decision(round, "openssl", "CVE-1")
						if which == 1 {
							in = decision(round, "zlib", "CVE-2")
						}
						rescoring, created, err := tx.CreateRescoringOnce(ctx, in)
						if err != nil {
							return err
						}
						ids[caller][which] = rescoring.ID
						if created {
							made[caller]++
						}
					}
					return nil
				})
			}
		}
		require.NoError(t, race(fns...), "round %d", round)
		total := 0
		for caller := range callers {
			total += made[caller]
			assert.Equal(t, ids[0][0], ids[caller][0], "round %d: caller %d was handed another rescoring", round, caller)
			if caller%2 == 1 {
				assert.Equal(t, ids[1][1], ids[caller][1], "round %d: caller %d", round, caller)
			}
		}
		assert.Equal(t, 2, total, "round %d: each decision was created by exactly one caller", round)
		require.Equal(t, 2, count(t, db, `SELECT count(*) FROM rescorings WHERE comment = $1`, "round "+strconv.Itoa(round)), "round %d", round)
	}
	assert.Equal(t, 2*rounds, count(t, db, `SELECT count(*) FROM rescorings`))
	assert.Equal(t, 2*rounds, eventKinds(t, db)[store.EventRescoringCreated])
	assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
}
