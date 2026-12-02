package blackduck

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"ocm.software/open-component-model/bindings/go/scan"
)

// The media types of the Black Duck REST API. For the status of a BOM and for its
// vulnerable components the Accept header selects the shape of the answer: version 6
// is the one with scores, remediation comments and remediation dates.
const (
	mediaTypeJSON   = "application/json"
	mediaTypeUser   = "application/vnd.blackducksoftware.user-4+json"
	mediaTypeStatus = "application/vnd.blackducksoftware.status-4+json"
	mediaTypeBOM    = "application/vnd.blackducksoftware.bill-of-materials-6+json"

	// MediaTypeCycloneDX is the media type under which a CycloneDX JSON document is
	// imported.
	MediaTypeCycloneDX = "application/vnd.cyclonedx"
	// MediaTypeSPDX is the media type under which an SPDX document is imported.
	MediaTypeSPDX = "application/spdx"
)

// The states of a scan, which is what Black Duck calls one import of a document.
const (
	ScanStateStarted = "STARTED"
	ScanStateSuccess = "SUCCESS"
	ScanStateFailure = "FAILURE"
)

// The states of the BOM of a project version with regard to one scan
// ([Client.ScanBOMStatus]).
const (
	ScanBOMNotIncluded = "NOT_INCLUDED"
	ScanBOMBuilding    = "BUILDING"
	ScanBOMSuccess     = "SUCCESS"
	ScanBOMFailure     = "FAILURE"
)

// The states of the BOM of a project version as a whole ([Client.VersionBOMStatus]).
const (
	VersionBOMProcessing           = "PROCESSING"
	VersionBOMProcessingWithErrors = "PROCESSING_WITH_ERRORS"
	VersionBOMUpToDate             = "UP_TO_DATE"
	VersionBOMUpToDateWithErrors   = "UP_TO_DATE_WITH_ERRORS"
)

// NotificationTypeVulnerability is the type of the notifications that say that the
// vulnerabilities of a component changed.
const NotificationTypeVulnerability = "VULNERABILITY"

const (
	// DefaultRetryAfter is how long the client waits before it repeats a request Black
	// Duck answered 429 or 503 without saying how long to wait.
	DefaultRetryAfter = 30 * time.Second
	// DefaultRetryBudget is how long one call waits in total for Black Duck to take a
	// request it answers 429 or 503, unless [WithRetryBudget] says otherwise.
	DefaultRetryBudget = 2 * time.Minute

	// MaxErrorBody is the number of bytes of an answer an [APIError] keeps.
	MaxErrorBody = 2 << 10

	// maxAnswer bounds the answer of Black Duck the client reads into memory. A page of
	// 500 vulnerable components is a few megabytes.
	maxAnswer = 256 << 20

	// tokenMargin is how long before its end a bearer token is replaced.
	tokenMargin = time.Minute

	// The page sizes of the lists the client reads. The server allows up to 1000.
	pageSize              = 100
	pageSizeVulnerable    = 500
	pageSizeNotifications = 100

	// notificationTime is the layout of the dates of a notification query: UTC with
	// milliseconds.
	notificationTime = "2006-01-02T15:04:05.000Z"
)

// ErrUnauthorized is matched by the error of a call Black Duck refuses the API token
// for: the token is wrong, expired or revoked. Nothing works until it is replaced.
var ErrUnauthorized = errors.New("black duck refuses the api token")

// APIError is an answer of Black Duck that is no success.
type APIError struct {
	// Method and Path name the request.
	Method, Path string
	// Status is the HTTP status of the answer.
	Status int
	// Body is the beginning of the answer, at most [MaxErrorBody] bytes.
	Body string
}

// Error names the request, the status and what Black Duck said.
func (e *APIError) Error() string {
	message := fmt.Sprintf("black duck answered %s %s with status %d", e.Method, e.Path, e.Status)
	if e.Body != "" {
		message += ": " + e.Body
	}
	return message
}

// IsNotFound reports whether err is an answer of Black Duck with the status 404.
func IsNotFound(err error) bool {
	var failure *APIError
	return errors.As(err, &failure) && failure.Status == http.StatusNotFound
}

// Client is a client of the REST API of one Black Duck server. It is the only place
// that knows the paths, media types and member names of that API.
//
// All requests of a client share one rate limit and one bearer token. The token is
// obtained with the API token when it is first needed, kept until a minute before it
// ends, and obtained again, once per call, when Black Duck answers 401.
//
// A request Black Duck answers 429 or 503 is repeated after the time its Retry-After
// header names ([DefaultRetryAfter] without one), as long as the context and the retry
// budget of the call allow the wait. When they do not, the error of the call matches
// [scan.ErrBusy]. Any other answer that is no success is an [*APIError].
//
// A client is safe for concurrent use.
type Client struct {
	base     *url.URL
	apiToken string
	http     *http.Client
	limiter  *rate.Limiter
	budget   time.Duration

	// authenticating is held by the one call that obtains a bearer token.
	authenticating chan struct{}
	// The bearer token and when to replace it, and the URLs of the projects found by
	// name, guarded by mu.
	mu       sync.Mutex
	bearer   string
	renewAt  time.Time
	projects map[string]string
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

// WithRetryBudget sets how long one call waits in total for Black Duck to take a
// request it answers 429 or 503. Default: [DefaultRetryBudget]. With a budget of zero
// such an answer fails the call at once.
func WithRetryBudget(budget time.Duration) ClientOption {
	return func(c *Client) { c.budget = max(budget, 0) }
}

// NewClient returns a client for the Black Duck server at baseURL that authenticates
// with apiToken and sends its requests with hc. The client of hc carries the TLS trust
// and the timeouts for the server; it needs no credentials.
//
// The URLs Black Duck names in its answers are followed on the host of baseURL only:
// the bearer token is never sent anywhere else.
func NewClient(baseURL, apiToken string, hc *http.Client, opts ...ClientOption) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	switch {
	case err != nil:
		return nil, fmt.Errorf("blackduck: invalid url: %w", err)
	case base.Scheme != "http" && base.Scheme != "https", base.Host == "":
		return nil, fmt.Errorf("blackduck: invalid url %q: an http or https URL with a host is needed", baseURL)
	case apiToken == "":
		return nil, errors.New("blackduck: no api token")
	case hc == nil:
		return nil, errors.New("blackduck: no http client")
	}
	base.RawQuery, base.Fragment, base.User = "", "", nil
	c := &Client{
		base:           base,
		apiToken:       apiToken,
		http:           hc,
		limiter:        rate.NewLimiter(rate.Inf, 1),
		budget:         DefaultRetryBudget,
		authenticating: make(chan struct{}, 1),
		projects:       map[string]string{},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// answer is what Black Duck sent back.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// meta is the _meta member of a resource of Black Duck.
type meta struct {
	Href  string `json:"href"`
	Links []link `json:"links"`
}

type link struct {
	Rel  string `json:"rel"`
	Href string `json:"href"`
}

// link returns the URL of the link with the given relation, "" without one.
func (m meta) link(rel string) string {
	for _, l := range m.Links {
		if l.Rel == rel {
			return l.Href
		}
	}
	return ""
}

// page is one page of a list of Black Duck.
type page[T any] struct {
	TotalCount int `json:"totalCount"`
	Items      []T `json:"items"`
}

// Authenticate obtains a new bearer token with the API token, whether the client holds
// one or not. The error matches [ErrUnauthorized] when Black Duck refuses the token.
func (c *Client) Authenticate(ctx context.Context) error {
	c.mu.Lock()
	held := c.bearer
	c.mu.Unlock()
	// The token the client holds counts as refused: another one is obtained.
	_, err := c.token(ctx, held)
	return err
}

// ServerVersion returns the version of the Black Duck server.
func (c *Client) ServerVersion(ctx context.Context) (string, error) {
	var current struct {
		Version string `json:"version"`
	}
	if err := c.get(ctx, "/api/current-version", nil, mediaTypeStatus, &current); err != nil {
		return "", err
	}
	if current.Version == "" {
		return "", errors.New("black duck names no version of itself")
	}
	return current.Version, nil
}

// FindVersion looks up the version with the given name of the project with the given
// name and returns its URL. Both names are compared as a whole: the filter of Black
// Duck matches names that merely begin alike.
func (c *Client) FindVersion(ctx context.Context, project, version string) (versionURL string, found bool, err error) {
	projectURL, found, err := c.findProject(ctx, project)
	if err != nil || !found {
		return "", false, err
	}
	type item struct {
		VersionName string `json:"versionName"`
		Meta        meta   `json:"_meta"`
	}
	query := url.Values{"q": {"versionName:" + version}}
	for candidate, err := range list[item](ctx, c, projectURL+"/versions", query, mediaTypeJSON, pageSize) {
		switch {
		case IsNotFound(err):
			// The project is gone since its URL was remembered.
			c.mu.Lock()
			delete(c.projects, project)
			c.mu.Unlock()
			return "", false, nil
		case err != nil:
			return "", false, fmt.Errorf("looking up version %q of project %q: %w", version, project, err)
		case candidate.VersionName == version && candidate.Meta.Href != "":
			return candidate.Meta.Href, true, nil
		}
	}
	return "", false, nil
}

// findProject returns the URL of the project with the given name. A project that was
// found once is not looked up again.
func (c *Client) findProject(ctx context.Context, name string) (projectURL string, found bool, err error) {
	c.mu.Lock()
	known, ok := c.projects[name]
	c.mu.Unlock()
	if ok {
		return known, true, nil
	}
	type item struct {
		Name string `json:"name"`
		Meta meta   `json:"_meta"`
	}
	for candidate, err := range list[item](ctx, c, "/api/projects", url.Values{"q": {"name:" + name}}, mediaTypeJSON, pageSize) {
		switch {
		case err != nil:
			return "", false, fmt.Errorf("looking up project %q: %w", name, err)
		case candidate.Name == name && candidate.Meta.Href != "":
			c.mu.Lock()
			c.projects[name] = candidate.Meta.Href
			c.mu.Unlock()
			return candidate.Meta.Href, true, nil
		}
	}
	return "", false, nil
}

// ImportSBOM uploads an SBOM document for the version with the given name of the
// project with the given name. Black Duck creates the project and the version when
// they do not exist, and processes the document later: the import has been taken when
// the call returns, not finished.
//
// mediaType is [MediaTypeCycloneDX] or [MediaTypeSPDX]; fileName is the name of the
// uploaded file. The scan the import becomes is named by Black Duck from what the
// document says it is about (the name of its metadata.component for CycloneDX), not by
// the caller: a document of the same name replaces the one imported before for the
// same version, and is refused with the status 409 when the name belongs to a scan of
// another version.
//
// Components Black Duck does not know are left out of its BOM: the client does not ask
// for custom components to be created for them.
func (c *Client) ImportSBOM(ctx context.Context, project, version, fileName string, document []byte, mediaType string) error {
	body, contentType, err := importForm(project, version, fileName, document, mediaType)
	if err != nil {
		return fmt.Errorf("writing the import form: %w", err)
	}
	header := http.Header{"Accept": {mediaTypeJSON}, "Content-Type": {contentType}}
	if _, err := c.call(ctx, http.MethodPost, "/api/scan/data", nil, header, body); err != nil {
		return fmt.Errorf("importing the sbom of version %q of project %q: %w", version, project, err)
	}
	return nil
}

// importForm returns the multipart form of an import and its content type: the names
// of project and version as fields, and the document as the file.
func importForm(project, version, fileName string, document []byte, mediaType string) (body []byte, contentType string, err error) {
	var buffer bytes.Buffer
	buffer.Grow(len(document) + 1024)
	form := multipart.NewWriter(&buffer)
	for _, field := range [...]struct{ name, value string }{{"projectName", project}, {"versionName", version}} {
		if err := form.WriteField(field.name, field.value); err != nil {
			return nil, "", err
		}
	}
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", fileName)},
		"Content-Type":        {mediaType},
	})
	if err != nil {
		return nil, "", err
	}
	if _, err := file.Write(document); err != nil {
		return nil, "", err
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), form.FormDataContentType(), nil
}

// Scan is one import of a document as Black Duck keeps it: a code location, which
// carries the name, with its latest scan.
type Scan struct {
	// Name is the name of the code location. It begins with what the imported document
	// says it is about.
	Name string
	// ID is the id of the latest scan of the code location, "" while it has none.
	ID string
	// State is the state of that scan: [ScanStateStarted], [ScanStateSuccess] or
	// [ScanStateFailure]; "" while there is no scan.
	State string
	// StatusMessage is what Black Duck says about the state.
	StatusMessage string
	// MatchCount is the number of components of the document Black Duck knows, -1 when
	// it does not say. The BOM of a scan without matches is never built.
	MatchCount int
}

// Scans returns the scans that are mapped to the project version with the given URL
// and whose name begins with namePrefix.
func (c *Client) Scans(ctx context.Context, versionURL, namePrefix string) ([]Scan, error) {
	type location struct {
		Name                 string `json:"name"`
		MappedProjectVersion string `json:"mappedProjectVersion"`
		Meta                 meta   `json:"_meta"`
	}
	type summary struct {
		ScanState     string   `json:"scanState"`
		StatusMessage string   `json:"statusMessage"`
		MatchCount    *float64 `json:"matchCount"`
		Meta          meta     `json:"_meta"`
	}

	var scans []Scan
	query := url.Values{"q": {"name:" + namePrefix}}
	for found, err := range list[location](ctx, c, "/api/codelocations", query, mediaTypeJSON, pageSize) {
		if err != nil {
			return nil, fmt.Errorf("looking up the scans named %q: %w", namePrefix, err)
		}
		if !strings.HasPrefix(found.Name, namePrefix) || !sameResource(found.MappedProjectVersion, versionURL) {
			continue
		}
		current := Scan{Name: found.Name, MatchCount: -1}
		if latest := found.Meta.link("latest-scan"); latest != "" {
			var latestScan summary
			switch err := c.get(ctx, latest, nil, mediaTypeJSON, &latestScan); {
			case IsNotFound(err):
				// The code location is there, its scan not yet.
			case err != nil:
				return nil, fmt.Errorf("reading the latest scan of %q: %w", found.Name, err)
			default:
				current.State = latestScan.ScanState
				current.StatusMessage = latestScan.StatusMessage
				current.ID = lastSegment(latestScan.Meta.Href)
				if latestScan.MatchCount != nil {
					current.MatchCount = int(*latestScan.MatchCount)
				}
			}
		}
		scans = append(scans, current)
	}
	return scans, nil
}

// ScanBOMStatus returns how far the BOM of the project version with the given URL is
// with regard to the scan with the given id: [ScanBOMNotIncluded], [ScanBOMBuilding],
// [ScanBOMSuccess] or [ScanBOMFailure]. Servers older than 2022.10.0 do not know the
// call: the error is then one [IsNotFound] reports.
func (c *Client) ScanBOMStatus(ctx context.Context, versionURL, scanID string) (string, error) {
	return c.bomStatus(ctx, versionURL+"/bom-status/"+url.PathEscape(scanID))
}

// VersionBOMStatus returns the state of the BOM of the project version with the given
// URL as a whole: one of the VersionBOM constants. It says [VersionBOMUpToDate] also
// before the processing of an import that was just taken has begun.
func (c *Client) VersionBOMStatus(ctx context.Context, versionURL string) (string, error) {
	return c.bomStatus(ctx, versionURL+"/bom-status")
}

func (c *Client) bomStatus(ctx context.Context, target string) (string, error) {
	var state struct {
		Status string `json:"status"`
	}
	if err := c.get(ctx, target, nil, mediaTypeBOM, &state); err != nil {
		return "", err
	}
	return state.Status, nil
}

// VulnerableComponent is one vulnerability of one component version in the BOM of a
// project version, with its remediation.
type VulnerableComponent struct {
	// ComponentName and ComponentVersionName name the component version.
	ComponentName        string `json:"componentName"`
	ComponentVersionName string `json:"componentVersionName"`
	// ComponentVersionOriginID names the origin of the component version, for example
	// its coordinates in a package repository. One component version can be in a BOM
	// with several origins.
	ComponentVersionOriginID string `json:"componentVersionOriginId"`
	// PackageURL is the package URL of the component version; servers older than
	// 2022.10.2 give none.
	PackageURL string `json:"packageUrl"`
	// Vulnerability is the vulnerability and its remediation.
	Vulnerability Vulnerability `json:"-"`
	// Raw is the vulnerabilityWithRemediation member as Black Duck sent it.
	Raw jsontext.Value `json:"vulnerabilityWithRemediation"`
}

// Vulnerability is what the client reads of the vulnerabilityWithRemediation member of
// a vulnerable component.
type Vulnerability struct {
	// Name is the id of the vulnerability, a CVE or a BDSA id.
	Name string `json:"vulnerabilityName"`
	// Source is where the vulnerability comes from: NVD or BDSA.
	Source string `json:"source"`
	// Related is the URL of the vulnerability of the other source that describes the
	// same issue, "" without one. Its last path segment is the id.
	Related string `json:"relatedVulnerability"`
	// OverallScore and BaseScore are CVSS scores, nil when Black Duck gives none.
	OverallScore *float64 `json:"overallScore"`
	BaseScore    *float64 `json:"baseScore"`
	// Severity is the severity literal, for example HIGH.
	Severity string `json:"severity"`
	// Description describes the vulnerability.
	Description string `json:"description"`

	// RemediationStatus is the status literal of the remediation, for example NEW.
	RemediationStatus string `json:"remediationStatus"`
	// RemediationComment is the comment on the remediation, "" without one.
	RemediationComment string `json:"remediationComment"`
	// RemediationCreatedAt and RemediationUpdatedAt are when the remediation was created
	// and last changed, as Black Duck writes them (RFC 3339).
	RemediationCreatedAt string `json:"remediationCreatedAt"`
	RemediationUpdatedAt string `json:"remediationUpdatedAt"`
	// RemediationCreatedBy and RemediationUpdatedBy are the names of the users who did.
	RemediationCreatedBy string `json:"remediationCreatedBy"`
	RemediationUpdatedBy string `json:"remediationUpdatedBy"`
}

// VulnerableComponents returns the vulnerable components of the BOM of the project
// version with the given URL, page by page. The sequence ends with the first error.
func (c *Client) VulnerableComponents(ctx context.Context, versionURL string) iter.Seq2[VulnerableComponent, error] {
	// Without the parameter a BDSA entry names its CVE only when the CVE has a score.
	query := url.Values{"showUnscoredRelatedVulnerability": {"true"}}
	return func(yield func(VulnerableComponent, error) bool) {
		for component, err := range list[VulnerableComponent](ctx, c, versionURL+"/vulnerable-bom-components", query, mediaTypeBOM, pageSizeVulnerable) {
			if err != nil {
				yield(VulnerableComponent{}, fmt.Errorf("reading the vulnerable components: %w", err))
				return
			}
			if len(component.Raw) > 0 {
				if err := json.Unmarshal(component.Raw, &component.Vulnerability, lenient); err != nil {
					yield(VulnerableComponent{}, fmt.Errorf("reading the vulnerability of component %q: %w", component.ComponentName, err))
					return
				}
			}
			if !yield(component, nil) {
				return
			}
		}
	}
}

// Notification is a notification of the type [NotificationTypeVulnerability].
type Notification struct {
	// CreatedAt is when Black Duck created the notification. Zero when it does not say.
	CreatedAt time.Time
	// Affected are the project versions whose BOM holds the component the notification
	// is about.
	Affected []AffectedProjectVersion
}

// AffectedProjectVersion names a project version by the names of project and version.
type AffectedProjectVersion struct {
	ProjectName        string `json:"projectName"`
	ProjectVersionName string `json:"projectVersionName"`
}

// Notifications returns the vulnerability notifications Black Duck created from since
// to until, page by page and in the order of Black Duck. The sequence ends with the
// first error.
//
// They are the notifications of the user the API token belongs to: about the projects
// that user created or watches. Black Duck keeps notifications for 14 days by default.
// A notification says that vulnerabilities were added to or removed from a component,
// or that the mapping between a CVE and a BDSA entry changed. Nothing announces a
// changed remediation or score.
func (c *Client) Notifications(ctx context.Context, since, until time.Time) iter.Seq2[Notification, error] {
	type item struct {
		Type      string `json:"type"`
		CreatedAt string `json:"createdAt"`
		Content   struct {
			Affected []AffectedProjectVersion `json:"affectedProjectVersions"`
		} `json:"content"`
	}
	// The dates have milliseconds: the first is rounded down and the last up, so that
	// nothing between since and until is left out.
	query := url.Values{
		"startDate": {since.UTC().Format(notificationTime)},
		"endDate":   {until.UTC().Add(time.Millisecond - time.Nanosecond).Format(notificationTime)},
		"filter":    {"notificationType:" + NotificationTypeVulnerability},
	}
	return func(yield func(Notification, error) bool) {
		for found, err := range list[item](ctx, c, "/api/notifications", query, mediaTypeJSON, pageSizeNotifications) {
			if err != nil {
				yield(Notification{}, fmt.Errorf("reading the notifications: %w", err))
				return
			}
			// The filter of the query is not to be trusted: the official clients of
			// Black Duck filter again as well.
			if found.Type != NotificationTypeVulnerability {
				continue
			}
			if !yield(Notification{CreatedAt: parseTime(found.CreatedAt), Affected: found.Content.Affected}, nil) {
				return
			}
		}
	}
}

// lenient reads what Black Duck sends as it is: an answer of a server is no place to
// insist on valid UTF-8 or on members named once.
var lenient = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// list reads the list at target page by page and yields its items. The sequence ends
// with the first error.
func list[T any](ctx context.Context, c *Client, target string, query url.Values, accept string, limit int) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var none T
		paged := url.Values{}
		for name, values := range query {
			paged[name] = values
		}
		paged.Set("limit", strconv.Itoa(limit))
		for offset := 0; ; {
			paged.Set("offset", strconv.Itoa(offset))
			var current page[T]
			if err := c.get(ctx, target, paged, accept, &current); err != nil {
				yield(none, err)
				return
			}
			for _, item := range current.Items {
				if !yield(item, nil) {
					return
				}
			}
			offset += len(current.Items)
			if len(current.Items) == 0 || offset >= current.TotalCount {
				return
			}
		}
	}
}

// get reads the JSON resource at target into out.
func (c *Client) get(ctx context.Context, target string, query url.Values, accept string, out any) error {
	got, err := c.call(ctx, http.MethodGet, target, query, http.Header{"Accept": {accept}}, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(got.body, out, lenient); err != nil {
		return fmt.Errorf("black duck answered GET %s with something that cannot be read: %w", requestPath(target), err)
	}
	return nil
}

// call sends an authenticated request and returns the answer when it is a success. A
// request Black Duck answers 401 is sent once more with a new bearer token.
func (c *Client) call(ctx context.Context, method, target string, query url.Values, header http.Header, body []byte) (*answer, error) {
	resolved, err := c.resolve(target, query)
	if err != nil {
		return nil, err
	}
	refused := ""
	for {
		bearer, err := c.token(ctx, refused)
		if err != nil {
			return nil, err
		}
		header.Set("Authorization", "Bearer "+bearer)
		got, err := c.send(ctx, method, resolved, header, body)
		if err != nil {
			return nil, err
		}
		switch {
		case got.status >= 200 && got.status < 300:
			return got, nil
		case got.status == http.StatusUnauthorized && refused == "":
			// The token ended early, or was revoked: one new one is tried.
			refused = bearer
		case got.status == http.StatusUnauthorized:
			return nil, fmt.Errorf("%w: a new bearer token is refused as well: %w", ErrUnauthorized, apiError(method, resolved, got))
		default:
			return nil, apiError(method, resolved, got)
		}
	}
}

// token returns the bearer token of the client. It obtains a new one when there is
// none and when the one there is about to end or is the one that was refused.
func (c *Client) token(ctx context.Context, refused string) (string, error) {
	held := func() (string, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.bearer, c.bearer != "" && c.bearer != refused && time.Now().Before(c.renewAt)
	}
	if bearer, ok := held(); ok {
		return bearer, nil
	}

	// One call authenticates; the others wait for it and use what it got.
	select {
	case c.authenticating <- struct{}{}:
		defer func() { <-c.authenticating }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if bearer, ok := held(); ok {
		return bearer, nil
	}

	target, err := c.resolve("/api/tokens/authenticate", nil)
	if err != nil {
		return "", err
	}
	// An empty body with its length: a POST without one is refused by some proxies.
	header := http.Header{"Authorization": {"token " + c.apiToken}, "Accept": {mediaTypeUser}}
	got, err := c.send(ctx, http.MethodPost, target, header, []byte{})
	if err != nil {
		return "", fmt.Errorf("authenticating with black duck: %w", err)
	}
	switch {
	case got.status == http.StatusUnauthorized || got.status == http.StatusForbidden:
		c.mu.Lock()
		c.bearer = ""
		c.mu.Unlock()
		return "", fmt.Errorf("%w: %w", ErrUnauthorized, apiError(http.MethodPost, target, got))
	case got.status < 200 || got.status >= 300:
		return "", fmt.Errorf("authenticating with black duck: %w", apiError(http.MethodPost, target, got))
	}
	var granted struct {
		BearerToken           string  `json:"bearerToken"`
		ExpiresInMilliseconds float64 `json:"expiresInMilliseconds"`
	}
	if err := json.Unmarshal(got.body, &granted, lenient); err != nil {
		return "", fmt.Errorf("authenticating with black duck: the answer cannot be read: %w", err)
	}
	if granted.BearerToken == "" {
		return "", errors.New("authenticating with black duck: the answer holds no bearer token")
	}
	lifetime := time.Duration(granted.ExpiresInMilliseconds) * time.Millisecond
	c.mu.Lock()
	c.bearer = granted.BearerToken
	// A token that lives shorter than twice the margin is used for half its life.
	c.renewAt = time.Now().Add(lifetime - min(tokenMargin, lifetime/2))
	c.mu.Unlock()
	return granted.BearerToken, nil
}

// send sends one request under the rate limit and returns the answer, whatever its
// status, except 429 and 503: for those it waits as the answer asks and sends the
// request again, as long as the context and the retry budget allow the wait.
func (c *Client) send(ctx context.Context, method string, target *url.URL, header http.Header, body []byte) (*answer, error) {
	waited := time.Duration(0)
	for {
		if err := c.limiter.Wait(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			// The wait for the rate limit would outlast the context.
			return nil, fmt.Errorf("%w: the rate limit for black duck leaves no room for %s %s: %w", scan.ErrBusy, method, target.Path, err)
		}
		got, err := c.roundTrip(ctx, method, target, header, body)
		if err != nil {
			return nil, err
		}
		if got.status != http.StatusTooManyRequests && got.status != http.StatusServiceUnavailable {
			return got, nil
		}

		wait := retryAfter(got.header.Get("Retry-After"))
		failure := apiError(method, target, got)
		if waited+wait > c.budget {
			return nil, fmt.Errorf("%w: black duck asks to wait %s, more than the %s a call waits in total: %w", scan.ErrBusy, wait, c.budget, failure)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return nil, fmt.Errorf("%w: black duck asks to wait %s, longer than the request has left: %w", scan.ErrBusy, wait, failure)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
		waited += wait
	}
}

// roundTrip sends one request and reads its answer.
func (c *Client) roundTrip(ctx context.Context, method string, target *url.URL, header http.Header, body []byte) (*answer, error) {
	var content io.Reader
	if body != nil {
		// A reader of bytes can be read again when the transport repeats the request.
		content = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), content)
	if err != nil {
		return nil, fmt.Errorf("blackduck: %s %s: %w", method, target.Path, err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("blackduck: %s %s: %w", method, target.Path, err)
	}
	defer func() { _ = response.Body.Close() }()
	content = io.LimitReader(response.Body, maxAnswer+1)
	read, err := io.ReadAll(content)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, fmt.Errorf("blackduck: reading the answer to %s %s: %w", method, target.Path, err)
	case len(read) > maxAnswer:
		return nil, fmt.Errorf("blackduck: the answer to %s %s is larger than %d bytes", method, target.Path, maxAnswer)
	}
	return &answer{status: response.StatusCode, header: response.Header, body: read}, nil
}

// resolve returns the URL of a request: for a path the URL below the base URL of the
// server, for a URL Black Duck named in an answer that URL on the host of the base URL.
// The server may know itself under another name than the client does, and the bearer
// token must not follow a link to anywhere else.
func (c *Client) resolve(target string, query url.Values) (*url.URL, error) {
	parsed, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("blackduck: invalid url %q: %w", target, err)
	}
	resolved := *c.base
	if parsed.Host == "" {
		resolved.Path = c.base.Path + parsed.Path
	} else {
		resolved.Path = parsed.Path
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

// sameResource reports whether two URLs of Black Duck name the same resource: whether
// their paths are equal. The host does not count; one server answers.
func sameResource(a, b string) bool {
	pathA, pathB := strings.TrimRight(requestPath(a), "/"), strings.TrimRight(requestPath(b), "/")
	return pathA != "" && pathA == pathB
}

// lastSegment returns the last segment of the path of a URL: the id of the resource
// the URL names.
func lastSegment(target string) string {
	segment := path.Base(strings.TrimRight(requestPath(target), "/"))
	if segment == "." || segment == "/" {
		return ""
	}
	return segment
}

// parseTime reads an instant as Black Duck writes it. Zero for what is none.
func parseTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
