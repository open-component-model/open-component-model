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

// rtSBOMPatience is how long a task that waits for SBOMs is put off in the tests that
// pin that the wait ends when the scan it waits for does: far longer than a test
// waits, so that only being woken lets the task run within the test.
const rtSBOMPatience = 10 * time.Minute

// rtHoldScans makes a scanner hold every scan until the returned function is called,
// which the end of the test does at the latest, and then answer it with outcome.
func rtHoldScans(t *testing.T, scanner *rtStub, outcome error) (release func()) {
	t.Helper()
	held := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	// Released before the scanner is closed: closing waits for the scans.
	t.Cleanup(release)
	scanner.change(func(s *rtStub) {
		s.refuse = func(scan.Request, int) error {
			select {
			case <-held:
				return outcome
			case <-time.After(wait):
				return errors.New("the test did not let the scan end")
			}
		}
	})
	return release
}

// Test_Integration_SBOMWake pins that a scanner that reads the SBOMs of another one
// waits for them no longer than it has to: the task that was put off is due at once
// when the scan it waits for has ended, and not when the time it was put off for has
// passed, which is ten minutes in this test.
func Test_Integration_SBOMWake(t *testing.T) {
	registry := rtStartRegistry(t)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	patient := rtQuickDispatcher
	patient.SBOMWait = rtSBOMPatience
	// scanning runs a service with a scanner that takes the inventory and holds its
	// scan, and one that reads its SBOMs; it returns when the task of that one was put
	// off for want of them.
	scanning := func(t *testing.T, outcome error) (db *storetest.DB, running *service, grype *rtStub, release func()) {
		t.Helper()
		db = storetest.New(t)
		trivy := rtNewStub(t, "trivy")
		release = rtHoldScans(t, trivy, outcome)
		grype = rtNewStub(t, "grype")
		running = rtStartScanning(t, db, rtQuickScheduler, patient, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, entry{"sbomFrom": "trivy"})),
			rtPlainHTTPEntry(registry.address))
		rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
		eventually(t, func(c *assert.CollectT) {
			putOff, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks
				WHERE scanner = 'grype' AND state = 'pending' AND not_before > now() + interval '5 minutes'`)
			require.NoError(c, err)
			assert.Equal(c, 1, putOff)
		}, "the task of the scanner that reads sboms was not put off until there are some")
		waited, _ := running.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", "grype", "reason", "sbom_wait")
		assert.InDelta(t, 1, waited, 0, "it was put off once, and is not asked for in between")
		require.Empty(t, grype.seen())
		require.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans`))
		return db, running, grype, release
	}
	// since returns how long after the last scan of trivy the last scan of grype ended.
	since := func(t *testing.T, db *storetest.DB) time.Duration {
		t.Helper()
		seconds := storetest.Value[float64](t, db, `
			SELECT EXTRACT(EPOCH FROM (SELECT last_finished_at FROM artifact_scans WHERE scanner = 'grype')
				- (SELECT last_finished_at FROM artifact_scans WHERE scanner = 'trivy'))::float8`)
		return time.Duration(seconds * float64(time.Second))
	}

	t.Run("the scan follows the commit of the sboms it waited for", func(t *testing.T) {
		db, _, grype, release := scanning(t, nil)
		release()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'grype' AND last_status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, 1, done)
		}, "the scanner that reads sboms did not scan when they were there")
		rtQueueIsEmpty(t, db)
		assert.Less(t, since(t, db), 30*time.Second, "the scan followed the one it waited for at once")
		requests := grype.seen()
		require.Len(t, requests, 1)
		assert.Equal(t, scan.TargetKindSBOM, requests[0].Target.Kind)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	})

	t.Run("a scan that ends without sboms ends the wait as well", func(t *testing.T) {
		db, _, grype, release := scanning(t, scan.ErrUnsupported)
		release()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'grype' AND last_status = 'skipped'`)
			require.NoError(c, err)
			assert.Equal(c, 1, done)
		}, "the scanner that reads sboms was not told that none are coming")
		rtQueueIsEmpty(t, db)
		assert.Less(t, since(t, db), 30*time.Second)
		assert.Empty(t, grype.seen(), "there was nothing to give it")
		assert.Equal(t, "no sbom available for artifact "+published.digestOf("img"),
			storetest.Value[string](t, db, `SELECT error FROM scans WHERE scanner = 'grype'`))
	})

	t.Run("a scan that ends while the task is on its way back to the queue leaves the task due all the same", func(t *testing.T) {
		// The scan the task waits for ends, and wakes who waits for it, after the task
		// was found to have to wait and before it is back in the queue: the statement
		// that puts the task off is made to wait for the test, which lets the scan end
		// in between.
		db := storetest.New(t)
		puttingOff, putOff := rtGateTasks(t, db, `NEW.scanner = 'grype' AND NEW.state = 'pending' AND NEW.not_before > now() + interval '5 minutes'`)
		trivy := rtNewStub(t, "trivy")
		release := rtHoldScans(t, trivy, nil)
		grype := rtNewStub(t, "grype")
		rtStartScanning(t, db, rtQuickScheduler, patient, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, entry{"sbomFrom": "trivy"})),
			rtPlainHTTPEntry(registry.address))
		// Opened before the service is stopped, whatever becomes of the test.
		t.Cleanup(putOff)
		rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
		eventually(t, func(c *assert.CollectT) {
			assert.True(c, puttingOff(), "the task of the scanner that reads sboms is being put off")
		}, "the task of the scanner that reads sboms was not put off")

		release()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'trivy' AND last_status = 'succeeded'`)
			require.NoError(c, err)
			open, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'trivy'`)
			require.NoError(c, err)
			assert.Equal(c, 1, done)
			assert.Zero(c, open)
		}, "the scan that takes the inventory did not end")
		require.True(t, puttingOff(), "the task is still on its way back to the queue")
		require.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND state = 'running'`),
			"the scan that ended found the task that waits for it running, and could not wake it")

		putOff()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = 'grype' AND last_status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, 1, done)
		}, "the task that was put off after the scan it waited for had ended was left to wait")
		rtQueueIsEmpty(t, db)
		assert.Len(t, grype.seen(), 1)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	})
}

// rtGateKey is the advisory lock a gated statement waits for.
const rtGateKey = 7306999

// rtGateTasks makes every statement that writes a task so that the condition holds for
// the new row (a trigger condition over NEW) wait until the test lets it pass: the
// returned open does that, for all of them and for good, and waiting reports whether a
// statement is waiting at present. It is how a test holds the service between two of
// its statements. The gate belongs to the database of the test.
func rtGateTasks(t *testing.T, db *storetest.DB, condition string) (waiting func() bool, open func()) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	conn, err := db.Pool.Acquire(ctx)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(rtGateKey))
	require.NoError(t, err)
	var once sync.Once
	open = func() {
		once.Do(func() {
			unlockCtx, cancel := context.WithTimeout(ctx, wait)
			defer cancel()
			_, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, int64(rtGateKey))
			if err != nil {
				// A session that cannot give the lock back is ended, which gives it back.
				_ = conn.Conn().Close(unlockCtx)
			}
			conn.Release()
			require.NoError(t, err)
		})
	}
	t.Cleanup(open)
	db.Exec(t, `CREATE FUNCTION rt_gate() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(`+strconv.Itoa(rtGateKey)+`);
			RETURN NEW;
		END $$`)
	db.Exec(t, `CREATE TRIGGER rt_gate BEFORE UPDATE ON scan_tasks FOR EACH ROW WHEN (`+condition+`) EXECUTE FUNCTION rt_gate()`)
	waiting = func() bool {
		held, err := rtCountRows(db, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE d.datname = current_database() AND l.locktype = 'advisory' AND l.objid = $1 AND NOT l.granted`, int64(rtGateKey))
		return err == nil && held > 0
	}
	return waiting, open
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
