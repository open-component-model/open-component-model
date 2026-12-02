package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Test_Integration_ScannerDeclaration pins the part of the record of a scanner that
// says what the scanner is: it is kept beside the rest of the record, replaced by what
// the scanner declares next, and written only when it changed.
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

	// The rest of the record exists first, as when the scheduler recorded the feed.
	_, err = db.Store.SetScannerCursor(ctx, scanner, "", "c1")
	require.NoError(t, err)
	state, err = db.Store.GetScannerState(ctx, scanner)
	require.NoError(t, err)
	assert.Nil(t, state.Declared)
	assert.Equal(t, "c1", state.Cursor)

	declared := scan.Capabilities{
		Name: scanner, Version: "0.76.2", DBUpdatedAt: db.Now(t), ChangeFeed: true,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense},
		ResourceTypes: []string{"ociImage", "blob"},
		TargetKinds:   []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM},
	}
	require.NoError(t, db.Store.RecordScannerDeclaration(ctx, scanner, declared))
	state, err = db.Store.GetScannerState(ctx, scanner)
	require.NoError(t, err)
	assert.Equal(t, &store.ScannerDeclaration{
		Version: "0.76.2", FindingTypes: declared.FindingTypes, ResourceTypes: declared.ResourceTypes, TargetKinds: declared.TargetKinds,
	}, state.Declared)
	assert.Equal(t, "c1", state.Cursor, "the rest of the record is left alone")
	assert.NotNil(t, state.CursorCheckedAt)
	assert.Nil(t, state.DBUpdatedAt, "the state of the vulnerability database is not part of the declaration")

	t.Run("the same declaration writes nothing", func(t *testing.T) {
		before := updatedAt(t)
		// The state of the database of the scanner moves on with every answer.
		again := declared
		again.DBUpdatedAt = declared.DBUpdatedAt.Add(6 * 60 * 60 * 1e9)
		require.NoError(t, db.Store.RecordScannerDeclaration(ctx, scanner, again))
		assert.Equal(t, before, updatedAt(t))
	})

	t.Run("a changed declaration replaces it as a whole", func(t *testing.T) {
		require.NoError(t, db.Store.RecordScannerDeclaration(ctx, scanner, scan.Capabilities{
			Version: "0.77.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		}))
		state, err := db.Store.GetScannerState(ctx, scanner)
		require.NoError(t, err)
		require.NotNil(t, state.Declared)
		assert.Equal(t, "0.77.0", state.Declared.Version)
		assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, state.Declared.FindingTypes)
		assert.Empty(t, state.Declared.ResourceTypes, "any resource type")
		assert.Empty(t, state.Declared.TargetKinds, "any target kind")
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
		require.NoError(t, db.Store.RecordScannerDeclaration(ctx, "license", scan.Capabilities{
			Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}, TargetKinds: []scan.TargetKind{scan.TargetKindSBOM},
		}))
		state, err := db.Store.GetScannerState(ctx, "license")
		require.NoError(t, err)
		require.NotNil(t, state.Declared)
		assert.Equal(t, []scan.FindingType{scan.FindingTypeLicense}, state.Declared.FindingTypes)
		assert.Empty(t, state.Cursor)
		assert.Nil(t, state.CursorCheckedAt)
	})
}
