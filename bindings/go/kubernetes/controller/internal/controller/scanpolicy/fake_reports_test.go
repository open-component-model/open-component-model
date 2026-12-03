package scanpolicy

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// reporting is what the fake service answers to the reads a publication of reports
// makes: what its policies report about their resources, the open findings of those
// resources, and its scanners. The lists are paged as the contract says, at most 500
// entries at once, and every request is counted.
type reporting struct {
	// reports are the resource reports of a policy, by its id.
	reports map[string][]odgv2.ResourceReport
	// findings are the open findings of a resource, by its id.
	findings map[int64][]odgv2.Finding
	scanners []odgv2.Scanner
	// failing makes the reads of findings fail.
	failing bool

	// revisions counts, by resource id, how often what the fake says about a resource
	// changed: its report, or its findings. A resource is reported with that number as
	// its revision, as the service reports one: another one whenever a reader of the
	// resource and its findings would see something else, and the same one whatever
	// becomes of the summary of its policy or of the other resources.
	revisions map[int64]int64
	// said is the report of a resource as it was stored last, encoded, by resource id.
	said map[int64]string

	reportPages  int
	findingPages int
	scannerLists int
	// queried are the resource ids of the first page of every query for findings.
	queried [][]int64
	// reportPagesOf counts the pages of resource reports by the id of their policy.
	reportPagesOf map[string]int
	// findingPagesFor are the resource ids of every page of findings that was asked for.
	findingPagesFor [][]int64
}

func newReporting() reporting {
	return reporting{
		reports: map[string][]odgv2.ResourceReport{}, findings: map[int64][]odgv2.Finding{},
		revisions: map[int64]int64{}, said: map[int64]string{},
	}
}

// revisionText is the revision of a resource whose state changed the given number of
// times.
func revisionText(changes int64) string {
	return "r" + strconv.FormatInt(changes, 10)
}

// revisionOf returns the revision the resource is reported with at present.
func (f *fakeService) revisionOf(resourceID int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return revisionText(f.reporting.revisions[resourceID])
}

// touch gives a resource a new revision without changing what is said about it: what
// the service does for a change no result shows.
func (f *fakeService) touch(resourceID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.revisions[resourceID]++
}

// reads is how often the fake was asked for what a publication reads.
type reads struct {
	ReportPages, FindingPages int
}

func (f *fakeService) reads() reads {
	f.mu.Lock()
	defer f.mu.Unlock()
	return reads{ReportPages: f.reporting.reportPages, FindingPages: f.reporting.findingPages}
}

// readsOf is how often the fake was asked for what a publication for one policy reads:
// for the resource reports of the policy with the id, and for findings of any of the
// resources with the given ids, which are those of the policy.
func (f *fakeService) readsOf(id string, resourceIDs ...int64) reads {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := reads{ReportPages: f.reporting.reportPagesOf[id]}
	for _, page := range f.reporting.findingPagesFor {
		if slices.ContainsFunc(page, func(resourceID int64) bool { return slices.Contains(resourceIDs, resourceID) }) {
			asked.FindingPages++
		}
	}
	return asked
}

// queriedResources returns the resource ids findings were asked for, per query.
func (f *fakeService) queriedResources() [][]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reporting.queried)
}

// setReports stores what a policy reports about its resources. A resource whose report
// says something else than the one stored for it before has a new revision.
func (f *fakeService) setReports(id string, reports ...odgv2.ResourceReport) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range reports {
		reports[i].PolicyID = id
		reports[i].Revision = ""
		encoded, err := json.Marshal(reports[i], runtime.JSONOptions)
		if err != nil {
			panic(err)
		}
		if resourceID := reports[i].ResourceID; f.reporting.said[resourceID] != string(encoded) {
			f.reporting.said[resourceID] = string(encoded)
			f.reporting.revisions[resourceID]++
		}
	}
	f.reporting.reports[id] = reports
}

// setFindings stores the open findings of a resource, which has a new revision with
// them.
func (f *fakeService) setFindings(resourceID int64, findings ...odgv2.Finding) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range findings {
		findings[i].ResourceID = resourceID
	}
	f.reporting.findings[resourceID] = findings
	f.reporting.revisions[resourceID]++
}

// changeFinding changes one open finding of a resource, which has a new revision with
// it.
func (f *fakeService) changeFinding(resourceID, findingID int64, change func(finding *odgv2.Finding)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.reporting.findings[resourceID] {
		if f.reporting.findings[resourceID][i].ID == findingID {
			change(&f.reporting.findings[resourceID][i])
			f.reporting.revisions[resourceID]++
			return
		}
	}
	panic(fmt.Sprintf("resource %d has no finding %d", resourceID, findingID))
}

func (f *fakeService) setScanners(scanners ...odgv2.Scanner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.scanners = scanners
}

func (f *fakeService) failFindings(failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.failing = failing
}

// pageOf cuts the page out of entries that starts at the offset the token names.
func pageOf[T any](entries []T, token string, size *int) (page []T, next string, err error) {
	offset := 0
	if token != "" {
		if offset, err = strconv.Atoi(token); err != nil || offset < 0 || offset > len(entries) {
			return nil, "", fmt.Errorf("invalid page_token %q", token)
		}
	}
	limit := 50
	if size != nil {
		limit = *size
	}
	if limit < 1 || limit > 500 {
		return nil, "", fmt.Errorf("invalid page_size %d", limit)
	}
	end := min(offset+limit, len(entries))
	if end < len(entries) {
		next = strconv.Itoa(end)
	}
	return entries[offset:end], next, nil
}

func (f *fakeService) ListResourceReports(w http.ResponseWriter, _ *http.Request, params odgv2.ListResourceReportsParams) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.reportPages++
	if params.PolicyID == nil {
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, "the fake lists the reports of one policy"))
		return
	}
	if f.reporting.reportPagesOf == nil {
		f.reporting.reportPagesOf = map[string]int{}
	}
	f.reporting.reportPagesOf[*params.PolicyID]++
	reports := slices.Clone(f.reporting.reports[*params.PolicyID])
	slices.SortFunc(reports, func(a, b odgv2.ResourceReport) int { return cmp.Compare(a.ResourceID, b.ResourceID) })
	page, next, err := pageOf(reports, cmp.Or(deref(params.PageToken), ""), params.PageSize)
	if err != nil {
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, err.Error()))
		return
	}
	listed := slices.Clone(page)
	for i := range listed {
		listed[i].Revision = revisionText(f.reporting.revisions[listed[i].ResourceID])
	}
	answer(w, http.StatusOK, odgv2.ResourceReportList{Reports: append([]odgv2.ResourceReport{}, listed...), NextPageToken: next})
}

func (f *fakeService) QueryFindings(w http.ResponseWriter, r *http.Request) {
	var request odgv2.QueryFindingsRequest
	if err := json.UnmarshalRead(r.Body, &request, json.RejectUnknownMembers(true)); err != nil {
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, err.Error()))
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.findingPages++
	f.reporting.findingPagesFor = append(f.reporting.findingPagesFor, slices.Clone(request.ResourceIds))
	if request.PageToken == "" {
		f.reporting.queried = append(f.reporting.queried, slices.Clone(request.ResourceIds))
	}
	switch {
	case f.reporting.failing:
		answer(w, http.StatusInternalServerError, failure(odgv2.ErrorCodeInternal, "the database is away"))
		return
	case len(request.ResourceIds) == 0 || len(request.ResourceIds) > 1000:
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, "the fake reads the findings of 1 to 1000 resource ids"))
		return
	}
	var findings []odgv2.Finding
	for _, id := range request.ResourceIds {
		findings = append(findings, f.reporting.findings[id]...)
	}
	// The order of the contract: what is due first, then the worst, then by id.
	slices.SortFunc(findings, func(a, b odgv2.Finding) int {
		return cmp.Or(cmp.Compare(b.EffectiveSeverityValue, a.EffectiveSeverityValue), cmp.Compare(a.ResourceID, b.ResourceID), cmp.Compare(a.ID, b.ID))
	})
	page, next, err := pageOf(findings, request.PageToken, request.PageSize)
	if err != nil {
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, err.Error()))
		return
	}
	answer(w, http.StatusOK, odgv2.FindingList{Findings: append([]odgv2.Finding{}, page...), NextPageToken: next})
}

func (f *fakeService) ListScanners(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reporting.scannerLists++
	answer(w, http.StatusOK, odgv2.ScannerList{Scanners: append([]odgv2.Scanner{}, f.reporting.scanners...)})
}

func deref[T any](value *T) T {
	if value == nil {
		var zero T
		return zero
	}
	return *value
}

// The test data of reports: one component version whose resources the policies select.

// The digest of the artifact of the test resources and the hash of the triage policy
// their findings were assessed under: 64 hex digits each, of no meaning.
var (
	testDigest       = "sha256:" + strings.Repeat("0a", 32)
	testTriagePolicy = strings.Repeat("1b", 32)
)

// day is a day of the test data, counted from one fixed day.
func day(n int) openapi_types.Date {
	return openapi_types.Date{Time: time.Date(2026, time.November, 1+n, 0, 0, 0, 0, time.UTC)}
}

// resourceReport returns what a policy of the tenant reports about the resource with
// the given id, scanned successfully by the given scanners.
func resourceReport(tenant string, resourceID int64, name string, scanners ...string) odgv2.ResourceReport {
	scannedAt := day(1).Time
	scans := make([]odgv2.ArtifactScanState, 0, len(scanners))
	for _, scanner := range scanners {
		scans = append(scans, odgv2.ArtifactScanState{
			Scanner: scanner, Status: odgv2.ScanStatusSucceeded, FinishedAt: scannedAt, SucceededAt: &scannedAt, Platforms: []string{},
		})
	}
	return odgv2.ResourceReport{
		ResourceID: resourceID,
		Tenant:     tenant,
		Resource: odgv2.TrackedResource{
			ID:          resourceID,
			FirstSeenAt: day(0).Time,
			LastSeenAt:  scannedAt,
			LastScans:   scans,
			Policies:    []string{},
			Summary:     []odgv2.ResourceFindingSummary{},
			Resource: odgv2.Resource{
				ComponentName: componentName, ComponentVersion: "1.2.3",
				Kind: odgv2.ResourceKindResource, Name: name, Version: "1.2.3", Type: "ociImage",
				Digest: testDigest, Tenant: tenant,
			},
		},
		Tasks:         []odgv2.ReportTask{},
		WorstSeverity: "CLEAN",
	}
}

// finding returns an open finding of a resource of the tenant in the data shape of its
// type, effective as the scanner rates it.
func finding(tenant string, id int64, findingType, datasource, key, severity string, value int, data map[string]any) odgv2.Finding {
	encoded, err := json.Marshal(data, runtime.JSONOptions)
	if err != nil {
		panic(err)
	}
	return odgv2.Finding{
		ID: id, Type: findingType, Datasource: datasource, Key: key,
		Data:         jsontext.Value(encoded),
		DiscoveredAt: day(2), FirstSeenAt: day(2).Time, LastSeenAt: day(3).Time,
		Severity: severity, SeverityValue: value,
		EffectiveSeverity: severity, EffectiveSeverityValue: value,
		Platforms:    []string{},
		State:        odgv2.AssessmentStateOpen,
		TriagePolicy: testTriagePolicy,
		Resource: odgv2.Resource{
			ComponentName: componentName, ComponentVersion: "1.2.3",
			Kind: odgv2.ResourceKindResource, Name: "image", Version: "1.2.3", Type: "ociImage",
			Digest: testDigest, Tenant: tenant,
		},
	}
}

// vulnerability returns an open vulnerability finding of a resource of the tenant: CVE
// number n in a package of its own.
func vulnerability(tenant string, id int64, severity string, value int) odgv2.Finding {
	cve := fmt.Sprintf("CVE-2026-%04d", id)
	pkg := fmt.Sprintf("lib%d", id)
	f := finding(tenant, id, "finding/vulnerability", "trivy", pkg+"|1.0.0|"+cve, severity, value, map[string]any{
		"package_name": pkg, "package_version": "1.0.0", "cve": cve,
		"summary": "an overflow in " + pkg, "cvss_score": 7.5,
	})
	if value > 0 {
		f.DueDate = new(day(32))
	}
	return f
}

// testRescoring is the id of the rescoring the test data is triaged with.
const testRescoring = "00000000-0000-4000-8000-000000000001"

// triaged marks a finding as rescored to a categorisation without value.
func triaged(finding *odgv2.Finding) {
	finding.EffectiveSeverity, finding.EffectiveSeverityValue = "NONE", 0
	finding.DueDate = nil
	finding.RescoringID = new(testRescoring)
}
