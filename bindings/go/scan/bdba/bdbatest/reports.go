package bdbatest

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// ReportCycloneDX is the type of the report that holds a product as a CycloneDX
	// document: its components, their licences and their vulnerabilities.
	ReportCycloneDX = "CYCLONEDX"
	// ReportTriages is the type of the report that holds the triages of a product as
	// VEX statements in a CycloneDX document.
	ReportTriages = "VEX_TRIAGES_CYCLONEDX"

	// ReportCreated and ReportBusy are the states of a report the server still makes.
	ReportCreated = "CREATED"
	ReportBusy    = "BUSY"
	// ReportReady is the state of a report that can be downloaded.
	ReportReady = "READY"
	// ReportFailed is the state of a report the server could not make.
	ReportFailed = "FAILED"

	// MediaTypeReportGenerate is the media type of the answer to a request for a
	// report. A request of the newer API has to name the media type of its answer in
	// its Accept header, as a real server asks.
	MediaTypeReportGenerate = "application/vnd.blackduck.sca.report-generate-1+json"
	// MediaTypeReport is the media type of the state of a report.
	MediaTypeReport = "application/vnd.blackduck.sca.report-1+json"
	// MediaTypeCycloneDX is the media type of the document of a report.
	MediaTypeCycloneDX = "application/vnd.cyclonedx+json"

	// DefaultSpecVersion is the version of CycloneDX a report is written in unless the
	// request names another.
	DefaultSpecVersion = "1.6"

	// vectorVersion begins a CVSS v3 vector that says its version, as the vectors of
	// a CycloneDX document do.
	vectorVersion = "CVSS:3"
)

// What the server writes as the state of the analysis of a triaged vulnerability, by
// the reason of the triage, and as what is done about it. How a real server maps its
// reasons is not known: this is what the names of the reasons suggest. A triage can
// say what its analysis is exported as ([Triage.State]).
var (
	statesOfReasons = map[string]string{
		"NA": "not_affected",
		"FP": "false_positive",
		"FD": "not_affected",
		"MI": "not_affected",
		"OT": "not_affected",
		"PA": "resolved",
		"VP": "resolved",
		"WF": "exploitable",
		"IG": "exploitable",
		"CO": "in_triage",
	}
	responsesOfReasons = map[string][]string{
		"WF": {"will_not_fix"},
		"VP": {"update"},
	}
)

// Report is a report as the server keeps it.
type Report struct {
	// ID is the id of the report, ProductID the id of the product it is of.
	ID, ProductID int
	// Type is the type of the report, [ReportCycloneDX] or [ReportTriages].
	Type string
	// Options are the options the request gave for the report.
	Options map[string]any
	// Status is the state of the report as the next question for it is answered.
	Status string
	// Downloads counts how often the report was downloaded.
	Downloads int
	// Deleted says that the report was deleted.
	Deleted bool
}

// report is a report on its way through the server, or done.
type report struct {
	Report
	// busy is how often the report is still said to be made.
	busy int
	// status and reason are what the making ends in.
	status, reason string
	// content is the document, made when the report was asked for.
	content []byte
}

// WithoutAPIv2 makes the server one that does not have the newer API (below /api-v2),
// and with it no reports: it answers 404 there, as an old server does.
func WithoutAPIv2() Option {
	return func(s *Server) { s.withoutAPIv2 = true }
}

// WithoutTriageReport makes the server one that does not know the report of triages
// ([ReportTriages]): it answers a request for one with 400.
func WithoutTriageReport() Option {
	return func(s *Server) { s.withoutTriageReport = true }
}

// WithAnalysisInExport makes the server write the analysis of a triaged vulnerability
// into the CycloneDX report of a product as well, not only into the report of triages.
func WithAnalysisInExport() Option {
	return func(s *Server) { s.analysisInExport = true }
}

// WithAnalysisTimes makes the server write when a triage was first recorded and last
// changed into the analysis it exports (firstIssued, lastUpdated). By default an
// exported analysis says no time, and the time of a triage is only in the format of
// BDBA itself.
func WithAnalysisTimes() Option {
	return func(s *Server) { s.analysisTimes = true }
}

// WithDetachedTriageReport makes the server write the report of triages without
// components: its statements point into the CycloneDX report of the product instead
// (BOM-Link references), as a VEX document may.
func WithDetachedTriageReport() Option {
	return func(s *Server) { s.detachedTriages = true }
}

// WithHistoricalInExport makes the server list the vulnerabilities that affect other
// versions of a component in the CycloneDX report as well. By default the report lists
// only those of the version that was found.
func WithHistoricalInExport() Option {
	return func(s *Server) { s.historicalInExport = true }
}

// WithReportProcessing sets how long the server takes to make a report, counted in
// questions: a report is busy the first questions times it is asked for. Default: 1.
func WithReportProcessing(questions int) Option {
	return func(s *Server) { s.reportProcessing = max(questions, 0) }
}

// ReportsEndIn sets what the reports of a type that follow end in: [ReportReady] by
// default, [ReportFailed] with the reason the server gives for the failure, or any
// other literal, which a report then keeps for good. An empty type is every type.
func (s *Server) ReportsEndIn(reportType, status, failReason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportEndings == nil {
		s.reportEndings = map[string][2]string{}
	}
	s.reportEndings[reportType] = [2]string{status, failReason}
}

// ReportsHold makes the reports of a type that follow hold the given document instead
// of the one the server would write from its products: a document of another server,
// or one that is not what a client reads. nil has the server write its own again.
func (s *Server) ReportsHold(reportType string, document []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportContents == nil {
		s.reportContents = map[string][]byte{}
	}
	if document == nil {
		delete(s.reportContents, reportType)
		return
	}
	s.reportContents[reportType] = slices.Clone(document)
}

// FinishReports ends the making of every report that is still made: the next question
// for it is answered with what its making ends in.
func (s *Server) FinishReports() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reports {
		r.busy = 0
	}
}

// Reports returns the reports the server was asked for, in the order they were asked
// for, those that were deleted since included.
func (s *Server) Reports() []Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	reports := make([]Report, 0, len(s.reports))
	for _, r := range s.reports {
		listed := r.Report
		listed.Status = r.status
		if r.busy > 0 {
			listed.Status = ReportBusy
		}
		reports = append(reports, listed)
	}
	return reports
}

// Remediate records that BDBA itself found a vulnerability of a component of a product
// not to apply, as it does for one that affects another architecture or a module the
// product does not hold. It is no triage: nobody is on record for it. The server
// exports it as an analysis, in the report of triages when the request asks for
// automatic remediations, with detail as its text.
func (s *Server) Remediate(id int, componentName, cve, detail string) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mustVulnerability(id, componentName, cve).remediation = detail
}

// writeAs answers with value as JSON of the given media type.
func (s *Server) writeAs(w http.ResponseWriter, status int, mediaType string, value any) {
	data, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// accepts lets a request through that names the media type of its answer, as the newer
// API asks of every request.
func (s *Server) accepts(mediaType string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), mediaType) {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxUpload))
			s.fail(w, http.StatusNotAcceptable, "Could not satisfy the request Accept header.")
			return
		}
		next(w, r)
	}
}

// createReport takes the request for a report of a product. It is answered at once;
// the report follows.
func (s *Server) createReport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ReportType    string         `json:"reportType"`
		ReportOptions map[string]any `json:"reportOptions"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxUpload))
	if err == nil {
		err = json.Unmarshal(body, &request)
	}
	if err != nil || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		s.fail(w, http.StatusBadRequest, "JSON parse error.")
		return
	}
	p := s.findProduct(w, r)
	if p == nil {
		return
	}

	options := request.ReportOptions
	option := func(name, fallback string) string {
		if value, ok := options[name].(string); ok {
			return value
		}
		return fallback
	}
	switch {
	case request.ReportType == ReportCycloneDX:
		switch {
		case options == nil:
			s.fail(w, http.StatusBadRequest, "reportOptions: This field is required.")
			return
		case option("format", "") != "JSON":
			// A real server writes XML as well; nothing here reads it.
			s.fail(w, http.StatusBadRequest, fmt.Sprintf("format: %q is not a valid choice.", option("format", "")))
			return
		case !slices.Contains([]string{"1.4", "1.5", "1.6"}, option("specVersion", DefaultSpecVersion)):
			s.fail(w, http.StatusBadRequest, fmt.Sprintf("specVersion: %q is not a valid choice.", option("specVersion", "")))
			return
		case !slices.Contains([]string{"ALL", "NO_VULNS"}, option("vulnerabilityFilter", "ALL")):
			s.fail(w, http.StatusBadRequest, fmt.Sprintf("vulnerabilityFilter: the test server does not filter by %q.", option("vulnerabilityFilter", "")))
			return
		}
	case request.ReportType == ReportTriages && !s.withoutTriageReport:
		if options == nil {
			s.fail(w, http.StatusBadRequest, "reportOptions: This field is required.")
			return
		}
	default:
		s.fail(w, http.StatusBadRequest, fmt.Sprintf("reportType: %q is not a valid choice.", request.ReportType))
		return
	}

	ending, ok := s.reportEndings[request.ReportType]
	if !ok {
		if ending, ok = s.reportEndings[""]; !ok {
			ending = [2]string{ReportReady, ""}
		}
	}
	s.reportID++
	created := &report{
		Report: Report{ID: s.reportID, ProductID: p.id, Type: request.ReportType, Options: options},
		busy:   s.reportProcessing,
		status: ending[0],
		reason: ending[1],
	}
	switch {
	case p.busy > 0 || p.status != StatusReady:
		created.status, created.reason = ReportFailed, "The product has not been analysed."
	case created.status != ReportReady:
	case s.reportContents[request.ReportType] != nil:
		created.content = s.reportContents[request.ReportType]
	default:
		var document map[string]any
		if request.ReportType == ReportTriages {
			automatic, given := options["includeAutomaticRemediations"].(bool)
			document = s.triagesDocument(p, created.ID, automatic || !given)
		} else {
			document = s.productDocument(p, created.ID, option("specVersion", DefaultSpecVersion), option("vulnerabilityFilter", "ALL") == "ALL")
		}
		if created.content, err = json.Marshal(document, runtime.JSONOptions); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.reports = append(s.reports, created)
	s.writeAs(w, http.StatusOK, MediaTypeReportGenerate, map[string]any{
		"_links":     []any{map[string]any{"href": s.public + "/api-v2/reports/" + strconv.Itoa(created.ID), "method": "GET", "rel": "report"}},
		"reportType": created.Type,
		"reportId":   created.ID,
	})
}

// findReport returns the report a request names, unless it was deleted.
func (s *Server) findReport(w http.ResponseWriter, r *http.Request) *report {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err == nil {
		for _, candidate := range s.reports {
			if candidate.ID == id && !candidate.Deleted {
				return candidate
			}
		}
	}
	s.fail(w, http.StatusNotFound, "Not found.")
	return nil
}

// report serves the state of a report.
func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	found := s.findReport(w, r)
	if found == nil {
		return
	}
	status, reason := found.status, found.reason
	if found.busy > 0 {
		found.busy--
		status, reason = ReportBusy, ""
	}
	at := s.instant().Format(time.RFC3339Nano)
	s.writeAs(w, http.StatusOK, MediaTypeReport, map[string]any{
		"_type": "report",
		"_links": []any{
			map[string]any{"href": s.public + r.URL.Path, "method": "GET", "rel": "self"},
			map[string]any{"href": s.public + r.URL.Path + "/download", "method": "GET", "rel": "download"},
		},
		"id":         found.ID,
		"user":       map[string]any{"id": 7, "_type": "user"},
		"created":    at,
		"modified":   at,
		"fileFormat": "json",
		"reportType": found.Type,
		"status":     status,
		"failReason": reason,
	})
}

// download serves the document of a report that is ready.
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	found := s.findReport(w, r)
	if found == nil {
		return
	}
	if found.busy > 0 || found.status != ReportReady {
		s.fail(w, http.StatusBadRequest, "The report is not ready.")
		return
	}
	found.Downloads++
	w.Header().Set("Content-Type", MediaTypeCycloneDX)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(found.content)
}

// deleteReport deletes a report.
func (s *Server) deleteReport(w http.ResponseWriter, r *http.Request) {
	found := s.findReport(w, r)
	if found == nil {
		return
	}
	found.Deleted, found.content = true, nil
	w.WriteHeader(http.StatusNoContent)
}

// reference returns the bom-ref of the component of a product at the given position.
func reference(position int) string {
	return "component-" + strconv.Itoa(position)
}

// serial returns the serial number of the document of a report of a product. Every
// report has its own, as every document of a real server has.
func serial(productID, reportID int) string {
	return fmt.Sprintf("urn:uuid:00000000-0000-4000-8000-%06d%06d", productID%1_000_000, reportID%1_000_000)
}

// header returns what every document of the server begins with.
func (s *Server) header(p *product, reportID int, specVersion string) map[string]any {
	return map[string]any{
		"bomFormat":    "CycloneDX",
		"specVersion":  specVersion,
		"serialNumber": serial(p.id, reportID),
		"version":      1,
		"metadata": map[string]any{
			"timestamp": s.instant().Format(time.RFC3339),
			"tools": map[string]any{"components": []any{
				map[string]any{"type": "application", "name": "Black Duck Binary Analysis"},
			}},
			"component": map[string]any{"type": "application", "bom-ref": "product-" + strconv.Itoa(p.id), "name": p.name},
		},
	}
}

// exportedComponent returns a component as a document lists it.
func exportedComponent(position int, c *component) map[string]any {
	listed := map[string]any{"type": "library", "bom-ref": reference(position), "name": c.Name}
	if c.Version != "" {
		listed["version"] = c.Version
	}
	if c.PURL != "" {
		listed["purl"] = c.PURL
	}
	if len(c.Licenses) > 0 {
		licences := make([]any, 0, len(c.Licenses))
		for _, name := range c.Licenses {
			licences = append(licences, map[string]any{"license": map[string]any{"name": name}})
		}
		listed["licenses"] = licences
	}
	return listed
}

// productDocument returns the CycloneDX document of a product: its components and,
// unless they are filtered out, their vulnerabilities. A vulnerability without an id
// is none a document can list.
func (s *Server) productDocument(p *product, reportID int, specVersion string, vulnerabilities bool) map[string]any {
	document := s.header(p, reportID, specVersion)
	components := make([]any, 0, len(p.components))
	listed := []any{}
	for position, c := range p.components {
		components = append(components, exportedComponent(position, c))
		for _, v := range c.vulnerabilities {
			if v.CVE == "" || v.Historical && !s.historicalInExport {
				continue
			}
			entry := map[string]any{
				"bom-ref": fmt.Sprintf("vulnerability-%d-%s", position, v.CVE),
				"id":      v.CVE,
				"source":  map[string]any{"name": "NVD", "url": "https://nvd.nist.gov/vuln/detail/" + v.CVE},
				"ratings": ratings(v),
				"affects": []any{map[string]any{"ref": reference(position)}},
			}
			if v.Summary != "" {
				entry["description"] = v.Summary
			}
			if analysis := s.analysis(v, true); analysis != nil && s.analysisInExport {
				entry["analysis"] = analysis
			}
			listed = append(listed, entry)
		}
	}
	document["components"] = components
	if vulnerabilities {
		document["vulnerabilities"] = listed
	}
	return document
}

// triagesDocument returns the triages of a product as a CycloneDX document of VEX
// statements: one vulnerability with its analysis per triaged vulnerability of a
// component, and the components they are about unless the report is detached.
func (s *Server) triagesDocument(p *product, reportID int, automatic bool) map[string]any {
	document := s.header(p, reportID, DefaultSpecVersion)
	components := []any{}
	statements := []any{}
	for position, c := range p.components {
		stated := false
		for _, v := range c.vulnerabilities {
			analysis := s.analysis(v, automatic)
			if analysis == nil || v.CVE == "" {
				continue
			}
			ref := reference(position)
			if s.detachedTriages {
				// The components are those of the other document of the product.
				ref = "urn:cdx:" + strings.TrimPrefix(serial(p.id, 0), "urn:uuid:") + "/1#" + ref
			}
			statements = append(statements, map[string]any{
				"id":       v.CVE,
				"source":   map[string]any{"name": "NVD", "url": "https://nvd.nist.gov/vuln/detail/" + v.CVE},
				"analysis": analysis,
				"affects":  []any{map[string]any{"ref": ref}},
			})
			stated = true
		}
		if stated && !s.detachedTriages {
			components = append(components, exportedComponent(position, c))
		}
	}
	if !s.detachedTriages {
		document["components"] = components
	}
	document["vulnerabilities"] = statements
	return document
}

// analysis returns the analysis the server exports for a vulnerability: the one its
// latest triage means, without a triage the remediation BDBA made on its own when
// those are asked for, and nil for a vulnerability nothing was decided about.
func (s *Server) analysis(v *vulnerability, automatic bool) map[string]any {
	if len(v.triages) == 0 {
		if v.remediation == "" || !automatic {
			return nil
		}
		return map[string]any{"state": "not_affected", "justification": "code_not_present", "detail": v.remediation}
	}
	latest := slices.MaxFunc(v.triages, func(a, b triage) int { return a.modified.Compare(b.modified) })
	first := slices.MinFunc(v.triages, func(a, b triage) int { return a.modified.Compare(b.modified) })
	analysis := map[string]any{"state": cmp.Or(latest.State, statesOfReasons[latest.Reason], "in_triage")}
	if latest.Description != "" {
		analysis["detail"] = latest.Description
	}
	if latest.Justification != "" {
		analysis["justification"] = latest.Justification
	}
	if response, ok := responsesOfReasons[latest.Reason]; ok {
		analysis["response"] = response
	}
	if s.analysisTimes {
		analysis["firstIssued"] = first.modified.Format(time.RFC3339Nano)
		analysis["lastUpdated"] = latest.modified.Format(time.RFC3339Nano)
	}
	return analysis
}

// ratings returns the ratings of a vulnerability as a document lists them: one per
// score the server has, the CVSS v3 one first. A vector says its version there.
func ratings(v *vulnerability) []any {
	listed := []any{}
	if v.CVSS3 > 0 && v.CVSS3 <= 10 {
		rating := map[string]any{"source": map[string]any{"name": "NVD"}, "score": v.CVSS3, "severity": severity(v.CVSS3, true), "method": "CVSSv31"}
		switch {
		case strings.HasPrefix(v.Vector3, vectorVersion):
			rating["vector"] = v.Vector3
		case v.Vector3 != "":
			rating["vector"] = vectorVersion + ".1/" + v.Vector3
		}
		listed = append(listed, rating)
	}
	if v.CVSS2 > 0 && v.CVSS2 <= 10 {
		listed = append(listed, map[string]any{"source": map[string]any{"name": "NVD"}, "score": v.CVSS2, "severity": severity(v.CVSS2, false), "method": "CVSSv2"})
	}
	return listed
}

// severity returns the severity of a CVSS base score, as CycloneDX writes it. CVSS v3
// knows a severity above high; v2 does not.
func severity(score float64, v3 bool) string {
	switch {
	case v3 && score >= 9:
		return "critical"
	case score >= 7:
		return "high"
	case score >= 4:
		return "medium"
	default:
		return "low"
	}
}
