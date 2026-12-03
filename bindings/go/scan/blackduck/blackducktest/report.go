package blackducktest

import (
	"archive/zip"
	"bytes"
	"encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// MediaTypeReport is the media type a report is asked for in.
	MediaTypeReport = "application/vnd.blackducksoftware.report-4+json"

	mediaTypeZip = "application/zip"

	// The states of a report.
	reportInProgress = "IN_PROGRESS"
	reportCompleted  = "COMPLETED"
	reportFailed     = "FAILED"
)

// reportKinds are the kinds of SBOM report the server writes, with the version of the
// specification the document says it follows.
var reportKinds = map[string]string{
	"CYCLONEDX_13": "1.3",
	"CYCLONEDX_14": "1.4",
	"CYCLONEDX_15": "1.5",
	"CYCLONEDX_16": "1.6",
}

// Report is one SBOM report the server was asked for.
type Report struct {
	// Project and Version name the project version the report is of.
	Project, Version string
	// Kind is the kind of report that was asked for, for example "CYCLONEDX_16".
	Kind string
	// Status is the state of the report: "IN_PROGRESS", "COMPLETED" or "FAILED".
	Status string
	// Downloaded tells how often the report was downloaded, Deleted whether it was
	// removed.
	Downloaded int
	Deleted    bool
}

// report is an SBOM report of a version.
type report struct {
	id      string
	version *version
	kind    string
	// questions is how often the report is still said to be in progress, end the state
	// it reaches then.
	questions int
	end       string
	archive   []byte

	downloaded int
	deleted    bool
}

func (r *report) status() string {
	if r.questions > 0 {
		return reportInProgress
	}
	return r.end
}

// ReportsEndIn sets the state the reports that follow end in: "COMPLETED" by default,
// "FAILED", or anything else.
func (s *Server) ReportsEndIn(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportEnd = status
}

// ReportsHold makes the server put change(document) into the reports that follow
// instead of the document it wrote: a report that holds something else than a client
// expects. A nil change puts in the document again.
func (s *Server) ReportsHold(change func(document []byte) []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportDocument = change
}

// Reports returns the SBOM reports the server was asked for, in the order of the
// requests.
func (s *Server) Reports() []Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	reports := make([]Report, 0, len(s.written))
	for _, r := range s.written {
		reports = append(reports, Report{
			Project: r.version.project.name, Version: r.version.name,
			Kind: r.kind, Status: r.status(), Downloaded: r.downloaded, Deleted: r.deleted,
		})
	}
	return reports
}

// createReport serves the request for an SBOM report of a version: the report is
// written from what the version holds now, and where it is to be asked for is the
// Location of the answer.
func (s *Server) createReport(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, maxUpload))
	if !s.reports {
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "the server has no "+r.Method+" "+r.URL.Path)
		return
	}
	v := s.findVersion(w, r)
	if v == nil {
		return
	}
	var asked struct {
		Format string `json:"reportFormat"`
		Kind   string `json:"sbomType"`
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case contentType != MediaTypeReport:
		s.fail(w, http.StatusUnsupportedMediaType, mediaTypeJSON, "{core.rest.unsupported_media_type}", "a report is asked for as "+MediaTypeReport)
		return
	case json.Unmarshal(body, &asked) != nil:
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{core.rest.invalid}", "the request for a report cannot be read")
		return
	}
	specVersion, known := reportKinds[asked.Kind]
	if !known || asked.Format != "JSON" {
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{core.rest.invalid}",
			"this server writes CycloneDX reports in the format JSON only, not sbomType "+asked.Kind+" in the format "+asked.Format)
		return
	}

	document := s.cycloneDX(v, specVersion)
	if s.reportDocument != nil {
		document = s.reportDocument(document)
	}
	written := &report{
		id:        s.id(),
		version:   v,
		kind:      asked.Kind,
		questions: s.reportQuestions,
		end:       s.reportEnd,
		archive:   s.archive(v, asked.Kind, document),
	}
	s.written = append(s.written, written)
	w.Header().Set("Location", s.href(s.versionPath(v)+"/reports/"+written.id))
	w.WriteHeader(http.StatusCreated)
}

// findReport returns the report a request names in its path.
func (s *Server) findReport(w http.ResponseWriter, r *http.Request) *report {
	v := s.findVersion(w, r)
	if v == nil {
		return nil
	}
	for _, written := range s.written {
		if written.version == v && written.id == r.PathValue("report") && !written.deleted {
			return written
		}
	}
	s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "no such report")
	return nil
}

func (s *Server) reportState(w http.ResponseWriter, r *http.Request) {
	written := s.findReport(w, r)
	if written == nil {
		return
	}
	status := written.status()
	if written.questions > 0 {
		written.questions--
	}
	path := s.versionPath(written.version) + "/reports/" + written.id
	s.write(w, http.StatusOK, MediaTypeReport, map[string]any{
		"status":       status,
		"reportFormat": "JSON",
		"reportType":   "SBOM",
		"fileName":     written.version.project.name + "-" + written.version.name + ".zip",
		"_meta": map[string]any{"href": s.href(path), "links": []any{
			map[string]any{"rel": "download", "href": s.href(path + "/download")},
		}},
	})
}

func (s *Server) downloadReport(w http.ResponseWriter, r *http.Request) {
	written := s.findReport(w, r)
	switch {
	case written == nil:
	case written.status() != reportCompleted:
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "the report is not written")
	case !strings.Contains(r.Header.Get("Accept"), mediaTypeZip):
		s.fail(w, http.StatusNotAcceptable, mediaTypeJSON, "{core.rest.not_acceptable}", "a report is downloaded as "+mediaTypeZip)
	default:
		written.downloaded++
		w.Header().Set("Content-Type", mediaTypeZip)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(written.archive)
	}
}

func (s *Server) deleteReport(w http.ResponseWriter, r *http.Request) {
	written := s.findReport(w, r)
	if written == nil {
		return
	}
	written.deleted = true
	w.WriteHeader(http.StatusNoContent)
}

// archive returns the ZIP archive a report is downloaded as: one directory with the
// document in it.
func (s *Server) archive(v *version, kind string, document []byte) []byte {
	var buffer bytes.Buffer
	packed := zip.NewWriter(&buffer)
	directory := v.project.name + "-" + v.name[:min(len(v.name), 12)]
	file, err := packed.Create(directory + "/sbom-" + strings.ToLower(kind) + ".json")
	if err == nil {
		_, err = file.Write(document)
	}
	if closeErr := packed.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		s.tb.Errorf("blackducktest: writing the archive of a report: %v", err)
	}
	return buffer.Bytes()
}

// The remediation statuses as the analysis of a CycloneDX report states them. A status
// that is not named is in no report.
var analyses = map[string]map[string]any{
	"AFFECTED":             {"state": "exploitable"},
	"REMEDIATION_REQUIRED": {"state": "exploitable"},
	"MITIGATED":            {"state": "not_affected", "justification": "protected_by_mitigating_control"},
	"NOT_AFFECTED":         {"state": "not_affected"},
	"NEEDS_REVIEW":         {"state": "in_triage"},
	"NEW":                  {"state": "in_triage"},
	"UNDER_INVESTIGATION":  {"state": "in_triage"},
	"PATCHED":              {"state": "resolved"},
	"REMEDIATION_COMPLETE": {"state": "resolved"},
}

// cycloneDX writes the CycloneDX report of a version, the way a Black Duck server does
// as far as its documentation says:
//
//   - Every component version of the BOM is a component, once per origin, with the
//     version "Unknown" when Black Duck knows none.
//   - Since 2025.10.0 a vulnerability has its rating with method and vector and the
//     analysis its remediation status stands for, and vulnerabilities that are
//     remediated as "IGNORED" or "DUPLICATE" are left out, as are, before 2026.1.1,
//     those that are "NEW". Older servers list every vulnerability, without analysis
//     and vector.
//   - A server whose SBOM template leaves vulnerabilities out lists none
//     ([WithoutReportVulnerabilities]).
//
// It models that behaviour of the server and nothing else: it is no writer of CycloneDX
// for anything of Open Delivery Gear.
func (s *Server) cycloneDX(v *version, specVersion string) []byte {
	enhanced := s.since(2025, 10, 0)
	components := []any{}
	vulnerabilities := []any{}
	for _, e := range v.entries {
		ref := e.componentVersionID + "/" + e.originID
		component := map[string]any{
			"type":    "library",
			"bom-ref": ref,
			"name":    e.Component,
			"version": e.Version,
			"properties": []any{
				map[string]any{"name": "BlackDuck-ComponentVersion", "value": e.componentVersionID},
				map[string]any{"name": "BlackDuck-ComponentOrigin", "value": e.OriginID},
			},
		}
		if e.Version == "" {
			component["version"] = "Unknown"
		}
		if e.PackageURL != "" {
			component["purl"] = e.PackageURL
		}
		components = append(components, component)

		analysis, stated := analyses[e.status]
		if !s.reportVulnerabilities || (enhanced && (!stated || (e.status == "NEW" && !s.since(2026, 1, 1)))) {
			continue
		}
		rating := map[string]any{"source": map[string]any{"name": source(e.ID)}}
		switch {
		case e.OverallScore != nil:
			rating["score"] = *e.OverallScore
		case e.BaseScore != nil:
			rating["score"] = *e.BaseScore
		}
		if e.Severity != "" {
			rating["severity"] = strings.ToLower(e.Severity)
		}
		vulnerability := map[string]any{
			"id":          e.ID,
			"source":      map[string]any{"name": source(e.ID)},
			"description": e.Description,
			"affects":     []any{map[string]any{"ref": ref}},
		}
		if enhanced {
			vulnerability["analysis"] = analysis
			if e.Vector != "" {
				rating["method"] = "CVSSv31"
				rating["vector"] = e.Vector
			}
		}
		if len(rating) > 1 {
			vulnerability["ratings"] = []any{rating}
		}
		vulnerabilities = append(vulnerabilities, vulnerability)
	}

	document := map[string]any{
		"bomFormat":    "CycloneDX",
		"specVersion":  specVersion,
		"serialNumber": "urn:uuid:" + s.id(),
		"version":      1,
		"metadata": map[string]any{
			"timestamp": s.instant().Format(timeLayout),
			"component": map[string]any{"type": "application", "bom-ref": v.id, "name": v.project.name, "version": v.name},
		},
		"components": components,
	}
	if s.reportVulnerabilities {
		document["vulnerabilities"] = vulnerabilities
	}
	written, err := json.Marshal(document, runtime.JSONOptions)
	if err != nil {
		s.tb.Errorf("blackducktest: writing a report: %v", err)
	}
	return slices.Clip(written)
}
