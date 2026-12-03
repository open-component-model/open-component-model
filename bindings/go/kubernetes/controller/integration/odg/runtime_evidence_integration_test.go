package odg_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// rtAnswering is a stub scanner that remembers what it answered.
type rtAnswering struct {
	*rtStub

	mu      sync.Mutex
	answers []*scan.Report
}

func (s *rtAnswering) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	report, err := s.rtStub.Scan(ctx, req)
	if err == nil {
		s.mu.Lock()
		s.answers = append(s.answers, report)
		s.mu.Unlock()
	}
	return report, err
}

// answered returns the reports the scanner answered so far, in their order.
func (s *rtAnswering) answered() []*scan.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.answers)
}

// Test_Integration_Evidence follows what a scanner delivers through the running service:
// the dispatcher asks the scanner service, commits its report, and the report can be
// read back through /api/v2 as the evidence of the scan, equal to what the scanner
// answered. A re-match that finds the same keeps nothing new and references it; one that
// finds something else has evidence of its own; and the retention removes evidence
// nothing references, and no other.
func Test_Integration_Evidence(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	reference, index := rtPushImage(t, registry, "images/app", "1.0.0",
		rtPlatformImage{os: "linux", architecture: "amd64"}, rtPlatformImage{os: "linux", architecture: "arm64"})
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").image("img", reference, index)
	published.publish()
	digest := published.digestOf("img")

	reported := []string{rtCVE}
	stub := &rtStub{
		capabilities: scan.Capabilities{
			Name: "trivy", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			DBUpdatedAt: time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC),
		},
		inventory: true,
		platforms: []string{rtAMD64, rtARM64},
	}
	stub.findings = func(scan.Request, string) []scan.VulnerabilityFinding {
		var findings []scan.VulnerabilityFinding
		for _, id := range reported {
			findings = append(findings, rtCritical(id))
		}
		return findings
	}
	trivy := &rtAnswering{rtStub: stub}
	stub.URL = rtServeScanner(t, trivy)

	env := &apiEnv{t: t, db: db, store: db.Store, principals: map[string]auth.Principal{}}
	entries := serviceEntries(t, db.Config, "api", "scheduler", "dispatcher")
	for _, configured := range entries {
		if configured["type"] == "odg.config.ocm.software/v1alpha1" {
			// Evidence that nothing references is removed once it is an hour old.
			configured["retention"] = entry{"evidence": "1h"}
		}
	}
	entries = append(entries, rtScanEntry(nil, rtScannerEntry("trivy", stub.URL, nil)), rtPlainHTTPEntry(registry.address))
	env.service = startService(t, append(rtComponents(rtQuickScheduler, rtQuickDispatcher), env.principalsComponent()), configFile(t, entries...))
	env.service.waitReady()
	env.admin = env.client("")
	env.as("reader-a", "reader:team-a")
	env.as("reader-b", "reader:team-b")

	spec, err := json.Marshal(rtPolicySpec(registry.specification(), rtAppComponent, nil), ocmruntime.JSONOptions)
	require.NoError(t, err)
	put := env.do("", http.MethodPut, "/api/v2/scan-policies/team-a.app", `{"tenant":"team-a","spec":`+string(spec)+`}`)
	require.Equal(t, http.StatusOK, put.Status, "%s", put.Body)

	// scans waits for so many succeeded scans of the image and returns them, the first
	// one first.
	scans := func(t *testing.T, want int) []odgv2.Scan {
		t.Helper()
		var listed []odgv2.Scan
		eventually(t, func(c *assert.CollectT) {
			answer := env.do("reader-a", http.MethodGet, "/api/v2/scans?digest="+digest, "")
			require.Equal(c, http.StatusOK, answer.Status, "%s", answer.Body)
			var list odgv2.ScanList
			require.NoError(c, json.Unmarshal(answer.Body, &list))
			listed = list.Scans
			require.Len(c, listed, want)
		}, "the image was not scanned")
		rtQueueIsEmpty(t, db)
		slices.SortFunc(listed, func(a, b odgv2.Scan) int { return int(a.ID - b.ID) })
		for _, listed := range listed {
			require.Equal(t, odgv2.ScanStatusSucceeded, listed.Status)
		}
		return listed
	}
	// evidence reads the evidence of a scan and checks it against its digest.
	evidence := func(t *testing.T, listed odgv2.Scan) []byte {
		t.Helper()
		answer := env.do("reader-a", http.MethodGet, fmt.Sprintf("/api/v2/scans/%d/evidence", listed.ID), "")
		require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
		sum := sha256.Sum256(answer.Body)
		require.NotNil(t, listed.EvidenceDigest)
		assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), *listed.EvidenceDigest)
		assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":", answer.Header.Get("Repr-Digest"))
		return answer.Body
	}
	documents := func(t *testing.T) int {
		t.Helper()
		return rtCount(t, db, `SELECT count(*) FROM evidence`)
	}

	var first odgv2.Scan
	t.Run("what the scanner answered is the evidence of the scan", func(t *testing.T) {
		listed := scans(t, 1)
		first = listed[0]
		require.Equal(t, odgv2.ScanKindContent, first.Kind)
		answers := trivy.answered()
		require.Len(t, answers, 1)
		require.Len(t, answers[0].Results, 2)
		require.NotNil(t, answers[0].Results[0].SBOM)

		document := evidence(t, first)
		assert.Equal(t, string(apiCanonical(t, answers[0])), string(document), "the report as the scanner service answered it")
		for i := range answers[0].Results {
			assert.Contains(t, string(document), string(answers[0].Results[i].SBOM.Document), "with the SBOM of every platform")
		}
		require.NotNil(t, first.EvidenceScanID)
		assert.Equal(t, first.ID, *first.EvidenceScanID)
		assert.Equal(t, 3, documents(t), "the report and the SBOM documents of the two platforms")

		// Another tenant, which does not use the artifact, is not given it.
		assert.Equal(t, http.StatusNotFound, env.do("reader-b", http.MethodGet, fmt.Sprintf("/api/v2/scans/%d/evidence", first.ID), "").Status)

		eventually(t, func(c *assert.CollectT) {
			stored, ok := env.service.rtMetric("ocm_system_ocm_k8s_toolkit_evidence_documents_total", "scanner", "trivy")
			assert.True(c, ok)
			assert.InDelta(c, 3, stored, 0)
			bytes, ok := env.service.rtMetric("ocm_system_ocm_k8s_toolkit_evidence_stored_bytes_total", "scanner", "trivy")
			assert.True(c, ok)
			assert.Positive(c, bytes)
			size, ok := env.service.rtMetric("ocm_system_ocm_k8s_toolkit_evidence_size_bytes")
			assert.True(c, ok)
			assert.Positive(c, size)
		}, "what was stored was not counted")
	})

	t.Run("a re-match that finds the same references it and stores nothing", func(t *testing.T) {
		trivy.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))
		listed := scans(t, 2)
		rematch := listed[1]
		require.Equal(t, odgv2.ScanKindMatch, rematch.Kind)
		require.NotNil(t, rematch.EvidenceDigest)
		assert.Equal(t, *first.EvidenceDigest, *rematch.EvidenceDigest)
		require.NotNil(t, rematch.EvidenceScanID)
		assert.Equal(t, first.ID, *rematch.EvidenceScanID)
		assert.Equal(t, 3, documents(t))
		answers := trivy.answered()
		require.Len(t, answers, 2)
		assert.Equal(t, string(apiCanonical(t, answers[0])), string(evidence(t, rematch)), "it is answered with what the first scan delivered")
		require.NotNil(t, rematch.DBUpdatedAt)
		assert.Equal(t, answers[1].DBUpdatedAt, rematch.DBUpdatedAt.UTC(), "the scan itself says which database it ran with")
	})

	t.Run("a re-match that finds something else has evidence of its own", func(t *testing.T) {
		trivy.change(func(*rtStub) { reported = []string{rtCVE, rtOtherCVE} })
		trivy.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		listed := scans(t, 3)
		changed := listed[2]
		require.NotNil(t, changed.EvidenceDigest)
		assert.NotEqual(t, *first.EvidenceDigest, *changed.EvidenceDigest)
		require.NotNil(t, changed.EvidenceScanID)
		assert.Equal(t, changed.ID, *changed.EvidenceScanID)
		answers := trivy.answered()
		require.Len(t, answers, 3)
		assert.Equal(t, string(apiCanonical(t, answers[2])), string(evidence(t, changed)))
		assert.Equal(t, 4, documents(t), "a report without SBOM documents: the scanner was given the stored ones")
		// The evidence of the scans before it is still what they reference.
		assert.Equal(t, string(apiCanonical(t, answers[0])), string(evidence(t, listed[0])))
	})

	t.Run("the retention removes evidence nothing references, and no other", func(t *testing.T) {
		// Evidence that no scan and no artifact references, delivered a day ago; and
		// everything else a day old as well.
		db.Exec(t, `UPDATE evidence SET created_at = created_at - interval '1 day'`)
		db.Exec(t, `INSERT INTO evidence (digest, kind, media_type, size, content, created_at)
			VALUES (sha256('orphan'), 'report', 'application/json', 2, '\x00', now() - interval '1 day')`)
		eventually(t, func(c *assert.CollectT) {
			orphans, err := rtCountRows(db, `SELECT count(*) FROM evidence WHERE digest = sha256('orphan')`)
			require.NoError(c, err)
			assert.Zero(c, orphans)
		}, "the evidence nothing references was not removed")
		assert.Equal(t, 4, documents(t), "what scans and the artifact reference stays")
		for _, listed := range scans(t, 3) {
			assert.NotEmpty(t, evidence(t, listed))
		}
		at, ok := env.service.rtMetric("ocm_system_ocm_k8s_toolkit_maintenance_last_success_timestamp_seconds", "task", "sweep_evidence")
		assert.True(t, ok)
		assert.Greater(t, at, float64(time.Now().Add(-time.Hour).Unix()))
	})
}
