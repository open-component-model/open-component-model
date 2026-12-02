package importer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacytest"
)

// Test_Integration_ImportSource reads a legacy database the way the phases of an import
// do.
func Test_Integration_ImportSource(t *testing.T) {
	legacy := legacytest.New(t)
	ctx := t.Context()
	oldest := time.Now().UTC().Truncate(time.Second).Add(-400 * 24 * time.Hour)
	rows, mix := legacytest.Synthetic(1000, oldest)
	legacy.Insert(t, rows...)

	source, err := OpenSource(ctx, legacy.URL(true), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close(context.Background()) })

	t.Run("the connection cannot write", func(t *testing.T) {
		_, err := source.conn.Exec(ctx, `UPDATE artefact_metadata SET datasource = 'importer'`)
		require.ErrorContains(t, err, "read-only transaction")
		_, err = source.conn.Exec(ctx, `CREATE TABLE imported (id int)`)
		require.ErrorContains(t, err, "read-only transaction")
	})

	t.Run("the extent is the rows, the findings among them and the oldest times", func(t *testing.T) {
		size, err := source.extent(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1000, size.rows)
		require.EqualValues(t, mix.Findings, size.findings)
		require.True(t, oldest.Add(time.Second).Equal(size.first), "the first row: %s", size.first)
		require.True(t, oldest.Add(90*time.Second).Equal(size.firstScan), "the first scan information: %s", size.firstScan)

		empty := legacytest.New(t)
		none, err := OpenSource(ctx, empty.URL(true), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = none.Close(context.Background()) })
		size, err = none.extent(ctx)
		require.NoError(t, err)
		require.Equal(t, extent{}, size)
	})

	t.Run("the selections are read in the order of the key, each row once, whatever the batch", func(t *testing.T) {
		want := map[selection]int{
			selectRescorings: mix.Rescorings,
			selectScanInfos:  mix.ScanInfos,
			selectOthers:     mix.Findings + mix.Kept + mix.Snapshots,
			selectFindings:   mix.Findings,
		}
		for which, n := range want {
			for _, batch := range []int{1000, 37} {
				seen := map[string]struct{}{}
				after := ""
				for {
					entries, err := source.entries(ctx, which, after, batch)
					require.NoError(t, err)
					for i := range entries {
						require.Greater(t, entries[i].ID, after)
						after = entries[i].ID
						seen[entries[i].ID] = struct{}{}
					}
					if len(entries) < batch {
						break
					}
				}
				require.Len(t, seen, n, "%s in batches of %d", which, batch)
			}
		}
	})

	t.Run("a row is read with every column", func(t *testing.T) {
		entries, err := source.entries(ctx, selectFindings, "", 1)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		entry := entries[0]
		require.Len(t, entry.ID, 32)
		require.Equal(t, "finding/vulnerability", entry.Type)
		require.Equal(t, "bdba", entry.Datasource)
		require.Equal(t, "resource", entry.ArtefactKind)
		require.Equal(t, "ociImage", entry.ArtefactType)
		require.NotEmpty(t, entry.ComponentName)
		require.Equal(t, entry.ComponentVersion, entry.ArtefactVersion)
		require.JSONEq(t, `{}`, string(entry.ExtraIdentity))
		require.Equal(t, "2592000s", entry.AllowedProcessingTime)
		require.False(t, entry.CreationDate.IsZero())
		require.False(t, entry.DiscoveryDate.IsZero())
		require.True(t, entry.Updated().Equal(entry.Created().Add(time.Hour)))
		finding, err := entry.Finding()
		require.NoError(t, err)
		require.Contains(t, finding.Key, "CVE-2024-")
	})

	t.Run("rescorings are read for components, and those of none on their own", func(t *testing.T) {
		count := func(components []string) (n int, names map[string]struct{}) {
			names = map[string]struct{}{}
			require.NoError(t, source.rescorings(ctx, components, func(e *legacymodel.Entry) {
				n++
				names[e.ComponentName] = struct{}{}
			}))
			return n, names
		}
		global, names := count(nil)
		require.Equal(t, legacy.Count(t, `type = 'rescorings' AND component_name IS NULL`), global)
		require.Equal(t, map[string]struct{}{"": {}}, names)

		bound, names := count([]string{"example.org/c0", "example.org/c1"})
		require.Equal(t, legacy.Count(t, `type = 'rescorings' AND component_name IN ('example.org/c0', 'example.org/c1')`), bound)
		require.Positive(t, bound)
		require.NotContains(t, names, "")
		require.Equal(t, mix.Rescorings, legacy.Count(t, `type = 'rescorings'`))
	})
}
