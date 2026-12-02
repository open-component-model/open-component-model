package odg_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/license"
	"ocm.software/open-component-model/bindings/go/triage"
)

// rtLicences is the finding configuration for rtLicences of the test: a copyleft licence is
// a blocker, every other one is recorded and not reported.
const rtLicences = `
- type: finding/license
  categorisations:
    - {id: OK, display_name: OK, value: 0, rescoring: manual}
    - id: BLOCKER
      display_name: Blocker
      value: 16
      allowed_processing_time: 0
      rescoring: manual
      selector: {license_names: ["GPL-.*"]}
`

// rtTriageWith is a triage.config.ocm.software that proposes the built-in policy and the
// given finding configurations beside it.
func rtTriageWith(t *testing.T, more string) entry {
	t.Helper()
	added, err := triage.Load(strings.NewReader(more))
	require.NoError(t, err)
	raw, err := json.Marshal(append(triage.DefaultConfig(), added...), ocmruntime.JSONOptions)
	require.NoError(t, err)
	var list []any
	require.NoError(t, json.Unmarshal(raw, &list))
	return entry{"type": "triage.config.ocm.software/v1alpha1", "findings": list}
}

// rtSchema describes the tables of a database: what must not change when a scanner is
// added.
func rtSchema(t *testing.T, db *storetest.DB) string {
	t.Helper()
	return storetest.Value[string](t, db, `
		SELECT string_agg(table_name || '.' || column_name || ' ' || data_type, E'\n' ORDER BY table_name, ordinal_position)
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name !~ '_[0-9]{6}$'`)
}

// Test_Integration_Scanners pins that a scanner is plugged in by configuration alone:
// a second vulnerability scanner and a licence scanner read the SBOMs the first scanner
// stored, without the content being fetched again, and their findings stand beside each
// other.
func Test_Integration_Scanners(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	content := strings.TrimPrefix(published.digestOf("img"), "sha256:")

	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
	grype := rtNewStub(t, "grype")
	grype.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
	extra := rtNewStub(t, "extra")
	extra.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
	licenseURL := rtServeScanner(t, license.New())
	scanners := []entry{
		rtScannerEntry("trivy", trivy.URL, nil),
		rtScannerEntry("grype", grype.URL, entry{"sbomFrom": "trivy"}),
		rtScannerEntry("license", licenseURL, entry{"sbomFrom": "trivy"}),
	}
	first := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, scanners...), rtPlainHTTPEntry(registry.address), rtTriageWith(t, rtLicences))

	succeeded := func(t *testing.T, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the scanners did not scan")
		rtQueueIsEmpty(t, db)
	}
	drive.putPolicy(t, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil))
	succeeded(t, 3)

	t.Run("the content is fetched once, for the scanner that takes the inventory", func(t *testing.T) {
		assert.Equal(t, 1, registry.fetched(content), "the content of the artifact was downloaded once")
		require.Len(t, trivy.seen(), 1)
		assert.Equal(t, scan.TargetKindFile, trivy.seen()[0].Target.Kind)
		require.Len(t, grype.seen(), 1)
		assert.Equal(t, scan.TargetKindSBOM, grype.seen()[0].Target.Kind, "the second scanner is given the sbom the first one stored")
		assert.Equal(t, published.digestOf("img"), grype.seen()[0].Resource.Digest)
		assert.Equal(t, "sbom", storetest.Value[string](t, db, `SELECT target FROM scans WHERE scanner = 'license'`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM artifact_sboms`), "only the scanner that saw the content has an sbom")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	})

	t.Run("the same vulnerability is a finding of each scanner, and one rescoring is about both", func(t *testing.T) {
		vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}
		found := drive.findings(t, rtQuery{policy: "app", types: vulnerabilities})
		require.Len(t, found, 2)
		datasources := []string{found[0].datasource, found[1].datasource}
		slices.Sort(datasources)
		assert.Equal(t, []string{"grype", "trivy"}, datasources)
		for _, f := range found {
			assert.Equal(t, "openssl|1.1.1|"+rtCVE, f.key)
			assert.Equal(t, "CRITICAL", f.effective)
		}

		drive.rescore(t, rtRescoring{
			resource: rtUsage("1.0.0", "img"), scope: triage.ScopeGlobal,
			selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, severity: "MEDIUM",
		})
		for _, f := range drive.findings(t, rtQuery{policy: "app", types: vulnerabilities}) {
			assert.Equal(t, "MEDIUM", f.effective, f.datasource)
		}
	})

	t.Run("licences are findings of their own type, reported as the triage policy says", func(t *testing.T) {
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license'`),
			"every licence of the inventory is a fact about the artifact")
		reported := drive.findings(t, rtQuery{policy: "app", types: []scan.FindingType{scan.FindingTypeLicense}})
		require.Len(t, reported, 1, "only the licence the policy has a categorisation for is reported")
		assert.Equal(t, "license", reported[0].datasource)
		assert.Contains(t, reported[0].key, "GPL-3.0-only")
		assert.Equal(t, "BLOCKER", reported[0].effective)
	})

	t.Run("a scanner is added by configuration: the database stays as it is", func(t *testing.T) {
		before := rtSchema(t, db)
		require.NoError(t, first.shutdown())

		rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, append(scanners, rtScannerEntry("extra", extra.URL, entry{"sbomFrom": "trivy"}))...),
			rtPlainHTTPEntry(registry.address), rtTriageWith(t, rtLicences))
		// The next expansion of the policy finds the artifact unscanned by the new scanner.
		rtExpandNow(t, db, "app")
		succeeded(t, 4)

		assert.Equal(t, before, rtSchema(t, db))
		require.Len(t, extra.seen(), 1)
		assert.Equal(t, scan.TargetKindSBOM, extra.seen()[0].Target.Kind)
		assert.Equal(t, 1, registry.fetched(content), "and the content is not fetched for it")
		assert.Len(t, drive.findings(t, rtQuery{policy: "app", types: []scan.FindingType{scan.FindingTypeVulnerability}}), 3)
	})
}

// Test_Integration_SBOMWait pins that a scanner that reads the SBOMs of another one is
// never told "there is no SBOM and none is coming" in the moment the other scanner
// commits them: whether SBOMs are stored and whether the scanner that takes them still
// has the artifact in its queue are two reads, and the commit of that scanner changes
// both at once. Many artifacts and a dependent scanner that asks without a pause make
// the moment come up.
func Test_Integration_SBOMWait(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	const artifacts = 60
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0")
	for n := range artifacts {
		published.blob("img-"+strconv.Itoa(n), "the image "+strconv.Itoa(n)+" of 1.0.0", true)
	}
	published.publish()

	trivy := rtNewStub(t, "trivy")
	// A scan takes a moment, as a real one does: the inventories arrive one by one
	// while the other scanner keeps asking for them.
	trivy.change(func(s *rtStub) {
		s.refuse = func(scan.Request, int) error {
			time.Sleep(3 * time.Millisecond)
			return nil
		}
	})
	grype := rtNewStub(t, "grype")
	impatient := rtQuickDispatcher
	impatient.SBOMWait = time.Millisecond
	impatient.IdleMin, impatient.IdleMax = time.Millisecond, 2*time.Millisecond
	rtStartScanning(t, db, rtQuickScheduler, impatient, []string{"scheduler", "dispatcher"},
		rtScanEntry(entry{"hostRateLimit": entry{"requestsPerSecond": 1000, "burst": 1000}},
			rtScannerEntry("trivy", trivy.URL, entry{"concurrency": 2}),
			rtScannerEntry("grype", grype.URL, entry{"sbomFrom": "trivy", "concurrency": 8})),
		rtPlainHTTPEntry(registry.address))

	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	eventually(t, func(c *assert.CollectT) {
		done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'grype'`)
		require.NoError(c, err)
		assert.Equal(c, artifacts, done)
	}, "the scanner that reads the sboms did not get to every artifact")
	rtQueueIsEmpty(t, db)

	assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`),
		"no scan is skipped for want of an sbom that was being committed")
	assert.Equal(t, artifacts, rtCount(t, db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'grype' AND last_status = 'succeeded'`))
	assert.Len(t, grype.seen(), artifacts, "and every artifact was read from its sbom once")
}

// rtLate is a scanner that is served but does not say what it scans until a test lets
// it: a scanner that is still starting, as one is that downloads its vulnerability
// database first.
type rtLate struct {
	*rtStub

	started atomic.Bool
}

func (s *rtLate) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	if !s.started.Load() {
		return scan.Capabilities{}, errors.New("the scanner is still starting")
	}
	return s.rtStub.Capabilities(ctx)
}

// Test_Integration_LateScanner pins that a scanner which answers only after a policy
// was expanded gets the artifacts of the policy when it answers, and not an expansion
// interval later. A policy that names no scanners is planned with the scanners that
// have said what they scan, and on a new installation the policies are there before a
// scanner has downloaded its vulnerability database.
func Test_Integration_LateScanner(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()

	trivy := rtNewStub(t, "trivy")
	grype := &rtLate{rtStub: &rtStub{
		capabilities: scan.Capabilities{
			Name:         "grype",
			Version:      "1.0.0",
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		},
		inventory: true,
	}}
	grype.URL = rtServeScanner(t, grype)
	// The policies of this service are expanded once and then an hour later: nothing but
	// the answer of the scanner makes the policy due again within the test.
	rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, nil)),
		rtPlainHTTPEntry(registry.address))

	scannedBy := func(t *testing.T, scanner, what string) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = $1 AND last_status = 'succeeded'`, scanner)
			require.NoError(c, err)
			assert.Equal(c, 1, done)
		}, what)
		rtQueueIsEmpty(t, db)
	}

	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	scannedBy(t, "trivy", "the scanner that had answered did not scan the artifact")
	assert.Empty(t, grype.seen(), "nothing is sent to a scanner that has not said what it scans")
	assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'grype'`))

	grype.started.Store(true)
	scannedBy(t, "grype", "the scanner that answered after the policy was expanded did not get its artifact")
	assert.Len(t, grype.seen(), 1)
	assert.Len(t, trivy.seen(), 1, "the scanner that had scanned the artifact is not asked again")
}

// rtFeed is a scanner whose source changes without being asked: it announces the digests
// a test tells it to, to whoever reads its change rtFeed.
type rtFeed struct {
	*rtStub

	feedMu sync.Mutex
	// announced are the digests announced so far; a cursor is the number of them the
	// reader has seen.
	announced []string
	reads     int
}

var _ scan.ChangeFeed = (*rtFeed)(nil)

// announce makes the feed say that an artifact changed.
func (f *rtFeed) announce(digest string) {
	f.feedMu.Lock()
	defer f.feedMu.Unlock()
	f.announced = append(f.announced, digest)
}

func (f *rtFeed) Changes(_ context.Context, cursor string) (digests []string, next string, err error) {
	f.feedMu.Lock()
	defer f.feedMu.Unlock()
	f.reads++
	seen := len(f.announced)
	if cursor != "" {
		if seen, err = strconv.Atoi(strings.TrimPrefix(cursor, "seen-")); err != nil {
			return nil, "", err
		}
	}
	return slices.Clone(f.announced[min(seen, len(f.announced)):]), "seen-" + strconv.Itoa(len(f.announced)), nil
}

// Test_Integration_ChangeFeed pins how a scanner is asked again whose findings change at
// their source: it reads the SBOMs of another scanner, waiting for them without using up
// attempts; what its change feed announces is read again at once; what the feed does not
// announce is found by the resync, and counted.
func Test_Integration_ChangeFeed(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	digest := published.digestOf("img")

	// The scanner that takes the inventory is busy at first: the other one has to wait.
	var mu sync.Mutex
	inventoryReady := false
	status := "NEW"
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.refuse = func(scan.Request, int) error {
			mu.Lock()
			defer mu.Unlock()
			if !inventoryReady {
				return scan.ErrBusy
			}
			return nil
		}
	})
	source := &rtFeed{rtStub: &rtStub{
		capabilities: scan.Capabilities{
			Name: "blackduck", Version: "2026.1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			TargetKinds: []scan.TargetKind{scan.TargetKindSBOM}, ChangeFeed: true,
		},
		findings: func(scan.Request, string) []scan.VulnerabilityFinding {
			mu.Lock()
			defer mu.Unlock()
			finding := rtCritical(rtCVE)
			finding.Assessment = &scan.SourceAssessment{Status: status, Comment: "set at the source", Raw: []byte(`{}`)}
			return []scan.VulnerabilityFinding{finding}
		},
	}}
	source.URL = rtServeScanner(t, source)

	running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil,
			rtScannerEntry("trivy", trivy.URL, nil),
			rtScannerEntry("blackduck", source.URL, entry{"sbomFrom": "trivy", "resyncInterval": "1h"})),
		rtPlainHTTPEntry(registry.address))
	scansOf := func(t *testing.T, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = 'blackduck' AND status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the source was not read")
		rtQueueIsEmpty(t, db)
	}
	external := func(t *testing.T) string {
		t.Helper()
		return storetest.Value[string](t, db, `SELECT status FROM external_assessments WHERE source = 'blackduck'`)
	}

	t.Run("a scanner that reads the sboms of another waits for them without using up attempts", func(t *testing.T) {
		drive.putPolicy(t, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil))
		eventually(t, func(c *assert.CollectT) {
			waited, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", "blackduck", "reason", "sbom_wait")
			assert.GreaterOrEqual(c, waited, 2.0)
		}, "the task of the scanner without sboms was not put back")
		busy, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", "blackduck", "reason", "busy")
		assert.Zero(t, busy, "a scanner that waits for the sboms of another one is not a busy scanner")
		assert.Empty(t, source.seen(), "nothing is sent to a scanner that only reads sboms while there are none")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'blackduck' AND attempts > 1`))

		mu.Lock()
		inventoryReady = true
		mu.Unlock()
		scansOf(t, 1)
		requests := source.seen()
		require.Len(t, requests, 1)
		assert.Equal(t, scan.TargetKindSBOM, requests[0].Target.Kind)
		assert.Equal(t, digest, requests[0].Resource.Digest)
		assert.Equal(t, "NEW", external(t))
		changes, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_external_assessment_changes_total", "source", "blackduck", "status", "NEW", "automated", "false")
		assert.InDelta(t, 1, changes, 0)
	})

	t.Run("what the change feed announces is read again", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			state, err := db.Store.GetScannerState(t.Context(), "blackduck")
			require.NoError(c, err)
			assert.Equal(c, "seen-0", state.Cursor, "the first read of a feed only takes its position")
			assert.NotNil(c, state.CursorCheckedAt)
		}, "the change feed was not read")

		mu.Lock()
		status = "NOT_AFFECTED"
		mu.Unlock()
		source.announce(digest)
		source.announce("sha256:" + strings.Repeat("0", 64)) // an artifact the service does not follow
		scansOf(t, 2)

		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'blackduck' AND kind = 'match' AND cause = 'change_feed'`))
		assert.Equal(t, "NOT_AFFECTED", external(t))
		state, err := db.Store.GetScannerState(t.Context(), "blackduck")
		require.NoError(t, err)
		assert.Equal(t, "seen-2", state.Cursor)
		at, ok := running.rtMetric("ocm_system_ocm_k8s_toolkit_scanner_change_feed_last_success_timestamp_seconds", "scanner", "blackduck")
		assert.True(t, ok)
		assert.Greater(t, at, float64(time.Now().Add(-time.Hour).Unix()))
		silent, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_source_silent_changes_total", "scanner", "blackduck")
		assert.Zero(t, silent, "a change the feed announced is not a silent one")

		// What the source says decides for its own finding, and for no other.
		for _, f := range drive.findings(t, rtQuery{policy: "app"}) {
			want := map[string]int{"blackduck": 0, "trivy": 8}[f.datasource]
			assert.Equal(t, want, f.effectiveValue, f.datasource)
		}
	})

	t.Run("what the feed does not announce is found by the resync", func(t *testing.T) {
		mu.Lock()
		status = "IGNORED"
		mu.Unlock()
		asked := len(trivy.seen())
		// The interval of the scanner has passed twice over since it last read the artifact.
		db.Exec(t, `UPDATE artifact_scans SET last_succeeded_at = now() - interval '3 hours', last_finished_at = now() - interval '3 hours'
			WHERE scanner = 'blackduck'`)
		eventually(t, func(c *assert.CollectT) {
			stale, ok := running.rtMetric("ocm_system_ocm_k8s_toolkit_artifact_scans_stale", "scanner", "blackduck")
			assert.True(c, ok)
			assert.InDelta(c, 1, stale, 0)
		}, "the artifact that was not read for long is not counted as stale")

		rtExpandNow(t, db, "app")
		scansOf(t, 3)
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'blackduck' AND kind = 'match' AND cause = 'resync'`))
		assert.Equal(t, "IGNORED", external(t))
		assert.Len(t, trivy.seen(), asked, "a scanner without resync interval is not asked again")
		eventually(t, func(c *assert.CollectT) {
			silent, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_source_silent_changes_total", "scanner", "blackduck")
			assert.InDelta(c, 1, silent, 0)
			stale, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_artifact_scans_stale", "scanner", "blackduck")
			assert.Zero(c, stale)
		}, "the silent change was not counted")
	})
}
