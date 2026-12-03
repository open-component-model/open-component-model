package store_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// commitEvidence commits the report of a match scan by trivy without a task, with the
// report as its evidence.
func commitEvidence(t *testing.T, db *storetest.DB, artifactID int64, report *scan.Report) store.CommitScanResult {
	t.Helper()
	res, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{
		ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: report,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Evidence: store.ReportEvidence(report),
	})
	require.NoError(t, err)
	return res
}

// canonical is the report as the evidence of a scan holds it: in the form of the
// scanner contract, encoded as a scanner service of this module answers.
func canonical(t *testing.T, report *scan.Report) []byte {
	t.Helper()
	wire, err := service.ReportToWire(report)
	require.NoError(t, err)
	document, err := json.Marshal(wire, ocmruntime.JSONOptions)
	require.NoError(t, err)
	return document
}

// digestOf is the digest of the evidence a report is.
func digestOf(t *testing.T, report *scan.Report) string {
	t.Helper()
	sum := sha256.Sum256(canonical(t, report))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// evidenceOf reads the evidence of a scan as whoever sees every tenant: what is stored
// about it, and the document.
func evidenceOf(t *testing.T, db *storetest.DB, scanID int64) (*store.StoredEvidence, []byte) {
	t.Helper()
	evidence, err := db.Store.ScanEvidence(t.Context(), store.AllTenants(), scanID)
	require.NoError(t, err)
	var document bytes.Buffer
	require.NoError(t, db.Store.WriteEvidence(t.Context(), evidence, &document))
	return evidence, document.Bytes()
}

// scanEvidence returns what the row of a scan says about its evidence: the digest as it
// is shown, empty without, and the scan the evidence was delivered for, 0 without.
func scanEvidence(t *testing.T, db *storetest.DB, scanID int64) (digest string, of int64) {
	t.Helper()
	digest = storetest.Value[string](t, db, `SELECT COALESCE('sha256:' || encode(evidence_digest, 'hex'), '') FROM scans WHERE id = $1`, scanID)
	of = storetest.Value[int64](t, db, `SELECT COALESCE(evidence_scan_id, 0) FROM scans WHERE id = $1`, scanID)
	return digest, of
}

// stateEvidence returns the digest the scan state of an artifact names, empty without.
func stateEvidence(t *testing.T, db *storetest.DB, artifactID int64) string {
	t.Helper()
	return storetest.Value[string](t, db,
		`SELECT COALESCE('sha256:' || encode(last_evidence_digest, 'hex'), '') FROM artifact_scans WHERE artifact_id = $1 AND scanner = $2`, artifactID, trivy)
}

// withSBOMs gives the results of a report the documents, in their order.
func withSBOMs(report *scan.Report, documents ...string) *scan.Report {
	for i, document := range documents {
		report.Results[i].SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(document)}
	}
	return report
}

// rematched is the report a scanner gives when it is asked again later, with a newer
// database: other times, the same findings.
func rematched(report *scan.Report, later time.Duration) *scan.Report {
	again := *report
	again.DBUpdatedAt = report.DBUpdatedAt.Add(later)
	return &again
}

func Test_Integration_Evidence(t *testing.T) {
	t.Parallel()

	t.Run("a report that says something new is stored, one that says the same references it", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsert(t, db, usage("1.0.0", "img", 1))
		selected(t, db, "app", "", ref.ID)
		artifactID := *ref.ArtifactID

		first := reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5)))
		r1 := commitEvidence(t, db, artifactID, first)
		require.False(t, r1.Unchanged)
		assert.Equal(t, digestOf(t, first), r1.EvidenceDigest)
		assert.Equal(t, 1, r1.EvidenceStored)
		assert.Positive(t, r1.EvidenceBytes)
		assert.Equal(t, r1.EvidenceBytes, storetest.Value[int64](t, db, `SELECT sum(octet_length(content))::bigint FROM evidence`))
		digest, of := scanEvidence(t, db, r1.ScanID)
		assert.Equal(t, r1.EvidenceDigest, digest)
		assert.Equal(t, r1.ScanID, of, "the evidence is that of the scan itself")
		assert.Equal(t, r1.EvidenceDigest, stateEvidence(t, db, artifactID))
		assert.Equal(t, 1, eventKinds(t, db)[store.EventScanEvidence])
		assert.Equal(t, r1.EvidenceDigest, storetest.Value[string](t, db,
			`SELECT data->>'digest' FROM events WHERE kind = 'scan.evidence' AND scan_id = $1 AND artifact_id = $2 AND actor = 'scanner/trivy'`,
			r1.ScanID, artifactID))

		// The same findings from a newer database: other bytes, nothing new to keep.
		second := rematched(first, 6*time.Hour)
		require.NotEqual(t, digestOf(t, first), digestOf(t, second))
		evidenceBefore, eventsBefore := written(t, db, "evidence"), count(t, db, `SELECT count(*) FROM events`)
		r2 := commitEvidence(t, db, artifactID, second)
		require.True(t, r2.Unchanged)
		assert.Equal(t, r1.EvidenceDigest, r2.EvidenceDigest)
		assert.Zero(t, r2.EvidenceStored)
		assert.Zero(t, r2.EvidenceBytes)
		assert.Equal(t, evidenceBefore, written(t, db, "evidence"), "no row of the evidence was written")
		assert.Equal(t, eventsBefore, count(t, db, `SELECT count(*) FROM events`))
		digest, of = scanEvidence(t, db, r2.ScanID)
		assert.Equal(t, r1.EvidenceDigest, digest)
		assert.Equal(t, r1.ScanID, of, "the scan says whose evidence it references")
		assert.Equal(t, second.DBUpdatedAt, storetest.Value[time.Time](t, db, `SELECT db_updated_at FROM scans WHERE id = $1`, r2.ScanID).UTC(),
			"the database of the re-match is on its own row")

		evidence, document := evidenceOf(t, db, r2.ScanID)
		assert.Equal(t, r1.EvidenceDigest, evidence.Digest)
		assert.Equal(t, r1.ScanID, evidence.ScanID)
		assert.Equal(t, store.MediaTypeScanReport, evidence.MediaType)
		assert.EqualValues(t, len(document), evidence.Size)
		assert.Equal(t, string(canonical(t, first)), string(document), "what is read is what the first scan delivered")

		// Other findings: evidence of its own.
		third := reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8)))
		r3 := commitEvidence(t, db, artifactID, third)
		require.False(t, r3.Unchanged)
		assert.Equal(t, digestOf(t, third), r3.EvidenceDigest)
		assert.Equal(t, 1, r3.EvidenceStored)
		assert.Equal(t, r3.EvidenceDigest, stateEvidence(t, db, artifactID))
		r4 := commitEvidence(t, db, artifactID, rematched(third, time.Hour))
		require.True(t, r4.Unchanged)
		assert.Equal(t, r3.EvidenceDigest, r4.EvidenceDigest)
		_, of = scanEvidence(t, db, r4.ScanID)
		assert.Equal(t, r3.ScanID, of)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM evidence`))
		assert.Equal(t, 2, eventKinds(t, db)[store.EventScanEvidence])

		// The list of scans shows it for every scan. The list is ordered by when each
		// scan says it finished, the later one first and of two that finished at the
		// same instant the one with the higher id. These four were stamped by the
		// database one after the other, and its clock can step back in between: which
		// of them the list names first is not theirs to say, so each is found by its id.
		scans, _, err := db.Store.ListScans(ctx, store.ScanFilter{Visible: store.AllTenants()}, store.Page{})
		require.NoError(t, err)
		require.Len(t, scans, 4)
		assert.True(t, slices.IsSortedFunc(scans, func(a, b store.Scan) int {
			if c := b.FinishedAt.Compare(a.FinishedAt); c != 0 {
				return c
			}
			return int(b.ID - a.ID)
		}), "the list is not in the order of the finish times and ids: %+v", scans)
		listed := make(map[int64]store.Scan, len(scans))
		for _, s := range scans {
			listed[s.ID] = s
		}
		for _, want := range []struct {
			id     int64
			digest string
			of     int64
		}{{r4.ScanID, r3.EvidenceDigest, r3.ScanID}, {r3.ScanID, r3.EvidenceDigest, r3.ScanID}, {r2.ScanID, r1.EvidenceDigest, r1.ScanID}, {r1.ScanID, r1.EvidenceDigest, r1.ScanID}} {
			got, ok := listed[want.id]
			require.True(t, ok, "scan %d is not listed", want.id)
			assert.Equal(t, want.digest, got.EvidenceDigest)
			require.NotNil(t, got.EvidenceScanID)
			assert.Equal(t, want.of, *got.EvidenceScanID)
		}
	})

	t.Run("the same content is one document, whichever artifact it is about and however it arrived", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ids := make([]int64, 3)
		for n := range ids {
			ref := upsert(t, db, usage("1.0.0", "img-"+strconv.Itoa(n), n+1))
			ids[n] = *ref.ArtifactID
		}
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		r1 := commitEvidence(t, db, ids[0], report)
		r2 := commitEvidence(t, db, ids[1], report)
		// A scanner pushed it.
		r3, err := db.Store.CommitScan(ctx, store.CommitScanParams{
			ArtifactID: ids[2], Scanner: trivy, Kind: store.ScanKindPush, Report: report, Evidence: store.ReportEvidence(report),
		})
		require.NoError(t, err)
		assert.Equal(t, 1, r1.EvidenceStored)
		for _, r := range []store.CommitScanResult{r2, r3} {
			require.False(t, r.Unchanged, "the report is the first of its artifact")
			assert.Equal(t, r1.EvidenceDigest, r.EvidenceDigest)
			assert.Zero(t, r.EvidenceStored)
			assert.Zero(t, r.EvidenceBytes)
			digest, of := scanEvidence(t, db, r.ScanID)
			assert.Equal(t, r1.EvidenceDigest, digest)
			assert.Equal(t, r.ScanID, of)
		}
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM evidence`))
		assert.Equal(t, 3, eventKinds(t, db)[store.EventScanEvidence], "each scan has its entry in the history")
	})

	t.Run("the sbom documents of a report are documents of their own", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		first, second := artifact(t, db, 1), artifact(t, db, 2)
		const amd, arm = `{"bomFormat":"CycloneDX","components":[{"name":"openssl"}]}`, `{"bomFormat":"CycloneDX","components":[{"name":"zlib"}]}`
		report := withSBOMs(reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8)), result("linux/arm64", vuln("zlib", "CVE-2", 5))), amd, arm)
		report.Target = scan.TargetKindOCILayout
		r1 := commitEvidence(t, db, first, report)
		assert.Equal(t, 3, r1.EvidenceStored, "the report and its two sbom documents")
		assert.Equal(t, digestOf(t, report), r1.EvidenceDigest)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM evidence WHERE kind = 'report' AND cardinality(parts) = 2`))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM evidence WHERE kind = 'sbom' AND parts = '{}'`))
		assert.Equal(t, 2, count(t, db, `SELECT jsonb_array_length(data->'sboms') FROM events WHERE kind = 'scan.evidence'`))

		evidence, document := evidenceOf(t, db, r1.ScanID)
		assert.Equal(t, string(canonical(t, report)), string(document), "read as one document, with the sbom documents in place")
		sum := sha256.Sum256(document)
		assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), evidence.Digest)
		assert.EqualValues(t, len(document), evidence.Size)

		// Every stored document is the one its digest names. A report is stored with the
		// digests where its sbom documents stand.
		rows, err := db.Pool.Query(t.Context(), `SELECT digest, kind, size, content FROM evidence ORDER BY kind, digest`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var (
				digest, content []byte
				kind            string
				size            int64
			)
			require.NoError(t, rows.Scan(&digest, &kind, &size, &content))
			zr, err := gzip.NewReader(bytes.NewReader(content))
			require.NoError(t, err)
			stored, err := io.ReadAll(zr)
			require.NoError(t, err)
			if kind == store.EvidenceSBOM {
				sum := sha256.Sum256(stored)
				assert.Equal(t, sum[:], digest)
				assert.EqualValues(t, len(stored), size)
				assert.Contains(t, []string{amd, arm}, string(stored))
				continue
			}
			assert.NotContains(t, string(stored), "CycloneDX")
			for _, sbom := range []string{amd, arm} {
				sum := sha256.Sum256([]byte(sbom))
				assert.Contains(t, string(stored), `"document":"sha256:`+hex.EncodeToString(sum[:])+`"`)
			}
		}
		require.NoError(t, rows.Err())

		// Another report with one of the documents stores the report only.
		other := withSBOMs(reportOf(result("linux/amd64", vuln("openssl", "CVE-3", 7))), amd)
		r2 := commitEvidence(t, db, second, other)
		assert.Equal(t, 1, r2.EvidenceStored)
		assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM evidence`))
		_, document = evidenceOf(t, db, r2.ScanID)
		assert.Equal(t, string(canonical(t, other)), string(document))

		// What is kept for matching is not touched by any of it.
		assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM artifact_sboms`))
	})

	t.Run("a scan without a report has none, and a report is kept only when it is given as evidence", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		artifactID := artifact(t, db, 1)
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))

		// Committed without evidence, and then again with it: the report says the same,
		// and the scan that last changed something has none to reference.
		bare := commit(t, db, artifactID, trivy, report)
		assert.Empty(t, bare.EvidenceDigest)
		unchanged := commitEvidence(t, db, artifactID, rematched(report, time.Hour))
		require.True(t, unchanged.Unchanged)
		assert.Empty(t, unchanged.EvidenceDigest)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM evidence`))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM scans WHERE evidence_digest IS NOT NULL OR evidence_scan_id IS NOT NULL`))
		_, err := db.Store.ScanEvidence(ctx, store.AllTenants(), unchanged.ScanID)
		require.ErrorIs(t, err, store.ErrNotFound)

		changed := reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5)))
		kept := commitEvidence(t, db, artifactID, changed)
		require.Equal(t, digestOf(t, changed), kept.EvidenceDigest)

		// A scan that failed or was skipped has no evidence, and leaves what the state
		// of the artifact names.
		for _, status := range []string{store.ScanFailed, store.ScanSkipped} {
			id, err := db.Store.RecordScan(ctx, store.ScanRecord{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Status: status, Error: "no"})
			require.NoError(t, err)
			digest, of := scanEvidence(t, db, id)
			assert.Empty(t, digest)
			assert.Zero(t, of)
			_, err = db.Store.ScanEvidence(ctx, store.AllTenants(), id)
			require.ErrorIs(t, err, store.ErrNotFound)
		}
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM evidence`))
		assert.Equal(t, kept.EvidenceDigest, stateEvidence(t, db, artifactID))

		// The scan after a failure is compared with nothing: its report is evidence of its
		// own, which is the document that is stored when the scanner sent the same bytes.
		after := commitEvidence(t, db, artifactID, changed)
		require.False(t, after.Unchanged)
		assert.Equal(t, kept.EvidenceDigest, after.EvidenceDigest)
		assert.Zero(t, after.EvidenceStored)
		_, of := scanEvidence(t, db, after.ScanID)
		assert.Equal(t, after.ScanID, of)

		// A report without evidence that changes something: the state names none.
		commit(t, db, artifactID, trivy, report)
		assert.Empty(t, stateEvidence(t, db, artifactID))
	})

	t.Run("a report that does not keep the scanner contract is refused, and nothing of it is written", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		artifactID := artifact(t, db, 1)
		// A vulnerability without the version of its package can be stored as a
		// finding; the contract requires the version.
		report := reportOf(result("", scan.VulnerabilityFinding{PackageName: "openssl", CVE: "CVE-1", Severity: "HIGH"}))
		params := store.CommitScanParams{
			ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: report, Evidence: store.ReportEvidence(report),
		}
		for name, commitScan := range map[string]func() error{
			"on the store": func() error {
				_, err := db.Store.CommitScan(t.Context(), params)
				return err
			},
			"in a transaction, which stays usable": func() error {
				return db.Store.InTx(t.Context(), func(tx *store.Tx) error {
					_, err := tx.CommitScan(t.Context(), params)
					var refused *store.ReportError
					if !errors.As(err, &refused) {
						return errors.New("the report was not refused")
					}
					if _, err := tx.GetArtifact(t.Context(), digest(1)); err != nil {
						return err
					}
					return err
				})
			},
		} {
			err := commitScan()
			var refused *store.ReportError
			require.ErrorAs(t, err, &refused, name)
			require.ErrorContains(t, err, "package_version", name)
		}
		for _, table := range []string{"scans", "artifact_scans", "findings", "evidence"} {
			assert.Zero(t, count(t, db, `SELECT count(*) FROM `+table), table)
		}
		// Without evidence the store takes it.
		_, err := db.Store.CommitScan(t.Context(), store.CommitScanParams{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: report})
		require.NoError(t, err)
	})

	t.Run("it is read by who sees a usage of the artifact", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		ref := upsertIn(t, db, "team-a", usage("1.0.0", "img", 1))
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		r := commitEvidence(t, db, *ref.ArtifactID, report)

		for name, visible := range map[string]store.Tenants{
			"every tenant": store.AllTenants(), "the tenant of the usage": store.OnlyTenants("team-a"), "that and others": store.OnlyTenants("", "team-a"),
		} {
			evidence, err := db.Store.ScanEvidence(ctx, visible, r.ScanID)
			require.NoError(t, err, name)
			assert.Equal(t, r.EvidenceDigest, evidence.Digest, name)
		}
		for name, visible := range map[string]store.Tenants{
			"another tenant": store.OnlyTenants("team-b"), "the empty tenant": store.OnlyTenants(""), "nobody": {},
		} {
			_, err := db.Store.ScanEvidence(ctx, visible, r.ScanID)
			require.ErrorIs(t, err, store.ErrNotFound, name)
		}
		_, err := db.Store.ScanEvidence(ctx, store.AllTenants(), r.ScanID+1000)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("a commit that is taken back leaves no evidence", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		artifactID := artifact(t, db, 1)
		report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
		errTakenBack := errors.New("taken back")
		err := db.Store.InTx(t.Context(), func(tx *store.Tx) error {
			res, err := tx.CommitScan(t.Context(), store.CommitScanParams{
				ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: report, Evidence: store.ReportEvidence(report),
			})
			if err != nil {
				return err
			}
			if res.EvidenceStored != 1 {
				return errors.New("the evidence was not stored")
			}
			return errTakenBack
		})
		require.ErrorIs(t, err, errTakenBack)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM evidence`))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM scans`))
	})
}

// sweep runs the retention of evidence older than a day over all documents.
func sweep(t *testing.T, db *storetest.DB) store.EvidenceSweep {
	t.Helper()
	swept, err := db.Store.SweepEvidence(t.Context(), 24*time.Hour, 1000)
	require.NoError(t, err)
	require.True(t, swept.Complete)
	return swept
}

// aged makes every stored document older by two days.
func aged(t *testing.T, db *storetest.DB) {
	t.Helper()
	db.Exec(t, `UPDATE evidence SET created_at = created_at - interval '2 days'`)
}

// newMonthsDB returns a database with the built-in policy in force and partitions of the
// scan history from a month long ago to now, and a time in that month. The partitions
// are created first: no row is there yet that belongs into one of them.
func newMonthsDB(t *testing.T) (*storetest.DB, time.Time) {
	t.Helper()
	db := storetest.New(t)
	now := db.Now(t)
	require.NoError(t, db.Store.EnsurePartitions(t.Context()))
	// Months are counted from the first of this month: adding months to the 31st skips some.
	old := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 12, 0, 0, 0, time.UTC).AddDate(0, -5, 0)
	require.NoError(t, db.Store.EnsurePartitionsRange(t.Context(), store.TableScans, old, now))
	inForce(t, db, defaultPolicy(t))
	return db, old
}

// finished gives a report the time its scan finished.
func finished(report *scan.Report, at time.Time) *scan.Report {
	report.StartedAt, report.FinishedAt = at.Add(-time.Minute), at
	return report
}

// dropOldScans is the retention of the scan history: everything older than 90 days.
func dropOldScans(t *testing.T, db *storetest.DB) {
	t.Helper()
	dropped, err := db.Store.DropExpiredPartitions(t.Context(), store.TableScans, 90*24*time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, dropped)
}

func Test_Integration_EvidenceRetention(t *testing.T) {
	t.Parallel()

	t.Run("only what nothing references any more, and only when it is old", func(t *testing.T) {
		t.Parallel()
		db, old := newMonthsDB(t)
		ctx := t.Context()
		first, second := artifact(t, db, 1), artifact(t, db, 2)

		// The first artifact: a report long ago, a re-match that said the same, and a
		// report this month that says something else. The second: one report long ago,
		// which is still what is known about it.
		superseded := finished(reportOf(result("", vuln("openssl", "CVE-1", 9.8))), old)
		s0 := commitEvidence(t, db, first, superseded)
		s1 := commitEvidence(t, db, first, finished(rematched(superseded, time.Hour), old.Add(time.Hour)))
		require.True(t, s1.Unchanged)
		current := commitEvidence(t, db, first, reportOf(result("", vuln("openssl", "CVE-1", 9.8), vuln("zlib", "CVE-2", 5))))
		standing := commitEvidence(t, db, second, finished(reportOf(result("", vuln("busybox", "CVE-3", 7))), old))
		require.Equal(t, 3, count(t, db, `SELECT count(*) FROM evidence`))
		require.Equal(t, 3, count(t, db, `SELECT count(*) FROM scans WHERE finished_at < now() - interval '90 days'`))

		// Without a retention nothing is removed, whatever there is.
		for _, retention := range []time.Duration{0, -time.Hour} {
			swept, err := db.Store.SweepEvidence(ctx, retention, 1000)
			require.NoError(t, err)
			assert.Zero(t, swept)
		}
		// Everything is referenced by a scan.
		aged(t, db)
		assert.Equal(t, store.EvidenceSweep{Examined: 3, Complete: true}, sweep(t, db))

		// The retention of the scan history takes the scans of long ago.
		db.Exec(t, `UPDATE evidence SET created_at = now()`)
		dropOldScans(t, db)
		require.Equal(t, 1, count(t, db, `SELECT count(*) FROM scans`))
		// What they delivered is not old enough yet.
		assert.Equal(t, store.EvidenceSweep{Examined: 3, Complete: true}, sweep(t, db))

		aged(t, db)
		size := storetest.Value[int64](t, db, `SELECT octet_length(content) FROM evidence WHERE 'sha256:' || encode(digest, 'hex') = $1`, s0.EvidenceDigest)
		assert.Equal(t, store.EvidenceSweep{Examined: 3, Removed: 1, Bytes: size, Complete: true}, sweep(t, db))
		assert.ElementsMatch(t, []string{current.EvidenceDigest, standing.EvidenceDigest}, evidenceDigests(t, db),
			"kept: what a retained scan references, and what is still the last report of an artifact whose scans are gone")
		assert.Equal(t, store.EvidenceSweep{Examined: 2, Complete: true}, sweep(t, db))

		// What is kept can be read.
		_, document := evidenceOf(t, db, current.ScanID)
		assert.NotEmpty(t, document)
		// A re-match of the second artifact references what is kept for it.
		again := commitEvidence(t, db, second, rematched(finished(reportOf(result("", vuln("busybox", "CVE-3", 7))), old), time.Hour))
		require.True(t, again.Unchanged)
		assert.Equal(t, standing.EvidenceDigest, again.EvidenceDigest)
		evidence, _ := evidenceOf(t, db, again.ScanID)
		assert.Equal(t, standing.ScanID, evidence.ScanID, "the scan it was delivered for is gone from the history; its id is still named")
	})

	t.Run("an sbom document goes a walk after the last report that carried it", func(t *testing.T) {
		t.Parallel()
		db, old := newMonthsDB(t)
		first, second := artifact(t, db, 1), artifact(t, db, 2)
		const shared, own = `{"bomFormat":"CycloneDX","components":[{"name":"openssl"}]}`, `{"bomFormat":"CycloneDX","components":[{"name":"zlib"}]}`

		gone := withSBOMs(finished(reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8)), result("linux/arm64")), old), shared, own)
		commitEvidence(t, db, first, gone)
		commitEvidence(t, db, first, reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 5)), result("linux/arm64")))
		staying := commitEvidence(t, db, second, withSBOMs(reportOf(result("linux/amd64", vuln("openssl", "CVE-1", 9.8))), shared))
		require.Equal(t, 5, count(t, db, `SELECT count(*) FROM evidence`))
		dropOldScans(t, db)
		aged(t, db)

		swept := sweep(t, db)
		assert.Equal(t, 5, swept.Examined)
		assert.Equal(t, 1, swept.Removed, "the report")
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM evidence WHERE kind = 'sbom'`))
		swept = sweep(t, db)
		assert.Equal(t, 1, swept.Removed, "the sbom document only it carried")
		assert.Zero(t, sweep(t, db).Removed)
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM evidence WHERE kind = 'report'`))
		sum := sha256.Sum256([]byte(shared))
		assert.Equal(t, hex.EncodeToString(sum[:]), storetest.Value[string](t, db, `SELECT encode(digest, 'hex') FROM evidence WHERE kind = 'sbom'`))
		_, document := evidenceOf(t, db, staying.ScanID)
		assert.Contains(t, string(document), shared)
	})

	t.Run("a call looks at so many documents and the next continues behind them", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		const documents = 5
		for n := range documents {
			commitEvidence(t, db, artifact(t, db, n+1), reportOf(result("", vuln("openssl", "CVE-"+strconv.Itoa(n), 9.8))))
		}
		aged(t, db)
		walk := func(limit int) store.EvidenceSweep {
			swept, err := db.Store.SweepEvidence(ctx, 24*time.Hour, limit)
			require.NoError(t, err)
			return swept
		}
		// Everything is referenced: a walk reads and removes nothing.
		assert.Equal(t, store.EvidenceSweep{Examined: 2}, walk(2))
		assert.Equal(t, store.EvidenceSweep{Examined: 2}, walk(2))
		assert.Equal(t, store.EvidenceSweep{Examined: 1, Complete: true}, walk(2))
		assert.Equal(t, store.EvidenceSweep{Examined: 2}, walk(2), "the next walk starts at the first document")
		assert.Equal(t, store.EvidenceSweep{Examined: 3, Complete: true}, walk(4))
		assert.Zero(t, walk(0))

		// Nothing references the documents any more: each call removes those it looks at.
		db.Exec(t, `UPDATE scans SET evidence_digest = NULL, evidence_scan_id = NULL`)
		db.Exec(t, `UPDATE artifact_scans SET last_evidence_digest = NULL`)
		assert.Equal(t, 2, walk(2).Removed)
		assert.Equal(t, 2, walk(2).Removed)
		last := walk(2)
		assert.Equal(t, store.EvidenceSweep{Examined: 1, Removed: 1, Bytes: last.Bytes, Complete: true}, last)
		assert.Positive(t, last.Bytes)
		assert.Equal(t, store.EvidenceSweep{Complete: true}, walk(2))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM evidence`))
	})

	t.Run("while another process is at maintenance the call does nothing", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx := t.Context()
		commitEvidence(t, db, artifact(t, db, 1), reportOf(result("", vuln("openssl", "CVE-1", 9.8))))
		db.Exec(t, `UPDATE scans SET evidence_digest = NULL, evidence_scan_id = NULL`)
		db.Exec(t, `UPDATE artifact_scans SET last_evidence_digest = NULL`)
		aged(t, db)

		tx, err := db.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7306003)`)
		require.NoError(t, err)
		swept, err := db.Store.SweepEvidence(ctx, 24*time.Hour, 1000)
		require.NoError(t, err)
		assert.Zero(t, swept)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM evidence`))

		require.NoError(t, tx.Rollback(ctx))
		assert.Equal(t, 1, sweep(t, db).Removed)
	})
}

// evidenceDigests returns the digests of the stored reports as they are shown.
func evidenceDigests(t *testing.T, db *storetest.DB) []string {
	t.Helper()
	rows, err := db.Pool.Query(t.Context(), `SELECT 'sha256:' || encode(digest, 'hex') FROM evidence WHERE kind = 'report'`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var digest string
		require.NoError(t, rows.Scan(&digest))
		out = append(out, digest)
	}
	require.NoError(t, rows.Err())
	return out
}

// Evidence that nothing references is removed by the retention, and the same document
// can be delivered again at that very moment. Whichever comes first, a scan never
// references a document that is not stored.
func Test_Integration_EvidenceIsDeliveredWhileItIsRemoved(t *testing.T) {
	t.Parallel()
	report := reportOf(result("", vuln("openssl", "CVE-1", 9.8)))
	// orphan stores the evidence of the report and takes every reference to it away.
	orphan := func(t *testing.T, db *storetest.DB) {
		t.Helper()
		commitEvidence(t, db, artifact(t, db, 1), report)
		db.Exec(t, `UPDATE scans SET evidence_digest = NULL, evidence_scan_id = NULL`)
		db.Exec(t, `UPDATE artifact_scans SET last_evidence_digest = NULL`)
		aged(t, db)
	}
	params := func(artifactID int64) store.CommitScanParams {
		return store.CommitScanParams{ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: report, Evidence: store.ReportEvidence(report)}
	}

	t.Run("a commit that references it comes first: it stays", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		orphan(t, db)
		second := artifact(t, db, 2)

		written, release, done := make(chan store.CommitScanResult, 1), make(chan struct{}), make(chan error, 1)
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		go func() {
			done <- db.Store.InTx(ctx, func(tx *store.Tx) error {
				res, err := tx.CommitScan(ctx, params(second))
				if err != nil {
					return err
				}
				written <- res
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
		var res store.CommitScanResult
		select {
		case res = <-written:
		case err := <-done:
			require.FailNow(t, "the report was not written", "%v", err)
		}
		assert.Zero(t, res.EvidenceStored, "the document is stored")

		// The reference is not committed, so the retention does not see it: the lock
		// the commit holds on the document is what keeps it.
		assert.Equal(t, store.EvidenceSweep{Examined: 1, Complete: true}, sweep(t, db))
		close(release)
		require.NoError(t, <-done)
		assert.Equal(t, store.EvidenceSweep{Examined: 1, Complete: true}, sweep(t, db))
		evidence, _ := evidenceOf(t, db, res.ScanID)
		assert.Equal(t, res.EvidenceDigest, evidence.Digest)
	})

	t.Run("the retention comes first: the commit waits and stores it again", func(t *testing.T) {
		t.Parallel()
		db := newTriageDB(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		orphan(t, db)
		second := artifact(t, db, 2)

		// What the retention does, held open between its two statements.
		tx, err := db.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT 1 FROM evidence FOR UPDATE`)
		require.NoError(t, err)

		type outcome struct {
			res store.CommitScanResult
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			res, err := db.Store.CommitScan(ctx, params(second))
			done <- outcome{res, err}
		}()
		require.NoError(t, waitBlocked(ctx, db, 1))
		select {
		case got := <-done:
			require.FailNow(t, "the commit did not wait", "%v", got.err)
		default:
		}
		_, err = tx.Exec(ctx, `DELETE FROM evidence`)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))

		got := <-done
		require.NoError(t, got.err)
		assert.Equal(t, 1, got.res.EvidenceStored, "the document was gone and is stored again")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM evidence`))
		evidence, document := evidenceOf(t, db, got.res.ScanID)
		assert.Equal(t, digestOf(t, report), evidence.Digest)
		assert.Equal(t, string(canonical(t, report)), string(document))
	})
}
