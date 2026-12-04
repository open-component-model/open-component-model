package odg_test

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/license"
)

// rtNothing is the inventory of a content scan that looked at nothing, or at something
// that holds no component: a CycloneDX document without components.
const rtNothing = `{"bomFormat":"CycloneDX","specVersion":"1.6","metadata":{"component":{"type":"application","name":"nothing"}},"components":[]}`

// rtInventoryWith is rtInventoryOf with one more package, under another copyleft licence.
func rtInventoryWith(res scan.Resource, platform string) []byte {
	with := `,{"type":"library","bom-ref":"pkg:apk/alpine/libgcc@13.2","name":"libgcc","version":"13.2","purl":"pkg:apk/alpine/libgcc@13.2","licenses":[{"license":{"id":"GPL-2.0-only"}}]}]}`
	return []byte(strings.TrimSuffix(string(rtInventoryOf(res, platform)), "]}") + with)
}

// rtScansOf counts the succeeded scans of a scanner of the given kind.
func rtScansOf(db *storetest.DB, scanner, kind string) (int, error) {
	return rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = $1 AND kind = $2 AND status = 'succeeded'`, scanner, kind)
}

// Test_Integration_HollowInventory pins that a content scan which looked at nothing is
// no basis for matching for ever, and that an artifact which truly holds nothing is not
// downloaded with every wave either.
//
// A scanner, as it is at first, takes an empty inventory of everything (it passes over
// the executable, as Trivy did over files without the executable bit). Wave after wave
// matches that inventory without a download: the scanner that took it has seen the
// content. Then the scanner is another version, one that looks into the executable:
// the next wave scans the content of both artifacts once more, the executable gets its
// inventory and the scanner that reads it is asked again by that, and the data file,
// which holds nothing whoever looks, stays as it is from then on.
func Test_Integration_HollowInventory(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").
		blob("tool", "the executable of 1.0.0", true).
		blob("data", "the data file of 1.0.0", true)
	published.publish()
	tool := strings.TrimPrefix(published.digestOf("tool"), "sha256:")
	data := strings.TrimPrefix(published.digestOf("data"), "sha256:")

	// inspects says whether the scanner looks into executables.
	var inspects atomic.Bool
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.sbom = func(req scan.Request, platform string) []byte {
			if req.Resource.Name == "tool" && inspects.Load() {
				return rtInventoryOf(req.Resource, platform)
			}
			return []byte(rtNothing)
		}
	})
	rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil), rtScannerEntry("license", rtServeScanner(t, license.New()), entry{"sbomFrom": "trivy"})),
		rtPlainHTTPEntry(registry.address), rtTriageWith(t, rtLicences))

	// settled waits until trivy has scanned content and matched so often, the licence
	// scanner has scanned so often, and the queue is worked off.
	settled := func(t *testing.T, content, match, licences int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			contents, err := rtScansOf(db, "trivy", "content")
			require.NoError(c, err)
			matches, err := rtScansOf(db, "trivy", "match")
			require.NoError(c, err)
			read, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = 'license' AND status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, []int{content, match, licences}, []int{contents, matches, read}, "content scans and matches of trivy, scans of the licence scanner")
		}, "the scans did not come about")
		rtQueueIsEmpty(t, db)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	}
	components := func(t *testing.T, resource string) int {
		t.Helper()
		return rtCount(t, db, `SELECT b.components FROM artifact_sboms b JOIN resources r ON r.artifact_id = b.artifact_id
			WHERE b.source = 'trivy' AND r.name = $1`, resource)
	}
	askedAbout := func(t *testing.T, resource string) string {
		t.Helper()
		return storetest.Value[string](t, db, `SELECT s.last_content_version FROM artifact_scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE s.scanner = 'trivy' AND r.name = $1`, resource)
	}
	wave := 1
	refresh := func() {
		wave++
		trivy.refresh(time.Date(2026, 11, wave, 6, 0, 0, 0, time.UTC))
	}

	drive.putPolicy(t, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil))
	settled(t, 2, 0, 2)

	t.Run("a scan that looked at nothing stores an inventory of nothing, and says so", func(t *testing.T) {
		assert.Equal(t, 1, registry.fetched(tool))
		assert.Equal(t, 1, registry.fetched(data))
		assert.Zero(t, components(t, "tool"))
		assert.Zero(t, components(t, "data"))
		assert.Equal(t, "1.0.0", askedAbout(t, "tool"), "the version that scanned the content is kept")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license'`), "and whoever reads the inventory finds nothing in it")
	})

	t.Run("the scanner that took the inventory is not asked for the content again: three waves, no download", func(t *testing.T) {
		for n := 1; n <= 3; n++ {
			refresh()
			settled(t, 2, 2*n, 2)
			assert.Equal(t, 1, registry.fetched(tool), "wave %d", n)
			assert.Equal(t, 1, registry.fetched(data), "wave %d", n)
		}
		assert.Equal(t, 6, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'trivy' AND kind = 'match' AND target = 'sbom'
			AND cause = 'rematch' AND details->>'components' = '0'`), "every match says that its inventory holds nothing")
	})

	t.Run("another version of the scanner scans the content once more, and what reads the inventory follows", func(t *testing.T) {
		inspects.Store(true)
		trivy.change(func(s *rtStub) { s.capabilities.Version = "1.1.0" })
		refresh()
		// Both artifacts are scanned as content; the licence scanner reads the one
		// inventory that is another one now.
		settled(t, 4, 6, 3)

		assert.Equal(t, 2, registry.fetched(tool), "the content of the executable was fetched for the scanner that may see into it")
		assert.Equal(t, 2, registry.fetched(data), "and so was the data file: the new version has not been asked about it")
		assert.Equal(t, 2, components(t, "tool"), "the hollow inventory is replaced")
		assert.Zero(t, components(t, "data"), "the data file holds nothing, whoever looks")
		assert.Equal(t, "1.1.0", askedAbout(t, "tool"))
		assert.Equal(t, "1.1.0", askedAbout(t, "data"))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'trivy' AND kind = 'content' AND cause = 'rematch'`),
			"the content scans are the wave's, which found nothing to match")

		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE s.scanner = 'license' AND r.name = 'data'`), "nobody reads an inventory again that is the one it read")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE s.scanner = 'license' AND r.name = 'tool' AND s.kind = 'match' AND s.cause = 'rematch' AND s.details->>'components' = '2'`),
			"the licence scanner was asked again, with the new inventory")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license'`), "and finds what the executable holds")
		reported := drive.findings(t, rtQuery{policy: "app", types: []scan.FindingType{scan.FindingTypeLicense}})
		require.Len(t, reported, 1)
		assert.Equal(t, "tool", reported[0].resource)
	})

	t.Run("an artifact that truly holds nothing is not downloaded again: three more waves", func(t *testing.T) {
		for n := 1; n <= 3; n++ {
			refresh()
			settled(t, 4, 6+2*n, 3)
			assert.Equal(t, 2, registry.fetched(tool), "wave %d", n)
			assert.Equal(t, 2, registry.fetched(data), "wave %d", n)
		}
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE s.scanner = 'trivy' AND r.name = 'data' AND s.kind = 'match' AND s.scanner_version = '1.1.0' AND s.details->>'components' = '0'`))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans s JOIN resources r ON r.artifact_id = s.artifact_id
			WHERE s.scanner = 'trivy' AND r.name = 'tool' AND s.kind = 'match' AND s.scanner_version = '1.1.0' AND s.details->>'components' = '2'`))
	})
}

// Test_Integration_ContentRescan pins the content scan a client asks for through the
// API, from the request to what is stored: the content is fetched and scanned again
// although the scanner has an inventory, the inventory is replaced, the findings follow
// the new report, the scanners that read the inventory are asked again by the commit
// that brought a new one, and a scan that brings what is there changes nothing.
func Test_Integration_ContentRescan(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	content := strings.TrimPrefix(published.digestOf("img"), "sha256:")

	// renewed says whether the scanner takes the inventory with one more package.
	var renewed atomic.Bool
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.sbom = func(req scan.Request, platform string) []byte {
			if renewed.Load() {
				return rtInventoryWith(req.Resource, platform)
			}
			return rtInventoryOf(req.Resource, platform)
		}
	})
	grype := rtNewStub(t, "grype")

	env := &apiEnv{t: t, db: db, store: db.Store, principals: map[string]auth.Principal{}}
	env.service = rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"api", "scheduler", "dispatcher"},
		rtScanEntry(nil,
			rtScannerEntry("trivy", trivy.URL, nil),
			rtScannerEntry("grype", grype.URL, entry{"sbomFrom": "trivy"}),
			rtScannerEntry("license", rtServeScanner(t, license.New()), entry{"sbomFrom": "trivy"})),
		rtPlainHTTPEntry(registry.address), rtTriageWith(t, rtLicences))

	// settled waits until every scanner has scanned so often and the queue is worked off.
	settled := func(t *testing.T, contents, matches, grypes, licences int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			var got [4]int
			var err error
			got[0], err = rtScansOf(db, "trivy", "content")
			require.NoError(c, err)
			got[1], err = rtScansOf(db, "trivy", "match")
			require.NoError(c, err)
			got[2], err = rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = 'grype' AND status = 'succeeded'`)
			require.NoError(c, err)
			got[3], err = rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = 'license' AND status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, [4]int{contents, matches, grypes, licences}, got, "content scans and matches of trivy, scans of grype, scans of the licence scanner")
		}, "the scans did not come about")
		rtQueueIsEmpty(t, db)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE status <> 'succeeded'`))
	}
	selector := `{"component_name":"` + rtAppComponent + `","component_version":"1.0.0","name":"img","type":"blob"}`
	// trigger asks for scans of the image and returns the tasks of the answer.
	trigger := func(t *testing.T, more string) []odgv2.ScanTask {
		t.Helper()
		answer := env.do("", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+selector+`]`+more+`}`)
		require.Equal(t, http.StatusCreated, answer.Status, "%s", answer.Body)
		var batch odgv2.ScanTaskBatch
		require.NoError(t, json.Unmarshal(answer.Body, &batch))
		return batch.Tasks
	}
	lastContentScan := func(t *testing.T) int64 {
		t.Helper()
		return storetest.Value[int64](t, db, `SELECT max(id) FROM scans WHERE scanner = 'trivy' AND kind = 'content'`)
	}
	findingEvents := func(t *testing.T) int {
		t.Helper()
		return rtCount(t, db, `SELECT count(*) FROM events WHERE kind LIKE 'finding.%' OR kind LIKE 'assessment.%' OR kind = 'scan.evidence'`)
	}

	rtPutPolicy(t, db, "app", "team-a", rtPolicySpec(registry.specification(), rtAppComponent, nil), "")
	settled(t, 1, 0, 1, 1)
	require.Equal(t, 1, registry.fetched(content))
	require.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license'`))

	t.Run("a scan that is asked for matches the inventory the scanner has", func(t *testing.T) {
		tasks := trigger(t, `,"scanners":["trivy"]`)
		require.Len(t, tasks, 1)
		assert.Equal(t, odgv2.TaskKindMatch, tasks[0].Kind)
		settled(t, 1, 1, 1, 1)
		assert.Equal(t, 1, registry.fetched(content), "which needs no content")
	})

	t.Run("content is not asked of a scanner that reads sboms", func(t *testing.T) {
		for _, scanner := range []string{"grype", "license"} {
			answer := env.do("", http.MethodPost, "/api/v2/scan-tasks", `{"resources":[`+selector+`],"content":true,"scanners":["trivy","`+scanner+`"]}`)
			require.Equal(t, http.StatusBadRequest, answer.Status, "%s", answer.Body)
			assert.Contains(t, string(answer.Body), `scanner \"`+scanner+`\" is given no content`)
		}
		rtQueueIsEmpty(t, db)
		settled(t, 1, 1, 1, 1)
	})

	var replaced int64
	t.Run("the content is scanned again: the inventory is replaced, the findings follow, and who reads the inventory reads the new one", func(t *testing.T) {
		renewed.Store(true)
		trivy.change(func(s *rtStub) { s.findings = rtEverywhere(rtOtherCVE) })
		before := lastContentScan(t)

		tasks := trigger(t, `,"scanners":["trivy"],"content":true`)
		require.Len(t, tasks, 1)
		assert.Equal(t, odgv2.TaskKindContent, tasks[0].Kind)
		assert.Equal(t, "trivy", tasks[0].Scanner)
		assert.Equal(t, odgv2.TaskCauseTrigger, tasks[0].Cause)
		settled(t, 2, 1, 2, 2)
		replaced = lastContentScan(t)
		require.Greater(t, replaced, before)

		assert.Equal(t, 2, registry.fetched(content), "the content was fetched again")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM artifact_sboms WHERE source = 'trivy'`), "one inventory per scanner and platform")
		assert.Equal(t, 3, rtCount(t, db, `SELECT components FROM artifact_sboms WHERE source = 'trivy'`), "the one of the new scan")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM events WHERE kind = 'scan_task.triggered' AND (data->>'content')::boolean
			AND data->>'kind' = 'content' AND data->>'scanner' = 'trivy'`), "the request is in the history as what it was")

		// The report of the new scan decides about the findings, as any report does.
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM findings WHERE datasource = 'trivy' AND resolved_at IS NOT NULL AND key LIKE '%' || $1`, rtCVE))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM findings WHERE datasource = 'trivy' AND resolved_at IS NULL AND key LIKE '%' || $1`, rtOtherCVE))
		assert.Equal(t, replaced, storetest.Value[int64](t, db, `SELECT evidence_scan_id FROM scans WHERE id = $1`, replaced),
			"and the scan has evidence of its own: its report says something else")

		// The scanners that read the inventory were asked by the commit that replaced
		// it, as the request was: at once, and for the reason of the request.
		requests := grype.seen()
		require.Len(t, requests, 2)
		assert.Equal(t, scan.TargetKindSBOM, requests[1].Target.Kind)
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner IN ('grype', 'license') AND kind = 'match' AND cause = 'trigger'
			AND details->>'components' = '3' AND id > $1`, replaced), "they were given the inventory of the new scan")
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license' AND resolved_at IS NULL`),
			"the licence of the package that is new in the inventory is a finding now")
	})

	t.Run("without scanners named, content is asked of those that take it; a scan that brings what is there changes nothing", func(t *testing.T) {
		written := findingEvents(t)
		tasks := trigger(t, `,"content":true`)
		require.Len(t, tasks, 1, "the scanners that read sboms get no task from the request")
		assert.Equal(t, "trivy", tasks[0].Scanner)
		assert.Equal(t, odgv2.TaskKindContent, tasks[0].Kind)
		settled(t, 3, 1, 2, 2)

		assert.Equal(t, 3, registry.fetched(content))
		same := lastContentScan(t)
		require.Greater(t, same, replaced)
		assert.Equal(t, replaced, storetest.Value[int64](t, db, `SELECT evidence_scan_id FROM scans WHERE id = $1`, same),
			"a report that says what the last one said references its evidence")
		assert.Equal(t, written, findingEvents(t), "and writes no finding, no assessment and no evidence")
		assert.Len(t, grype.seen(), 2, "nobody reads an inventory again that is the one it read")
	})

	t.Run("content that is asked for while the scanner matches is scanned when the match has ended", func(t *testing.T) {
		release := rtHoldScans(t, trivy, nil)
		matching := trigger(t, `,"scanners":["trivy"]`)
		require.Len(t, matching, 1)
		require.Equal(t, odgv2.TaskKindMatch, matching[0].Kind)
		eventually(t, func(c *assert.CollectT) {
			assert.Len(c, trivy.seen(), 5, "the scanner was not asked to match")
		}, "the match did not start")

		asked := trigger(t, `,"scanners":["trivy"],"content":true`)
		require.Len(t, asked, 1)
		assert.Equal(t, matching[0].ID, asked[0].ID, "there is one task per scanner and artifact")
		assert.Equal(t, odgv2.TaskKindContent, asked[0].Kind)
		assert.Equal(t, odgv2.TaskStateRunning, asked[0].State, "a worker has it, and is matching")

		release()
		settled(t, 4, 2, 2, 2)
		assert.Equal(t, 4, registry.fetched(content))
		requests := trivy.seen()
		require.Len(t, requests, 6)
		assert.Equal(t, scan.TargetKindSBOM, requests[4].Target.Kind, "the work in progress was the match it was asked for")
		assert.Equal(t, scan.TargetKindFile, requests[5].Target.Kind, "and the content followed")
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'trivy' AND kind = 'match' AND cause = 'trigger' AND id > $1`, replaced),
			"the match is recorded as the match it was, whatever its task had become")
	})
}
