package odg_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// apiCanonical is a report as the evidence of a scan holds it: in the form of the
// scanner contract, encoded as a scanner service of this module answers.
func apiCanonical(t *testing.T, report *scan.Report) []byte {
	t.Helper()
	wire, err := scanservice.ReportToWire(report)
	require.NoError(t, err)
	document, err := json.Marshal(wire, ocmruntime.JSONOptions)
	require.NoError(t, err)
	return document
}

// apiScan returns the scan with an id as the list of scans shows it to a principal.
func (e *apiEnv) apiScan(principal string, id int64) odgv2.Scan {
	e.t.Helper()
	listed := e.do(principal, http.MethodGet, "/api/v2/scans?page_size=500", "")
	require.Equal(e.t, http.StatusOK, listed.Status, "%s", listed.Body)
	for _, listed := range apiDecoded[odgv2.ScanList](e.t, listed.Body).Scans {
		if listed.ID == id {
			return listed
		}
	}
	require.FailNow(e.t, "the scan is not listed", "scan %d", id)
	return odgv2.Scan{}
}

// Test_Integration_APIEvidence pins what the API says about the evidence of scans: the
// list of scans names it, the document that is read is the one the digest names, and it
// is what the scanner delivered, whichever way it arrived.
func Test_Integration_APIEvidence(t *testing.T) {
	w := startAPIWorld(t)
	ctx := t.Context()
	evidencePath := func(id int64) string { return fmt.Sprintf("/api/v2/scans/%d/evidence", id) }
	// read reads the evidence of a scan and checks that the document, its digest in the
	// headers and the digest the list of scans shows agree.
	read := func(principal string, id int64) []byte {
		t.Helper()
		answer := w.do(principal, http.MethodGet, evidencePath(id), "")
		require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
		assert.Equal(t, "application/json", answer.Header.Get("Content-Type"))
		assert.Equal(t, "nosniff", answer.Header.Get("X-Content-Type-Options"))
		assert.Equal(t, strconv.Itoa(len(answer.Body)), answer.Header.Get("Content-Length"))
		sum := sha256.Sum256(answer.Body)
		assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":", answer.Header.Get("Repr-Digest"))
		assert.Equal(t, `"sha256:`+hex.EncodeToString(sum[:])+`"`, answer.Header.Get("ETag"))
		listed := w.apiScan(principal, id)
		require.NotNil(t, listed.EvidenceDigest)
		assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), *listed.EvidenceDigest, "the digest the list shows is that of the document")
		return answer.Body
	}

	t.Run("the document is what the scanner delivered, with its SBOM documents", func(t *testing.T) {
		document := read("reader-a", w.scanA)
		assert.Equal(t, string(apiCanonical(t, w.reportA)), string(document))
		assert.Contains(t, string(document), apiSBOM)
		listed := w.apiScan("reader-a", w.scanA)
		require.NotNil(t, listed.EvidenceScanID)
		assert.Equal(t, w.scanA, *listed.EvidenceScanID)

		// The generated client gets the same bytes.
		answer, err := w.admin.GetScanEvidenceWithResponse(ctx, w.scanA)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, answer.StatusCode())
		assert.Equal(t, string(document), string(answer.Body))
		require.NotNil(t, answer.JSON200)
		assert.JSONEq(t, string(document), string(*answer.JSON200))
	})

	t.Run("a scan whose report says the same is answered with the evidence of the scan before it", func(t *testing.T) {
		again := w.critical()
		rematch := w.commit("trivy", 1, store.ScanKindMatch, again)
		require.True(t, rematch.Unchanged)
		listed := w.apiScan("reader-a", rematch.ScanID)
		require.NotNil(t, listed.EvidenceScanID)
		assert.Equal(t, w.scanA, *listed.EvidenceScanID, "the scan names the one whose evidence it references")
		assert.Equal(t, string(apiCanonical(t, w.reportA)), string(read("reader-a", rematch.ScanID)))
		assert.NotEqual(t, string(apiCanonical(t, w.reportA)), string(apiCanonical(t, again)), "the report of the re-match has other times")
	})

	t.Run("a pushed report is evidence, and the same report has the same digest however it arrived", func(t *testing.T) {
		// A scanner is asked about the first artifact and finds something else than
		// before. The same report is pushed for the second artifact, written down as
		// another scanner would: other white space, another order of the members.
		report := w.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability("CVE-2024-7777", 7.5)}})
		asked := w.commit("trivy", 1, store.ScanKindContent, report)
		require.False(t, asked.Unchanged)
		require.NotEmpty(t, asked.EvidenceDigest)

		var wire servicev1.ScanReport
		require.NoError(t, json.Unmarshal(apiCanonical(t, report), &wire))
		require.Len(t, wire.Results, 1)
		require.Len(t, wire.Results[0].Findings, 1)
		require.NotNil(t, wire.DBUpdatedAt)
		finding := wire.Results[0].Findings[0]
		pushed := fmt.Sprintf(`{
			"report": {
				"finished_at": %q, "started_at": %q, "db_updated_at": %q, "scanner_version": %q,
				"results": [ { "sbom": { "document": %s, "format": "cyclonedx" }, "findings": [ { "data": %s, "type": %q } ] } ],
				"target": %q
			},
			"digest": %q, "scanner": "trivy"
		}`, wire.FinishedAt.Format(time.RFC3339Nano), wire.StartedAt.Format(time.RFC3339Nano), wire.DBUpdatedAt.Format(time.RFC3339Nano),
			wire.ScannerVersion, apiSBOM, finding.Data, finding.Type, wire.Target, apiDigest(2))
		accepted := w.do("scanner", http.MethodPost, "/api/v2/scan-reports", pushed)
		require.Equal(t, http.StatusAccepted, accepted.Status, "%s", accepted.Body)

		scans, err := w.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Digest: new(apiDigest(2))})
		require.NoError(t, err)
		require.NotNil(t, scans.JSON200)
		var push *odgv2.Scan
		for i := range scans.JSON200.Scans {
			if scans.JSON200.Scans[i].Kind == odgv2.ScanKindPush {
				push = &scans.JSON200.Scans[i]
			}
		}
		require.NotNil(t, push, "the pushed report is a scan")
		require.NotNil(t, push.EvidenceDigest)
		assert.Equal(t, asked.EvidenceDigest, *push.EvidenceDigest, "asked for about one artifact, pushed for another: one document")
		require.NotNil(t, push.EvidenceScanID)
		assert.Equal(t, push.ID, *push.EvidenceScanID)
		assert.Equal(t, string(apiCanonical(t, report)), string(read("", push.ID)))
		assert.Equal(t, 3, storetest.Value[int](t, w.db, `SELECT count(*) FROM evidence WHERE kind = 'report'`),
			"the first reports of the two artifacts, and the one both have now")
	})

	t.Run("who sees no usage of the artifact, and a scan without evidence", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, w.do("reader-a", http.MethodGet, evidencePath(w.scanB), "").Status)
		assert.Equal(t, http.StatusOK, w.do("", http.MethodGet, evidencePath(w.scanB), "").Status)
		// A reader of another tenant does not learn the digest either.
		for _, listed := range apiDecoded[odgv2.ScanList](t, w.do("reader-a", http.MethodGet, "/api/v2/scans", "").Body).Scans {
			assert.Equal(t, apiDigest(1), listed.Digest)
		}
		// A scanner may push and list scanners, and reads no evidence.
		assert.Equal(t, http.StatusForbidden, w.do("scanner", http.MethodGet, evidencePath(w.scanA), "").Status)

		stored, err := w.store.GetArtifact(ctx, apiDigest(1))
		require.NoError(t, err)
		failed, err := w.store.RecordScan(ctx, store.ScanRecord{
			ArtifactID: stored.ID, Scanner: "trivy", Kind: store.ScanKindMatch, Status: store.ScanFailed, Error: "the scanner said no",
		})
		require.NoError(t, err)
		listed := w.apiScan("", failed)
		assert.Nil(t, listed.EvidenceDigest)
		assert.Nil(t, listed.EvidenceScanID)
		missing := w.do("", http.MethodGet, evidencePath(failed), "")
		assert.Equal(t, http.StatusNotFound, missing.Status)
		assert.Equal(t, odgv2.ErrorCodeNotFound, missing.code(t))
		assert.Empty(t, missing.Header.Get("Repr-Digest"))
	})

	t.Run("the history says which scan has which evidence", func(t *testing.T) {
		events, err := w.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventScanEvidence}})
		require.NoError(t, err)
		require.NotNil(t, events.JSON200)
		byScan := map[int64]string{}
		for _, event := range events.JSON200.Events {
			var data struct {
				ScanID int64  `json:"scan_id"`
				Digest string `json:"digest"`
			}
			require.NoError(t, json.Unmarshal(event.Data, &data))
			byScan[data.ScanID] = data.Digest
			assert.NotEmpty(t, event.Digest, "the event names the artifact")
		}
		first := w.apiScan("", w.scanA)
		require.NotNil(t, first.EvidenceDigest)
		assert.Equal(t, *first.EvidenceDigest, byScan[w.scanA])
		assert.Contains(t, byScan, w.scanB)
	})
}
