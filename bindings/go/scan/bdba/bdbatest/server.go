package bdbatest

import (
	"encoding/json/v2"
	"fmt"
	"io"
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
	// DefaultAPIToken is the API token a server accepts unless [WithAPIToken] says
	// otherwise.
	DefaultAPIToken = "bdbatest"
	// DefaultGroup is the id of the one group a server has unless [WithGroup] says
	// otherwise.
	DefaultGroup = 42
	// DefaultUser is the name of the user a triage is recorded under unless the triage
	// names one.
	DefaultUser = "somebody@example.com"

	// StatusBusy is the state of a product the server still analyses.
	StatusBusy = "B"
	// StatusReady is the state of a product whose analysis is done.
	StatusReady = "R"
	// StatusFailed is the state of a product whose analysis failed.
	StatusFailed = "F"

	// MaxFileName is the longest file name the server takes for an upload. A real
	// server answers a longer one with 500, and so does this one.
	MaxFileName = 241

	// metaHeaderPrefix begins the name of a request header that sets a custom data
	// attribute, as a server sees it: Go writes header names in its canonical form.
	metaHeaderPrefix = "Meta-"

	// timeLayout is how the server writes instants: without a zone, which means UTC.
	timeLayout = "2006-01-02T15:04:05.000000"

	// maxUpload bounds what the server reads of an upload.
	maxUpload = 1 << 30
)

// Component is a component BDBA finds in an upload.
type Component struct {
	// Name and Version name the component. A component BDBA cannot tell the version of
	// has none.
	Name, Version string
	// PURL is the package URL the server exports for the component, "" for none. The
	// format of BDBA itself has none.
	PURL string
	// Licenses are the names of the licences of the component. All of them are served
	// as its list of licences; the last one is also served as the one licence BDBA
	// shows.
	Licenses []string
	// Vulnerabilities are the known vulnerabilities of the component.
	Vulnerabilities []Vulnerability
}

// Vulnerability is a vulnerability of a component.
type Vulnerability struct {
	// CVE is the id of the vulnerability. A vulnerability without one is served
	// without one.
	CVE string
	// CVSS2 and CVSS3 are the CVSS v2 and v3 base scores, 0 for none: a real server
	// writes "0" for a score it lacks, and so does this one.
	CVSS2, CVSS3 float64
	// Vector3 is the CVSS v3 vector, "" for none.
	Vector3 string
	// Summary describes the vulnerability.
	Summary string
	// Historical says that the vulnerability affects other versions of the component
	// than the one BDBA found: it is served as not exact.
	Historical bool
}

// Triage is a triage somebody records for a vulnerability.
type Triage struct {
	// Reason is the reason literal, for example "OT".
	Reason string
	// Description is the comment.
	Description string
	// Scope is how far the triage reaches, "R" (this product) unless set.
	Scope string
	// By is the name of the user who records it, [DefaultUser] unless set.
	By string
	// State is the state the server exports as the analysis of the vulnerability
	// ("not_affected", "resolved", …). Unless set it is the one the reason suggests.
	State string
	// Justification is the justification the server exports with the analysis
	// ("code_not_reachable", …), "" for none.
	Justification string
}

// Upload is one upload the server was given.
type Upload struct {
	// ProductID is the id of the product the upload became.
	ProductID int
	// Name is the file name of the upload: the last segment of the request path.
	Name string
	// Group is the group the request named.
	Group int
	// CustomData are the custom data attributes the request set.
	CustomData map[string]string
	// Content is what was uploaded.
	Content []byte
}

// Product is a product as the server keeps it.
type Product struct {
	ID         int
	Name       string
	CustomData map[string]string
	// Status is the state of the analysis as the next question for it is answered.
	Status string
}

// Request is one request the server received.
type Request struct {
	Method, Path string
	Query        url.Values
}

// Option configures [New].
type Option func(*Server)

// WithAPIToken sets the API token the server accepts.
func WithAPIToken(token string) Option {
	return func(s *Server) { s.APIToken = token }
}

// WithGroup sets the id of the one group the server has.
func WithGroup(id int) Option {
	return func(s *Server) { s.Group = id }
}

// WithProcessing sets how long the server takes to analyse an upload, counted in
// questions: a product is busy the first questions times it is asked for. Default: 2.
// Time is counted in questions, not in seconds, so tests do not depend on a clock.
func WithProcessing(questions int) Option {
	return func(s *Server) { s.processing = max(questions, 0) }
}

// WithMaxPageSize sets how many products one page of a list holds. Default: 100.
func WithMaxPageSize(items int) Option {
	return func(s *Server) { s.maxPage = max(items, 1) }
}

// WithSnakeCaseNames makes the server name every member of its answers in snake case
// ("rescan_possible", "fail_reason") and write scores as numbers. By default it
// answers the way a real server was seen to: some members are named with dashes
// ("rescan-possible", "fail-reason") and scores are strings.
func WithSnakeCaseNames() Option {
	return func(s *Server) { s.snakeCase = true }
}

// WithPublicURL makes the server name itself under base, in the URL of the next page
// of a list and in the URL of a report, instead of under the URL it is reached at: a
// server behind a proxy that knows itself by another name.
func WithPublicURL(base string) Option {
	return func(s *Server) { s.public = strings.TrimRight(base, "/") }
}

// WithClock sets the clock of the server. Default: [time.Now].
func WithClock(now func() time.Time) Option {
	return func(s *Server) { s.now = now }
}

// Server is a BDBA server for tests. Its methods are safe for concurrent use with each
// other and with requests; those that change a product fail the test when the product
// does not exist.
type Server struct {
	// URL is the base URL of the server.
	URL string
	// APIToken is the API token the server accepted when it was started.
	APIToken string
	// Group is the id of the one group the server has.
	Group int

	tb     testing.TB
	server *httptest.Server

	mu sync.Mutex

	public     string
	now        func() time.Time
	maxPage    int
	processing int
	snakeCase  bool

	// What the analyses that follow end in.
	endStatus, endReason string

	token    string
	nextID   int
	triageID int

	knowledge []Component
	products  []*product
	uploads   []Upload
	requests  []Request

	// The reports of the newer API, and how the server makes them.
	reports             []*report
	reportID            int
	reportProcessing    int
	reportEndings       map[string][2]string
	reportContents      map[string][]byte
	withoutAPIv2        bool
	withoutTriageReport bool
	analysisInExport    bool
	analysisTimes       bool
	detachedTriages     bool
	historicalInExport  bool

	// How the server takes and lists triages through the newer API.
	descriptionLimit  int
	unfilteredTriages bool

	rejections   int
	rejectMethod string
	rejectPath   string
	rejectStatus int
	rejectRetry  string
	rejected     int
}

// product is an upload on its way through the server, or done.
type product struct {
	id         int
	name       string
	group      int
	customData map[string]string
	size       int
	updated    time.Time

	// busy is how often the product is still said to be analysed.
	busy int
	// status and reason are what the analysis ends in.
	status, reason string
	stale          bool
	rescanPossible bool

	components []*component
}

type component struct {
	Component
	vulnerabilities []*vulnerability
}

type vulnerability struct {
	Vulnerability
	triages []triage
	// remediation is why BDBA itself found the vulnerability not to apply, "" when it
	// did not.
	remediation string
}

type triage struct {
	Triage
	id       int
	modified time.Time
}

// New starts a server. It is closed when the test ends.
func New(tb testing.TB, opts ...Option) *Server {
	tb.Helper()
	s := &Server{
		APIToken:         DefaultAPIToken,
		Group:            DefaultGroup,
		tb:               tb,
		now:              time.Now,
		maxPage:          100,
		processing:       2,
		reportProcessing: 1,
		endStatus:        StatusReady,
		nextID:           1000,
	}
	for _, opt := range opts {
		opt(s)
	}
	s.token = s.APIToken

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/apps/{group}/{$}", s.authenticated(s.listProducts))
	mux.HandleFunc("PUT /api/upload/{name}", s.authenticated(s.upload))
	mux.HandleFunc("GET /api/product/{id}/{$}", s.authenticated(s.result))
	mux.HandleFunc("POST /api/product/{id}/rescan", s.authenticated(s.rescan))
	if !s.withoutAPIv2 {
		mux.HandleFunc("POST /api-v2/products/{id}/report", s.authenticated(s.accepts(MediaTypeReportGenerate, s.createReport)))
		mux.HandleFunc("GET /api-v2/reports/{id}", s.authenticated(s.accepts(MediaTypeReport, s.report)))
		mux.HandleFunc("GET /api-v2/reports/{id}/download", s.authenticated(s.accepts(MediaTypeCycloneDX, s.download)))
		mux.HandleFunc("DELETE /api-v2/reports/{id}", s.authenticated(s.deleteReport))
		mux.HandleFunc("GET /api-v2/triages", s.authenticated(s.accepts(MediaTypeTriageList, s.listTriages)))
		mux.HandleFunc("POST /api-v2/triages", s.authenticated(s.accepts(MediaTypeTriage, s.createTriage)))
		mux.HandleFunc("PATCH /api-v2/triages/{id}", s.authenticated(s.accepts(MediaTypeTriage, s.updateTriage)))
		mux.HandleFunc("DELETE /api-v2/triages/{id}", s.authenticated(s.deleteTriage))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, http.StatusNotFound, "the server has no "+r.Method+" "+r.URL.Path)
	})

	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One request at a time: the state of the server is simple to reason about.
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query()})
		if s.rejections > 0 && (s.rejectMethod == "" || s.rejectMethod == r.Method) && strings.HasPrefix(r.URL.Path, s.rejectPath) {
			s.rejections--
			s.rejected++
			// The body is read to its end: the client is told as a whole, not cut off.
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxUpload))
			if s.rejectRetry != "" {
				w.Header().Set("Retry-After", s.rejectRetry)
			}
			s.fail(w, s.rejectStatus, "the server turns the request away")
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

// SetComponents says what BDBA finds: the components of every upload that follows,
// whatever is uploaded. Products that exist keep what was found in them.
func (s *Server) SetComponents(components ...Component) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.knowledge = cloneComponents(components)
}

// AnalysesEndIn sets what the analyses that follow end in: "R" by default, "F" with the
// reason BDBA gives for the failure, or any other literal, which a product then keeps
// for good.
func (s *Server) AnalysesEndIn(status, failReason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endStatus, s.endReason = status, failReason
}

// AddProduct adds a product whose analysis is done, with the given components, as if
// it had been uploaded and analysed before the test began. It returns its id.
func (s *Server) AddProduct(name string, customData map[string]string, components ...Component) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	added := s.newProduct(name, s.Group, customData, 1, components)
	added.busy = 0
	return added.id
}

// SetProductComponents replaces what BDBA found in a product, as an update of what
// BDBA knows does. Triages of vulnerabilities that are still there are kept.
func (s *Server) SetProductComponents(id int, components ...Component) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.mustProduct(id)
	previous := p.components
	p.components = s.components(components)
	for _, c := range p.components {
		for _, v := range c.vulnerabilities {
			if old := find(previous, c.Name, v.CVE); old != nil {
				v.triages, v.remediation = old.triages, old.remediation
			}
		}
	}
	p.updated = s.instant()
}

// Triage records a triage for the vulnerability with the given id of the component
// with the given name in a product, the way a person does in BDBA: it is modified now.
// A vulnerability can carry several triages.
func (s *Server) Triage(id int, componentName, cve string, record Triage) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.mustVulnerability(id, componentName, cve)
	if record.Scope == "" {
		record.Scope = ScopeProduct
	}
	if record.By == "" {
		record.By = DefaultUser
	}
	s.triageID++
	v.triages = append(v.triages, triage{Triage: record, id: s.triageID, modified: s.later(v)})
}

// Untriage removes every triage of the vulnerability with the given id of the component
// with the given name in a product.
func (s *Server) Untriage(id int, componentName, cve string) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mustVulnerability(id, componentName, cve).triages = nil
}

// MarkStale marks the analysis of a product as stale, as a new version of the analysis
// of BDBA does, and says whether BDBA still has the content to analyse again.
func (s *Server) MarkStale(id int, rescanPossible bool) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.mustProduct(id)
	p.stale, p.rescanPossible = true, rescanPossible
}

// Delete removes a product, as somebody does in BDBA.
func (s *Server) Delete(id int) {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mustProduct(id)
	s.products = slices.DeleteFunc(s.products, func(p *product) bool { return p.id == id })
}

// SetAPIToken replaces the API token the server accepts: the token a client holds has
// been revoked.
func (s *Server) SetAPIToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

// RejectNext makes the server answer the next requests requests, whatever they are,
// with the given status and, unless it is empty, the given Retry-After header.
func (s *Server) RejectNext(requests, status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections, s.rejectMethod, s.rejectPath, s.rejectStatus, s.rejectRetry = requests, "", "", status, retryAfter
}

// RejectNextUploads makes the server answer the next count uploads with the given
// status and, unless it is empty, the given Retry-After header, after it has read what
// was uploaded. Other requests are answered as usual.
func (s *Server) RejectNextUploads(count, status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections, s.rejectMethod, s.rejectPath, s.rejectStatus, s.rejectRetry = count, http.MethodPut, "", status, retryAfter
}

// Rejected returns how many requests the server has turned away because of
// [Server.RejectNext] and [Server.RejectNextUploads].
func (s *Server) Rejected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

// FinishAnalyses ends the analysis of every product that is still busy: the next
// question for it is answered with what its analysis ends in.
func (s *Server) FinishAnalyses() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.products {
		p.busy = 0
	}
}

// Uploads returns the uploads the server was given, in the order they arrived.
func (s *Server) Uploads() []Upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.uploads)
}

// Products returns the products whose custom data hold every given attribute with the
// given value, in the order they were created. Without attributes it returns all.
func (s *Server) Products(customData map[string]string) []Product {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []Product
	for _, p := range s.products {
		matches := true
		for name, value := range customData {
			matches = matches && p.customData[name] == value
		}
		if !matches {
			continue
		}
		status := p.status
		if p.busy > 0 {
			status = StatusBusy
		}
		found = append(found, Product{ID: p.id, Name: p.name, CustomData: cloneMap(p.customData), Status: status})
	}
	return found
}

// Requests returns the requests the server received, in the order they arrived.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Count returns how many requests with the given method the server received for a path
// that begins with pathPrefix.
func (s *Server) Count(method, pathPrefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, request := range s.requests {
		if request.Method == method && strings.HasPrefix(request.Path, pathPrefix) {
			count++
		}
	}
	return count
}

// instant returns the time of the clock of the server.
func (s *Server) instant() time.Time {
	return s.now().UTC().Truncate(time.Microsecond)
}

func (s *Server) mustProduct(id int) *product {
	s.tb.Helper()
	for _, p := range s.products {
		if p.id == id {
			return p
		}
	}
	s.tb.Fatalf("bdbatest: there is no product %d", id)
	return nil
}

func (s *Server) mustVulnerability(id int, componentName, cve string) *vulnerability {
	s.tb.Helper()
	found := find(s.mustProduct(id).components, componentName, cve)
	if found == nil {
		s.tb.Fatalf("bdbatest: product %d has no vulnerability %s of component %q", id, cve, componentName)
	}
	return found
}

func find(components []*component, componentName, cve string) *vulnerability {
	for _, c := range components {
		if c.Name != componentName {
			continue
		}
		for _, v := range c.vulnerabilities {
			if v.CVE == cve {
				return v
			}
		}
	}
	return nil
}

// newProduct adds a product for an upload of size bytes that finds the given
// components once it is analysed.
func (s *Server) newProduct(name string, group int, customData map[string]string, size int, components []Component) *product {
	s.nextID++
	created := &product{
		id:             s.nextID,
		name:           name,
		group:          group,
		customData:     cloneMap(customData),
		size:           size,
		updated:        s.instant(),
		busy:           s.processing,
		status:         s.endStatus,
		reason:         s.endReason,
		rescanPossible: true,
		components:     s.components(components),
	}
	s.products = append(s.products, created)
	return created
}

func (s *Server) components(given []Component) []*component {
	kept := make([]*component, 0, len(given))
	for _, c := range cloneComponents(given) {
		entry := &component{Component: c}
		for _, v := range c.Vulnerabilities {
			entry.vulnerabilities = append(entry.vulnerabilities, &vulnerability{Vulnerability: v})
		}
		kept = append(kept, entry)
	}
	return kept
}

func cloneComponents(components []Component) []Component {
	cloned := slices.Clone(components)
	for i := range cloned {
		cloned[i].Licenses = slices.Clone(cloned[i].Licenses)
		cloned[i].Vulnerabilities = slices.Clone(cloned[i].Vulnerabilities)
	}
	return cloned
}

func cloneMap(m map[string]string) map[string]string {
	cloned := make(map[string]string, len(m))
	for name, value := range m {
		cloned[name] = value
	}
	return cloned
}

// write answers with value as JSON.
func (s *Server) write(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// fail answers with an error.
func (s *Server) fail(w http.ResponseWriter, status int, message string) {
	s.write(w, status, map[string]any{"meta": map[string]any{"code": status}, "detail": message})
}

// authenticated lets a request with the API token as bearer token through.
func (s *Server) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token != s.token {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxUpload))
			s.fail(w, http.StatusUnauthorized, "Invalid token.")
			return
		}
		next(w, r)
	}
}

// listProducts serves the products of a group, page by page. The q parameter holds
// terms of the form meta:NAME=VALUE; a product matches when the value of each named
// attribute contains what the term asks for.
func (s *Server) listProducts(w http.ResponseWriter, r *http.Request) {
	group, err := strconv.Atoi(r.PathValue("group"))
	if err != nil || group != s.Group {
		s.fail(w, http.StatusNotFound, "No such group.")
		return
	}
	query := r.URL.Query()
	var matching []*product
	for _, p := range s.products {
		if p.group == group && contains(p.customData, query.Get("q")) {
			matching = append(matching, p)
		}
	}

	page, _ := strconv.Atoi(query.Get("page"))
	page = max(page, 1)
	from := min((page-1)*s.maxPage, len(matching))
	to := min(from+s.maxPage, len(matching))
	listed := make([]any, 0, to-from)
	for _, p := range matching[from:to] {
		listed = append(listed, map[string]any{
			"id":          p.id,
			"product_id":  p.id,
			"name":        p.name,
			"custom_data": cloneMap(p.customData),
		})
	}
	answer := map[string]any{"meta": map[string]any{"code": http.StatusOK}, "products": listed, "next": nil}
	if to < len(matching) {
		query.Set("page", strconv.Itoa(page+1))
		answer["next"] = s.public + r.URL.Path + "?" + query.Encode()
	}
	s.write(w, http.StatusOK, answer)
}

// contains reports whether custom data match a query of the server.
func contains(customData map[string]string, query string) bool {
	for term := range strings.FieldsSeq(query) {
		attribute, ok := strings.CutPrefix(term, "meta:")
		if !ok {
			return false
		}
		name, value, ok := strings.Cut(attribute, "=")
		if !ok {
			return false
		}
		held, ok := customData[name]
		if !ok || !strings.Contains(held, value) {
			return false
		}
	}
	return true
}

// upload takes an upload: the body as it is, the group and the custom data from
// headers. It is answered at once; the analysis follows.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	content, err := io.ReadAll(io.LimitReader(r.Body, maxUpload))
	if err != nil {
		s.fail(w, http.StatusBadRequest, "The upload could not be read.")
		return
	}
	name := r.PathValue("name")
	if len(name) > MaxFileName {
		s.fail(w, http.StatusInternalServerError, "Server Error (500)")
		return
	}
	group, err := strconv.Atoi(r.Header.Get("Group"))
	if err != nil || group != s.Group {
		s.fail(w, http.StatusForbidden, "You do not have access to that group.")
		return
	}
	customData := map[string]string{}
	for header, values := range r.Header {
		attribute, ok := strings.CutPrefix(header, metaHeaderPrefix)
		if !ok || len(values) == 0 {
			continue
		}
		// An attribute that is set to nothing is removed.
		if values[0] != "" {
			customData[strings.ToUpper(strings.ReplaceAll(attribute, "-", "_"))] = values[0]
		}
	}

	created := s.newProduct(name, group, customData, len(content), s.knowledge)
	s.uploads = append(s.uploads, Upload{ProductID: created.id, Name: name, Group: group, CustomData: cloneMap(customData), Content: content})
	s.write(w, http.StatusOK, map[string]any{
		"meta":    map[string]any{"code": http.StatusOK},
		"results": s.describe(created, StatusBusy),
	})
}

// result serves a product with what was found in it. A product that is still analysed
// is served without components.
func (s *Server) result(w http.ResponseWriter, r *http.Request) {
	p := s.findProduct(w, r)
	if p == nil {
		return
	}
	status := p.status
	if p.busy > 0 {
		p.busy--
		status = StatusBusy
	}
	described := s.describe(p, status)
	if status == StatusReady {
		components := make([]any, 0, len(p.components))
		for _, c := range p.components {
			components = append(components, s.describeComponent(c))
		}
		described["components"] = components
	}
	s.write(w, http.StatusOK, map[string]any{"meta": map[string]any{"code": http.StatusOK}, "results": described})
}

// rescan begins the analysis of a product anew, when the server still has its content.
func (s *Server) rescan(w http.ResponseWriter, r *http.Request) {
	p := s.findProduct(w, r)
	if p == nil {
		return
	}
	if !p.rescanPossible {
		s.fail(w, http.StatusBadRequest, "The file is not available for rescanning.")
		return
	}
	p.busy, p.stale = s.processing, false
	p.status, p.reason = s.endStatus, s.endReason
	p.components = s.components(s.knowledge)
	p.updated = s.instant()
	s.write(w, http.StatusOK, map[string]any{"meta": map[string]any{"code": http.StatusOK}})
}

func (s *Server) findProduct(w http.ResponseWriter, r *http.Request) *product {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err == nil {
		for _, p := range s.products {
			if p.id == id {
				return p
			}
		}
	}
	s.fail(w, http.StatusNotFound, "Not found.")
	return nil
}

// name returns the name of a member the server writes with dashes unless it was told
// to write snake case.
func (s *Server) name(dashed string) string {
	if s.snakeCase {
		return strings.ReplaceAll(dashed, "-", "_")
	}
	return dashed
}

// score writes a score the way the server does: as a string, or as a number.
func (s *Server) score(value float64) any {
	if s.snakeCase {
		return value
	}
	if value == 0 {
		return "0"
	}
	return strconv.FormatFloat(value, 'f', 1, 64)
}

// describe returns what the server says about a product, without its components.
func (s *Server) describe(p *product, status string) map[string]any {
	described := map[string]any{
		"id":                      p.id,
		"product_id":              p.id,
		"group_id":                p.group,
		"name":                    p.name,
		"filename":                p.name,
		"report_url":              fmt.Sprintf("%s/products/%d/", s.public, p.id),
		"status":                  status,
		"stale":                   p.stale,
		s.name("rescan-possible"): p.rescanPossible,
		"custom_data":             cloneMap(p.customData),
		"last_updated":            p.updated.Format(timeLayout),
		"components":              []any{},
	}
	switch status {
	case StatusFailed:
		described[s.name("fail-reason")] = p.reason
	case StatusReady:
		described["binary_bytes"] = p.size
		described["scanned_bytes"] = p.size
	}
	return described
}

func (s *Server) describeComponent(c *component) map[string]any {
	described := map[string]any{
		"lib":                      c.Name,
		"version":                  nil,
		"vulns":                    []any{},
		"license":                  nil,
		"licenses":                 nil,
		s.name("extended-objects"): []any{},
		s.name("vuln-count"):       map[string]any{"total": len(c.vulnerabilities)},
	}
	if c.Version != "" {
		described["version"] = c.Version
	}
	if len(c.Licenses) > 0 {
		all := make([]any, 0, len(c.Licenses))
		for _, name := range c.Licenses {
			all = append(all, map[string]any{"name": name, "type": nil, "url": nil})
		}
		described["licenses"] = map[string]any{"licenses": all}
		described["license"] = all[len(all)-1]
	}
	vulnerabilities := make([]any, 0, len(c.vulnerabilities))
	for _, v := range c.vulnerabilities {
		about := map[string]any{
			"cve":          v.CVE,
			"cvss":         s.score(v.CVSS2),
			"cvss3_score":  s.score(v.CVSS3),
			"cvss3_vector": v.Vector3,
			"summary":      v.Summary,
		}
		if v.CVE == "" {
			delete(about, "cve")
		}
		triages := make([]any, 0, len(v.triages))
		for _, recorded := range v.triages {
			triages = append(triages, map[string]any{
				"id":          recorded.id,
				"vuln_id":     v.CVE,
				"component":   c.Name,
				"vendor":      nil,
				"codetype":    "NA",
				"version":     c.Version,
				"modified":    recorded.modified.Format(timeLayout),
				"scope":       recorded.Scope,
				"reason":      recorded.Reason,
				"description": recorded.Description,
				"user":        map[string]any{"id": 7, "email": recorded.By, "firstname": "", "lastname": "", "username": recorded.By},
			})
		}
		vulnerabilities = append(vulnerabilities, map[string]any{"vuln": about, "exact": !v.Historical, "triage": triages})
	}
	described["vulns"] = vulnerabilities
	return described
}
