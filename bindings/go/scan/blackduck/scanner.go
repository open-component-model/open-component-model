package blackduck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	blackduckv1alpha1 "ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "blackduck"

const (
	// digestAlgorithm is the prefix of the digests the scanner knows artifacts by.
	digestAlgorithm = "sha256:"
	// digestHexLength is the length of what follows the prefix.
	digestHexLength = 64

	// firstPoll is the longest the scanner waits before it first asks Black Duck about
	// an import it has just taken.
	firstPoll = 5 * time.Second

	// The pace of [Scanner.Run]: how soon a failed connection is tried again at first
	// and at most, and how often a connection that works is tried anyway.
	firstReconnect    = 5 * time.Second
	maxReconnect      = time.Minute
	reconnectInterval = time.Hour

	spanScan = "blackduck.scan"
)

// ErrNotReady is matched by the error of a scanner that cannot scan yet, or not any
// more: it has not authenticated with Black Duck, or Black Duck refuses its API token.
// [Scanner.Connect] changes that. It matches [scan.ErrNotReady] as well.
var ErrNotReady error = notReadyError{}

// notReadyError is ErrNotReady: an error of its own text that is a scan.ErrNotReady.
type notReadyError struct{}

func (notReadyError) Error() string { return "the black duck scanner is not ready" }

func (notReadyError) Unwrap() error { return scan.ErrNotReady }

// errNotConnected is why a scanner is not ready before its first connection.
var errNotConnected = errors.New("it has not authenticated with black duck yet")

// Scanner scans SBOMs with a Black Duck server and reports what Black Duck knows about
// them, the remediation state of every vulnerability included, and sets remediation
// states there. It implements [scan.Scanner], [scan.ChangeFeed] and
// [scan.AssessmentWriter] and is safe for concurrent use.
//
// Everything is kept in one Black Duck project. An artifact is a version of that
// project, named by the hexadecimal part of the digest of the artifact; its SBOMs, one
// per platform, are imported once, merged into a single CycloneDX document. Black Duck
// does not attribute a vulnerability to a platform, and a digest never changes: a later
// scan of the same artifact imports nothing and reads what Black Duck says now.
type Scanner struct {
	client           *Client
	project          string
	pollInterval     time.Duration
	scanTimeout      time.Duration
	reportTimeout    time.Duration
	feedOverlap      time.Duration
	automatedComment []*regexp.Regexp
	systemUsers      []string
	// justifications names the justification that is written with a status.
	justifications map[string]string
	// parseReport reads the CycloneDX report of a project version.
	parseReport reportParser

	// connection is what the last attempt to connect found.
	connection atomic.Pointer[connection]
	// reconnect wakes Run when a call found the API token refused.
	reconnect chan struct{}
	// The pace of Run: how soon a failed connection is tried again at first and at
	// most, and how often a connection that works is renewed.
	reconnectFirst, reconnectMax, reconnectEvery time.Duration
	// now is the clock the change feed reads its cursor from.
	now func() time.Time
}

// connection is the state of the scanner towards its server.
type connection struct {
	// version is the version of the server; "" while the scanner is not connected.
	version string
	// err is why the scanner is not connected.
	err error
}

var (
	_ scan.Scanner          = (*Scanner)(nil)
	_ scan.ChangeFeed       = (*Scanner)(nil)
	_ scan.AssessmentWriter = (*Scanner)(nil)
)

// Option configures [New].
type Option func(*Scanner)

// WithProjectName sets the name of the Black Duck project everything is kept in.
// Default: the default of the configuration type, "odg".
func WithProjectName(name string) Option {
	return func(s *Scanner) {
		if name != "" {
			s.project = name
		}
	}
}

// WithPollInterval sets how often the scanner asks Black Duck whether an import has
// been processed. Default: 30s.
func WithPollInterval(interval time.Duration) Option {
	return func(s *Scanner) {
		if interval > 0 {
			s.pollInterval = interval
		}
	}
}

// WithScanTimeout bounds one scan, the wait for Black Duck to process an import
// included. Default: 25m.
func WithScanTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.scanTimeout = timeout
		}
	}
}

// WithFeedOverlap sets how far before its cursor the change feed reads notifications
// again. Default: 10m.
func WithFeedOverlap(overlap time.Duration) Option {
	return func(s *Scanner) { s.feedOverlap = max(overlap, 0) }
}

// WithAutomatedComments sets the patterns of the remediation comments Black Duck's
// automation writes. Without a pattern no comment marks a remediation as automated.
// Default: the one pattern of the configuration type, "^BDSA Auto-remediated:".
func WithAutomatedComments(patterns ...*regexp.Regexp) Option {
	return func(s *Scanner) { s.automatedComment = slices.Clone(patterns) }
}

// WithSystemUsers sets the names of the users Black Duck's automation acts as.
// Default: the one user of the configuration type, "blackduck_system".
func WithSystemUsers(users ...string) Option {
	return func(s *Scanner) { s.systemUsers = slices.Clone(users) }
}

// WithReportTimeout sets how long a scan waits for Black Duck to write the SBOM report
// before it goes on without it. Default: 5m.
func WithReportTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.reportTimeout = timeout
		}
	}
}

// WithJustifications sets, by remediation status, the justification that is sent with
// a status [Scanner.WriteAssessments] writes. Without an entry for a status none is
// sent. Default: the one entry of the configuration type, NOT_CONTROLLED with
// NOT_AFFECTED.
func WithJustifications(byStatus map[string]string) Option {
	return func(s *Scanner) { s.justifications = maps.Clone(byStatus) }
}

// New returns a scanner that works with the Black Duck server of the client. It is not
// ready before [Scanner.Connect] succeeded once; [Scanner.Run] sees to that.
func New(client *Client, opts ...Option) *Scanner {
	s := &Scanner{
		client:           client,
		project:          blackduckv1alpha1.DefaultProjectName,
		pollInterval:     blackduckv1alpha1.DefaultPollInterval,
		scanTimeout:      blackduckv1alpha1.DefaultScanTimeout,
		reportTimeout:    blackduckv1alpha1.DefaultReportTimeout,
		feedOverlap:      blackduckv1alpha1.DefaultFeedOverlap,
		automatedComment: []*regexp.Regexp{regexp.MustCompile(blackduckv1alpha1.DefaultAutomatedCommentPattern)},
		systemUsers:      []string{blackduckv1alpha1.DefaultSystemUser},
		justifications:   map[string]string{blackduckv1alpha1.DefaultJustifiedStatus: blackduckv1alpha1.DefaultJustification},
		parseReport:      parseReport,
		reconnect:        make(chan struct{}, 1),
		reconnectFirst:   firstReconnect,
		reconnectMax:     maxReconnect,
		reconnectEvery:   reconnectInterval,
		now:              time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	s.connection.Store(&connection{err: errNotConnected})
	return s
}

// NewFromConfig returns the scanner a configuration describes, as
// [blackduckv1alpha1.LookupConfig] returns it: the client for the server at its URL
// with its rate limit and the report it reads, and the scanner with its settings.
// apiToken is the API token of the Black Duck user the scanner acts as, hc the client
// its requests are sent with.
func NewFromConfig(cfg *blackduckv1alpha1.Config, apiToken string, hc *http.Client) (*Scanner, error) {
	if cfg == nil {
		return nil, errors.New("blackduck: no configuration")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("blackduck: invalid configuration: %w", err)
	}
	var clientOptions []ClientOption
	if limit := cfg.RateLimit; limit != nil {
		clientOptions = append(clientOptions, WithRateLimit(limit.RequestsPerSecond, limit.Burst))
	}
	switch cfg.Report {
	case "":
	case blackduckv1alpha1.ReportNone:
		clientOptions = append(clientOptions, WithReport(""))
	default:
		clientOptions = append(clientOptions, WithReport(cfg.Report))
	}
	client, err := NewClient(cfg.URL, apiToken, hc, clientOptions...)
	if err != nil {
		return nil, err
	}

	options := []Option{WithProjectName(cfg.ProjectName)}
	if cfg.PollInterval != nil {
		options = append(options, WithPollInterval(time.Duration(*cfg.PollInterval)))
	}
	if cfg.ScanTimeout != nil {
		options = append(options, WithScanTimeout(time.Duration(*cfg.ScanTimeout)))
	}
	if cfg.FeedOverlap != nil {
		options = append(options, WithFeedOverlap(time.Duration(*cfg.FeedOverlap)))
	}
	if cfg.AutomatedCommentPatterns != nil {
		patterns := make([]*regexp.Regexp, 0, len(cfg.AutomatedCommentPatterns))
		for _, pattern := range cfg.AutomatedCommentPatterns {
			// Validate has compiled every pattern.
			patterns = append(patterns, regexp.MustCompile(pattern))
		}
		options = append(options, WithAutomatedComments(patterns...))
	}
	if cfg.SystemUsers != nil {
		options = append(options, WithSystemUsers(cfg.SystemUsers...))
	}
	if cfg.ReportTimeout != nil {
		options = append(options, WithReportTimeout(time.Duration(*cfg.ReportTimeout)))
	}
	if cfg.Justifications != nil {
		options = append(options, WithJustifications(cfg.Justifications))
	}
	return New(client, options...), nil
}

// Connect authenticates with Black Duck and reads the version of the server. After a
// success the scanner is ready.
//
// A scanner that is ready stays ready when a later Connect fails, unless Black Duck
// refuses the API token (an error matching [ErrUnauthorized]): a server that cannot be
// reached for a moment does not make the scanner forget that its token works.
func (s *Scanner) Connect(ctx context.Context) error {
	version, err := s.connect(ctx)
	if err != nil {
		if errors.Is(err, ErrUnauthorized) || s.connection.Load().version == "" {
			s.connection.Store(&connection{err: err})
		}
		return err
	}
	s.connection.Store(&connection{version: version})
	return nil
}

func (s *Scanner) connect(ctx context.Context) (string, error) {
	if err := s.client.Authenticate(ctx); err != nil {
		return "", err
	}
	version, err := s.client.ServerVersion(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the version of black duck: %w", err)
	}
	return version, nil
}

// Run connects the scanner to Black Duck and keeps it connected until ctx is done; it
// returns nil then. A connection that fails is tried again after 5 s, then with
// doubling waits of up to a minute. A connection that works is renewed every hour,
// which also notices a server that was upgraded, and at once when a scan finds the API
// token refused.
func (s *Scanner) Run(ctx context.Context) error {
	retry := s.reconnectFirst
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		case <-s.reconnect:
		}
		before := s.connection.Load().version
		err := s.Connect(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			slog.WarnContext(ctx, "black duck cannot be connected to", "error", err, "retry_in", retry.String())
			timer.Reset(retry)
			retry = min(2*retry, s.reconnectMax)
		default:
			if version := s.connection.Load().version; version != before {
				slog.InfoContext(ctx, "connected to black duck", "version", version, "project", s.project)
			}
			retry = s.reconnectFirst
			timer.Reset(s.reconnectEvery)
		}
	}
}

// ready returns the version of the server the scanner is connected to, or why it is
// not ready.
func (s *Scanner) ready() (string, error) {
	current := s.connection.Load()
	if current.version == "" {
		return "", fmt.Errorf("%w: %w", ErrNotReady, current.err)
	}
	return current.version, nil
}

// failed returns the error of a call to Black Duck as the scanner reports it. When
// Black Duck refuses the API token, the scanner is not ready any more and says so.
func (s *Scanner) failed(err error) error {
	if !errors.Is(err, ErrUnauthorized) {
		return err
	}
	s.connection.Store(&connection{err: err})
	select {
	case s.reconnect <- struct{}{}:
	default:
	}
	return fmt.Errorf("%w: %w", ErrNotReady, err)
}

// Capabilities returns what the scanner scans: SBOMs of resources of any type, for
// vulnerabilities. Its version is the version of the Black Duck server, it has a
// change feed and it writes assessments back. It fails with an error matching
// [ErrNotReady] until the scanner has connected to Black Duck, and makes no request: it
// answers from what the last connection found.
func (s *Scanner) Capabilities(context.Context) (scan.Capabilities, error) {
	version, err := s.ready()
	if err != nil {
		return scan.Capabilities{}, err
	}
	return scan.Capabilities{
		Name:         Name,
		Version:      version,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		TargetKinds:  []scan.TargetKind{scan.TargetKindSBOM},
		ChangeFeed:   true,
		Writeback:    true,
	}, nil
}

// Scan returns what Black Duck knows about the artifact the SBOMs of the target
// describe: one result without a platform for all of them.
//
// The artifact is the version of the project that is named by the digest of the
// resource of req. When Black Duck has no import for it, the SBOMs of the target are
// merged into one CycloneDX document, imported, and the scan waits until Black Duck
// has processed the import. When it has one, nothing is imported; a scan that was cut
// off while it waited goes on waiting when it is repeated. Then the vulnerable
// components of the version are read: they are the findings, and every finding carries
// the remediation Black Duck holds for it as its assessment. What the CycloneDX report
// of the version says about a finding (its rating with the CVSS vector, description
// and advisories) replaces what the list of vulnerable components says, for the
// findings the report lists; see [Scanner.enrich]. A scan that had to do without the
// report says so in the details of its report ([DetailReportFallback]).
//
// The error matches
//   - [scan.ErrUnsupported] for a target that is no SBOM, for a resource without a
//     sha256 digest and for SBOMs that are not CycloneDX JSON: only those can be merged;
//   - [ErrNotReady] while the scanner is not connected, and when Black Duck refuses the
//     API token during the scan;
//   - [scan.ErrBusy] when Black Duck turns requests away for longer than the scan can
//     wait;
//   - [context.DeadlineExceeded] when Black Duck has not processed the import within
//     the scan timeout.
//
// An import Black Duck fails to process, or reports in a state the scanner does not
// know, fails the scan; there are no partial reports.
func (s *Scanner) Scan(ctx context.Context, req scan.Request) (report *scan.Report, err error) {
	target := req.Target
	if target.Kind != scan.TargetKindSBOM {
		return nil, fmt.Errorf("%w: target kind %q: black duck is given sboms only", scan.ErrUnsupported, target.Kind)
	}
	hex, ok := digestHex(req.Resource.Digest)
	if !ok {
		return nil, fmt.Errorf("%w: digest %q of the resource: black duck keeps an artifact by its sha256 digest", scan.ErrUnsupported, req.Resource.Digest)
	}
	if len(target.Parts) == 0 {
		return nil, errors.New("blackduck: sbom target has no parts")
	}
	for i, part := range target.Parts {
		if mediaType, _, err := mime.ParseMediaType(part.MediaType); err == nil && mediaType == repository.MediaTypeSPDXJSON {
			return nil, fmt.Errorf("%w: sbom part %d is an SPDX document: only CycloneDX documents can be merged into the one document black duck is given", scan.ErrUnsupported, i)
		}
	}
	version, err := s.ready()
	if err != nil {
		return nil, err
	}
	started := time.Now()

	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanScan, trace.WithAttributes(
		attribute.String("blackduck.project", s.project),
		attribute.String("blackduck.version", hex),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	ctx, cancel := context.WithTimeout(ctx, s.scanTimeout)
	defer cancel()

	versionURL, imported, err := s.processed(ctx, hex, target.Parts)
	if err != nil {
		return nil, s.failed(fmt.Errorf("blackduck: %s%s: %w", digestAlgorithm, hex, err))
	}
	span.SetAttributes(attribute.Bool("blackduck.imported", imported))

	findings, details, err := s.findings(s.client.VulnerableComponents(ctx, versionURL))
	if err != nil {
		return nil, s.failed(fmt.Errorf("blackduck: %s%s: %w", digestAlgorithm, hex, err))
	}
	if len(findings) > 0 {
		if err := s.enrich(ctx, versionURL, findings, details); err != nil {
			return nil, s.failed(fmt.Errorf("blackduck: %s%s: %w", digestAlgorithm, hex, err))
		}
	}
	if imported {
		details[DetailImported] = "true"
	}
	if len(details) == 0 {
		details = nil
	}
	return &scan.Report{
		Target:         scan.TargetKindSBOM,
		Results:        []scan.PlatformResult{{Vulnerabilities: findings}},
		ScannerVersion: version,
		Details:        details,
		StartedAt:      started,
		FinishedAt:     time.Now(),
	}, nil
}

// processed makes sure that Black Duck has the SBOMs of the artifact with the given
// digest and has processed them. It returns the URL of the project version and whether
// it imported the SBOMs to get there.
func (s *Scanner) processed(ctx context.Context, hex string, parts []scan.Part) (string, bool, error) {
	// The scan is named by Black Duck after what the document says it is about.
	scanName := s.project + "/" + hex
	var (
		imported bool
		// waitingFor is what the last look at Black Duck found to be still open.
		waitingFor string
		// upToDate is how often in a row the BOM of the version as a whole was up to
		// date: what counts on a server that does not tell per scan.
		upToDate int
	)
	for pause := min(firstPoll, s.pollInterval); ; pause = s.pollInterval {
		versionURL, progress, err := s.inspect(ctx, hex, scanName, &upToDate)
		switch {
		case err != nil:
			return "", imported, s.timedOut(waitingFor, err)
		case progress == "":
			return versionURL, imported, nil
		case progress == missing && !imported:
			document, err := merge(scanName, parts)
			if err != nil {
				return "", false, err
			}
			fileName := strings.ReplaceAll(scanName, "/", "-") + ".json"
			if err := s.client.ImportSBOM(ctx, s.project, hex, fileName, document, MediaTypeCycloneDX); err != nil {
				return "", false, s.timedOut(waitingFor, err)
			}
			imported = true
			slog.InfoContext(ctx, "sbom imported into black duck", "project", s.project, "version", hex,
				"documents", len(parts), "bytes", len(document))
		}
		waitingFor = progress
		if err := wait(ctx, pause); err != nil {
			return "", imported, s.timedOut(waitingFor, err)
		}
	}
}

// missing is the progress of an artifact Black Duck has no import for.
const missing = "black duck has no scan of the artifact yet"

// inspect asks Black Duck how far it is with the artifact. progress is "" when the
// import has been processed, and says what is being waited for otherwise; it is
// [missing] when there is no import. An import that failed is an error.
func (s *Scanner) inspect(ctx context.Context, hex, scanName string, upToDate *int) (versionURL, progress string, err error) {
	versionURL, found, err := s.client.FindVersion(ctx, s.project, hex)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", missing, nil
	}
	scans, err := s.client.Scans(ctx, versionURL, scanName)
	if err != nil {
		return "", "", err
	}
	if len(scans) == 0 {
		return versionURL, missing, nil
	}

	// One document is imported per artifact, so there is one scan; were there more, the
	// artifact would be processed when all of them are.
	asked := false
	for _, current := range scans {
		switch current.State {
		case ScanStateSuccess:
		case "", ScanStateStarted:
			return versionURL, fmt.Sprintf("black duck is reading the import %q", current.Name), nil
		case ScanStateFailure:
			return "", "", fmt.Errorf("black duck failed to read the import %q: %s", current.Name, current.StatusMessage)
		default:
			return "", "", fmt.Errorf("the import %q is in the state %q, which is not known: %s", current.Name, current.State, current.StatusMessage)
		}
		if current.MatchCount == 0 {
			// Black Duck knows none of the components: there is no BOM to build.
			continue
		}

		status, err := "", error(nil)
		if current.ID != "" {
			status, err = s.client.ScanBOMStatus(ctx, versionURL, current.ID)
		}
		switch {
		case current.ID == "" || IsNotFound(err):
			// A server that does not tell per scan.
			if asked {
				continue
			}
			asked = true
			if progress, err := s.versionProcessed(ctx, versionURL, upToDate); err != nil || progress != "" {
				return versionURL, progress, err
			}
			continue
		case err != nil:
			return "", "", err
		}
		switch status {
		case ScanBOMSuccess:
		case ScanBOMNotIncluded, ScanBOMBuilding:
			return versionURL, fmt.Sprintf("black duck is building the BOM of the import %q (%s)", current.Name, status), nil
		case ScanBOMFailure:
			return "", "", fmt.Errorf("black duck failed to build the BOM of the import %q", current.Name)
		default:
			return "", "", fmt.Errorf("the BOM of the import %q is in the state %q, which is not known", current.Name, status)
		}
	}
	return versionURL, "", nil
}

// versionProcessed tells from the state of the BOM of the version as a whole whether
// an import has been processed. That state reads "up to date" also before Black Duck
// has begun with an import, so it counts when it is read twice in a row.
func (s *Scanner) versionProcessed(ctx context.Context, versionURL string, upToDate *int) (progress string, err error) {
	status, err := s.client.VersionBOMStatus(ctx, versionURL)
	if err != nil {
		return "", err
	}
	switch status {
	case VersionBOMUpToDate:
		if *upToDate++; *upToDate >= 2 {
			return "", nil
		}
		return "the BOM of the version is up to date; black duck is asked once more to be sure", nil
	case VersionBOMProcessing:
		*upToDate = 0
		return "black duck is building the BOM of the version", nil
	case VersionBOMProcessingWithErrors, VersionBOMUpToDateWithErrors:
		return "", fmt.Errorf("black duck built the BOM of the version with errors (%s)", status)
	default:
		return "", fmt.Errorf("the BOM of the version is in the state %q, which is not known", status)
	}
}

// merge reads the SBOM documents of the parts and merges them into the one CycloneDX
// document Black Duck is given, which says that it is about name.
func merge(name string, parts []scan.Part) ([]byte, error) {
	documents := make([][]byte, 0, len(parts))
	for i, part := range parts {
		if part.Content == nil {
			return nil, fmt.Errorf("sbom part %d has no content", i)
		}
		reader, err := part.Content.ReadCloser()
		if err != nil {
			return nil, fmt.Errorf("sbom part %d: %w", i, err)
		}
		document, err := io.ReadAll(reader)
		if err = errors.Join(err, reader.Close()); err != nil {
			return nil, fmt.Errorf("sbom part %d: %w", i, err)
		}
		documents = append(documents, document)
	}
	merged, err := cyclonedx.Merge(name, documents...)
	switch {
	case errors.Is(err, cyclonedx.ErrNotCycloneDX):
		return nil, fmt.Errorf("%w: only CycloneDX documents can be merged into the one document black duck is given: %w", scan.ErrUnsupported, err)
	case err != nil:
		return nil, fmt.Errorf("merging the sboms: %w", err)
	}
	return merged, nil
}

// wait pauses for d. It does not begin a pause the context would end: the error then
// matches [context.DeadlineExceeded] at once.
func wait(ctx context.Context, d time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	return sleep(ctx, d)
}

// timedOut returns err as it is unless it is a deadline that passed: then the error
// says that the scan ran out of time, and what it was waiting for.
func (s *Scanner) timedOut(waitingFor string, err error) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if waitingFor == "" {
		return fmt.Errorf("the scan ran out of time (scan timeout %s): %w", s.scanTimeout, err)
	}
	return fmt.Errorf("the scan ran out of time (scan timeout %s): %s: %w", s.scanTimeout, waitingFor, err)
}

// digestHex returns the hexadecimal part of a sha256 digest.
func digestHex(digest string) (string, bool) {
	hex, ok := strings.CutPrefix(digest, digestAlgorithm)
	return hex, ok && isDigestHex(hex)
}

// isDigestHex reports whether s is the hexadecimal part of a sha256 digest, in lower
// case as digests are written.
func isDigestHex(s string) bool {
	if len(s) != digestHexLength {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
