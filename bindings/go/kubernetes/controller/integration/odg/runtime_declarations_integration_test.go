package odg_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// rtQuiet is for how long a test looks at something that must not happen. The
// schedulers of these tests ask every scanner ten times a second, so that it is a
// dozen answers long.
const rtQuiet = 1500 * time.Millisecond

// rtNewLate serves a scanner with the given name that scans everything, reports
// vulnerabilities and takes an inventory of content, but does not say so until a test
// lets it, and falls silent again when a test tells it to.
func rtNewLate(t *testing.T, name string) *rtLate {
	t.Helper()
	late := &rtLate{rtStub: &rtStub{
		capabilities: scan.Capabilities{
			Name:         name,
			Version:      "1.0.0",
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		},
		inventory: true,
	}}
	late.URL = rtServeScanner(t, late)
	return late
}

// rtExpansions returns how many expansions the schedulers of the given processes have
// finished successfully.
func rtExpansions(processes ...*service) int {
	total := 0.0
	for _, process := range processes {
		finished, _ := process.rtMetric("ocm_system_ocm_k8s_toolkit_policy_expansions_total", "outcome", "ok")
		total += finished
	}
	return int(total)
}

// rtDeclared returns what is kept as the declarations of the scanners, and their
// revision.
func rtDeclared(t *testing.T, db *storetest.DB, scanners ...string) (map[string]scan.Capabilities, int64) {
	t.Helper()
	declared, revision, err := db.Store.ScannerDeclarations(t.Context(), scanners)
	require.NoError(t, err)
	return declared, revision
}

// rtPolicy reads a scan policy.
func rtPolicy(t *testing.T, db *storetest.DB, id string) *store.Policy {
	t.Helper()
	policy, err := db.Store.GetPolicy(t.Context(), id)
	require.NoError(t, err)
	return policy
}

// rtNotExpanded looks at a policy for a while and fails the test when it is expanded,
// or made due, in that time: nothing but what the test does next may bring that about.
func rtNotExpanded(t *testing.T, db *storetest.DB, id, why string) {
	t.Helper()
	before := rtPolicy(t, db, id)
	require.NotNil(t, before.LastExpandedAt)
	require.Never(t, func() bool {
		same, err := rtCountRows(db, `SELECT count(*) FROM scan_policies WHERE id = $1 AND last_expanded_at = $2 AND next_expand_at = $3`,
			id, *before.LastExpandedAt, before.NextExpandAt)
		return err != nil || same != 1
	}, rtQuiet, 50*time.Millisecond, why)
}

// rtScannedBy waits until a scanner has scanned the given number of artifacts
// successfully and the queue is worked off.
func rtScannedBy(t *testing.T, db *storetest.DB, scanner string, artifacts int, what string) {
	t.Helper()
	eventually(t, func(c *assert.CollectT) {
		done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = $1 AND last_status = 'succeeded'`, scanner)
		require.NoError(c, err)
		assert.Equal(c, artifacts, done)
	}, what)
	rtQueueIsEmpty(t, db)
}

// Test_Integration_ScannerDeclarations pins that a policy which names no scanners gets
// the artifacts it selects scanned by a scanner as soon as that scanner has said what
// it scans, whichever process it says so to and whenever that process started: what a
// scanner declares is kept for all of them, and a declaration that is new makes every
// policy due, once. The policies of this test are expanded once and then an hour
// later: nothing but a declaration makes the policy due again within the test.
func Test_Integration_ScannerDeclarations(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	trivy := rtNewStub(t, "trivy")
	grype := rtNewLate(t, "grype")
	// start starts a process of the service that schedules and dispatches. It runs
	// until the test stops it or ends.
	start := func() *service {
		return rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, nil)),
			rtPlainHTTPEntry(registry.address))
	}

	// A process is ready only when what its scanners answered is kept: the declaration
	// of the scanner that answers is on record before any policy can be expanded, and
	// is no news afterwards. (Were it recorded a moment later, it would make the policy
	// that was just expanded due once more: an expansion that is in flight when a
	// declaration is recorded is repeated.)
	first := start()
	declared, revision := rtDeclared(t, db, "trivy", "grype")
	require.Contains(t, declared, "trivy", "the process is ready, and what its scanner answered is not kept yet")
	require.EqualValues(t, 1, revision)

	// The policy is expanded while one scanner has answered and the other has not: no
	// process was ever told what that one scans.
	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	rtScannedBy(t, db, "trivy", 1, "the scanner that had answered did not scan the artifact")
	eventually(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, rtExpansions(first))
	}, "the expansion of the policy did not end")
	rtNotExpanded(t, db, "app", "the policy was expanded a second time although no scanner declared anything after it was put")
	require.Equal(t, 1, rtExpansions(first))
	require.Empty(t, grype.seen(), "nothing is sent to a scanner that has not said what it scans")
	require.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`), "and nothing is queued for it")
	declared, revision = rtDeclared(t, db, "trivy", "grype")
	require.Contains(t, declared, "trivy")
	require.NotContains(t, declared, "grype")
	require.EqualValues(t, 1, revision)
	// The scheduler that expanded the policy goes away, and with it what it knew.
	require.NoError(t, first.shutdown())

	second := start()
	t.Run("a scanner that answers a scheduler which started after the expansion gets its artifacts at once", func(t *testing.T) {
		rtNotExpanded(t, db, "app", "a scheduler that starts, and is told by a scanner what it told the one before, expanded the policy")

		grype.started.Store(true)
		rtScannedBy(t, db, "grype", 1, "the scanner that answered after the policy was expanded, to another scheduler, did not get its artifact")
		assert.Len(t, grype.seen(), 1)
		assert.Len(t, trivy.seen(), 1, "the scanner that had scanned the artifact is not asked again")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'grype' AND kind = 'content' AND cause = 'expansion'`))
		declared, revision := rtDeclared(t, db, "trivy", "grype")
		assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, declared["grype"].FindingTypes)
		assert.EqualValues(t, 2, revision)
	})

	t.Run("the policies became due once, not with every answer of the scanner", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, 1, rtExpansions(second))
		}, "the expansion the declaration caused did not end")
		rtNotExpanded(t, db, "app", "the policy was expanded again although the scanner declared nothing new")
		assert.Equal(t, 1, rtExpansions(second))
	})

	require.NoError(t, second.shutdown())
	third := start()
	t.Run("what the scanners declare to a process that starts later is no news, and makes nothing due", func(t *testing.T) {
		rtNotExpanded(t, db, "app", "a restart of the service expanded the policy")
		assert.Zero(t, rtExpansions(third))
		_, revision := rtDeclared(t, db)
		assert.EqualValues(t, 2, revision)
	})

	t.Run("a scanner that declares another finding type makes the policies due once more, and once", func(t *testing.T) {
		grype.change(func(s *rtStub) {
			s.capabilities.Version = "1.1.0"
			s.capabilities.FindingTypes = []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense}
		})
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, 1, rtExpansions(third))
		}, "the policy was not expanded again when a scanner declared something new")
		declared, revision := rtDeclared(t, db, "grype")
		assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense}, declared["grype"].FindingTypes)
		assert.EqualValues(t, 3, revision)
		rtNotExpanded(t, db, "app", "the policy was expanded more than once for one declaration")
		assert.Equal(t, 1, rtExpansions(third))

		// Another version alone changes nothing about what is scanned.
		grype.change(func(s *rtStub) { s.capabilities.Version = "1.2.0" })
		eventually(t, func(c *assert.CollectT) {
			declared, _, err := db.Store.ScannerDeclarations(t.Context(), []string{"grype"})
			require.NoError(c, err)
			assert.Equal(c, "1.2.0", declared["grype"].Version)
		}, "the new version of the scanner was not recorded")
		rtNotExpanded(t, db, "app", "another version of a scanner expanded the policy")
		assert.Equal(t, 1, rtExpansions(third))
		rtQueueIsEmpty(t, db)
		assert.Len(t, grype.seen(), 1, "an artifact the scanner has scanned is not scanned again for it")
	})
}

// Test_Integration_ScannerDownAtStart pins that a process which starts while a scanner
// is down plans the scans of that scanner all the same, from what the scanner declared
// to a process before: when a policy is expanded, and when the digest of a resource is
// found out. The tasks wait in the queue, and are worked off when the scanner is back.
func Test_Integration_ScannerDownAtStart(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	// One resource whose descriptor names its digest, and one whose digest the service
	// has to find out.
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").
		blob("img", "the image of 1.0.0", true).blob("raw", "content without a declared digest", false)
	published.publish()
	trivy := rtNewStub(t, "trivy")
	grype := rtNewLate(t, "grype")
	grype.started.Store(true)
	start := func() *service {
		return rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, nil)),
			rtPlainHTTPEntry(registry.address))
	}

	// A process of the service is told by both scanners what they scan. Then it ends,
	// and one of the scanners goes down.
	first := start()
	eventually(t, func(c *assert.CollectT) {
		declared, _, err := db.Store.ScannerDeclarations(t.Context(), []string{"trivy", "grype"})
		require.NoError(c, err)
		assert.Len(c, declared, 2)
	}, "what the scanners declared was not kept")
	require.NoError(t, first.shutdown())
	grype.started.Store(false)

	second := start()
	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	scannedBy := func(t *testing.T, scanner string, artifacts int, what string) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM artifact_scans WHERE scanner = $1 AND last_status = 'succeeded'`, scanner)
			require.NoError(c, err)
			assert.Equal(c, artifacts, done)
		}, what)
	}
	scannedBy(t, "trivy", 2, "the scanner that is up did not scan both artifacts")

	t.Run("the scans of the scanner that is down are planned, by the expansion and by the task that finds out a digest", func(t *testing.T) {
		eventually(t, func(c *assert.CollectT) {
			planned, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND kind = 'content' AND state <> 'failed'`)
			require.NoError(c, err)
			assert.Equal(c, 2, planned)
		}, "the scans of the scanner that is down were not planned")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND cause = 'expansion'`),
			"for the resource whose digest its descriptor names")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND cause = 'resolve'`),
			"for the resource whose digest was found out")
		eventually(t, func(c *assert.CollectT) {
			waited, _ := second.rtMetric("ocm_system_ocm_k8s_toolkit_scan_task_releases_total", "scanner", "grype", "reason", "busy")
			assert.Positive(c, waited)
		}, "the tasks of the scanner that is down did not go back to the queue as those of a busy scanner do")
		assert.Empty(t, grype.seen(), "nothing is sent to a scanner that is down")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'grype'`), "and waiting for it is no failed scan")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND attempts > 1`), "nor an attempt")
	})

	t.Run("the tasks are worked off when the scanner is back", func(t *testing.T) {
		grype.started.Store(true)
		rtScannedBy(t, db, "grype", 2, "the scanner that came back did not scan what was queued for it")
		assert.Len(t, grype.seen(), 2)
		assert.Len(t, trivy.seen(), 2)
		_, revision := rtDeclared(t, db)
		assert.EqualValues(t, 2, revision, "that the scanner is back is no news about what it scans")
	})
}

// Test_Integration_ScannerDeclarationsOfReplicas pins that a declaration makes the
// policies due once however many schedulers are told it: every process asks the
// scanners, and to exactly one of them what a scanner declares is news.
func Test_Integration_ScannerDeclarationsOfReplicas(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	trivy := rtNewStub(t, "trivy")
	grype := rtNewLate(t, "grype")

	schedulers := make([]*service, 0, 3)
	for range 3 {
		schedulers = append(schedulers, rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler"},
			rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("grype", grype.URL, nil)),
			rtPlainHTTPEntry(registry.address)))
	}
	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	eventually(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, rtExpansions(schedulers...))
	}, "the policy was not expanded")
	require.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks`), "one task, for the scanner that has answered")
	rtNotExpanded(t, db, "app", "the policy was expanded again although no scanner declared anything new")

	// The scanner answers all three of them within a tenth of a second.
	grype.started.Store(true)
	eventually(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, rtExpansions(schedulers...))
		planned, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE scanner = 'grype' AND kind = 'content'`)
		require.NoError(c, err)
		assert.Equal(c, 1, planned)
	}, "the policy was not expanded again when the scanner answered")
	rtNotExpanded(t, db, "app", "the policy was expanded once per scheduler that was told what the scanner scans")
	assert.Equal(t, 2, rtExpansions(schedulers...), "the first expansion, and one for the declaration")
	_, revision := rtDeclared(t, db)
	assert.EqualValues(t, 2, revision, "the first declaration of each scanner, once")
	assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
}

// rtCounted is a scanner that counts how often it is asked what it scans.
type rtCounted struct {
	*rtStub
	asked atomic.Int32
}

func (s *rtCounted) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	s.asked.Add(1)
	return s.rtStub.Capabilities(ctx)
}

// Test_Integration_ScannerDeclarationOfTheFirstAnswer pins that a process keeps what a
// scanner declares from the first answer on, whatever its roles are: the process hands
// its registry the store before it asks any scanner. A process without scheduler asks a
// scanner every 30 seconds and nothing else of it; were the store handed over by the
// parts of a role when they are built, which is after the first answer, a scanner that
// is new would be known to the service a poll later than it answered.
//
// The part the process is built with here does nothing: only the process itself can
// have handed the store over.
func Test_Integration_ScannerDeclarationOfTheFirstAnswer(t *testing.T) {
	for _, role := range []odgv1alpha1.Role{odgv1alpha1.RoleDispatcher, odgv1alpha1.RoleAPI} {
		t.Run("a process with the role "+string(role), func(t *testing.T) {
			db := storetest.New(t)
			trivy := &rtCounted{rtStub: &rtStub{capabilities: scan.Capabilities{
				Name: "trivy", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			}}}
			trivy.URL = rtServeScanner(t, trivy)

			entries := append(serviceEntries(t, db.Config, string(role)), rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)))
			started := startService(t, newProbe().as(role), configFile(t, entries...))
			started.waitReady()

			eventually(t, func(c *assert.CollectT) {
				declared, revision, err := db.Store.ScannerDeclarations(context.WithoutCancel(t.Context()), []string{"trivy"})
				require.NoError(c, err)
				require.Contains(c, declared, "trivy")
				assert.Equal(c, []scan.FindingType{scan.FindingTypeVulnerability}, declared["trivy"].FindingTypes)
				assert.EqualValues(c, 1, revision)
			}, "what the scanner declared was not kept")
			require.EqualValues(t, 1, trivy.asked.Load(), "the declaration was kept with a later answer than the first")
		})
	}
}
