package blackducktest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// DefaultVersion is the version a server says it has unless [WithVersion] says
	// otherwise.
	DefaultVersion = "2026.1.1"
	// DefaultUser is the name of the user the API token belongs to unless [WithUser]
	// says otherwise: the user new remediations are created by.
	DefaultUser = "odg-scanner"
	// DefaultAPIToken is the API token a server accepts unless [WithAPIToken] says
	// otherwise.
	DefaultAPIToken = "blackducktest"

	// MediaTypeBOM is the media type the status of a BOM and the vulnerable components
	// are served in, and have to be asked for in.
	MediaTypeBOM = "application/vnd.blackducksoftware.bill-of-materials-6+json"
	// MediaTypeCycloneDX is the media type of the documents the server imports.
	MediaTypeCycloneDX = "application/vnd.cyclonedx"

	// NotificationVulnerability is the type of the notifications about vulnerabilities
	// that were added to or removed from a component.
	NotificationVulnerability = "VULNERABILITY"
	// NotificationBOMComputed is the type of the notification the server creates when
	// the BOM of an import has been built.
	NotificationBOMComputed = "VERSION_BOM_CODE_LOCATION_BOM_COMPUTED"

	mediaTypeUser   = "application/vnd.blackducksoftware.user-4+json"
	mediaTypeStatus = "application/vnd.blackducksoftware.status-4+json"
	mediaTypeJSON   = "application/json"

	// timeLayout is how the server writes instants and wants the dates of a
	// notification query: UTC with milliseconds.
	timeLayout = "2006-01-02T15:04:05.000Z"

	// tokenLifetime is how long a bearer token is said to live. The server does not
	// watch a clock: tokens end when a test says so.
	tokenLifetime = 2 * time.Hour

	// maxUpload bounds what the server reads of an import.
	maxUpload = 256 << 20

	// The states of a scan and of a BOM with regard to a scan.
	stateStarted      = "STARTED"
	stateSuccess      = "SUCCESS"
	stateFailure      = "FAILURE"
	statusNotIncluded = "NOT_INCLUDED"
	statusBuilding    = "BUILDING"
	// The states of the BOM of a version as a whole.
	versionProcessing = "PROCESSING"
	versionUpToDate   = "UP_TO_DATE"
	versionWithErrors = "UP_TO_DATE_WITH_ERRORS"
)

// Finding is one vulnerability of one component version as Black Duck knows it.
type Finding struct {
	// Component and Version name the component version. Both are needed, except that a
	// component Black Duck does not know the version of has none.
	Component, Version string
	// OriginID names the origin of the component version. Entries that differ in
	// nothing but their origin are entries of their own.
	OriginID string
	// PackageURL is the package URL of the component version, "" to give none.
	PackageURL string
	// ID is the id of the vulnerability, a CVE or a BDSA id.
	ID string
	// Related is the id of the vulnerability of the other source that describes the
	// same issue, "" for none. It is served as a URL.
	Related string
	// OverallScore and BaseScore are CVSS scores, nil to give none.
	OverallScore, BaseScore *float64
	// Severity is the severity literal, for example "HIGH".
	Severity string
	// Description describes the vulnerability.
	Description string
	// Vector is the CVSS vector of the vulnerability with its prefix, for example
	// "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"; "" to give none. The list of
	// vulnerable components has no vector: only the SBOM report says it.
	Vector string
}

// Remediation is a change of the remediation of a vulnerable component.
type Remediation struct {
	// Status is the new status literal, for example "NOT_AFFECTED".
	Status string
	// Comment is the new comment.
	Comment string
	// By is the name of the user who makes the change.
	By string
}

// Import is one document the server was given.
type Import struct {
	// Project and Version are the names the request gave.
	Project, Version string
	// FileName and MediaType are those of the uploaded file.
	FileName, MediaType string
	// Document is the uploaded file.
	Document []byte
	// ScanName is the name the server gave the scan.
	ScanName string
}

// Request is one request the server received.
type Request struct {
	Method, Path string
	Query        url.Values
	// Accept is the Accept header of the request.
	Accept string
}

// Option configures [New].
type Option func(*Server)

// WithVersion sets the version the server says it has.
func WithVersion(version string) Option {
	return func(s *Server) { s.version = version }
}

// WithUser sets the name of the user the API token belongs to.
func WithUser(name string) Option {
	return func(s *Server) { s.user = name }
}

// WithAPIToken sets the API token the server accepts.
func WithAPIToken(token string) Option {
	return func(s *Server) { s.APIToken = token }
}

// WithProcessing sets how long the server takes to process an import, counted in
// questions: the latest scan of an import is "STARTED" the first reading times it is
// asked for, and the BOM is not built the first building times its status is asked
// for after that. Default: 1 and 2.
func WithProcessing(reading, building int) Option {
	return func(s *Server) { s.reading, s.building = max(reading, 0), max(building, 0) }
}

// WithCreationDelay makes a version an import created appear only after its project
// has been asked for versions lookups times. Default: 0.
func WithCreationDelay(lookups int) Option {
	return func(s *Server) { s.creationDelay = max(lookups, 0) }
}

// WithoutScanBOMStatus makes the server one older than 2022.10.0, which does not tell
// the status of a BOM per scan (404). The status of the BOM of a version as a whole
// then reads "UP_TO_DATE" once before the server begins to build the BOM of an import,
// which is what makes that status unsafe to rely on when it is read once.
func WithoutScanBOMStatus() Option {
	return func(s *Server) { s.perScan = false }
}

// WithMaxPageSize sets the largest page the server returns, whatever limit a request
// names. Default: 1000, as on a real server.
func WithMaxPageSize(items int) Option {
	return func(s *Server) { s.maxPage = max(items, 1) }
}

// WithScanNameSuffix makes the server append suffix to the name of every scan, the way
// a real server appends " spdx/sbom" to the scans of SPDX documents.
func WithScanNameSuffix(suffix string) Option {
	return func(s *Server) { s.nameSuffix = suffix }
}

// WithPublicURL makes the server name its resources under base instead of under the
// URL it is reached at: a server behind a proxy that knows itself by another name.
func WithPublicURL(base string) Option {
	return func(s *Server) { s.public = strings.TrimRight(base, "/") }
}

// WithClock sets the clock of the server. Default: [time.Now].
func WithClock(now func() time.Time) Option {
	return func(s *Server) { s.now = now }
}

// WithoutReports makes the server one that writes no SBOM reports: it does not know
// the call (404).
func WithoutReports() Option {
	return func(s *Server) { s.reports = false }
}

// WithReportProcessing sets how long the server takes to write an SBOM report, counted
// in questions: a report is "IN_PROGRESS" the first questions times it is asked for.
// Default: 1.
func WithReportProcessing(questions int) Option {
	return func(s *Server) { s.reportQuestions = max(questions, 0) }
}

// WithoutReportVulnerabilities makes the server write SBOM reports that list no
// vulnerabilities: one whose SBOM template leaves them out.
func WithoutReportVulnerabilities() Option {
	return func(s *Server) { s.reportVulnerabilities = false }
}

// WithCommentLimit makes the server refuse a remediation whose comment is longer than
// characters (400). Default: no limit.
func WithCommentLimit(characters int) Option {
	return func(s *Server) { s.commentLimit = max(characters, 0) }
}

// Server is a Black Duck server for tests. Its methods are safe for concurrent use
// with each other and with requests; those that change something for a version fail
// the test when the version does not exist.
type Server struct {
	// URL is the base URL of the server.
	URL string
	// APIToken is the API token the server accepted when it was started.
	APIToken string

	tb     testing.TB
	server *httptest.Server

	mu sync.Mutex

	version, user string
	public        string
	nameSuffix    string
	now           func() time.Time
	maxPage       int
	perScan       bool
	reading       int
	building      int
	creationDelay int

	// What the server does about SBOM reports and remediations that are written.
	reports               bool
	reportQuestions       int
	reportVulnerabilities bool
	reportEnd             string
	reportDocument        func(document []byte) []byte
	commentLimit          int

	// What the imports that follow end in.
	endState, endStatus, endMessage string

	token   string
	bearers map[string]struct{}
	issued  int
	nextID  int

	knowledge     []Finding
	projects      []*project
	locations     []*location
	notifications []*notification
	imports       []Import
	requests      []Request
	written       []*report
	updates       []Update

	rejections   int
	rejectStatus int
	rejectRetry  string
	rejected     int
	// rejectMethod and rejectSuffix name the requests that are turned away: all when
	// both are empty.
	rejectMethod, rejectSuffix string
}

type project struct {
	id, name string
	versions []*version
}

type version struct {
	id, name string
	project  *project
	// hidden is how often the versions of the project are still listed without it.
	hidden  int
	entries []*entry
}

// entry is a vulnerable component of a version with its remediation.
type entry struct {
	Finding
	componentID, componentVersionID, originID string

	status, comment      string
	createdAt, updatedAt time.Time
	createdBy, updatedBy string
	justification        string
}

// location is a code location with its latest scan.
type location struct {
	id, name string
	version  *version
	created  time.Time
	scan     *scanRun
}

// scanRun is one import on its way through the server.
type scanRun struct {
	id string
	// reading and building are the questions still answered with "not yet".
	reading, building int
	// state and status are what the scan and its BOM end in.
	state, status, message string
	// stale tells that a server without a status per scan has said "up to date" once
	// before it began to build the BOM.
	stale bool
	built bool
	// knowledge is what the BOM holds once it is built.
	knowledge []Finding
}

type notification struct {
	id      string
	kind    string
	created time.Time
	content map[string]any
}

// New starts a server. It is closed when the test ends.
func New(tb testing.TB, opts ...Option) *Server {
	tb.Helper()
	s := &Server{
		APIToken:  DefaultAPIToken,
		tb:        tb,
		version:   DefaultVersion,
		user:      DefaultUser,
		now:       time.Now,
		maxPage:   1000,
		perScan:   true,
		reading:   1,
		building:  2,
		endState:  stateSuccess,
		endStatus: stateSuccess,

		reports:               true,
		reportQuestions:       1,
		reportVulnerabilities: true,
		reportEnd:             reportCompleted,
		bearers:               map[string]struct{}{},
	}
	for _, opt := range opts {
		opt(s)
	}
	s.token = s.APIToken

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/tokens/authenticate", s.authenticate)
	mux.HandleFunc("GET /api/current-version", s.currentVersion)
	mux.HandleFunc("GET /api/projects", s.authenticated(s.listProjects))
	mux.HandleFunc("GET /api/projects/{project}/versions", s.authenticated(s.listVersions))
	mux.HandleFunc("GET /api/projects/{project}/versions/{version}/bom-status", s.authenticated(s.versionBOMStatus))
	mux.HandleFunc("GET /api/projects/{project}/versions/{version}/bom-status/{scan}", s.authenticated(s.scanBOMStatus))
	mux.HandleFunc("GET /api/projects/{project}/versions/{version}/vulnerable-bom-components", s.authenticated(s.vulnerableComponents))
	mux.HandleFunc("POST /api/scan/data", s.authenticated(s.importSBOM))
	mux.HandleFunc("GET /api/codelocations", s.authenticated(s.listCodeLocations))
	mux.HandleFunc("GET /api/codelocations/{location}/latest-scan-summary", s.authenticated(s.latestScan))
	mux.HandleFunc("GET /api/notifications", s.authenticated(s.listNotifications))
	mux.HandleFunc("PUT /api/projects/{project}/versions/{version}/components/{component}/versions/{componentVersion}/origins/{origin}/vulnerabilities/{vulnerability}/remediation",
		s.authenticated(s.updateRemediation))
	mux.HandleFunc("POST /api/projects/{project}/versions/{version}/sbom-reports", s.authenticated(s.createReport))
	mux.HandleFunc("GET /api/projects/{project}/versions/{version}/reports/{report}", s.authenticated(s.reportState))
	mux.HandleFunc("GET /api/projects/{project}/versions/{version}/reports/{report}/download.zip", s.authenticated(s.downloadReport))
	mux.HandleFunc("DELETE /api/projects/{project}/versions/{version}/reports/{report}", s.authenticated(s.deleteReport))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "the server has no "+r.Method+" "+r.URL.Path)
	})

	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One request at a time: the state of the server is simple to reason about.
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Accept: r.Header.Get("Accept")})
		if s.rejections > 0 && (s.rejectMethod == "" || s.rejectMethod == r.Method) && strings.HasSuffix(r.URL.Path, s.rejectSuffix) {
			s.rejections--
			s.rejected++
			// The body is read to its end: the client is told as a whole, not cut off.
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxUpload))
			if s.rejectRetry != "" {
				w.Header().Set("Retry-After", s.rejectRetry)
			}
			s.fail(w, s.rejectStatus, mediaTypeJSON, "{core.rest.rejected}", "the server turns the request away")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	tb.Cleanup(s.server.Close)
	s.URL = s.server.URL
	if s.public == "" {
		s.public = s.URL
	}
	return s
}

// SetFindings says what Black Duck knows: the vulnerable components the BOM of every
// import that follows holds, whatever the imported document lists. Without findings an
// import matches no component and gets no BOM.
func (s *Server) SetFindings(findings ...Finding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.knowledge = slices.Clone(findings)
}

// ImportsEndIn sets what the imports that follow end in: the state of the scan
// ("SUCCESS" by default, "FAILURE", or anything else) with its message, and the status
// of the BOM with regard to the scan ("SUCCESS" by default, "FAILURE", or anything
// else). A server without a status per scan reports a failed BOM as
// "UP_TO_DATE_WITH_ERRORS" and any other literal as it is.
func (s *Server) ImportsEndIn(scanState, bomStatus, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endState, s.endStatus, s.endMessage = scanState, bomStatus, message
}

// ExpireTokens ends every bearer token the server has issued. A request with one is
// answered 401 until the client has authenticated again.
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.bearers)
}

// SetAPIToken replaces the API token the server accepts and ends every bearer token:
// the token a client holds has been revoked.
func (s *Server) SetAPIToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	clear(s.bearers)
}

// RejectNext makes the server answer the next requests requests, whatever they are,
// with the given status and, unless it is empty, the given Retry-After header.
func (s *Server) RejectNext(requests, status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections, s.rejectStatus, s.rejectRetry = requests, status, retryAfter
	s.rejectMethod, s.rejectSuffix = "", ""
}

// RejectNextTo makes the server turn away the next requests that have the given method
// and a path ending with pathSuffix, as many of them as requests says: they are answered
// with the given status and, unless it is empty, the given Retry-After header. Every
// other request is served.
func (s *Server) RejectNextTo(method, pathSuffix string, requests, status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections, s.rejectStatus, s.rejectRetry = requests, status, retryAfter
	s.rejectMethod, s.rejectSuffix = method, pathSuffix
}

// Rejected returns how many requests the server has turned away because of
// [Server.RejectNext].
func (s *Server) Rejected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

// AddFinding adds a vulnerable component to the BOM of a version, as an update of what
// Black Duck knows does, and creates the notification that announces it.
func (s *Server) AddFinding(projectName, versionName string, finding Finding) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.mustVersion(projectName, versionName)
	added := s.addEntry(v, finding)
	s.notifyVulnerability(v, added, "newVulnerabilityIds")
}

// DropFinding removes the vulnerability with the given id from the component with the
// given name in the BOM of a version, with every origin it has, as an update of what
// Black Duck knows does, and creates the notification that announces it.
func (s *Server) DropFinding(projectName, versionName, component, id string) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.mustVersion(projectName, versionName)
	var dropped *entry
	v.entries = slices.DeleteFunc(v.entries, func(e *entry) bool {
		if e.Component != component || e.ID != id {
			return false
		}
		dropped = e
		return true
	})
	if dropped == nil {
		s.tb.Fatalf("blackducktest: version %q of project %q has no vulnerability %s of component %q", versionName, projectName, id, component)
	}
	s.notifyVulnerability(v, dropped, "deletedVulnerabilityIds")
}

// Remediate changes the remediation of the vulnerability with the given id of the
// component with the given name in the BOM of a version, for every origin it has, the
// way a person does in Black Duck: the remediation is updated now, by that person. No
// notification is created: Black Duck announces no changed remediation.
func (s *Server) Remediate(projectName, versionName, component, id string, change Remediation) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.mustEntries(projectName, versionName, component, id) {
		s.change(e, change.Status, change.Comment, "", change.By)
	}
}

// AutoRemediate changes the remediation the way the security advisories of Black Duck
// do on their own: the status becomes "IGNORED" with a comment that begins with "BDSA
// Auto-remediated:", updated a moment after the remediation was created and under the
// name of the user who scanned. No notification is created.
func (s *Server) AutoRemediate(projectName, versionName, component, id string) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.mustEntries(projectName, versionName, component, id) {
		e.status = "IGNORED"
		e.comment = fmt.Sprintf("BDSA Auto-remediated: %s is related to a vulnerability of %s, but the BDSA team has determined that this component version is not affected.", id, component)
		e.updatedAt = e.createdAt.Add(time.Second)
	}
}

// Notify creates a vulnerability notification for a version without changing its BOM:
// what Black Duck sends when the mapping between a CVE and a BDSA entry changes.
func (s *Server) Notify(projectName, versionName string) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyVulnerability(s.mustVersion(projectName, versionName), nil, "updatedVulnerabilityIds")
}

// NotifyForeign creates a vulnerability notification about a project version the
// server does not keep: a notification about a project somebody else made.
func (s *Server) NotifyForeign(projectName, versionName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	foreign := &version{id: s.id(), name: versionName, project: &project{id: s.id(), name: projectName}}
	s.notifyVulnerability(foreign, nil, "newVulnerabilityIds")
}

// Imports returns the documents the server was given, in the order it got them.
func (s *Server) Imports() []Import {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.imports)
}

// Requests returns the requests the server received, in the order it got them.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Count returns how many requests with the given method the server received whose path
// ends with pathSuffix.
func (s *Server) Count(method, pathSuffix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, request := range s.requests {
		if request.Method == method && strings.HasSuffix(request.Path, pathSuffix) {
			count++
		}
	}
	return count
}

// Versions returns the names of the versions of the project with the given name, in
// the order they were created.
func (s *Server) Versions(projectName string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, p := range s.projects {
		if p.name == projectName {
			for _, v := range p.versions {
				names = append(names, v.name)
			}
		}
	}
	return names
}

// instant returns the time of the clock the way the server records instants: in whole
// milliseconds.
func (s *Server) instant() time.Time {
	return s.now().UTC().Truncate(time.Millisecond)
}

// announced returns the instant a notification is created at: the next whole
// millisecond, so that a notification is never earlier than the clock.
func (s *Server) announced() time.Time {
	return s.instant().Add(time.Millisecond)
}

// id returns an id no other resource of the server has.
func (s *Server) id() string {
	s.nextID++
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", s.nextID, s.nextID)
}

func (s *Server) href(path string) string {
	return s.public + path
}

func (s *Server) mustVersion(projectName, versionName string) *version {
	s.tb.Helper()
	for _, p := range s.projects {
		if p.name != projectName {
			continue
		}
		for _, v := range p.versions {
			if v.name == versionName {
				return v
			}
		}
	}
	s.tb.Fatalf("blackducktest: project %q has no version %q", projectName, versionName)
	return nil
}

func (s *Server) mustEntries(projectName, versionName, component, id string) []*entry {
	s.tb.Helper()
	var found []*entry
	for _, e := range s.mustVersion(projectName, versionName).entries {
		if e.Component == component && e.ID == id {
			found = append(found, e)
		}
	}
	if len(found) == 0 {
		s.tb.Fatalf("blackducktest: version %q of project %q has no vulnerability %s of component %q", versionName, projectName, id, component)
	}
	return found
}

// addEntry puts a finding into the BOM of a version, with the remediation Black Duck
// gives a vulnerability it has just found. A finding the BOM holds already stays as it
// is, with its remediation.
func (s *Server) addEntry(v *version, finding Finding) *entry {
	for _, e := range v.entries {
		if e.Component == finding.Component && e.Version == finding.Version && e.OriginID == finding.OriginID && e.ID == finding.ID {
			return e
		}
	}
	at := s.instant()
	added := &entry{
		Finding:            finding,
		componentID:        s.id(),
		componentVersionID: s.id(),
		originID:           s.id(),
		status:             "NEW",
		createdAt:          at,
		updatedAt:          at,
		createdBy:          s.user,
		updatedBy:          s.user,
	}
	v.entries = append(v.entries, added)
	return added
}

func (s *Server) versionPath(v *version) string {
	return "/api/projects/" + v.project.id + "/versions/" + v.id
}

// notifyVulnerability creates a vulnerability notification for a version. about is the
// entry it is about, nil for none; list is the member of the content that names it.
func (s *Server) notifyVulnerability(v *version, about *entry, list string) {
	content := map[string]any{
		"newVulnerabilityIds":     []any{},
		"updatedVulnerabilityIds": []any{},
		"deletedVulnerabilityIds": []any{},
		"affectedProjectVersions": []any{map[string]any{
			"projectName":        v.project.name,
			"projectVersionName": v.name,
			"projectVersion":     s.href(s.versionPath(v)),
		}},
	}
	if about != nil {
		content["componentName"] = about.Component
		content["versionName"] = about.Version
		content[list] = []any{map[string]any{
			"source":          source(about.ID),
			"vulnerabilityId": about.ID,
			"vulnerability":   s.href("/api/vulnerabilities/" + about.ID),
			"severity":        about.Severity,
		}}
	}
	s.notifications = append(s.notifications, &notification{id: s.id(), kind: NotificationVulnerability, created: s.announced(), content: content})
}

// source returns the source of a vulnerability: Black Duck's own advisories or the NVD.
func source(id string) string {
	if strings.HasPrefix(id, "BDSA-") {
		return "BDSA"
	}
	return "NVD"
}

// write answers a request with a JSON value.
func (s *Server) write(w http.ResponseWriter, status int, contentType string, value any) {
	body, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		s.tb.Errorf("blackducktest: writing an answer: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// fail answers a request with an error the way Black Duck does.
func (s *Server) fail(w http.ResponseWriter, status int, contentType, code, message string) {
	s.write(w, status, contentType, map[string]any{"errorCode": code, "errorMessage": message, "arguments": []any{}})
}

// page returns the bounds of the page of a list of total items a request asks for.
func (s *Server) page(r *http.Request, total int) (from, to int) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 10
	}
	limit = min(limit, s.maxPage)
	offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
	if err != nil || offset < 0 {
		offset = 0
	}
	from = min(offset, total)
	return from, min(from+limit, total)
}

// list answers a request for a list with the page it asks for.
func (s *Server) list(w http.ResponseWriter, r *http.Request, contentType string, items []any) {
	from, to := s.page(r, len(items))
	s.write(w, http.StatusOK, contentType, map[string]any{
		"totalCount": len(items),
		"items":      items[from:to],
		"_meta":      map[string]any{"href": s.href(r.URL.Path), "links": []any{}},
	})
}

// filter returns what a request filters the given member by ("q=name:value"), and
// whether it filters at all. The filter matches every name that contains the value,
// whatever its case.
func filter(r *http.Request, member string) (func(name string) bool, bool) {
	for _, q := range r.URL.Query()["q"] {
		if value, ok := strings.CutPrefix(q, member+":"); ok {
			value = strings.ToLower(value)
			return func(name string) bool { return strings.Contains(strings.ToLower(name), value) }, true
		}
	}
	return func(string) bool { return true }, false
}

// authenticated wraps a handler that needs a bearer token.
func (s *Server) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, issued := s.bearers[bearer]; !ok || !issued {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxUpload))
			s.fail(w, http.StatusUnauthorized, mediaTypeUser, "{core.rest.unauthorized}", "Unauthorized")
			return
		}
		next(w, r)
	}
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "token ")
	if !ok || token == "" || token != s.token {
		s.fail(w, http.StatusUnauthorized, mediaTypeUser, "{core.rest.unauthorized}", "Unauthorized")
		return
	}
	s.issued++
	bearer := fmt.Sprintf("bearer-%d", s.issued)
	s.bearers[bearer] = struct{}{}
	s.write(w, http.StatusOK, mediaTypeUser, map[string]any{
		"bearerToken":           bearer,
		"expiresInMilliseconds": tokenLifetime.Milliseconds(),
	})
}

func (s *Server) currentVersion(w http.ResponseWriter, _ *http.Request) {
	s.write(w, http.StatusOK, mediaTypeStatus, map[string]any{
		"version": s.version,
		"_meta":   map[string]any{"href": s.href("/api/current-version"), "links": []any{}},
	})
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	matches, _ := filter(r, "name")
	var items []any
	for _, p := range s.projects {
		if matches(p.name) {
			items = append(items, map[string]any{
				"name": p.name,
				"_meta": map[string]any{"href": s.href("/api/projects/" + p.id), "links": []any{
					map[string]any{"rel": "versions", "href": s.href("/api/projects/" + p.id + "/versions")},
				}},
			})
		}
	}
	s.list(w, r, mediaTypeJSON, items)
}

func (s *Server) listVersions(w http.ResponseWriter, r *http.Request) {
	var found *project
	for _, p := range s.projects {
		if p.id == r.PathValue("project") {
			found = p
		}
	}
	if found == nil {
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "no such project")
		return
	}
	matches, _ := filter(r, "versionName")
	var items []any
	for _, v := range found.versions {
		if v.hidden > 0 {
			// The version is being created.
			v.hidden--
			continue
		}
		if matches(v.name) {
			items = append(items, map[string]any{
				"versionName": v.name,
				"phase":       "DEVELOPMENT",
				"_meta": map[string]any{"href": s.href(s.versionPath(v)), "links": []any{
					map[string]any{"rel": "vulnerable-components", "href": s.href(s.versionPath(v) + "/vulnerable-bom-components")},
					map[string]any{"rel": "bom-status", "href": s.href(s.versionPath(v) + "/bom-status")},
				}},
			})
		}
	}
	s.list(w, r, mediaTypeJSON, items)
}

// findVersion returns the version a request names in its path.
func (s *Server) findVersion(w http.ResponseWriter, r *http.Request) *version {
	for _, p := range s.projects {
		if p.id != r.PathValue("project") {
			continue
		}
		for _, v := range p.versions {
			if v.id == r.PathValue("version") && v.hidden == 0 {
				return v
			}
		}
	}
	s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "no such project version")
	return nil
}

// acceptsBOM checks that a request asks for the media type the BOM resources are
// served in.
func (s *Server) acceptsBOM(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Accept") == MediaTypeBOM {
		return true
	}
	s.fail(w, http.StatusNotAcceptable, mediaTypeJSON, "{core.rest.not_acceptable}",
		"this server answers "+r.URL.Path+" as "+MediaTypeBOM+" only; a real one answers other media types in other shapes")
	return false
}

func (s *Server) versionBOMStatus(w http.ResponseWriter, r *http.Request) {
	v := s.findVersion(w, r)
	if v == nil || !s.acceptsBOM(w, r) {
		return
	}
	status := versionUpToDate
	for _, l := range s.locations {
		run := l.scan
		if l.version != v || run.reading > 0 || run.state != stateSuccess || len(run.knowledge) == 0 || run.built {
			continue
		}
		if s.perScan {
			status = versionProcessing
			continue
		}
		// A server without a status per scan: this status is what a client waits on.
		switch {
		case !run.stale:
			// The BOM is not begun yet, and the status does not show it.
			run.stale = true
		case run.building > 0:
			run.building--
			status = versionProcessing
		default:
			s.build(l)
			switch run.status {
			case stateSuccess:
			case stateFailure:
				status = versionWithErrors
			default:
				status = run.status
			}
		}
		break
	}
	s.write(w, http.StatusOK, MediaTypeBOM, map[string]any{"status": status})
}

func (s *Server) scanBOMStatus(w http.ResponseWriter, r *http.Request) {
	v := s.findVersion(w, r)
	if v == nil || !s.acceptsBOM(w, r) {
		return
	}
	var found *location
	for _, l := range s.locations {
		if l.version == v && l.scan.id == r.PathValue("scan") {
			found = l
		}
	}
	if found == nil || !s.perScan {
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "no such resource")
		return
	}
	run := found.scan
	status := statusNotIncluded
	switch {
	case run.reading > 0 || run.state != stateSuccess || len(run.knowledge) == 0:
		// Not read yet, not readable, or nothing in it Black Duck knows: no BOM.
	case run.built:
		status = run.status
	case run.building > 0:
		run.building--
		status = statusBuilding
	default:
		s.build(found)
		status = run.status
	}
	s.write(w, http.StatusOK, MediaTypeBOM, map[string]any{"status": status})
}

// build finishes the BOM of an import: the vulnerable components appear in the
// version, and a notification says that the BOM was computed.
func (s *Server) build(l *location) {
	run := l.scan
	run.built = true
	if run.status != stateSuccess {
		return
	}
	for _, finding := range run.knowledge {
		s.addEntry(l.version, finding)
	}
	s.notifications = append(s.notifications, &notification{id: s.id(), kind: NotificationBOMComputed, created: s.announced(), content: map[string]any{
		"projectVersion": s.href(s.versionPath(l.version)),
		"codeLocation":   s.href("/api/codelocations/" + l.id),
		"scanSummary":    s.href("/api/scan-summaries/" + run.id),
	}})
}

func (s *Server) vulnerableComponents(w http.ResponseWriter, r *http.Request) {
	v := s.findVersion(w, r)
	if v == nil || !s.acceptsBOM(w, r) {
		return
	}
	items := make([]any, 0, len(v.entries))
	for _, e := range v.entries {
		componentVersion := "/api/components/" + e.componentID + "/versions/" + e.componentVersionID
		remediation := map[string]any{
			"vulnerabilityName":          e.ID,
			"description":                e.Description,
			"vulnerabilityPublishedDate": e.createdAt.Format(timeLayout),
			"vulnerabilityUpdatedDate":   e.createdAt.Format(timeLayout),
			"source":                     source(e.ID),
			"remediationStatus":          e.status,
			"remediationCreatedAt":       e.createdAt.Format(timeLayout),
			"remediationUpdatedAt":       e.updatedAt.Format(timeLayout),
			"remediationCreatedBy":       e.createdBy,
			"remediationUpdatedBy":       e.updatedBy,
			"bdsaTags":                   []any{},
		}
		// Members without a value are absent, as on a real server.
		if e.Severity != "" {
			remediation["severity"] = e.Severity
		}
		if e.OverallScore != nil {
			remediation["overallScore"] = *e.OverallScore
		}
		if e.BaseScore != nil {
			remediation["baseScore"] = *e.BaseScore
		}
		if e.Related != "" {
			remediation["relatedVulnerability"] = s.href("/api/vulnerabilities/" + e.Related)
		}
		if e.comment != "" {
			remediation["remediationComment"] = e.comment
		}
		item := map[string]any{
			"componentVersion":             s.href(componentVersion),
			"componentName":                e.Component,
			"componentVersionOriginName":   "blackducktest",
			"componentVersionOriginId":     e.OriginID,
			"ignored":                      false,
			"vulnerabilityWithRemediation": remediation,
			"_meta": map[string]any{
				"href":  s.href(s.versionPath(v) + componentVersion[len("/api"):] + "/origins/" + e.originID + "/vulnerabilities/" + e.ID + "/remediation"),
				"links": []any{},
			},
		}
		if e.Version != "" {
			item["componentVersionName"] = e.Version
		}
		if e.PackageURL != "" {
			item["packageUrl"] = e.PackageURL
		}
		items = append(items, item)
	}
	s.list(w, r, MediaTypeBOM, items)
}

// document is the little the server reads of a document it imports, the way a Black
// Duck server does: whether it is a CycloneDX document, and what it says it is about,
// which Black Duck names the scan after. It models that behaviour of the server and
// nothing else: it is no reader of CycloneDX for anything of Open Delivery Gear, whose
// own handling of CycloneDX is in ocm.software/open-component-model/bindings/go/scan/cyclonedx.
type document struct {
	BOMFormat string `json:"bomFormat"`
	Metadata  struct {
		Component struct {
			Name string `json:"name"`
		} `json:"component"`
	} `json:"metadata"`
}

func (s *Server) importSBOM(w http.ResponseWriter, r *http.Request) {
	parts, err := r.MultipartReader()
	if err != nil {
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "the import is no multipart form: "+err.Error())
		return
	}
	received := Import{}
	fields := map[string]string{}
	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "the import cannot be read: "+err.Error())
			return
		}
		content, err := io.ReadAll(io.LimitReader(part, maxUpload))
		if err != nil {
			s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "the import cannot be read: "+err.Error())
			return
		}
		if part.FormName() == "file" {
			received.FileName, received.Document = part.FileName(), content
			received.MediaType, _, _ = mime.ParseMediaType(part.Header.Get("Content-Type"))
			continue
		}
		fields[part.FormName()] = string(content)
	}
	received.Project, received.Version = fields["projectName"], fields["versionName"]

	var read document
	switch {
	case received.Project == "" || received.Version == "":
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "projectName and versionName are required")
		return
	case received.Document == nil:
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "the import has no file")
		return
	case received.MediaType != MediaTypeCycloneDX:
		s.fail(w, http.StatusUnsupportedMediaType, mediaTypeJSON, "{scan.data.unsupported}",
			"this server imports files of the type "+MediaTypeCycloneDX+" only, not "+received.MediaType)
		return
	case json.Unmarshal(received.Document, &read) != nil || read.BOMFormat != "CycloneDX":
		s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{scan.data.invalid}", "the file is no CycloneDX document")
		return
	}

	// The scan is named after what the document says it is about, and after the file
	// when the document does not say.
	received.ScanName = read.Metadata.Component.Name
	if received.ScanName == "" {
		received.ScanName = received.FileName
	}
	received.ScanName += s.nameSuffix

	var existing *location
	for _, l := range s.locations {
		if l.name == received.ScanName {
			existing = l
		}
	}
	if existing != nil && (existing.version.project.name != received.Project || existing.version.name != received.Version) {
		s.fail(w, http.StatusConflict, mediaTypeJSON, "{scan.data.conflict}",
			"the scan "+received.ScanName+" is already mapped to a different project version")
		return
	}

	run := &scanRun{
		id:        s.id(),
		reading:   s.reading,
		building:  s.building,
		state:     s.endState,
		status:    s.endStatus,
		message:   s.endMessage,
		knowledge: slices.Clone(s.knowledge),
	}
	if existing != nil {
		// A document of the same name replaces the scan.
		existing.scan = run
	} else {
		s.locations = append(s.locations, &location{
			id:      s.id(),
			name:    received.ScanName,
			version: s.ensureVersion(received.Project, received.Version),
			created: s.instant(),
			scan:    run,
		})
	}
	s.imports = append(s.imports, received)
	w.WriteHeader(http.StatusCreated)
}

// ensureVersion returns the version with the given name of the project with the given
// name. An import creates what does not exist.
func (s *Server) ensureVersion(projectName, versionName string) *version {
	var found *project
	for _, p := range s.projects {
		if p.name == projectName {
			found = p
		}
	}
	if found == nil {
		found = &project{id: s.id(), name: projectName}
		s.projects = append(s.projects, found)
	}
	for _, v := range found.versions {
		if v.name == versionName {
			return v
		}
	}
	created := &version{id: s.id(), name: versionName, project: found, hidden: s.creationDelay}
	found.versions = append(found.versions, created)
	return created
}

func (s *Server) listCodeLocations(w http.ResponseWriter, r *http.Request) {
	matches, _ := filter(r, "name")
	var items []any
	for _, l := range s.locations {
		if l.version.hidden > 0 || !matches(l.name) {
			continue
		}
		path := "/api/codelocations/" + l.id
		items = append(items, map[string]any{
			"name":                 l.name,
			"mappedProjectVersion": s.href(s.versionPath(l.version)),
			"createdAt":            l.created.Format(timeLayout),
			"updatedAt":            l.created.Format(timeLayout),
			"_meta": map[string]any{"href": s.href(path), "links": []any{
				map[string]any{"rel": "scans", "href": s.href(path + "/scan-summaries")},
				map[string]any{"rel": "latest-scan", "href": s.href(path + "/latest-scan-summary")},
			}},
		})
	}
	s.list(w, r, mediaTypeJSON, items)
}

func (s *Server) latestScan(w http.ResponseWriter, r *http.Request) {
	for _, l := range s.locations {
		if l.id != r.PathValue("location") {
			continue
		}
		run := l.scan
		state, message := run.state, run.message
		if run.reading > 0 {
			run.reading--
			state, message = stateStarted, ""
		}
		s.write(w, http.StatusOK, mediaTypeJSON, map[string]any{
			"scanState":     state,
			"statusMessage": message,
			"scanType":      "SBOM",
			"matchCount":    len(run.knowledge),
			"createdAt":     l.created.Format(timeLayout),
			"_meta":         map[string]any{"href": s.href("/api/scan-summaries/" + run.id), "links": []any{}},
		})
		return
	}
	s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "no such code location")
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	bound := func(name string) (time.Time, bool) {
		value := r.URL.Query().Get(name)
		if value == "" {
			return time.Time{}, true
		}
		at, err := time.Parse(timeLayout, value)
		if err != nil {
			s.fail(w, http.StatusBadRequest, mediaTypeJSON, "{core.rest.invalid_date}", name+" "+value+" is not a date of the form "+timeLayout)
			return time.Time{}, false
		}
		return at, true
	}
	from, ok := bound("startDate")
	if !ok {
		return
	}
	until, ok := bound("endDate")
	if !ok {
		return
	}

	// Newest first, and of every type: the filter of the request is not applied.
	var items []any
	for _, n := range slices.Backward(s.notifications) {
		if n.created.Before(from) || (!until.IsZero() && n.created.After(until)) {
			continue
		}
		items = append(items, map[string]any{
			"type":        n.kind,
			"contentType": mediaTypeJSON,
			"createdAt":   n.created.Format(timeLayout),
			"content":     n.content,
			"_meta":       map[string]any{"href": s.href("/api/notifications/" + n.id), "links": []any{}},
		})
	}
	s.list(w, r, mediaTypeJSON, items)
}
