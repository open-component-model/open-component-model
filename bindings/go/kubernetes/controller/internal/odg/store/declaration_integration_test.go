package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// declare records what a scanner declared and returns whether that was news.
func declare(t *testing.T, db *storetest.DB, scanner string, declared scan.Capabilities) bool {
	t.Helper()
	news, err := db.Store.RecordScannerDeclaration(t.Context(), scanner, declared)
	require.NoError(t, err)
	return news
}

// declarations returns what is recorded for the scanners, and the revision.
func declarations(t *testing.T, db *storetest.DB, scanners ...string) (map[string]scan.Capabilities, int64) {
	t.Helper()
	declared, revision, err := db.Store.ScannerDeclarations(t.Context(), scanners)
	require.NoError(t, err)
	return declared, revision
}

// Test_Integration_ScannerDeclaration pins the part of the record of a scanner that
// says what the scanner is: it is kept beside the rest of the record, replaced by what
// the scanner declares next, written only when it changed, and news only when it says
// something else about what the scanner scans.
func Test_Integration_ScannerDeclaration(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	const scanner = "trivy"
	updatedAt := func(t *testing.T) string {
		t.Helper()
		return storetest.Value[string](t, db, `SELECT updated_at::text FROM settings WHERE key = 'scanner/' || $1`, scanner)
	}

	state, err := db.Store.GetScannerState(ctx, scanner)
	require.NoError(t, err)
	assert.Nil(t, state.Declared, "nothing is recorded for a scanner that never answered")
	declared, revision := declarations(t, db, scanner, "license")
	assert.Empty(t, declared)
	assert.Zero(t, revision, "no declaration was recorded yet")

	// The rest of the record exists first, as when the scheduler recorded the feed.
	_, err = db.Store.SetScannerCursor(ctx, scanner, "", "c1")
	require.NoError(t, err)
	state, err = db.Store.GetScannerState(ctx, scanner)
	require.NoError(t, err)
	assert.Nil(t, state.Declared)
	assert.Equal(t, "c1", state.Cursor)

	answered := scan.Capabilities{
		Name: scanner, Version: "0.76.2", DBUpdatedAt: db.Now(t), ChangeFeed: true,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense},
		ResourceTypes: []string{"ociImage", "blob"},
		TargetKinds:   []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM},
	}
	assert.True(t, declare(t, db, scanner, answered), "the first declaration of a scanner is news")
	state, err = db.Store.GetScannerState(ctx, scanner)
	require.NoError(t, err)
	assert.Equal(t, &store.ScannerDeclaration{
		Version: "0.76.2", FindingTypes: answered.FindingTypes, ResourceTypes: answered.ResourceTypes, TargetKinds: answered.TargetKinds,
	}, state.Declared)
	assert.Equal(t, "c1", state.Cursor, "the rest of the record is left alone")
	assert.NotNil(t, state.CursorCheckedAt)
	assert.Nil(t, state.DBUpdatedAt, "the state of the vulnerability database is not part of the declaration")

	declared, revision = declarations(t, db, scanner, "license")
	assert.Equal(t, map[string]scan.Capabilities{scanner: {
		Version: "0.76.2", FindingTypes: answered.FindingTypes, ResourceTypes: answered.ResourceTypes, TargetKinds: answered.TargetKinds,
	}}, declared, "of the capabilities, what a declaration holds; and no entry for a scanner without one")
	assert.EqualValues(t, 1, revision)

	t.Run("the same declaration writes nothing and is no news", func(t *testing.T) {
		before := updatedAt(t)
		// The state of the database of the scanner moves on with every answer.
		again := answered
		again.DBUpdatedAt = answered.DBUpdatedAt.Add(6 * time.Hour)
		assert.False(t, declare(t, db, scanner, again))
		assert.Equal(t, before, updatedAt(t))
		_, revision := declarations(t, db, scanner)
		assert.EqualValues(t, 1, revision)
	})

	t.Run("another version, or the same lists in another order, is recorded and no news", func(t *testing.T) {
		upgraded := answered
		upgraded.Version = "0.76.3"
		upgraded.FindingTypes = []scan.FindingType{scan.FindingTypeLicense, scan.FindingTypeVulnerability, scan.FindingTypeLicense}
		upgraded.ResourceTypes = []string{"blob", "ociImage"}
		upgraded.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout}
		assert.False(t, declare(t, db, scanner, upgraded))
		declared, revision := declarations(t, db, scanner)
		assert.Equal(t, "0.76.3", declared[scanner].Version)
		assert.Equal(t, upgraded.ResourceTypes, declared[scanner].ResourceTypes, "what is recorded is what the scanner said, as it said it")
		assert.EqualValues(t, 1, revision)
	})

	t.Run("a declaration that says something else about what is scanned replaces it as a whole, and is news", func(t *testing.T) {
		assert.True(t, declare(t, db, scanner, scan.Capabilities{
			Version: "0.77.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		}))
		state, err := db.Store.GetScannerState(ctx, scanner)
		require.NoError(t, err)
		require.NotNil(t, state.Declared)
		assert.Equal(t, "0.77.0", state.Declared.Version)
		assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, state.Declared.FindingTypes)
		assert.Empty(t, state.Declared.ResourceTypes, "any resource type")
		assert.Empty(t, state.Declared.TargetKinds, "any target kind")
		declared, revision := declarations(t, db, scanner)
		assert.Equal(t, scan.Capabilities{Version: "0.77.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, declared[scanner])
		assert.EqualValues(t, 2, revision)

		// Each of the three lists is part of what a scanner scans.
		for i, change := range []func(c *scan.Capabilities){
			func(c *scan.Capabilities) { c.FindingTypes = append(c.FindingTypes, scan.FindingTypeLicense) },
			func(c *scan.Capabilities) { c.ResourceTypes = []string{"ociImage"} },
			func(c *scan.Capabilities) { c.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM} },
		} {
			next := scan.Capabilities{Version: "0.77.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}
			change(&next)
			assert.True(t, declare(t, db, scanner, next), "change %d", i)
			assert.False(t, declare(t, db, scanner, next), "change %d, again", i)
		}
		_, revision = declarations(t, db, scanner)
		assert.EqualValues(t, 5, revision)
	})

	t.Run("the other writers of the record keep it", func(t *testing.T) {
		news, err := db.Store.AdvanceScannerDB(ctx, scanner, db.Now(t))
		require.NoError(t, err)
		require.True(t, news)
		moved, err := db.Store.SetScannerCursor(ctx, scanner, "c1", "c2")
		require.NoError(t, err)
		require.True(t, moved)
		state, err := db.Store.GetScannerState(ctx, scanner)
		require.NoError(t, err)
		require.NotNil(t, state.Declared)
		assert.Equal(t, "0.77.0", state.Declared.Version)
		assert.Equal(t, "c2", state.Cursor)
		assert.NotNil(t, state.DBUpdatedAt)
	})

	t.Run("a scanner without any other record gets one", func(t *testing.T) {
		_, before := declarations(t, db)
		assert.True(t, declare(t, db, "license", scan.Capabilities{
			Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}, TargetKinds: []scan.TargetKind{scan.TargetKindSBOM},
		}))
		state, err := db.Store.GetScannerState(ctx, "license")
		require.NoError(t, err)
		require.NotNil(t, state.Declared)
		assert.Equal(t, []scan.FindingType{scan.FindingTypeLicense}, state.Declared.FindingTypes)
		assert.Empty(t, state.Cursor)
		assert.Nil(t, state.CursorCheckedAt)
		declared, revision := declarations(t, db, scanner, "license", "never")
		assert.Len(t, declared, 2)
		assert.Equal(t, before+1, revision, "the revision counts the news of all scanners")
	})
}

// Test_Integration_ScannerDeclarationMakesPoliciesDue pins what follows from a scanner
// that declares for the first time what it scans, or something else than before: every
// scan policy is due for expansion at once, and an expansion that planned without the
// declaration leaves its policy due. Nothing follows from a declaration that is no news.
func Test_Integration_ScannerDeclarationMakesPoliciesDue(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	vulnerabilities := scan.Capabilities{Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}
	nextExpansion := func(t *testing.T, id string) time.Time {
		t.Helper()
		policy, err := db.Store.GetPolicy(ctx, id)
		require.NoError(t, err)
		return policy.NextExpandAt
	}
	// due says whether a policy is due: the others of this test are an hour away.
	due := func(t *testing.T, id string) bool {
		t.Helper()
		return !nextExpansion(t, id).After(db.Now(t).Add(time.Minute))
	}
	// expanded ends an expansion of every policy that planned with the declarations as
	// they are, and leaves the policies due again in an hour.
	expanded := func(t *testing.T, ids ...string) {
		t.Helper()
		_, revision := declarations(t, db)
		for _, id := range ids {
			policy, err := db.Store.GetPolicy(ctx, id)
			require.NoError(t, err)
			require.NoError(t, db.Store.FinishExpansion(ctx, id, policy.Generation, revision, db.Now(t).Add(time.Hour), ""))
			require.False(t, due(t, id))
		}
	}

	for _, id := range []string{"waiting", "other", "overdue", "deleted"} {
		putPolicy(t, db, id, "")
	}
	expanded(t, "waiting", "other", "overdue", "deleted")
	db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '3 hours' WHERE id = 'overdue'`)
	overdueSince := nextExpansion(t, "overdue")
	_, err := db.Store.DeletePolicy(ctx, "deleted")
	require.NoError(t, err)
	deletedNext := nextExpansion(t, "deleted")

	t.Run("the first declaration of a scanner makes every policy due", func(t *testing.T) {
		require.True(t, declare(t, db, "trivy", vulnerabilities))
		assert.True(t, due(t, "waiting"))
		assert.True(t, due(t, "other"))
		assert.Equal(t, overdueSince, nextExpansion(t, "overdue"), "a policy that was due before keeps its place")
		assert.Equal(t, deletedNext, nextExpansion(t, "deleted"), "a deleted policy is not expanded")

		first, err := db.Store.ClaimDuePolicy(ctx, time.Minute)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Equal(t, "overdue", first.ID, "and is expanded before those that became due now")
	})

	t.Run("a declaration that is no news makes nothing due", func(t *testing.T) {
		expanded(t, "waiting", "other", "overdue")
		require.False(t, declare(t, db, "trivy", vulnerabilities))
		upgraded := vulnerabilities
		upgraded.Version = "1.1.0"
		require.False(t, declare(t, db, "trivy", upgraded), "another version of the scanner scans the same")
		for _, id := range []string{"waiting", "other", "overdue"} {
			assert.False(t, due(t, id), id)
		}
	})

	t.Run("a declaration that changes, and the first one of another scanner, make every policy due once more", func(t *testing.T) {
		withLicences := vulnerabilities
		withLicences.Version = "1.1.0"
		withLicences.FindingTypes = append(withLicences.FindingTypes, scan.FindingTypeLicense)
		require.True(t, declare(t, db, "trivy", withLicences))
		for _, id := range []string{"waiting", "other", "overdue"} {
			assert.True(t, due(t, id), id)
		}
		expanded(t, "waiting", "other", "overdue")
		require.False(t, declare(t, db, "trivy", withLicences))
		assert.False(t, due(t, "waiting"))

		require.True(t, declare(t, db, "grype", vulnerabilities))
		assert.True(t, due(t, "waiting"))
		expanded(t, "waiting", "other", "overdue")
	})

	t.Run("an expansion that planned without a declaration leaves its policy due", func(t *testing.T) {
		// The expansion reads what the scanners declare, and plans.
		_, planned := declarations(t, db, "trivy", "grype", "license")
		claimed, err := db.Store.GetPolicy(ctx, "waiting")
		require.NoError(t, err)
		require.NoError(t, db.Store.ExtendExpansion(ctx, "waiting", claimed.Generation, 10*time.Minute))

		// A scanner answers for the first time while it does. The policy is due at once,
		// but its expansion holds it and extends its claim.
		require.True(t, declare(t, db, "license", scan.Capabilities{Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}}))
		require.NoError(t, db.Store.ExtendExpansion(ctx, "waiting", claimed.Generation, 10*time.Minute))
		require.False(t, due(t, "waiting"))

		require.NoError(t, db.Store.FinishExpansion(ctx, "waiting", claimed.Generation, planned, db.Now(t).Add(time.Hour), ""))
		assert.True(t, due(t, "waiting"), "the expansion planned without the scanner: the policy is expanded again")
		finished, err := db.Store.GetPolicy(ctx, "waiting")
		require.NoError(t, err)
		assert.Equal(t, claimed.Generation, finished.ExpandedGeneration, "the expansion is recorded all the same")
		assert.NotNil(t, finished.LastExpandedAt)

		// The expansion that follows planned with it.
		expanded(t, "waiting")
		// One that failed stays due as well, instead of waiting out its backoff.
		require.True(t, declare(t, db, "license", scan.Capabilities{
			Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}, TargetKinds: []scan.TargetKind{scan.TargetKindSBOM},
		}))
		require.NoError(t, db.Store.FinishExpansion(ctx, "waiting", claimed.Generation, planned, db.Now(t).Add(time.Hour), "registry unreachable"))
		assert.True(t, due(t, "waiting"))
	})

	t.Run("a transaction can hold the declarations at the revision it planned with", func(t *testing.T) {
		_, revision := declarations(t, db)
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			held, err := tx.HoldScannerDeclarations(ctx, revision)
			require.NoError(t, err)
			assert.True(t, held)
			return nil
		}))
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			held, err := tx.HoldScannerDeclarations(ctx, revision-1)
			require.NoError(t, err)
			assert.False(t, held, "the declarations changed since that revision")
			return nil
		}))

		// While they are held, a declaration that is news waits; one that is not does not.
		holding, release := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			assert.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
				if _, err := tx.HoldScannerDeclarations(ctx, revision); err != nil {
					return err
				}
				close(holding)
				<-release
				return nil
			}))
		})
		<-holding
		_, err := db.Store.RecordScannerDeclaration(ctx, "grype", vulnerabilities)
		require.NoError(t, err, "an answer that says what is recorded waits for nobody")
		recorded := make(chan bool, 1)
		wg.Go(func() {
			news, err := db.Store.RecordScannerDeclaration(context.WithoutCancel(ctx), "late", vulnerabilities)
			assert.NoError(t, err)
			recorded <- news
		})
		err = waitBlocked(ctx, db, 1)
		close(release)
		require.NoError(t, err, "the declaration did not wait for the transaction that holds the declarations")
		assert.True(t, <-recorded)
		wg.Wait()
		_, after := declarations(t, db)
		assert.Equal(t, revision+1, after)
	})
}

// Test_Integration_ScannerDeclarationIsNewsOnce pins that a declaration is news to
// exactly one of the processes that record it at the same moment, and that the policies
// become due through that one: every process of the service asks the scanners, and all
// of them are answered the same.
func Test_Integration_ScannerDeclarationIsNewsOnce(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	policy := putPolicy(t, db, "app", "")
	const processes = 6

	for round := range 20 {
		_, before := declarations(t, db)
		require.NoError(t, db.Store.FinishExpansion(ctx, "app", policy.Generation, before, db.Now(t).Add(time.Hour), ""))
		// In every round the scanner declares something it did not declare the round before.
		answered := scan.Capabilities{Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}
		if round%2 == 1 {
			answered.FindingTypes = append(answered.FindingTypes, scan.FindingTypeLicense)
		}
		var news [processes]bool
		fns := make([]func() error, processes)
		for i := range fns {
			fns[i] = func() error {
				var err error
				news[i], err = db.Store.RecordScannerDeclaration(ctx, "trivy", answered)
				return err
			}
		}
		require.NoError(t, race(fns...), "round %d", round)

		told := 0
		for _, n := range news {
			if n {
				told++
			}
		}
		assert.Equal(t, 1, told, "round %d: the declaration was news to %d processes", round, told)
		_, after := declarations(t, db)
		assert.Equal(t, before+1, after, "round %d", round)
		got, err := db.Store.GetPolicy(ctx, "app")
		require.NoError(t, err)
		assert.False(t, got.NextExpandAt.After(db.Now(t).Add(time.Minute)), "round %d: the policy is not due", round)
	}
	assert.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock")
}
