package store_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/triage"
)

// scannerReports holds reports of real scanners, as the CycloneDX parser reads them.
const scannerReports = "../../../../../scan/cyclonedx/testdata"

// scannerFindings returns the vulnerabilities of a report of a real scanner.
func scannerFindings(t *testing.T, name string) []scan.VulnerabilityFinding {
	t.Helper()
	f, err := os.Open(filepath.Join(scannerReports, name))
	require.NoError(t, err)
	defer f.Close()
	findings, _, err := cyclonedx.ParseVulnerabilities(f)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	return findings
}

// reportedFindingData stores findings every way the store takes them (reports of
// scanners with and without triage of their own, uploads in the shapes odg-core stores,
// a later report that says something else about some of them) and returns what every
// read of the store that hands out the data of a finding returns for them, one line
// each: what was read, a tab, and the data as it was returned.
func reportedFindingData(t *testing.T) []string {
	t.Helper()
	ctx := t.Context()
	db := storetest.New(t)
	more, err := triage.Load(strings.NewReader(`
- type: finding/sast
  categorisations:
    - {id: NONE, display_name: None, value: 0}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 14}
`))
	require.NoError(t, err)
	policy, err := triage.NewPolicy(append(triage.DefaultConfig(), more...), nil,
		triage.WithWriteback(toBlackDuck(map[string]string{"NONE": "NOT_AFFECTED"})))
	require.NoError(t, err)
	inForce(t, db, policy)
	enableWriteback(t, db, blackduck, true)

	image, other := usage("1.0.0", "img", 1), usage("1.0.0", "other", 2)
	imageRef, otherRef := upsert(t, db, image), upsert(t, db, other)
	selected(t, db, "app", "", imageRef.ID, otherRef.ID)
	artifactNames := map[int64]string{*imageRef.ArtifactID: "img", *otherRef.ArtifactID: "other"}

	// Reports of real scanners, one of them for two platforms.
	alpine := scannerFindings(t, "trivy-alpine-3.15.0-amd64.cdx.json")
	commit(t, db, *imageRef.ArtifactID, trivy, reportOf(result("linux/amd64", alpine...), result("linux/arm64", alpine[1:]...)))
	commit(t, db, *imageRef.ArtifactID, grype, reportOf(result("linux/amd64", scannerFindings(t, "grype-built-amd64.cdx.json")...)))

	// A report with everything a vulnerability can carry and with next to nothing, and a
	// finding of another type beside them.
	full := vuln("openssl", "CVE-1", 9.8)
	full.Aliases = []string{"GHSA-aaaa-bbbb-cccc", "RHSA-2026:0001"}
	full.Summary = "openssl: \"quoted\" text, a backslash \\ and a line\nbreak"
	full.Recommendation = "Upgrade openssl to version 3.0.99"
	full.URLs = []string{"https://nvd.nist.gov/vuln/detail/CVE-1", "https://example.org/advisories/1?a=b&c=d"}
	whole := vuln("zlib", "CVE-2", 5)
	second := reportOf(result("", full, whole, unscored("busybox", "CVE-3", "HIGH"), vuln("openssl-libs", "CVE-1", 9.8)))
	second.Results[0].Other = []scan.Finding{{
		Type: triage.FindingTypeLicense,
		Data: []byte(`{"package_name":"busybox","package_version":"1.0.0","license":{"name":"GPL-2.0-only"},"severity":"BLOCKER"}`),
	}}
	res, err := db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: *otherRef.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch, Report: second,
	})
	require.NoError(t, err)
	require.Equal(t, 5, res.Opened)

	// A scanner whose source has a triage state of its own for every finding.
	remediated := vuln("openssl", "CVE-1", 9.8)
	remediated.Summary = "What Black Duck says about CVE-1"
	remediated.RatingSource = "blackduck"
	remediated.Assessment = &scan.SourceAssessment{Status: "NEW", UpdatedAt: time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)}
	commit(t, db, *imageRef.ArtifactID, blackduck, reportOf(result("", remediated, vuln("zlib", "CVE-2", 5))))
	commit(t, db, *otherRef.ArtifactID, blackduck, reportOf(result("", remediated)))

	// Uploads in the shapes odg-core stores: a vulnerability as its BDBA extension wrote
	// it, with members no scanner of this service reports, and a finding of another type.
	const bdba = "bdba"
	uploads := []store.FindingUpload{
		{
			ArtifactID: *otherRef.ArtifactID, Datasource: bdba, Type: scan.FindingTypeVulnerability,
			Data: map[string]any{
				"package_name": "openssl", "package_version": "1.0.0", "base_url": "https://bdba.example.org",
				"report_url": "https://bdba.example.org/products/1", "product_id": 1, "group_id": 407, "severity": "CRITICAL",
				"cve": "CVE-1", "cvss_v3_score": 9.8, "cvss": map[string]any{"access_vector": "N", "privileges_required": "N"},
				"summary": "As BDBA has it", "filesystem_paths": []any{map[string]any{"path": "usr/lib/libssl.so", "type": "elf"}},
			},
			Platforms: []string{"linux/amd64"},
		},
		{
			ArtifactID: *otherRef.ArtifactID, Datasource: bdba, Type: scan.FindingTypeVulnerability,
			Data: map[string]any{"package_name": "zlib", "cve": "CVE-2", "cvss_score": nil, "severity": "MEDIUM", "urls": []any{}, "aliases": nil},
		},
		{
			ArtifactID: *otherRef.ArtifactID, Datasource: "sast-lint", Type: triage.FindingTypeSAST,
			Data: map[string]any{"sast_status": "no-linter", "sub_type": "local-linting", "severity": "BLOCKER", "cve": "not an advisory"},
		},
	}
	refs, _, err := db.Store.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	for _, ref := range refs {
		require.True(t, ref.Opened)
	}

	// Later reports say something else about some findings: another score and another
	// text for a vulnerability two packages have, another package URL for one finding,
	// other platforms for some, and one finding is gone.
	rated := full
	rated.CVSSScore, rated.Summary = new(7.5), "openssl: rated again"
	moved := whole
	moved.PURL = "pkg:apk/alpine/zlib@1.0.0?arch=x86_64"
	libs := vuln("openssl-libs", "CVE-1", 7.5)
	res, err = db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: *otherRef.ArtifactID, Scanner: trivy, Kind: store.ScanKindMatch, Cause: store.CauseRematch,
		Report: reportOf(result("", rated, moved, libs)),
	})
	require.NoError(t, err)
	require.Equal(t, 3, res.Changed)
	require.Equal(t, 2, res.Resolved)
	commit(t, db, *imageRef.ArtifactID, trivy, reportOf(result("linux/amd64", alpine[2:]...), result("linux/arm64", alpine...)))
	uploads[0].Data["summary"] = "As BDBA has it now"
	refs, _, err = db.Store.UpsertFindings(ctx, uploads[:1], store.UpsertFindingsOptions{Actor: "uploader"})
	require.NoError(t, err)
	require.True(t, refs[0].Changed)

	// A decision about CVE-1 in openssl, wherever it is: it keeps the finding it was made
	// on as evidence and is written back to the source that has a state for it.
	rescoring := rescore(t, db, scopeOf(image, triage.ScopeGlobal), "NONE")

	var out []string
	line := func(what string, data []byte) {
		require.NotContains(t, what, "\t")
		require.NotContains(t, string(data), "\n")
		out = append(out, what+"\t"+string(data))
	}
	name := func(f store.Finding) string {
		return artifactNames[f.ArtifactID] + " " + f.Datasource + " " + string(f.Type) + " " + f.Key
	}

	// Every finding, by its id, by its key and by many keys at once.
	var keys []store.FindingKey
	byID := map[int64]store.Finding{}
	for id := 1; id <= count(t, db, `SELECT max(id) FROM findings`); id++ {
		finding, err := db.Store.GetFinding(ctx, int64(id))
		require.NoError(t, err)
		line("finding "+name(*finding), finding.Data)
		byKey, err := db.Store.FindFinding(ctx, finding.ArtifactID, finding.Datasource, finding.Type, finding.Key)
		require.NoError(t, err)
		require.Equal(t, finding, byKey)
		keys = append(keys, store.FindingKey{ArtifactID: finding.ArtifactID, Datasource: finding.Datasource, Type: finding.Type, Key: finding.Key})
		byID[finding.ID] = *finding
	}
	found, err := db.Store.FindFindings(ctx, keys)
	require.NoError(t, err)
	require.Len(t, found, len(keys))
	for _, finding := range found {
		require.Equal(t, byID[finding.ID], finding)
	}

	// The assessments of the findings in the two usages, as they are and as they were.
	all := store.AssessmentFilter{Visible: store.AllTenants(), IncludeResolved: true}
	listed, next, err := db.Store.ListAssessments(ctx, all, store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Empty(t, next)
	require.NotEmpty(t, listed)
	for _, a := range listed {
		line("assessment "+a.Resource.Name+" "+name(a.Finding)+" "+a.State+" "+a.Severity+"/"+a.EffectiveSeverity, a.Finding.Data)
		require.Equal(t, byID[a.Finding.ID].Data, a.Finding.Data)
	}
	then, next, err := db.Store.ListAssessmentsAsOf(ctx, all, db.Now(t).Add(time.Hour), store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Empty(t, next)
	require.Len(t, then, len(listed))
	for _, a := range then {
		line("assessment as of "+a.Resource.Name+" "+name(a.Finding), a.Finding.Data)
	}

	// What a decision keeps as evidence, and what a scanner is given to write it back.
	stored, err := db.Store.GetRescoring(ctx, rescoring.ID)
	require.NoError(t, err)
	assert.Equal(t, rescoring.Evidence, stored.Evidence)
	line("evidence of the rescoring", stored.Evidence)
	for _, artifactID := range []int64{*imageRef.ArtifactID, *otherRef.ArtifactID} {
		pending, err := db.Store.PendingWritebacks(ctx, artifactID, blackduck)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		decision := pending[0].Decision()
		line("write-back "+artifactNames[artifactID]+" "+pending[0].Key+" "+decision.Status, decision.Data)
	}

	// The history of the findings that changed: what they said before.
	events, next, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: store.AllTenants(), Kinds: []string{store.EventFindingChanged}},
		store.Page{Size: store.MaxPageSize})
	require.NoError(t, err)
	require.Empty(t, next)
	require.NotEmpty(t, events)
	for i := len(events) - 1; i >= 0; i-- {
		line("event "+strconv.Itoa(len(events)-i)+" "+events[i].Actor+" "+name(byID[*events[i].FindingID]), events[i].Data)
	}
	return out
}

// findingDataGolden is what reportedFindingData returned with the store as it was before
// advisories were kept apart from findings (commit 826852bb3), when the data of a
// finding was one JSON value in one row.
const findingDataGolden = "testdata/finding_data.golden"

// Whatever reads the data of a finding gets it as its source reported it: the members
// of the occurrence and those of the advisory are put together again by every read, for
// every way a finding gets into the store. What is read has the members the store
// returned when it kept that data in one piece, each with its value byte for byte as
// it was then; only the order of the members of a finding is another.
func Test_Integration_FindingDataIsReadAsReported(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(findingDataGolden)
	require.NoError(t, err)
	want := strings.Split(strings.TrimSuffix(string(golden), "\n"), "\n")
	got := reportedFindingData(t)
	require.Len(t, got, len(want))
	// members returns the members of a JSON object with their values as they are
	// written. An object that has a member twice is not read.
	members := func(object string) map[string]jsontext.Value {
		var out map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(object), &out), object)
		require.NotNil(t, out, object)
		return out
	}
	for i := range want {
		wantRead, wantData, _ := strings.Cut(want[i], "\t")
		gotRead, gotData, _ := strings.Cut(got[i], "\t")
		require.Equal(t, wantRead, gotRead, "line %d", i+1)
		require.Equal(t, members(wantData), members(gotData), "line %d: %s", i+1, wantRead)
	}
}
