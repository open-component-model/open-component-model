package store_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// dataByFinding returns the data of the findings of a list, by finding.
func dataByFinding(list []store.Assessment) map[int64]string {
	out := make(map[int64]string, len(list))
	for i := range list {
		out[list[i].Finding.ID] = string(list[i].Finding.Data)
	}
	return out
}

// readSingly returns the data of the open findings of a usage as the single read of
// each finding gives it, which fetches the advisory with the finding and knows no cache.
func readSingly(t *testing.T, db *storetest.DB, resourceID int64) map[int64]string {
	t.Helper()
	rows, err := db.Pool.Query(t.Context(), `SELECT finding_id FROM assessments WHERE resource_id = $1 AND state = 'open'`, resourceID)
	require.NoError(t, err)
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	out := make(map[int64]string, len(ids))
	for _, id := range ids {
		finding, err := db.Store.GetFinding(t.Context(), id)
		require.NoError(t, err)
		out[id] = string(finding.Data)
	}
	return out
}

// The lists of assessments read the advisories of a page through the cache of the
// store. Whatever the cache holds, a list gives the data of every finding as its source
// reported it.
func Test_Integration_AdvisoryCache(t *testing.T) {
	t.Parallel()
	db := newTriageDB(t)
	ctx := t.Context()
	ref := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
	const advisories = 12
	findings := make([]scan.VulnerabilityFinding, 0, advisories+1)
	for i := range advisories {
		finding := vuln("pkg-"+strconv.Itoa(i), "CVE-"+strconv.Itoa(i), 7.5)
		finding.Summary = "what CVE-" + strconv.Itoa(i) + " is about"
		findings = append(findings, finding)
	}
	// Two findings of one advisory: the same vulnerability in two packages.
	second := vuln("other", "CVE-0", 7.5)
	second.Summary = findings[0].Summary
	findings = append(findings, second)
	commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", findings...)))
	require.Equal(t, advisories, count(t, db, `SELECT count(*) FROM advisories`))

	filter := store.AssessmentFilter{Visible: store.AllTenants(), ResourceIDs: []int64{ref.ID}}
	list := func(t *testing.T, q interface {
		ListAssessments(ctx context.Context, f store.AssessmentFilter, page store.Page) ([]store.Assessment, string, error)
	},
	) map[int64]string {
		t.Helper()
		got, next, err := q.ListAssessments(ctx, filter, store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		require.Empty(t, next)
		return dataByFinding(got)
	}
	want := readSingly(t, db, ref.ID)
	require.Len(t, want, advisories+1)

	t.Run("a cold cache is filled by the first list and answers the second", func(t *testing.T) {
		db.Store.LimitAdvisoryCache(store.AdvisoryCacheEntries, store.AdvisoryCacheBytes)
		entries, _ := db.Store.AdvisoryCacheSize()
		require.Zero(t, entries)
		assert.Equal(t, want, list(t, db.Store))
		entries, bytes := db.Store.AdvisoryCacheSize()
		assert.Equal(t, advisories, entries, "every advisory once, however many findings reference it")
		assert.Positive(t, bytes)
		assert.Equal(t, want, list(t, db.Store))
		again, _ := db.Store.AdvisoryCacheSize()
		assert.Equal(t, advisories, again)
	})

	t.Run("a cache that is too small holds what fits and the list is right all the same", func(t *testing.T) {
		for name, bounds := range map[string]struct {
			entries int
			bytes   int64
		}{
			"three advisories": {3, 1 << 20}, "the bytes of about two": {1000, 400}, "nothing": {0, 0},
		} {
			db.Store.LimitAdvisoryCache(bounds.entries, bounds.bytes)
			for range 3 {
				assert.Equal(t, want, list(t, db.Store), name)
				entries, bytes := db.Store.AdvisoryCacheSize()
				assert.LessOrEqual(t, entries, bounds.entries, name)
				assert.LessOrEqual(t, bytes, bounds.bytes, name)
			}
		}
		db.Store.LimitAdvisoryCache(3, 1<<20)
		list(t, db.Store)
		entries, _ := db.Store.AdvisoryCacheSize()
		assert.Equal(t, 3, entries, "full")
	})

	t.Run("a list as of an instant and a list in a snapshot read through it too", func(t *testing.T) {
		db.Store.LimitAdvisoryCache(store.AdvisoryCacheEntries, store.AdvisoryCacheBytes)
		then, _, err := db.Store.ListAssessmentsAsOf(ctx, filter, db.Now(t).Add(time.Hour), store.Page{Size: store.MaxPageSize})
		require.NoError(t, err)
		assert.Equal(t, want, dataByFinding(then))
		entries, _ := db.Store.AdvisoryCacheSize()
		assert.Equal(t, advisories, entries)

		db.Store.LimitAdvisoryCache(store.AdvisoryCacheEntries, store.AdvisoryCacheBytes)
		require.NoError(t, db.Store.Snapshot(ctx, func(tx *store.Tx) error {
			assert.Equal(t, want, list(t, tx))
			return nil
		}))
		entries, _ = db.Store.AdvisoryCacheSize()
		assert.Equal(t, advisories, entries, "a transaction that only reads sees committed rows only")
	})

	t.Run("a transaction that writes reads its advisories from the database and leaves the cache alone", func(t *testing.T) {
		db.Store.LimitAdvisoryCache(store.AdvisoryCacheEntries, store.AdvisoryCacheBytes)
		undone := errors.New("the transaction is rolled back")
		upload := store.FindingUpload{
			ArtifactID: *ref.ArtifactID, Datasource: "bdba", Type: scan.FindingTypeVulnerability,
			Data: map[string]any{"package_name": "busybox", "package_version": "1.0.0", "cve": "CVE-900", "cvss_v3_score": 9.1, "severity": "CRITICAL", "summary": "never committed"},
		}
		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			if _, _, err := tx.UpsertFindings(ctx, []store.FindingUpload{upload}, store.UpsertFindingsOptions{}); err != nil {
				return err
			}
			// The list sees the finding of the transaction with its advisory, which no
			// other transaction can see.
			inside := list(t, tx)
			assert.Len(t, inside, len(want)+1)
			uncommitted := 0
			for id, data := range inside {
				if _, known := want[id]; known {
					assert.Equal(t, want[id], data)
					continue
				}
				uncommitted++
				assert.Contains(t, data, `"never committed"`)
				assert.Contains(t, data, `"busybox"`)
			}
			assert.Equal(t, 1, uncommitted)
			return undone
		})
		require.ErrorIs(t, err, undone)
		entries, _ := db.Store.AdvisoryCacheSize()
		assert.Zero(t, entries, "neither the advisory that was rolled back nor any other was put into the cache")
		assert.Equal(t, want, list(t, db.Store), "and the list is what it was")
		assert.Equal(t, advisories, count(t, db, `SELECT count(*) FROM advisories`))
	})

	t.Run("a finding that names another advisory reads as that one at once", func(t *testing.T) {
		db.Store.LimitAdvisoryCache(store.AdvisoryCacheEntries, store.AdvisoryCacheBytes)
		require.Equal(t, want, list(t, db.Store))
		changed := append([]scan.VulnerabilityFinding{}, findings...)
		changed[3].Summary = "what the source says about CVE-3 now"
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", changed...)))
		now := list(t, db.Store)
		assert.Equal(t, readSingly(t, db, ref.ID), now)
		differing := 0
		for id, data := range now {
			if data != want[id] {
				differing++
				assert.Contains(t, data, "what the source says about CVE-3 now")
			}
		}
		assert.Equal(t, 1, differing)
		entries, _ := db.Store.AdvisoryCacheSize()
		assert.Equal(t, advisories+1, entries, "the advisory it named before is still a row, and still held")
		commit(t, db, *ref.ArtifactID, trivy, reportOf(result("", findings...)))
		assert.Equal(t, want, list(t, db.Store))
	})

	t.Run("readers at the same time, on a cache that keeps dropping", func(t *testing.T) {
		db.Store.LimitAdvisoryCache(4, 1<<20)
		const readers, rounds = 8, 20
		var wg sync.WaitGroup
		failed := make(chan error, readers)
		for range readers {
			wg.Go(func() {
				for range rounds {
					got, _, err := db.Store.ListAssessments(ctx, filter, store.Page{Size: store.MaxPageSize})
					if err == nil && !assert.ObjectsAreEqual(want, dataByFinding(got)) {
						err = errors.New("a list read the data of a finding as something else than its source reported")
					}
					if err != nil {
						failed <- err
						return
					}
				}
			})
		}
		wg.Wait()
		close(failed)
		for err := range failed {
			require.NoError(t, err)
		}
		entries, _ := db.Store.AdvisoryCacheSize()
		assert.LessOrEqual(t, entries, 4)
	})
}
