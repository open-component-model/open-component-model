package odg_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The two platforms of the images of the test, and the second finding beside rtCVE.
const (
	rtAMD64    = "linux/amd64"
	rtARM64    = "linux/arm64"
	rtOtherCVE = "CVE-2024-0002"
)

// Test_Integration_MultiArch pins that an image of several platforms is scanned as a
// whole: one scan for every platform, one SBOM per platform, findings that say on which
// platforms they were seen, and a scan from SBOMs that fails when a platform has none.
func Test_Integration_MultiArch(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}

	reference, index := rtPushImage(t, registry, "images/app", "1.0.0",
		rtPlatformImage{os: "linux", architecture: "amd64"}, rtPlatformImage{os: "linux", architecture: "arm64"})
	partial, partialIndex := rtPushImage(t, registry, "images/partial", "1.0.0",
		rtPlatformImage{os: "linux", architecture: "amd64", sbom: true}, rtPlatformImage{os: "linux", architecture: "arm64"})
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").
		image("img", reference, index).image("partial", partial, partialIndex)
	published.publish()

	// What the scanner reports per platform: a test changes it between scans.
	reported := map[string][]string{rtAMD64: {rtCVE}, rtARM64: {rtCVE, rtOtherCVE}}
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.platforms = []string{rtAMD64, rtARM64}
		s.capabilities.DBUpdatedAt = time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)
		s.findings = func(_ scan.Request, platform string) []scan.VulnerabilityFinding {
			var findings []scan.VulnerabilityFinding
			for _, id := range reported[platform] {
				findings = append(findings, rtCritical(id))
			}
			return findings
		}
	})
	report := func(amd, arm []string) {
		trivy.change(func(*rtStub) { reported = map[string][]string{rtAMD64: amd, rtARM64: arm} })
	}
	rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))

	// What is found of the image, as "<cve> <platforms>".
	found := func(t *testing.T, resolved bool) map[string][]string {
		t.Helper()
		platforms := map[string][]string{}
		for _, f := range drive.findings(t, rtQuery{policy: "app", resolved: resolved}) {
			if f.resolved == resolved {
				platforms[f.key] = f.platforms
			}
		}
		return platforms
	}
	// Events about findings and assessments: a wave adds events about its operation.
	const history = `SELECT count(*) FROM events WHERE kind LIKE 'finding.%' OR kind LIKE 'assessment.%'`
	scans := func(t *testing.T, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the image was not scanned")
		rtQueueIsEmpty(t, db)
	}
	keyOf := func(id string) string { return "openssl|1.1.1|" + id }

	t.Run("one scan covers every platform, and a finding says where it was seen", func(t *testing.T) {
		drive.putPolicy(t, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Resources.Names = []string{"img"}
		}))
		scans(t, 1)

		requests := trivy.seen()
		require.Len(t, requests, 1, "the image is sent once, with every platform in it")
		assert.Equal(t, scan.TargetKindOCILayout, requests[0].Target.Kind)
		assert.Equal(t, published.digestOf("img"), requests[0].Resource.Digest)
		assert.Equal(t, []string{rtAMD64, rtARM64}, storetest.Value[[]string](t, db, `SELECT platforms FROM scans`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM artifact_sboms WHERE source = 'trivy'`), "one sbom per platform")
		assert.Equal(t, map[string][]string{keyOf(rtCVE): {rtAMD64, rtARM64}, keyOf(rtOtherCVE): {rtARM64}}, found(t, false))
	})

	t.Run("a report that says what the one before said writes nothing but the scan", func(t *testing.T) {
		before := rtCount(t, db, history)
		trivy.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))
		scans(t, 2)

		requests := trivy.seen()
		require.Len(t, requests, 2)
		assert.Equal(t, scan.TargetKindSBOM, requests[1].Target.Kind)
		require.Len(t, requests[1].Target.Parts, 2, "the stored sbom of every platform is matched")
		assert.Equal(t, []string{rtAMD64, rtARM64}, []string{requests[1].Target.Parts[0].Platform, requests[1].Target.Parts[1].Platform})
		assert.Equal(t, before, rtCount(t, db, history), "no event")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings`))
	})

	t.Run("a finding that one platform no longer has stays open on the others", func(t *testing.T) {
		report([]string{rtCVE}, []string{rtOtherCVE})
		trivy.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		scans(t, 3)

		assert.Equal(t, map[string][]string{keyOf(rtCVE): {rtAMD64}, keyOf(rtOtherCVE): {rtARM64}}, found(t, false))
		assert.Equal(t, 1, drive.events(t, store.EventFindingChanged))
		assert.Zero(t, drive.events(t, store.EventFindingResolved))
	})

	t.Run("a finding no platform has any more is resolved, because its source no longer reports it", func(t *testing.T) {
		report(nil, []string{rtOtherCVE})
		trivy.refresh(time.Date(2026, 11, 4, 6, 0, 0, 0, time.UTC))
		scans(t, 4)

		assert.Equal(t, map[string][]string{keyOf(rtOtherCVE): {rtARM64}}, found(t, false))
		assert.Equal(t, map[string][]string{keyOf(rtCVE): {rtAMD64}}, found(t, true))
		assert.Equal(t, "source_absent", storetest.Value[string](t, db, `SELECT data->>'cause' FROM events WHERE kind = 'finding.resolved'`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings`), "nothing is deleted")
	})

	t.Run("a scan from sboms fails at once when a platform has none", func(t *testing.T) {
		drive.putPolicy(t, "strict", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, func(spec *odgv2.ScanPolicySpec) {
			spec.Resources.Names = []string{"partial"}
			spec.Mode = odgv2.ScanModeSbom
		}))
		var failed store.Task
		eventually(t, func(c *assert.CollectT) {
			tasks, _, err := db.Store.ListTasks(t.Context(), store.TaskFilter{Visible: store.AllTenants(), States: []store.TaskState{store.TaskFailed}}, store.Page{})
			require.NoError(c, err)
			require.Len(c, tasks, 1)
			failed = tasks[0]
		}, "the task did not fail")
		assert.Equal(t, 1, failed.Attempts, "another attempt cannot end differently")
		assert.Equal(t, scan.ModeSBOM, failed.Mode)
		assert.Equal(t, published.digestOf("partial"), failed.Digest)
		assert.Contains(t, failed.LastError, rtARM64, "the error names the platform without sbom")
		assert.Len(t, trivy.seen(), 4, "nothing was sent to the scanner")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE status = 'failed'`))

		eventually(t, func(c *assert.CollectT) {
			policy, err := db.Store.GetPolicy(t.Context(), "strict")
			require.NoError(c, err)
			var summary odgv2.PolicySummary
			require.NoError(c, json.Unmarshal(policy.Summary, &summary))
			assert.Equal(c, 1, summary.Resources)
			assert.Equal(c, 1, summary.Failed)
			assert.Zero(c, summary.Pending)
			assert.Zero(c, summary.Scanned)
		}, "the summary of the policy does not show the failed task")
	})
}
