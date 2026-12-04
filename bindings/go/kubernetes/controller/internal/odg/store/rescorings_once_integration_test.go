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

// A decision that is taken over from a document is not made again when a rescoring in
// force decides its findings that way already, whoever made that one and in whatever
// words: CreateRescoringUnlessDecided returns it and writes nothing. What still makes
// it another decision is pinned as well.
func Test_Integration_CreateRescoringUnlessDecided(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5.0))))

	// byHand is what the dashboard sends: the name of the package and the vulnerability.
	byHand := func(pkg, cve string, mutate ...func(*store.NewRescoring)) store.NewRescoring {
		in := store.NewRescoring{
			Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": pkg, "cve": cve},
			Scope: triage.ScopeFor(img, triage.ScopeSingle), Severity: "NONE", Comment: "not reachable",
			Justification: triage.JustificationVulnerableCodeNotInExecutePath, Actor: "tester",
		}
		for _, m := range mutate {
			m(&in)
		}
		return in
	}
	// imported is what an import makes of a statement that was matched to the finding:
	// the subject of the finding, the origin of a document and words of its own.
	imported := func(pkg, cve string, mutate ...func(*store.NewRescoring)) (store.NewRescoring, []triage.Subject) {
		data := map[string]any{"package_name": pkg, "purl": "pkg:apk/alpine/" + pkg + "@1.0.0", "cve": cve}
		in := byHand(pkg, cve, func(in *store.NewRescoring) {
			in.Selector, in.Origin, in.Comment = data, store.RescoringVEX, "VEX not_affected: never called (Example Product Security)"
			in.MatchingRules, in.CreatedAt = []string{"vex"}, time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		})
		for _, m := range mutate {
			m(&in)
		}
		finding, err := triage.FindingSubject(in.FindingType, data)
		require.NoError(t, err)
		return in, []triage.Subject{finding}
	}
	unlessDecided := func(t *testing.T, in store.NewRescoring, findings []triage.Subject) (*store.Rescoring, bool) {
		t.Helper()
		rescoring, created, err := db.Store.CreateRescoringUnlessDecided(ctx, in, findings)
		require.NoError(t, err)
		require.NotNil(t, rescoring)
		return rescoring, created
	}

	manual, created, err := db.Store.CreateRescoringOnce(ctx, byHand("openssl", "CVE-1"))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, []string{"openssl"}, manual.Subject.Keys, "the rescoring made by hand names the package by its name")
	events, rows := eventKinds(t, db), count(t, db, `SELECT count(*) FROM rescorings`)
	fingerprint := written(t, db, "assessments")

	t.Run("a decision that is made already is the rescoring in force, and nothing is written", func(t *testing.T) {
		asIs, _ := imported("openssl", "CVE-1")
		subject, err := triage.RescoringSubject(asIs.FindingType, asIs.Selector)
		require.NoError(t, err)
		require.NotEqual(t, manual.Subject.Keys, subject.Keys, "the import would name the package by its package URL")
		for name, mutate := range map[string]func(*store.NewRescoring){
			"as the document says it": func(*store.NewRescoring) {},
			"in yet other words":      func(in *store.NewRescoring) { in.Comment = "VEX fixed" },
			"without an origin":       func(in *store.NewRescoring) { in.Origin = "" },
			"with a deadline":         func(in *store.NewRescoring) { in.AllowedProcessingTime = new(48 * time.Hour) },
		} {
			in, findings := imported("openssl", "CVE-1", mutate)
			found, created := unlessDecided(t, in, findings)
			assert.False(t, created, name)
			assert.Equal(t, manual.ID, found.ID, name)
			assert.Equal(t, store.RescoringManual, found.Origin, name)
			assert.Equal(t, "not reachable", found.Comment, name)
		}
		assert.Equal(t, rows, count(t, db, `SELECT count(*) FROM rescorings`))
		assert.Equal(t, events, eventKinds(t, db), "no event either")
		assert.Equal(t, fingerprint, written(t, db, "assessments"), "and nothing is assessed")
		// CreateRescoringOnce holds the same decision against the words and the origin.
		twice, created, err := db.Store.CreateRescoringOnce(ctx, asIs)
		require.NoError(t, err)
		assert.True(t, created, "the rule of a rescoring a client sends is not the rule of an import")
		_, done, err := db.Store.RevokeRescoring(ctx, twice.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, done)
	})

	t.Run("a decision that says something else is made", func(t *testing.T) {
		next := img
		next.Version, next.ComponentVersion = "1.1.0", "1.1.0"
		differing := map[string]func(*store.NewRescoring){
			"another tenant":            func(in *store.NewRescoring) { in.Tenant = "team-b" },
			"another justification":     func(in *store.NewRescoring) { in.Justification = triage.JustificationComponentNotPresent },
			"no justification":          func(in *store.NewRescoring) { in.Justification = "" },
			"another severity":          func(in *store.NewRescoring) { in.Severity, in.Justification = "LOW", "" },
			"the scope of the artefact": func(in *store.NewRescoring) { in.Scope = triage.ScopeFor(img, triage.ScopeArtefact) },
			"another version":           func(in *store.NewRescoring) { in.Scope = triage.ScopeFor(next, triage.ScopeSingle) },
		}
		before := count(t, db, `SELECT count(*) FROM rescorings`)
		ids := map[string]string{manual.ID: "the one made by hand"}
		for name, mutate := range differing {
			in, findings := imported("openssl", "CVE-1", mutate)
			rescoring, created := unlessDecided(t, in, findings)
			assert.True(t, created, name)
			assert.Equal(t, store.RescoringVEX, rescoring.Origin, name)
			if known, twice := ids[rescoring.ID]; twice {
				t.Errorf("%s is the rescoring of %s", name, known)
			}
			ids[rescoring.ID] = name
		}
		assert.Equal(t, before+len(differing), count(t, db, `SELECT count(*) FROM rescorings`))
		// Each of them is made once as well, and is the one in force for its decision.
		for name, mutate := range differing {
			in, findings := imported("openssl", "CVE-1", mutate)
			rescoring, created := unlessDecided(t, in, findings)
			assert.False(t, created, name)
			assert.Equal(t, name, ids[rescoring.ID], name)
		}
		assert.Equal(t, before+len(differing), count(t, db, `SELECT count(*) FROM rescorings`))
	})

	t.Run("a finding nothing decides is decided, and a rescoring must be about every finding", func(t *testing.T) {
		in, findings := imported("zlib", "CVE-2")
		first, created := unlessDecided(t, in, findings)
		require.True(t, created)
		assert.Equal(t, "NONE", effective(t, assessments(t, db, ref.ID))["CVE-2"])
		again, created := unlessDecided(t, in, findings)
		assert.False(t, created)
		assert.Equal(t, first.ID, again.ID)

		// The decision is taken for a second finding that the one in force is not
		// about: the package is known by another name there.
		other, err := triage.FindingSubject(in.FindingType, map[string]any{"package_name": "libz", "purl": "pkg:apk/alpine/zlib@1.0.0", "cve": "CVE-2"})
		require.NoError(t, err)
		artefact := func(in *store.NewRescoring) { in.Scope = triage.ScopeFor(img, triage.ScopeArtefact) }
		byName, created, err := db.Store.CreateRescoringOnce(ctx, byHand("zlib", "CVE-2", artefact))
		require.NoError(t, err)
		require.True(t, created)
		wide, wideFindings := imported("zlib", "CVE-2", artefact)
		found, created := unlessDecided(t, wide, wideFindings)
		assert.False(t, created, "the one made by hand is about the finding")
		assert.Equal(t, byName.ID, found.ID)
		both, created := unlessDecided(t, wide, append(wideFindings, other))
		assert.True(t, created, "and not about the other one: the decision is made for both")
		assert.NotEqual(t, byName.ID, both.ID)
	})

	t.Run("a revoked rescoring is not in force, and of several the newest is the one", func(t *testing.T) {
		_, done, err := db.Store.RevokeRescoring(ctx, manual.ID, "", "tester")
		require.NoError(t, err)
		require.True(t, done)
		in, findings := imported("openssl", "CVE-1")
		anew, created := unlessDecided(t, in, findings)
		assert.True(t, created)
		assert.NotEqual(t, manual.ID, anew.ID)
		assert.Equal(t, time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), anew.CreatedAt.UTC())
		// A person decides the same later, in other words.
		later, created, err := db.Store.CreateRescoringOnce(ctx, byHand("openssl", "CVE-1", func(in *store.NewRescoring) { in.Comment = "decided again" }))
		require.NoError(t, err)
		require.True(t, created)
		found, created := unlessDecided(t, in, findings)
		assert.False(t, created)
		assert.Equal(t, later.ID, found.ID)
	})

	t.Run("what cannot be asked is refused", func(t *testing.T) {
		in, findings := imported("openssl", "CVE-1")
		_, _, err := db.Store.CreateRescoringUnlessDecided(ctx, in, nil)
		require.ErrorContains(t, err, "no finding is given")
		in.Origin = "guessed"
		_, _, err = db.Store.CreateRescoringUnlessDecided(ctx, in, findings)
		require.ErrorContains(t, err, `unknown origin "guessed"`)
	})
}

// The same decision is taken over by several callers at once, while another caller
// makes it by hand: every caller that took it over is handed a rescoring that decides
// the finding, at most one of them made one, and nobody waits for anybody in a circle.
func Test_Integration_CreateRescoringUnlessDecidedAtOnce(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	img := usage("1.0.0", "img", 1)
	ref := upsertIn(t, db, "team-a", img)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	data := map[string]any{"package_name": "openssl", "purl": "pkg:apk/alpine/openssl@1.0.0", "cve": "CVE-1"}
	finding, err := triage.FindingSubject(scan.FindingTypeVulnerability, data)
	require.NoError(t, err)
	const callers, rounds = 5, 20
	for round := range rounds {
		ids := make([]string, callers)
		made := make([]bool, callers)
		fns := make([]func() error, callers)
		for caller := range callers {
			fns[caller] = func() error {
				in := store.NewRescoring{
					Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Selector: data,
					Scope: triage.ScopeFor(img, triage.ScopeSingle), Severity: "NONE", Origin: store.RescoringVEX,
					Comment: "caller " + strconv.Itoa(caller), Justification: triage.JustificationVulnerableCodeNotPresent, Actor: "tester",
				}
				var (
					rescoring *store.Rescoring
					err       error
				)
				if caller == 0 {
					// By hand, by the name of the package: it is created whatever the
					// others do.
					in.Origin, in.Comment = store.RescoringManual, "by hand"
					in.Selector = map[string]any{"package_name": "openssl", "cve": "CVE-1"}
					rescoring, made[caller], err = db.Store.CreateRescoringOnce(ctx, in)
				} else {
					rescoring, made[caller], err = db.Store.CreateRescoringUnlessDecided(ctx, in, []triage.Subject{finding})
				}
				if err != nil {
					return err
				}
				ids[caller] = rescoring.ID
				return nil
			}
		}
		before := count(t, db, `SELECT count(*) FROM rescorings`)
		require.NoError(t, race(fns...), "round %d", round)
		require.True(t, made[0], "round %d", round)
		// Of those who took the decision over at most one made a rescoring: the first of
		// them, when it came before the one by hand.
		handed := []string{ids[0]}
		for caller := 1; caller < callers; caller++ {
			if made[caller] {
				handed = append(handed, ids[caller])
			}
		}
		assert.LessOrEqual(t, len(handed), 2, "round %d: the decision was taken over more than once", round)
		assert.Equal(t, before+len(handed), count(t, db, `SELECT count(*) FROM rescorings`), "round %d", round)
		for caller := 1; caller < callers; caller++ {
			assert.Contains(t, handed, ids[caller], "round %d: caller %d was handed a rescoring nobody made in this round", round, caller)
		}
		// Nothing is in force for the next round.
		for _, id := range handed {
			_, _, err := db.Store.RevokeRescoring(ctx, id, "", "tester")
			require.NoError(t, err, "round %d", round)
		}
	}
	assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
}
