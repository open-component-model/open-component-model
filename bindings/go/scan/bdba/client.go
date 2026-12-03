package bdba

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The states of the analysis of a product. BDBA knows further ones for an analysis on
// its way; only [StatusReady] and [StatusFailed] say that it has ended.
const (
	// StatusBusy is the state of a product BDBA is analysing.
	StatusBusy = "B"
	// StatusReady is the state of a product whose analysis is done.
	StatusReady = "R"
	// StatusFailed is the state of a product BDBA could not analyse.
	StatusFailed = "F"
)

// The scopes of a triage: how far the decision reaches in BDBA.
const (
	// TriageScopeAccount is a triage for every product of the account.
	TriageScopeAccount = "CA"
	// TriageScopeGroup is a triage for every product of one group.
	TriageScopeGroup = "G"
	// TriageScopeFileName is a triage for every product with the file name of one.
	TriageScopeFileName = "FN"
	// TriageScopeFileHash is a triage for every product with the content of one.
	TriageScopeFileHash = "FH"
	// TriageScopeResult is a triage for one product.
	TriageScopeResult = "R"
)

const (
	// DefaultRetryAfter is how long the client waits before it repeats a request BDBA
	// answered 429 or 503 without saying how long to wait.
	DefaultRetryAfter = 30 * time.Second
	// DefaultRetryBudget is how long one call waits in total for BDBA to take a request
	// it answers 429 or 503, unless [WithRetryBudget] says otherwise.
	DefaultRetryBudget = 2 * time.Minute

	// MaxErrorBody is the number of bytes of an answer an [APIError] keeps.
	MaxErrorBody = 2 << 10

	// MaxFileName is the longest name BDBA takes for an upload; it answers 500 for a
	// longer one.
	MaxFileName = 241

	// maxAnswer bounds the answer of BDBA the client reads into memory. The analysis of
	// an image with a few hundred components is a few megabytes.
	maxAnswer = 256 << 20

	// maxPages bounds the pages of one list: a server that names itself as the next
	// page does not keep the client busy forever.
	maxPages = 10_000

	// metaHeaderPrefix begins the name of a request header that sets a custom data
	// attribute of a product. BDBA strips it and reads the rest in upper case with
	// underscores for dashes.
	metaHeaderPrefix = "META-"
)

// ErrUnauthorized is matched by the error of a call BDBA refuses the API token for: the
// token is wrong, expired or revoked. Nothing works until it is replaced.
var ErrUnauthorized = errors.New("bdba refuses the api token")

// The reports of the newer API of BDBA (below /api-v2) an export is made of. BDBA makes
// a report on request, later, and keeps it until it is deleted.
const (
	// exportTriageReport says whether an export reads the triages of a product from a
	// report of their own (VEX_TRIAGES_CYCLONEDX). It is the one switch for that
	// report: the API of BDBA lists it beside the CycloneDX report of a product, which
	// suggests that the latter carries no analysis of its vulnerabilities. Should a
	// server turn out to write the analyses into the CycloneDX report, false saves
	// four requests per product and reading.
	exportTriageReport = true

	// reportCycloneDX asks for the CycloneDX report of a product: its components with
	// their licences, and every vulnerability BDBA knows of them. Paths of files are
	// left out: nothing reads them, and they make most of the document.
	reportCycloneDX = `{"reportType":"CYCLONEDX","reportOptions":{"format":"JSON","specVersion":"1.6","vulnerabilityFilter":"ALL","vulnerabilityFilterCvssVersion":"3","includePaths":false}}`
	// reportTriages asks for the triages of a product as VEX statements in a
	// CycloneDX document, those BDBA made on its own included: it remediates a
	// vulnerability itself when it affects another architecture or a module the
	// product does not hold.
	reportTriages = `{"reportType":"VEX_TRIAGES_CYCLONEDX","reportOptions":{"includeAutomaticRemediations":true}}`

	// The media types the newer API answers with. It refuses a request that does not
	// name the one of its answer.
	mediaTypeReportGenerate = "application/vnd.blackduck.sca.report-generate-1+json"
	mediaTypeReport         = "application/vnd.blackduck.sca.report-1+json"
	mediaTypeCycloneDX      = "application/vnd.cyclonedx+json"

	// The states of a report that say it has ended. A report in any other state
	// (CREATED, BUSY) is on its way.
	reportReady  = "READY"
	reportFailed = "FAILED"

	// DefaultReportTimeout is how long an export waits for BDBA to make its reports,
	// unless [WithReportTimeout] says otherwise. A report is made in seconds.
	DefaultReportTimeout = 2 * time.Minute
	// firstReportPoll is the longest an export waits before it first asks BDBA about
	// its reports. The waits that follow double, up to the poll interval of the call.
	firstReportPoll = time.Second
	// discardTimeout bounds the removal of a report.
	discardTimeout = 10 * time.Second
)

// The triages of the newer API of BDBA (below /api-v2): the calls a triage is written,
// changed and removed with, and the one that lists the triages of a product with the
// ids those calls need.
//
// The API BDBA had before (PUT /api/triage/vulnerability/, what the former Open
// Delivery Gear set its triages with) is not used for writing: nothing that is known of
// it removes a triage, and a decision that is taken back has to be removed. The newer
// API is described by the OpenAPI document BDBA publishes, creates, changes and deletes
// a triage by its id, and lists the triages of one product; the export is read through
// it already. A server without it cannot be written to ([ErrNoTriageAPI]).
const (
	mediaTypeTriage     = "application/vnd.blackduck.sca.triage-1+json"
	mediaTypeTriageList = "application/vnd.blackduck.sca.triage-list-1+json"

	// triageScopeScan is the scope of a triage for one product as the newer API names
	// it: what [TriageScopeResult] is in the format of BDBA itself. It is the only
	// scope the client writes: a triage of the client never reaches another product.
	triageScopeScan = "SCAN"

	// triagePage is how many triages the client asks for at a time.
	triagePage = 100

	// MaxTriageDescription is the number of characters of the description of a triage
	// the client writes. The OpenAPI document of BDBA gives the description no limit,
	// where it gives other texts one (255 characters for the description of a group):
	// the bound is the client's own, so that one decision cannot make a request of
	// any size.
	MaxTriageDescription = 1000
)

// writableReasons are the reasons a triage can be written with, by the literal BDBA
// lists the reason of a triage with ("OT"); the value is the name the newer API takes
// for it in a request ("OTHER"). BDBA lists three reasons more that its API takes from
// nobody: "NA" (not affected), "PA" (patched) and "IG" (ignored).
var writableReasons = map[string]string{
	"VP": "VENDOR_PATCHED",
	"FD": "FEATURE_DISABLED",
	"OT": "OTHER",
	"CO": "COMMENT",
	"FP": "FALSE_POSITIVE",
	"WF": "WONT_FIX",
	"MI": "MITIGATED",
}

// WritableReasons returns the reason literals a triage can be written with, sorted:
// those of the reasons BDBA lists triages with that its API takes in a request.
func WritableReasons() []string {
	return slices.Sorted(maps.Keys(writableReasons))
}

// ErrNoTriageAPI is matched by the error of a call for triages when the server does
// not have the newer API of BDBA: it answers 404 there. Nothing can be written to such
// a server.
var ErrNoTriageAPI = errors.New("the bdba server has no api to write triages with")

// ErrNoExport is matched by the error of [Client.Export] when BDBA answers but gives no
// export of the product: the server does not have the API for it, it refuses the
// request for a report, the report fails, is not made in time, or cannot be read. What
// BDBA says about the product in its own format ([Client.Analysis]) is not touched by
// any of that.
var ErrNoExport = errors.New("bdba exports nothing of the product")

// APIError is an answer of BDBA that is no success.
type APIError struct {
	// Method and Path name the request.
	Method, Path string
	// Status is the HTTP status of the answer.
	Status int
	// Body is the beginning of the answer, at most [MaxErrorBody] bytes.
	Body string
}

// Error names the request, the status and what BDBA said.
func (e *APIError) Error() string {
	message := fmt.Sprintf("bdba answered %s %s with status %d", e.Method, e.Path, e.Status)
	if e.Body != "" {
		message += ": " + e.Body
	}
	return message
}

// IsNotFound reports whether err is an answer of BDBA with the status 404.
func IsNotFound(err error) bool {
	var failure *APIError
	return errors.As(err, &failure) && failure.Status == http.StatusNotFound
}

// Client is a client of the REST API of one BDBA server (Black Duck Binary Analysis,
// formerly Protecode SC). It is the only place that knows the paths, headers and member
// names of that API.
//
// Uploads, the state of a product and what BDBA says about it in its own format are
// the calls of the client the former Open Delivery Gear used (below /api), which is
// the reference for them. The export of a product in CycloneDX ([Client.Export]) is
// made of the reports of the newer API of BDBA (below /api-v2), as its OpenAPI
// document describes them; the former client did not use them. Triages are listed,
// recorded, changed and removed through the newer API as well ([Client.ProductTriages],
// [Client.CreateTriage], [Client.UpdateTriage], [Client.DeleteTriage]): it is the one
// that removes a triage.
//
// Every request carries the API token as a bearer token; BDBA has no session to
// obtain. An answer 401 is an error matching [ErrUnauthorized].
//
// A request BDBA answers 429 or 503 is repeated after the time its Retry-After header
// names ([DefaultRetryAfter] without one), as long as the context and the retry budget
// of the call allow the wait. When they do not, the error of the call matches
// [scan.ErrBusy]. Any other answer that is no success is an [*APIError].
//
// A client is safe for concurrent use; all its requests share one rate limit.
type Client struct {
	base          *url.URL
	apiToken      string
	http          *http.Client
	limiter       *rate.Limiter
	budget        time.Duration
	reportTimeout time.Duration
}

// ClientOption configures [NewClient].
type ClientOption func(*Client)

// WithRateLimit limits the requests of the client to requestsPerSecond with bursts of
// up to burst. Without the option, and for values that are not positive, there is no
// limit.
func WithRateLimit(requestsPerSecond float64, burst int) ClientOption {
	return func(c *Client) {
		if requestsPerSecond > 0 && burst > 0 {
			c.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), burst)
		}
	}
}

// WithRetryBudget sets how long one call waits in total for BDBA to take a request it
// answers 429 or 503. Default: [DefaultRetryBudget]. With a budget of zero such an
// answer fails the call at once.
func WithRetryBudget(budget time.Duration) ClientOption {
	return func(c *Client) { c.budget = max(budget, 0) }
}

// WithReportTimeout sets how long an export waits for BDBA to make its reports. Default:
// [DefaultReportTimeout]. A report that is not made in that time is none: the error of
// the export matches [ErrNoExport].
func WithReportTimeout(timeout time.Duration) ClientOption {
	return func(c *Client) {
		if timeout > 0 {
			c.reportTimeout = timeout
		}
	}
}

// NewClient returns a client for the BDBA server at baseURL that authenticates with
// apiToken and sends its requests with hc. The client of hc carries the TLS trust and
// the timeouts for the server; it needs no credentials. A timeout of hc bounds a whole
// request, the upload of content included.
//
// The URLs BDBA names in its answers are followed on the host of baseURL only: the API
// token is never sent anywhere else.
func NewClient(baseURL, apiToken string, hc *http.Client, opts ...ClientOption) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	switch {
	case err != nil:
		return nil, fmt.Errorf("bdba: invalid url: %w", err)
	case base.Scheme != "http" && base.Scheme != "https", base.Host == "":
		return nil, fmt.Errorf("bdba: invalid url %q: an http or https URL with a host is needed", baseURL)
	case apiToken == "":
		return nil, errors.New("bdba: no api token")
	case hc == nil:
		return nil, errors.New("bdba: no http client")
	}
	base.RawQuery, base.Fragment, base.User = "", "", nil
	c := &Client{
		base:          base,
		apiToken:      apiToken,
		http:          hc,
		limiter:       rate.NewLimiter(rate.Inf, 1),
		budget:        DefaultRetryBudget,
		reportTimeout: DefaultReportTimeout,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Product is an upload as BDBA lists it: what it calls an application, a product or a
// result, depending on the place.
type Product struct {
	// ID is the id of the product.
	ID int
	// Name is the name of the product: the file name it was uploaded under.
	Name string
	// CustomData are the custom data attributes of the product. BDBA keeps their names
	// in upper case with underscores.
	CustomData map[string]string
}

// FindProducts returns the products of a group whose custom data hold every attribute
// of customData with exactly the given value, in the order of BDBA. The query of BDBA
// matches values that merely contain what is asked for; the client compares again.
// Names of attributes are compared as BDBA keeps them: in upper case, dashes as
// underscores.
func (c *Client) FindProducts(ctx context.Context, group int, customData map[string]string) ([]Product, error) {
	type listed struct {
		ProductID  *int              `json:"product_id"`
		ID         *int              `json:"id"`
		Name       string            `json:"name"`
		CustomData map[string]string `json:"custom_data"`
	}
	type page struct {
		Products []listed `json:"products"`
		Next     string   `json:"next"`
	}

	wanted := make(map[string]string, len(customData))
	for name, value := range customData {
		wanted[attributeName(name)] = value
	}
	terms := make([]string, 0, len(wanted))
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		terms = append(terms, "meta:"+name+"="+wanted[name])
	}

	var found []Product
	target, query := "/api/apps/"+strconv.Itoa(group)+"/", url.Values{}
	if len(terms) > 0 {
		query.Set("q", strings.Join(terms, " "))
	}
	for pages := 0; target != ""; pages++ {
		if pages == maxPages {
			return nil, fmt.Errorf("listing the products of group %d: more than %d pages", group, maxPages)
		}
		var current page
		if err := c.get(ctx, target, query, &current); err != nil {
			return nil, fmt.Errorf("listing the products of group %d: %w", group, err)
		}
		for _, candidate := range current.Products {
			id := candidate.ProductID
			if id == nil {
				id = candidate.ID
			}
			if id == nil {
				return nil, fmt.Errorf("listing the products of group %d: bdba lists a product without an id", group)
			}
			held := make(map[string]string, len(candidate.CustomData))
			for name, value := range candidate.CustomData {
				held[attributeName(name)] = value
			}
			if !holds(held, wanted) {
				continue
			}
			found = append(found, Product{ID: *id, Name: candidate.Name, CustomData: held})
		}
		// The next page is a URL that carries its query.
		target, query = current.Next, nil
	}
	return found, nil
}

// holds reports whether held has every attribute of wanted with its value.
func holds(held, wanted map[string]string) bool {
	for name, value := range wanted {
		if got, ok := held[name]; !ok || got != value {
			return false
		}
	}
	return true
}

// attributeName returns the name of a custom data attribute as BDBA keeps it.
func attributeName(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// Upload is what BDBA is told about content it is given.
type Upload struct {
	// Name is the file name of the upload, which becomes the name of the product. It
	// is at most [MaxFileName] bytes long.
	Name string
	// Group is the id of the group the product is created in.
	Group int
	// CustomData are the custom data attributes the product is given: what it is found
	// again by. Names consist of letters, digits and underscores; values are printable
	// ASCII.
	CustomData map[string]string
}

// Upload gives BDBA content to analyse and returns the id of the product the upload
// became. BDBA analyses later: the upload has been taken when the call returns, not
// analysed.
//
// content is called for the content, once per attempt: the request is sent again when
// BDBA turns it away. The content is streamed; nothing of it is kept in memory.
func (c *Client) Upload(ctx context.Context, upload Upload, content func() (io.ReadCloser, error)) (productID int, err error) {
	switch {
	case upload.Name == "":
		return 0, errors.New("bdba: an upload needs a name")
	case len(upload.Name) > MaxFileName:
		return 0, fmt.Errorf("bdba: the name of an upload is at most %d bytes long, %q has %d", MaxFileName, upload.Name, len(upload.Name))
	case content == nil:
		return 0, errors.New("bdba: an upload needs content")
	}
	header := http.Header{
		"Group":        {strconv.Itoa(upload.Group)},
		"Content-Type": {"application/octet-stream"},
	}
	for name, value := range upload.CustomData {
		if !validAttribute(name, value) {
			return 0, fmt.Errorf("bdba: custom data attribute %q cannot be sent: names are letters, digits and underscores, values printable ASCII", name)
		}
		// A request header: BDBA reads the dashes back as underscores.
		header[metaHeaderPrefix+strings.ReplaceAll(attributeName(name), "_", "-")] = []string{value}
	}

	// The name is one path segment, escaped the way a form value is: that is how the
	// reference client names an upload.
	target := "/api/upload/" + url.QueryEscape(upload.Name)
	got, err := c.call(ctx, http.MethodPut, target, nil, header, content)
	if err != nil {
		return 0, fmt.Errorf("uploading %q: %w", upload.Name, err)
	}
	var taken struct {
		Results struct {
			ProductID *int `json:"product_id"`
		} `json:"results"`
	}
	if err := decode(got.body, &taken); err != nil {
		return 0, fmt.Errorf("uploading %q: bdba answered with something that cannot be read: %w", upload.Name, err)
	}
	if taken.Results.ProductID == nil {
		return 0, fmt.Errorf("uploading %q: the answer of bdba names no product", upload.Name)
	}
	return *taken.Results.ProductID, nil
}

// validAttribute reports whether a custom data attribute can be sent as a header.
func validAttribute(name, value string) bool {
	if name == "" {
		return false
	}
	for _, c := range []byte(name) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	for _, c := range []byte(value) {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return value == strings.TrimSpace(value)
}

// Analysis is a product with what BDBA found in it.
type Analysis struct {
	// ProductID is the id of the product.
	ProductID int `json:"product_id"`
	// Name is the name of the product, Filename the file name of its upload.
	Name     string `json:"name"`
	Filename string `json:"filename"`
	// Status is the state of the analysis: [StatusReady], [StatusFailed], or one of the
	// states of an analysis on its way, of which [StatusBusy] is one.
	Status string `json:"status"`
	// FailReason is why the analysis failed.
	FailReason string `json:"fail_reason"`
	// ReportURL is the URL of the product in the user interface of BDBA.
	ReportURL string `json:"report_url"`
	// Stale says that BDBA has changed how it analyses since it analysed the product:
	// an analysis now might find something else.
	Stale bool `json:"stale"`
	// RescanPossible says that BDBA still has the content and can analyse it again.
	RescanPossible bool `json:"rescan_possible"`
	// BinaryBytes and ScannedBytes are the sizes of the upload and of what BDBA
	// analysed of it; nil when BDBA does not say.
	BinaryBytes  *Number `json:"binary_bytes"`
	ScannedBytes *Number `json:"scanned_bytes"`
	// CustomData are the custom data attributes of the product.
	CustomData map[string]string `json:"custom_data"`
	// Components are the components BDBA found. Empty until the analysis is done.
	Components []Component `json:"components"`
}

// Component is a component BDBA found in a product.
type Component struct {
	// Lib is the name of the component.
	Lib string `json:"lib"`
	// Version is the version of the component, "" when BDBA could not tell.
	Version string `json:"version"`
	// Vulnerabilities are the known vulnerabilities of the component, those that only
	// affect other versions of it included.
	Vulnerabilities []Vulnerability `json:"vulns"`
	// License is the licence BDBA shows for the component; Licenses holds all of them
	// and is the list to prefer when it is there.
	License  *License  `json:"license"`
	Licenses *Licenses `json:"licenses"`
}

// License is a licence of a component.
type License struct {
	// Name is the name of the licence.
	Name string `json:"name"`
}

// Licenses are the licences of a component.
type Licenses struct {
	Licenses []License `json:"licenses"`
}

// Vulnerability is a vulnerability of a component with its triages.
type Vulnerability struct {
	// Exact says that the version BDBA found is affected. A vulnerability that is not
	// exact affects other versions of the component: BDBA calls it historical.
	Exact bool `json:"exact"`
	// Vuln describes the vulnerability.
	Vuln Vuln `json:"vuln"`
	// Triages are the triages that apply to the vulnerability in this product. Raw is
	// the same list as BDBA sent it, with the names of its members in snake case.
	Triages []Triage       `json:"-"`
	Raw     jsontext.Value `json:"triage"`
	// RawTriages is the list under the name older servers use.
	RawTriages jsontext.Value `json:"triages"`
}

// Vuln is what BDBA says about a vulnerability.
type Vuln struct {
	// CVE is the id of the vulnerability.
	CVE string `json:"cve"`
	// CVSS is the CVSS v2 base score, CVSS3Score the v3 one; nil or zero when BDBA has
	// none.
	CVSS       *Number `json:"cvss"`
	CVSS3Score *Number `json:"cvss3_score"`
	// CVSS3Vector is the CVSS v3 vector.
	CVSS3Vector string `json:"cvss3_vector"`
	// Summary describes the vulnerability.
	Summary string `json:"summary"`
}

// Triage is a decision somebody recorded in BDBA about a vulnerability of a component:
// that it does not count.
type Triage struct {
	// ID is the id of the triage.
	ID int `json:"id"`
	// VulnID is the id of the vulnerability; Component and Version name the component.
	VulnID    string `json:"vuln_id"`
	Component string `json:"component"`
	Version   string `json:"version"`
	// Scope is how far the triage reaches: one of the TriageScope constants.
	Scope string `json:"scope"`
	// Reason is the reason literal of the triage, for example "OT".
	Reason string `json:"reason"`
	// Description is the comment on the triage.
	Description string `json:"description"`
	// Modified is when the triage was last changed, as BDBA writes it.
	Modified string `json:"modified"`
	// User is who changed it.
	User TriageUser `json:"user"`
}

// TriageUser is the user of a triage.
type TriageUser struct {
	Username string `json:"username"`
	Email    string `json:"email"`
}

// Number is a number BDBA writes as a number or as a string, depending on the member
// and the version of the server.
type Number float64

// UnmarshalJSON reads a number, a string that holds one, or null. A string that holds
// none, the empty one included, is read as zero: BDBA writes "" for a score it lacks.
func (n *Number) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if unquoted, err := strconv.Unquote(text); err == nil {
		text = strings.TrimSpace(unquoted)
	}
	*n = 0
	if text == "" || text == "null" {
		return nil
	}
	if parsed, err := strconv.ParseFloat(text, 64); err == nil {
		*n = Number(parsed)
	}
	return nil
}

// Analysis returns the product with the given id and what BDBA found in it. The error
// is one [IsNotFound] reports when BDBA has no such product.
func (c *Client) Analysis(ctx context.Context, productID int) (*Analysis, error) {
	target := "/api/product/" + strconv.Itoa(productID) + "/"
	got, err := c.call(ctx, http.MethodGet, target, nil, http.Header{"Accept": {"application/json"}}, nil)
	if err != nil {
		return nil, fmt.Errorf("reading product %d: %w", productID, err)
	}
	// BDBA names some members with dashes and others with underscores, and has changed
	// its mind about which. The reference client reads them all as snake case.
	normalised, err := snakeCaseNames(got.body)
	if err != nil {
		return nil, fmt.Errorf("reading product %d: bdba answered with something that cannot be read: %w", productID, err)
	}
	var answered struct {
		Results *Analysis `json:"results"`
	}
	if err := decode(normalised, &answered); err != nil {
		return nil, fmt.Errorf("reading product %d: bdba answered with something that cannot be read: %w", productID, err)
	}
	if answered.Results == nil {
		return nil, fmt.Errorf("reading product %d: the answer of bdba holds no results", productID)
	}
	analysis := answered.Results
	if analysis.ProductID == 0 {
		analysis.ProductID = productID
	}
	for i := range analysis.Components {
		vulnerabilities := analysis.Components[i].Vulnerabilities
		for j := range vulnerabilities {
			v := &vulnerabilities[j]
			if len(v.Raw) == 0 || v.Raw.Kind() == jsontext.KindNull {
				v.Raw, v.RawTriages = v.RawTriages, nil
			}
			if len(v.Raw) == 0 || v.Raw.Kind() == jsontext.KindNull {
				v.Raw = nil
				continue
			}
			if err := decode(v.Raw, &v.Triages); err != nil {
				return nil, fmt.Errorf("reading product %d: the triages of %s of component %q: %w", productID, v.Vuln.CVE, analysis.Components[i].Lib, err)
			}
		}
	}
	return analysis, nil
}

// Rescan asks BDBA to analyse the content of a product again. It can when the product
// says so ([Analysis.RescanPossible]); the analysis is redone later, and the product is
// busy until then.
func (c *Client) Rescan(ctx context.Context, productID int) error {
	target := "/api/product/" + strconv.Itoa(productID) + "/rescan"
	// An empty body with its length: a POST without one is refused by some proxies.
	_, err := c.call(ctx, http.MethodPost, target, nil, http.Header{"Accept": {"application/json"}}, noContent)
	if err != nil {
		return fmt.Errorf("asking for product %d to be analysed again: %w", productID, err)
	}
	return nil
}

// Export is what BDBA exports of a product in CycloneDX.
type Export struct {
	// Document is the CycloneDX JSON document of the product: the components BDBA
	// found with their licences, and the vulnerabilities of those components.
	Document []byte
	// Triages is a CycloneDX JSON document with the triages of the product as VEX
	// statements: vulnerabilities with an analysis. It is nil when BDBA was not asked
	// for it, because Document carries the analyses itself, and when BDBA gave none;
	// NoTriages says why then.
	Triages []byte
	// NoTriages is why BDBA gave no document of the triages although it was asked
	// for one. It matches [ErrNoExport].
	NoTriages error
}

// Export has BDBA export a product whose analysis is done, and returns the documents.
// BDBA makes a report on request: Export asks for the reports, waits until they are
// made, reads them, and deletes them from BDBA. It first asks about a report after a
// second at most, then at waits that double up to pollInterval, and gives up on a
// report when the report timeout of the client has passed.
//
// The error matches [ErrNoExport] when BDBA answers but gives no document of the
// product. Triages that are missing are no error: see [Export.NoTriages].
func (c *Client) Export(ctx context.Context, productID int, pollInterval time.Duration) (*Export, error) {
	if pollInterval <= 0 {
		pollInterval = firstReportPoll
	}
	deadline := time.Now().Add(c.reportTimeout)
	product, err := c.createReport(ctx, productID, reportCycloneDX)
	if err != nil {
		return nil, fmt.Errorf("exporting product %d: %w", productID, err)
	}
	// Both reports are asked for before either is waited for: BDBA makes them at the
	// same time.
	exported := &Export{}
	triages := 0
	if exportTriageReport {
		triages, err = c.createReport(ctx, productID, reportTriages)
		switch {
		case errors.Is(err, ErrNoExport):
			exported.NoTriages = fmt.Errorf("the triages of product %d: %w", productID, err)
		case err != nil:
			c.discard(ctx, product, err)
			return nil, fmt.Errorf("exporting the triages of product %d: %w", productID, err)
		}
	}

	pause := min(firstReportPoll, pollInterval)
	if err := wait(ctx, pause); err != nil {
		c.discard(ctx, product, err)
		c.discard(ctx, triages, err)
		return nil, fmt.Errorf("exporting product %d: %w", productID, err)
	}
	exported.Document, err = c.readReport(ctx, product, deadline, pause, pollInterval)
	if err != nil {
		c.discard(ctx, triages, err)
		return nil, fmt.Errorf("exporting product %d: %w", productID, err)
	}
	if triages != 0 {
		exported.Triages, err = c.readReport(ctx, triages, deadline, pause, pollInterval)
		switch {
		case errors.Is(err, ErrNoExport):
			exported.NoTriages = fmt.Errorf("the triages of product %d: %w", productID, err)
		case err != nil:
			return nil, fmt.Errorf("exporting the triages of product %d: %w", productID, err)
		}
	}
	return exported, nil
}

// createReport asks BDBA for a report of a product and returns the id of the report.
func (c *Client) createReport(ctx context.Context, productID int, request string) (int, error) {
	target := "/api-v2/products/" + strconv.Itoa(productID) + "/report"
	header := http.Header{"Accept": {mediaTypeReportGenerate}, "Content-Type": {"application/json"}}
	got, err := c.call(ctx, http.MethodPost, target, nil, header, func() (io.ReadCloser, error) {
		return jsonContent{strings.NewReader(request)}, nil
	})
	if err != nil {
		return 0, noExport(err)
	}
	var created struct {
		ReportID *int `json:"reportId"`
	}
	if err := decode(got.body, &created); err != nil {
		return 0, fmt.Errorf("%w: bdba answered POST %s with something that cannot be read: %w", ErrNoExport, target, err)
	}
	if created.ReportID == nil || *created.ReportID == 0 {
		return 0, fmt.Errorf("%w: the answer of bdba to POST %s names no report", ErrNoExport, target)
	}
	return *created.ReportID, nil
}

// readReport waits until BDBA has made a report, reads it, and deletes it from BDBA,
// whatever became of it. pause is the wait before BDBA is asked a second time; the
// waits that follow double, up to pollInterval.
func (c *Client) readReport(ctx context.Context, reportID int, deadline time.Time, pause, pollInterval time.Duration) (content []byte, err error) {
	defer func() { c.discard(ctx, reportID, err) }()
	target := "/api-v2/reports/" + strconv.Itoa(reportID)
	for {
		got, err := c.call(ctx, http.MethodGet, target, nil, http.Header{"Accept": {mediaTypeReport}}, nil)
		if err != nil {
			return nil, noExport(err)
		}
		var state struct {
			Status     string `json:"status"`
			FailReason string `json:"failReason"`
		}
		if err := decode(got.body, &state); err != nil {
			return nil, fmt.Errorf("%w: bdba answered GET %s with something that cannot be read: %w", ErrNoExport, target, err)
		}
		if state.Status == reportReady {
			break
		}
		if state.Status == reportFailed {
			return nil, fmt.Errorf("%w: bdba failed to make report %d: %s", ErrNoExport, reportID, state.FailReason)
		}
		if time.Until(deadline) < pause {
			return nil, fmt.Errorf("%w: bdba has not made report %d within %s (status %q)", ErrNoExport, reportID, c.reportTimeout, state.Status)
		}
		if err := wait(ctx, pause); err != nil {
			return nil, err
		}
		pause = min(2*pause, max(pollInterval, pause))
	}
	got, err := c.call(ctx, http.MethodGet, target+"/download", nil, http.Header{"Accept": {mediaTypeCycloneDX}}, nil)
	if err != nil {
		return nil, noExport(err)
	}
	return got.body, nil
}

// discard deletes a report from BDBA: it is made for one reading. cause is the error
// the reading ended with, nil when it went well. A report that cannot be deleted is
// left behind, with a warning; nothing depends on it. The removal does not end with
// ctx: a scan that was cut off leaves nothing behind either.
func (c *Client) discard(ctx context.Context, reportID int, cause error) {
	if reportID == 0 || errors.Is(cause, ErrUnauthorized) {
		// No report, or a token BDBA refuses: it would refuse the removal as well.
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	target := "/api-v2/reports/" + strconv.Itoa(reportID)
	if _, err := c.call(ctx, http.MethodDelete, target, nil, http.Header{"Accept": {mediaTypeReport}}, nil); err != nil {
		slog.WarnContext(ctx, "a report could not be deleted from bdba; it is left behind", "report", reportID, "error", err)
	}
}

// noExport returns the error of a call for a report as an export reports it. An answer
// that says the request is not one BDBA takes (any 4xx but a refused token) matches
// [ErrNoExport]: a server without the newer API answers 404, one that does not know a
// report or one of its options 400. A server that fails (5xx), turns requests away or
// does not answer is no different from one that does so for any other call.
func noExport(err error) error {
	var failure *APIError
	if !errors.As(err, &failure) || failure.Status < 400 || failure.Status >= 500 ||
		errors.Is(err, ErrUnauthorized) || errors.Is(err, scan.ErrBusy) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrNoExport, err)
}

// ProductTriage is a triage that is for one product alone, as the newer API of BDBA
// lists it.
type ProductTriage struct {
	// ID is the id of the triage: what it is changed and removed by. Zero when BDBA
	// names none for it.
	ID int
	// ProductID is the id of the product the triage is for.
	ProductID int
	// Component and Version name the component and VulnID the vulnerability the triage
	// is about. Version is empty for a component BDBA gives no version for.
	Component, Version, VulnID string
	// Reason is the reason literal of the triage as BDBA lists it, for example "OT".
	Reason string
	// Description is the comment on the triage.
	Description string
}

// listedTriage is a triage as the newer API answers with it. It names no id of its
// own: the id is the end of the link the triage has to itself.
type listedTriage struct {
	ID               *int    `json:"id"`
	ComponentName    string  `json:"componentName"`
	ComponentVersion *string `json:"componentVersion"`
	VulnID           string  `json:"vulnId"`
	Scope            string  `json:"scope"`
	Rationale        string  `json:"rationale"`
	Description      string  `json:"description"`
	Product          *struct {
		ID *int `json:"id"`
	} `json:"product"`
	Links []struct {
		Rel  string `json:"rel"`
		Href string `json:"href"`
	} `json:"_links"`
}

// triage returns a listed triage as the client hands it out.
func (l *listedTriage) triage() ProductTriage {
	read := ProductTriage{Component: l.ComponentName, VulnID: l.VulnID, Reason: l.Rationale, Description: l.Description}
	if l.ComponentVersion != nil {
		read.Version = *l.ComponentVersion
	}
	if l.Product != nil && l.Product.ID != nil {
		read.ProductID = *l.Product.ID
	}
	// An answer may name the reason the way a request does.
	for literal, name := range writableReasons {
		if name == l.Rationale {
			read.Reason = literal
		}
	}
	if l.ID != nil {
		read.ID = *l.ID
		return read
	}
	for _, link := range l.Links {
		if link.Rel != "self" {
			continue
		}
		parsed, err := url.Parse(link.Href)
		if err != nil {
			continue
		}
		segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if id, err := strconv.Atoi(segments[len(segments)-1]); err == nil && id > 0 {
			read.ID = id
		}
	}
	return read
}

// ProductTriages returns the triages that are for the given product alone (the scope
// BDBA calls "scan"), in the order of BDBA. A triage that reaches the product from
// further up, because it is for its group, its file name, its content or the whole
// account, is not among them.
//
// The filters of the list are not relied upon: a triage BDBA lists that is for another
// product, or of another scope, is left out here. Neither is the size of a page: the
// list is read until BDBA has listed as many triages as it says there are, and until
// a page comes back empty when it does not say. The error matches [ErrNoTriageAPI]
// when the server does not have the API.
func (c *Client) ProductTriages(ctx context.Context, productID int) ([]ProductTriage, error) {
	type page struct {
		Collection *struct {
			ItemCount *int `json:"itemCount"`
		} `json:"_collection"`
		Items []listedTriage `json:"_items"`
	}
	var triages []ProductTriage
	for pages, offset := 0, 0; ; pages++ {
		if pages == maxPages {
			return nil, fmt.Errorf("listing the triages of product %d: more than %d pages", productID, maxPages)
		}
		query := url.Values{
			"product": {strconv.Itoa(productID)},
			"scope":   {triageScopeScan},
			"_limit":  {strconv.Itoa(triagePage)},
			"_offset": {strconv.Itoa(offset)},
		}
		got, err := c.call(ctx, http.MethodGet, "/api-v2/triages", query, http.Header{"Accept": {mediaTypeTriageList}}, nil)
		switch {
		case IsNotFound(err):
			return nil, fmt.Errorf("listing the triages of product %d: %w: %w", productID, ErrNoTriageAPI, err)
		case err != nil:
			return nil, fmt.Errorf("listing the triages of product %d: %w", productID, err)
		}
		var current page
		if err := decode(got.body, &current); err != nil {
			return nil, fmt.Errorf("listing the triages of product %d: bdba answered with something that cannot be read: %w", productID, err)
		}
		for i := range current.Items {
			listed := current.Items[i].triage()
			if listed.ProductID == productID && (current.Items[i].Scope == triageScopeScan || current.Items[i].Scope == TriageScopeResult) {
				triages = append(triages, listed)
			}
		}
		offset += len(current.Items)
		if len(current.Items) == 0 || (current.Collection != nil && current.Collection.ItemCount != nil && offset >= *current.Collection.ItemCount) {
			return triages, nil
		}
	}
}

// rationale returns the name the newer API takes in a request for a reason literal.
func rationale(reason string) (string, error) {
	name, ok := writableReasons[reason]
	if !ok {
		return "", fmt.Errorf("bdba: %q is no reason a triage can be written with: it is one of %s", reason, strings.Join(WritableReasons(), ", "))
	}
	return name, nil
}

// CreateTriage records a triage for one product: the vulnerability VulnID of the
// component Component in the version Version does not count there, for the reason
// Reason (one of [WritableReasons]) and with the description Description. The scope of
// the triage is the product ProductID and nothing else; ID is not read. It returns the
// triage with the id BDBA gave it, zero when the answer names none.
//
// BDBA is not asked whether the product has such a vulnerability first: that is the
// caller's to know.
func (c *Client) CreateTriage(ctx context.Context, triage ProductTriage) (ProductTriage, error) {
	name, err := rationale(triage.Reason)
	if err != nil {
		return ProductTriage{}, err
	}
	type product struct {
		ID int `json:"id"`
	}
	request := struct {
		ComponentName string `json:"componentName"`
		// The version is a member a request has to have; it is null for a component
		// without one.
		ComponentVersion *string `json:"componentVersion"`
		VulnID           string  `json:"vulnId"`
		Scope            string  `json:"scope"`
		Rationale        string  `json:"rationale"`
		Description      string  `json:"description"`
		Product          product `json:"product"`
	}{
		ComponentName: triage.Component, VulnID: triage.VulnID, Scope: triageScopeScan,
		Rationale: name, Description: triage.Description, Product: product{ID: triage.ProductID},
	}
	if triage.Version != "" {
		request.ComponentVersion = &triage.Version
	}
	got, err := c.sendJSON(ctx, http.MethodPost, "/api-v2/triages", request)
	if err != nil {
		return ProductTriage{}, fmt.Errorf("recording a triage of %s for product %d: %w", triage.VulnID, triage.ProductID, err)
	}
	var created listedTriage
	if err := decode(got.body, &created); err == nil {
		triage.ID = created.triage().ID
	} else {
		// The triage is recorded all the same.
		triage.ID = 0
	}
	return triage, nil
}

// UpdateTriage changes the reason (one of [WritableReasons]) and the description of the
// triage with the given id. The error is one [IsNotFound] reports when BDBA has no such
// triage any more.
func (c *Client) UpdateTriage(ctx context.Context, triageID int, reason, description string) error {
	name, err := rationale(reason)
	if err != nil {
		return err
	}
	request := struct {
		Rationale   string `json:"rationale"`
		Description string `json:"description"`
	}{Rationale: name, Description: description}
	if _, err := c.sendJSON(ctx, http.MethodPatch, "/api-v2/triages/"+strconv.Itoa(triageID), request); err != nil {
		return fmt.Errorf("changing triage %d: %w", triageID, err)
	}
	return nil
}

// DeleteTriage removes the triage with the given id. A triage BDBA does not have any
// more is removed: that is no error.
func (c *Client) DeleteTriage(ctx context.Context, triageID int) error {
	target := "/api-v2/triages/" + strconv.Itoa(triageID)
	_, err := c.call(ctx, http.MethodDelete, target, nil, http.Header{"Accept": {mediaTypeTriage}}, nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("removing triage %d: %w", triageID, err)
	}
	return nil
}

// sendJSON sends a request of the newer API for a triage whose body is value as JSON.
func (c *Client) sendJSON(ctx context.Context, method, target string, value any) (*answer, error) {
	body, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("bdba: %s %s: %w", method, target, err)
	}
	header := http.Header{"Accept": {mediaTypeTriage}, "Content-Type": {"application/json"}}
	return c.call(ctx, method, target, nil, header, func() (io.ReadCloser, error) {
		return jsonContent{strings.NewReader(string(body))}, nil
	})
}

// jsonContent is the content of a request whose body is a JSON document. Its length is
// known, so the request is not sent in chunks.
type jsonContent struct{ *strings.Reader }

func (jsonContent) Close() error { return nil }

// noContent is the content of a request with an empty body.
func noContent() (io.ReadCloser, error) { return http.NoBody, nil }

// lenient reads what BDBA sends as it is: an answer of a server is no place to insist
// on valid UTF-8 or on members named once.
var lenient = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

func decode(data []byte, out any) error {
	return json.Unmarshal(data, out, lenient)
}

// snakeCaseNames returns the JSON document with every dash in the name of a member
// replaced by an underscore, at any depth. Values are kept as they are.
func snakeCaseNames(data []byte) ([]byte, error) {
	in := jsontext.NewDecoder(bytes.NewReader(data), lenient)
	var out bytes.Buffer
	out.Grow(len(data))
	enc := jsontext.NewEncoder(&out, lenient)
	for {
		kind := in.PeekKind()
		if kind == 0 {
			// The end of the document, or what is wrong with it.
			if _, err := in.ReadToken(); !errors.Is(err, io.EOF) {
				return nil, err
			}
			if out.Len() == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return out.Bytes(), nil
		}
		parent, members := in.StackIndex(in.StackDepth())
		isName := parent == jsontext.KindBeginObject && members%2 == 0 && kind == jsontext.KindString
		switch {
		case isName:
			token, err := in.ReadToken()
			if err != nil {
				return nil, err
			}
			if err := enc.WriteToken(jsontext.String(strings.ReplaceAll(token.String(), "-", "_"))); err != nil {
				return nil, err
			}
		case kind == jsontext.KindBeginObject, kind == jsontext.KindEndObject, kind == jsontext.KindBeginArray, kind == jsontext.KindEndArray:
			token, err := in.ReadToken()
			if err != nil {
				return nil, err
			}
			if err := enc.WriteToken(token); err != nil {
				return nil, err
			}
		default:
			value, err := in.ReadValue()
			if err != nil {
				return nil, err
			}
			if err := enc.WriteValue(value); err != nil {
				return nil, err
			}
		}
	}
}

// answer is what BDBA sent back.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// get reads the JSON resource at target into out.
func (c *Client) get(ctx context.Context, target string, query url.Values, out any) error {
	got, err := c.call(ctx, http.MethodGet, target, query, http.Header{"Accept": {"application/json"}}, nil)
	if err != nil {
		return err
	}
	if err := decode(got.body, out); err != nil {
		return fmt.Errorf("bdba answered GET %s with something that cannot be read: %w", requestPath(target), err)
	}
	return nil
}

// call sends an authenticated request and returns the answer when it is a success.
// content is nil for a request without a body.
func (c *Client) call(ctx context.Context, method, target string, query url.Values, header http.Header, content func() (io.ReadCloser, error)) (*answer, error) {
	resolved, err := c.resolve(target, query)
	if err != nil {
		return nil, err
	}
	header.Set("Authorization", "Bearer "+c.apiToken)
	got, err := c.send(ctx, method, resolved, header, content)
	if err != nil {
		return nil, err
	}
	switch {
	case got.status >= 200 && got.status < 300:
		return got, nil
	case got.status == http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: %w", ErrUnauthorized, apiError(method, resolved, got))
	default:
		return nil, apiError(method, resolved, got)
	}
}

// send sends one request under the rate limit and returns the answer, whatever its
// status, except 429 and 503: for those it waits as the answer asks and sends the
// request again, as long as the context and the retry budget allow the wait.
func (c *Client) send(ctx context.Context, method string, target *url.URL, header http.Header, content func() (io.ReadCloser, error)) (*answer, error) {
	waited := time.Duration(0)
	for {
		if err := c.limiter.Wait(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			// The wait for the rate limit would outlast the context.
			return nil, fmt.Errorf("%w: the rate limit for bdba leaves no room for %s %s: %w", scan.ErrBusy, method, target.Path, err)
		}
		got, err := c.roundTrip(ctx, method, target, header, content)
		if err != nil {
			return nil, err
		}
		if got.status != http.StatusTooManyRequests && got.status != http.StatusServiceUnavailable {
			return got, nil
		}

		wait := retryAfter(got.header.Get("Retry-After"))
		failure := apiError(method, target, got)
		if waited+wait > c.budget {
			return nil, fmt.Errorf("%w: bdba asks to wait %s, more than the %s a call waits in total: %w", scan.ErrBusy, wait, c.budget, failure)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return nil, fmt.Errorf("%w: bdba asks to wait %s, longer than the request has left: %w", scan.ErrBusy, wait, failure)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
		waited += wait
	}
}

// roundTrip sends one request and reads its answer.
func (c *Client) roundTrip(ctx context.Context, method string, target *url.URL, header http.Header, content func() (io.ReadCloser, error)) (*answer, error) {
	var body io.ReadCloser
	if content != nil {
		opened, err := content()
		if err != nil {
			return nil, fmt.Errorf("bdba: %s %s: the content to send: %w", method, target.Path, err)
		}
		body = opened
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, fmt.Errorf("bdba: %s %s: %w", method, target.Path, err)
	}
	if sized, ok := body.(interface{ Len() int }); ok {
		// Content of a known length is sent with it.
		request.ContentLength = int64(sized.Len())
	}
	if content != nil {
		// The transport asks for the content again when it has to send the request
		// a second time, for example after a redirect.
		request.GetBody = content
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("bdba: %s %s: %w", method, target.Path, err)
	}
	defer func() { _ = response.Body.Close() }()
	read, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, fmt.Errorf("bdba: reading the answer to %s %s: %w", method, target.Path, err)
	case len(read) > maxAnswer:
		return nil, fmt.Errorf("bdba: the answer to %s %s is larger than %d bytes", method, target.Path, maxAnswer)
	}
	return &answer{status: response.StatusCode, header: response.Header, body: read}, nil
}

// resolve returns the URL of a request: for a path the URL below the base URL of the
// server, for a URL BDBA named in an answer that URL on the host of the base URL. The
// server may know itself under another name than the client does, and the API token
// must not follow a link to anywhere else.
func (c *Client) resolve(target string, query url.Values) (*url.URL, error) {
	parsed, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("bdba: invalid url %q: %w", target, err)
	}
	resolved := *c.base
	if parsed.Host == "" {
		resolved.Path = c.base.Path + parsed.Path
		resolved.RawPath = ""
		if parsed.RawPath != "" {
			resolved.RawPath = c.base.EscapedPath() + parsed.RawPath
		}
	} else {
		resolved.Path, resolved.RawPath = parsed.Path, parsed.RawPath
	}
	values := parsed.Query()
	for name, value := range query {
		values[name] = value
	}
	resolved.RawQuery = values.Encode()
	return &resolved, nil
}

func apiError(method string, target *url.URL, got *answer) *APIError {
	body := got.body
	if len(body) > MaxErrorBody {
		body = body[:MaxErrorBody]
	}
	return &APIError{
		Method: method,
		Path:   target.Path,
		Status: got.status,
		Body:   strings.TrimSpace(strings.ToValidUTF8(string(body), "")),
	}
}

// retryAfter returns how long a Retry-After header asks to wait: a number of seconds
// or a date. [DefaultRetryAfter] for a header that says neither, at least a second.
func retryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.Atoi(header); err == nil {
		return max(time.Duration(seconds)*time.Second, time.Second)
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(time.Until(date), time.Second)
	}
	return DefaultRetryAfter
}

// sleep waits for d or until ctx is done, whichever comes first.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// requestPath returns the path of a path or URL, for messages.
func requestPath(target string) string {
	if parsed, err := url.Parse(target); err == nil {
		return parsed.Path
	}
	return target
}

// The layouts BDBA writes instants in: with a zone, or without one, which means UTC.
var timeLayouts = [...]string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"}

// parseTime reads an instant as BDBA writes it. Zero for what is none.
func parseTime(value string) time.Time {
	for _, layout := range timeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}
