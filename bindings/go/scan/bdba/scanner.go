package bdba

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/scan"
	bdbav1alpha1 "ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "bdba"

const (
	// digestAlgorithm is the prefix of the digests the scanner knows artifacts by.
	digestAlgorithm = "sha256:"
	// digestHexLength is the length of what follows the prefix.
	digestHexLength = 64

	// firstPoll is the longest the scanner waits before it first asks BDBA about an
	// analysis that is on its way.
	firstPoll = 5 * time.Second

	// The pace of [Scanner.Run]: how soon a failed connection is tried again at first
	// and at most, and how often a connection that works is tried anyway.
	firstReconnect    = 5 * time.Second
	maxReconnect      = time.Minute
	reconnectInterval = time.Hour

	spanScan = "bdba.scan"
)

// ODGCommentPattern matches the description of a triage Open Delivery Gear wrote
// itself. Such a triage is never a decision of a person at BDBA, whatever the patterns
// of automated comments are set to.
const ODGCommentPattern = `^\[ODG\]`

var odgComment = regexp.MustCompile(ODGCommentPattern)

// ErrNotReady is matched by the error of a scanner that cannot scan yet, or not any
// more: it has not reached BDBA with its API token, or BDBA refuses the token.
// [Scanner.Connect] changes that. It matches [scan.ErrNotReady] as well.
var ErrNotReady error = notReadyError{}

// notReadyError is ErrNotReady: an error of its own text that is a scan.ErrNotReady.
type notReadyError struct{}

func (notReadyError) Error() string { return "the bdba scanner is not ready" }

func (notReadyError) Unwrap() error { return scan.ErrNotReady }

// errNotConnected is why a scanner is not ready before its first connection.
var errNotConnected = errors.New("it has not reached bdba with its api token yet")

// ErrNoProduct is matched by the error of a scan of an sbom target for which BDBA
// holds no product: BDBA analyses content, and an sbom target has none to give it. A
// scan of the content of the artifact creates the product.
//
// When BDBA holds nothing at all of the artifact, the error matches
// [scan.ErrUnsupported] as well: SBOMs of an artifact BDBA never analysed are nothing
// it scans, as for an artifact whose scan policy keeps its content from scanners. When
// BDBA holds the artifact for some platforms and not for others, something was lost,
// and the scan fails.
var ErrNoProduct = errors.New("bdba holds no analysis of the artifact, and a scan without content cannot have it made")

// Scanner has content analysed by a BDBA server (Black Duck Binary Analysis) and
// reports what BDBA finds in it: vulnerabilities, with the triages people recorded for
// them in BDBA, and licences. It writes triage decisions that were made elsewhere to
// BDBA as triages of its own ([Scanner.WriteAssessments]). It implements [scan.Scanner]
// and [scan.AssessmentWriter] and is safe for concurrent use.
//
// BDBA keeps an upload as a product. The scanner keeps one product per artifact and
// platform, in one BDBA group, and finds it again by two custom data attributes: the
// digest of the artifact and the platform. An artifact BDBA holds is not uploaded
// again: a later scan reads what BDBA says about it now.
//
// What BDBA found is read from its CycloneDX export of the product, with the reader
// every scanner's CycloneDX is read with; see [Scanner.Scan] for what is still read
// from the format of BDBA itself.
type Scanner struct {
	client           *Client
	group            int
	pollInterval     time.Duration
	scanTimeout      time.Duration
	automatedComment []*regexp.Regexp
	tempDir          string

	// connection is what the last attempt to connect found.
	connection atomic.Pointer[connection]
	// reconnect wakes Run when a call found the API token refused.
	reconnect chan struct{}
	// The pace of Run: how soon a failed connection is tried again at first and at
	// most, and how often a connection that works is renewed.
	reconnectFirst, reconnectMax, reconnectEvery time.Duration
}

// connection is the state of the scanner towards its server.
type connection struct {
	// connected says that BDBA took the API token for the group.
	connected bool
	// err is why the scanner is not connected.
	err error
}

var _ scan.Scanner = (*Scanner)(nil)

// Option configures [New].
type Option func(*Scanner)

// WithPollInterval sets how often the scanner asks BDBA whether an analysis is done.
// Default: 30s.
func WithPollInterval(interval time.Duration) Option {
	return func(s *Scanner) {
		if interval > 0 {
			s.pollInterval = interval
		}
	}
}

// WithScanTimeout bounds one scan, the upload and the wait for BDBA to analyse it
// included. Default: 25m.
func WithScanTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.scanTimeout = timeout
		}
	}
}

// WithAutomatedComments sets the patterns of the descriptions automation gives the
// triages it sets, besides [ODGCommentPattern], which always counts. Default: the one
// pattern of the configuration type.
func WithAutomatedComments(patterns ...*regexp.Regexp) Option {
	return func(s *Scanner) { s.automatedComment = slices.Clone(patterns) }
}

// WithTempDir sets the directory an OCI layout is unpacked under while its images are
// uploaded. Default: the temporary directory of the system.
func WithTempDir(dir string) Option {
	return func(s *Scanner) { s.tempDir = dir }
}

// New returns a scanner that works with the BDBA server of the client and keeps its
// products in the group with the given id. It is not ready before [Scanner.Connect]
// succeeded once; [Scanner.Run] sees to that.
func New(client *Client, group int, opts ...Option) *Scanner {
	s := &Scanner{
		client:           client,
		group:            group,
		pollInterval:     bdbav1alpha1.DefaultPollInterval,
		scanTimeout:      bdbav1alpha1.DefaultScanTimeout,
		automatedComment: []*regexp.Regexp{regexp.MustCompile(bdbav1alpha1.DefaultAutomatedCommentPattern)},
		reconnect:        make(chan struct{}, 1),
		reconnectFirst:   firstReconnect,
		reconnectMax:     maxReconnect,
		reconnectEvery:   reconnectInterval,
	}
	for _, opt := range opts {
		opt(s)
	}
	s.connection.Store(&connection{err: errNotConnected})
	return s
}

// NewFromConfig returns the scanner a configuration describes, as
// [bdbav1alpha1.LookupConfig] returns it: the client for the server at its URL with its
// rate limit, and the scanner with its settings. apiToken is the API token of the BDBA
// user the scanner acts as, hc the client its requests are sent with, and tempDir the
// directory OCI layouts are unpacked under ("" is the system's).
func NewFromConfig(cfg *bdbav1alpha1.Config, apiToken string, hc *http.Client, tempDir string) (*Scanner, error) {
	if cfg == nil {
		return nil, errors.New("bdba: no configuration")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("bdba: invalid configuration: %w", err)
	}
	var clientOptions []ClientOption
	if limit := cfg.RateLimit; limit != nil {
		clientOptions = append(clientOptions, WithRateLimit(limit.RequestsPerSecond, limit.Burst))
	}
	client, err := NewClient(cfg.URL, apiToken, hc, clientOptions...)
	if err != nil {
		return nil, err
	}

	options := []Option{WithTempDir(tempDir)}
	if cfg.PollInterval != nil {
		options = append(options, WithPollInterval(time.Duration(*cfg.PollInterval)))
	}
	if cfg.ScanTimeout != nil {
		options = append(options, WithScanTimeout(time.Duration(*cfg.ScanTimeout)))
	}
	if cfg.AutomatedCommentPatterns != nil {
		patterns := make([]*regexp.Regexp, 0, len(cfg.AutomatedCommentPatterns))
		for _, pattern := range cfg.AutomatedCommentPatterns {
			// Validate has compiled every pattern.
			patterns = append(patterns, regexp.MustCompile(pattern))
		}
		options = append(options, WithAutomatedComments(patterns...))
	}
	return New(client, cfg.Group, options...), nil
}

// probeDigest is the digest [Scanner.Connect] looks products up by: one no artifact
// has.
var probeDigest = strings.Repeat("0", digestHexLength)

// Connect asks BDBA for the products of an artifact that does not exist: the call
// every scan begins with, which needs the API token and access to the group. After a
// success the scanner is ready.
//
// A scanner that is ready stays ready when a later Connect fails, unless BDBA refuses
// the API token (an error matching [ErrUnauthorized]): a server that cannot be reached
// for a moment does not make the scanner forget that its token works.
func (s *Scanner) Connect(ctx context.Context) error {
	_, err := s.client.FindProducts(ctx, s.group, map[string]string{CustomDataDigest: probeDigest})
	if err != nil {
		if errors.Is(err, ErrUnauthorized) || !s.connection.Load().connected {
			s.connection.Store(&connection{err: err})
		}
		return err
	}
	s.connection.Store(&connection{connected: true})
	return nil
}

// Run connects the scanner to BDBA and keeps it connected until ctx is done; it returns
// nil then. A connection that fails is tried again after 5 s, then with doubling waits
// of up to a minute. A connection that works is tried every hour, and at once when a
// scan finds the API token refused.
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
		before := s.connection.Load().connected
		err := s.Connect(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			slog.WarnContext(ctx, "bdba cannot be connected to", "error", err, "retry_in", retry.String())
			timer.Reset(retry)
			retry = min(2*retry, s.reconnectMax)
		default:
			if !before {
				slog.InfoContext(ctx, "connected to bdba", "group", s.group)
			}
			retry = s.reconnectFirst
			timer.Reset(s.reconnectEvery)
		}
	}
}

// ready returns why the scanner is not ready, nil when it is.
func (s *Scanner) ready() error {
	if current := s.connection.Load(); !current.connected {
		return fmt.Errorf("%w: %w", ErrNotReady, current.err)
	}
	return nil
}

// failed returns the error of a call to BDBA as the scanner reports it. When BDBA
// refuses the API token, the scanner is not ready any more and says so.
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

// Capabilities returns what the scanner scans: the content of images, archives and
// files, for vulnerabilities and licences; and SBOMs, which stand for an artifact it
// has scanned before. It declares that it writes assessments back. BDBA does not tell
// its version, so the scanner has none. It fails with an error matching [ErrNotReady]
// until the scanner has connected to BDBA, and makes no request: it answers from what
// the last connection found.
func (s *Scanner) Capabilities(context.Context) (scan.Capabilities, error) {
	if err := s.ready(); err != nil {
		return scan.Capabilities{}, err
	}
	return scan.Capabilities{
		Name:         Name,
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense},
		// Not the type sbom: a document is nothing BDBA analyses.
		ResourceTypes: slices.DeleteFunc(scan.ContentResourceTypes(), func(resourceType string) bool { return resourceType == "sbom" }),
		TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
		Writeback:     true,
	}, nil
}

// Scan returns what BDBA finds in the artifact of req: one result per platform.
//
// The artifact is known to BDBA by the digest of the resource of req. For every
// platform of it BDBA keeps one product: for every image of an OCI layout, and one for
// an archive or a file.
//
//   - Content (oci_layout, archive, file) is uploaded for every platform BDBA holds no
//     product of, and for one whose analysis failed; the scan then waits until BDBA
//     has analysed it. Nothing is uploaded for a platform BDBA holds. A scan that was
//     cut off while it waited goes on waiting when it is repeated.
//   - An sbom target stands for an artifact that was scanned before: its documents are
//     not read, and the products of its platforms are read again. The error matches
//     [ErrNoProduct] when BDBA holds none for a platform.
//
// A product BDBA marks as stale, because it has changed how it analyses, is analysed
// again when BDBA still has the content.
//
// The findings of a product are read from what BDBA exports of it in CycloneDX
// ([Client.Export]), a fresh export at every scan: the vulnerabilities of its
// components and their licences. The result of a content target carries that document,
// without its vulnerabilities, as its SBOM; it is what an sbom target of a later scan
// is made of. What BDBA says about the product in its own format is read as well, for
// what the export does not say: whether the analysis is done, failed or stale, which
// vulnerabilities affect other versions of a component only, and the triages people
// recorded, with their reasons, who recorded them and when. The assessment of a
// vulnerability is the triage that was changed last, with its reason literal as the
// status; where nobody is on record and BDBA exports an analysis all the same, a
// conclusion of its own, the assessment is that analysis.
//
// When BDBA gives no export of a product, or one that cannot be read, the scan reports
// that product from the format of BDBA itself, as a server without the export is
// reported throughout; the details of the report count such products
// ([DetailWithoutExport]).
//
// The error matches
//   - [scan.ErrUnsupported] for a target of an unknown kind, for a resource without a
//     sha256 digest, and for an sbom target of an artifact BDBA holds nothing of;
//   - [ErrNotReady] while the scanner is not connected, and when BDBA refuses the API
//     token during the scan;
//   - [scan.ErrBusy] when BDBA turns requests away for longer than the scan can wait;
//   - [context.DeadlineExceeded] when BDBA has not analysed and exported everything
//     within the scan timeout.
//
// A product BDBA fails to analyse fails the scan; there are no partial reports.
func (s *Scanner) Scan(ctx context.Context, req scan.Request) (report *scan.Report, err error) {
	target := req.Target
	switch target.Kind {
	case scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile:
	default:
		return nil, fmt.Errorf("%w: target kind %q", scan.ErrUnsupported, target.Kind)
	}
	hex, ok := digestHex(req.Resource.Digest)
	if !ok {
		return nil, fmt.Errorf("%w: digest %q of the resource: bdba keeps an artifact by its sha256 digest", scan.ErrUnsupported, req.Resource.Digest)
	}
	switch {
	case len(target.Parts) == 0:
		return nil, fmt.Errorf("bdba: %s target has no parts", target.Kind)
	case target.Kind != scan.TargetKindSBOM && len(target.Parts) != 1:
		return nil, fmt.Errorf("bdba: %s target has %d parts, exactly one is expected", target.Kind, len(target.Parts))
	case target.Kind != scan.TargetKindSBOM && target.Parts[0].Content == nil:
		return nil, fmt.Errorf("bdba: the part of the %s target has no content", target.Kind)
	}
	if err := s.ready(); err != nil {
		return nil, err
	}
	started := time.Now()

	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanScan, trace.WithAttributes(
		attribute.Int("bdba.group", s.group),
		attribute.String("bdba.digest", hex),
		attribute.String("scan.target", string(target.Kind)),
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
	fail := func(err error) error {
		return s.failed(fmt.Errorf("bdba: %s%s: %w", digestAlgorithm, hex, err))
	}

	units, cleanup, err := s.units(ctx, target)
	if err != nil {
		return nil, fail(err)
	}
	defer cleanup()

	run := &scanRun{scanner: s, resource: req.Resource, hex: hex, withoutExport: map[int]struct{}{}, withoutTriages: map[int]struct{}{}}
	if err := run.products(ctx, units); err != nil {
		return nil, fail(err)
	}
	// Everything BDBA lacked has been uploaded: what was laid out for it is not needed
	// while BDBA analyses.
	cleanup()
	span.SetAttributes(attribute.Int("bdba.uploaded", run.uploaded))
	if err := run.analysed(ctx); err != nil {
		return nil, fail(err)
	}
	if err := run.exports(ctx); err != nil {
		return nil, fail(err)
	}

	results := make([]scan.PlatformResult, 0, len(run.items))
	var totals counts
	for i := range run.items {
		item := &run.items[i]
		result, counted, err := run.result(ctx, item, target.Kind != scan.TargetKindSBOM)
		if err != nil {
			return nil, fail(fmt.Errorf("product %d%s: %w", item.id, onPlatform(item.platform), err))
		}
		totals.add(counted)
		results = append(results, result)
	}
	return &scan.Report{
		Target:     target.Kind,
		Results:    results,
		Details:    run.details(totals),
		StartedAt:  started,
		FinishedAt: time.Now(),
	}, nil
}

// scanRun is one scan on its way.
type scanRun struct {
	scanner  *Scanner
	resource scan.Resource
	hex      string

	items []item
	// What the details of the report say about the scan.
	uploaded, rescanned, stale int
	// withoutExport are the products BDBA gave no export of, or none that could be
	// read; withoutTriages those it gave no triages of although it was asked.
	withoutExport, withoutTriages map[int]struct{}
}

// item is one unit of a scan with the product BDBA keeps for it.
type item struct {
	unit
	// id is the id of the product.
	id int
	// uploaded says that this scan uploaded the product, rescanned that it asked BDBA
	// to analyse it again.
	uploaded, rescanned bool
	// read is what BDBA said about the product when it was found, until it is used.
	read *Analysis
	// export is what BDBA exports of the product; nil when it exports nothing of it.
	export *Export
	// analysis is the finished analysis.
	analysis *Analysis
}

// productsOf returns the products BDBA holds for the artifact with the given digest:
// the id of the product of every platform, by the value of [CustomDataPlatform]. Of
// several products for one platform the one uploaded last counts. It is what a scan
// reads, and what a triage for the artifact would have to be written to.
func (s *Scanner) productsOf(ctx context.Context, hex string) (map[string]int, error) {
	known, err := s.client.FindProducts(ctx, s.group, map[string]string{CustomDataDigest: hex})
	if err != nil {
		return nil, err
	}
	byPlatform := make(map[string]int, len(known))
	for _, product := range known {
		platform := product.CustomData[CustomDataPlatform]
		if product.ID > byPlatform[platform] {
			byPlatform[platform] = product.ID
		}
	}
	return byPlatform, nil
}

// products finds the product of every unit, and uploads the content of the units BDBA
// has no product of, or only one whose analysis failed.
func (r *scanRun) products(ctx context.Context, units []unit) error {
	s := r.scanner
	byPlatform, err := s.productsOf(ctx, r.hex)
	if err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(units))
	r.items = make([]item, 0, len(units))
	for _, u := range units {
		platform := platformValue(u.platform)
		if _, twice := seen[platform]; twice && u.content != nil {
			return fmt.Errorf("two parts of the artifact are for the platform %q: bdba could not tell their products apart", platform)
		}
		seen[platform] = struct{}{}

		current := item{unit: u}
		var failure string
		if id, ok := byPlatform[platform]; ok {
			analysis, err := s.client.Analysis(ctx, id)
			switch {
			case IsNotFound(err):
				// Listed a moment ago and gone now: as if it had never been there.
			case err != nil:
				return err
			case analysis.Status == StatusFailed && u.content != nil:
				failure = fmt.Sprintf("bdba failed to analyse product %d%s: %s", id, onPlatform(u.platform), analysis.FailReason)
				slog.WarnContext(ctx, "bdba failed to analyse a product before; its content is uploaded again",
					"product", id, "digest", digestAlgorithm+r.hex, "platform", u.platform, "reason", analysis.FailReason)
			default:
				current.id, current.read = id, analysis
			}
		}
		if current.id == 0 {
			if u.content == nil {
				if len(byPlatform) == 0 {
					return fmt.Errorf("%w: %w", scan.ErrUnsupported, ErrNoProduct)
				}
				return fmt.Errorf("%w%s", ErrNoProduct, onPlatform(u.platform))
			}
			id, err := s.client.Upload(ctx, Upload{
				Name:       productName(r.resource, r.hex, u.platform),
				Group:      s.group,
				CustomData: customData(r.resource, r.hex, u.platform),
			}, u.content)
			if err != nil {
				if failure != "" {
					return fmt.Errorf("%w (%s)", err, failure)
				}
				return err
			}
			current.id, current.uploaded = id, true
			r.uploaded++
			slog.InfoContext(ctx, "content uploaded to bdba", "product", id, "digest", digestAlgorithm+r.hex, "platform", u.platform)
		}
		r.items = append(r.items, current)
	}
	return nil
}

// analysed waits until BDBA has analysed the product of every item.
func (r *scanRun) analysed(ctx context.Context) error {
	s := r.scanner
	// waitingFor is what the last look at BDBA found to be still open.
	waitingFor := ""
	for pause := min(firstPoll, s.pollInterval); ; pause = s.pollInterval {
		open := ""
		for i := range r.items {
			current := &r.items[i]
			if current.analysis != nil {
				continue
			}
			analysis := current.read
			current.read = nil
			if analysis == nil {
				var err error
				if analysis, err = s.client.Analysis(ctx, current.id); err != nil {
					return s.timedOut(waitingFor, err)
				}
			}
			switch analysis.Status {
			case StatusReady:
				asked, err := r.again(ctx, current, analysis)
				if err != nil {
					return s.timedOut(waitingFor, err)
				}
				if asked {
					open = fmt.Sprintf("bdba analyses product %d%s again", current.id, onPlatform(current.platform))
					continue
				}
				if analysis.BinaryBytes != nil && analysis.ScannedBytes != nil && (*analysis.BinaryBytes == 0 || *analysis.ScannedBytes == 0) {
					return fmt.Errorf("bdba analysed nothing of product %d%s: the upload has %s bytes, of which %s were analysed",
						current.id, onPlatform(current.platform), bytesOf(analysis.BinaryBytes), bytesOf(analysis.ScannedBytes))
				}
				current.analysis = analysis
			case StatusFailed:
				return fmt.Errorf("bdba failed to analyse product %d%s: %s", current.id, onPlatform(current.platform), analysis.FailReason)
			default:
				// Busy, or one of the other states of an analysis on its way.
				open = fmt.Sprintf("bdba is analysing product %d%s (status %q)", current.id, onPlatform(current.platform), analysis.Status)
			}
		}
		if open == "" {
			return nil
		}
		waitingFor = open
		if err := wait(ctx, pause); err != nil {
			return s.timedOut(waitingFor, err)
		}
	}
}

// exports has BDBA export the product of every item, each product once. A product BDBA
// gives no export of is left without one and reported from the analysis; any other
// failure, a refused token and a scan that runs out of time among them, ends the scan.
func (r *scanRun) exports(ctx context.Context) error {
	s := r.scanner
	read := make(map[int]*Export, len(r.items))
	for i := range r.items {
		current := &r.items[i]
		if exported, twice := read[current.id]; twice {
			current.export = exported
			continue
		}
		exported, err := s.client.Export(ctx, current.id, s.pollInterval)
		switch {
		case errors.Is(err, ErrNoExport):
			r.withoutExport[current.id] = struct{}{}
			slog.WarnContext(ctx, "bdba gives no export of a product; it is reported from the format of bdba itself",
				"product", current.id, "digest", digestAlgorithm+r.hex, "platform", current.platform, "error", err)
		case err != nil:
			return s.timedOut(fmt.Sprintf("bdba exports product %d%s", current.id, onPlatform(current.platform)), err)
		case exported.NoTriages != nil:
			r.withoutTriages[current.id] = struct{}{}
			slog.WarnContext(ctx, "bdba gives no export of the triages of a product; they are read from the format of bdba itself",
				"product", current.id, "digest", digestAlgorithm+r.hex, "platform", current.platform, "error", exported.NoTriages)
		}
		read[current.id], current.export = exported, exported
	}
	return nil
}

// result returns the result of an item: from what BDBA exports of its product, and from
// the analysis in the format of BDBA itself when there is no export, or none that can
// be read.
func (r *scanRun) result(ctx context.Context, current *item, withSBOM bool) (scan.PlatformResult, counts, error) {
	if current.export != nil {
		result, counted, err := r.fromExport(ctx, current, withSBOM)
		if err == nil {
			return result, counted, nil
		}
		r.withoutExport[current.id] = struct{}{}
		slog.WarnContext(ctx, "the export of a product cannot be read; it is reported from the format of bdba itself",
			"product", current.id, "digest", digestAlgorithm+r.hex, "platform", current.platform, "error", err)
	}
	return r.scanner.fromAnalysis(current, withSBOM)
}

// again asks BDBA to analyse a product again when its analysis is stale and BDBA still
// has the content, and reports whether it did. A product is asked for once per scan,
// and not when this scan uploaded it. A stale analysis that cannot be redone, or that
// BDBA answers it will not redo, is reported as it is and counted.
func (r *scanRun) again(ctx context.Context, current *item, analysis *Analysis) (bool, error) {
	if !analysis.Stale || current.uploaded || current.rescanned {
		return false, nil
	}
	if !analysis.RescanPossible {
		r.stale++
		return false, nil
	}
	err := r.scanner.client.Rescan(ctx, current.id)
	var refused *APIError
	switch {
	case err == nil:
		current.rescanned = true
		r.rescanned++
		return true, nil
	case errors.As(err, &refused) && !errors.Is(err, ErrUnauthorized) && !errors.Is(err, scan.ErrBusy):
		slog.WarnContext(ctx, "bdba does not analyse a stale product again; it is reported as it is",
			"product", current.id, "platform", current.platform, "error", err)
		r.stale++
		return false, nil
	default:
		return false, err
	}
}

func bytesOf(n *Number) string {
	return strconv.FormatFloat(float64(*n), 'f', -1, 64)
}

// The keys of the details of a report besides [scan.DetailUnratedVulnerabilities],
// which counts the vulnerabilities BDBA lists without a score to rate them by; those
// are in no result. A key is absent when its count is zero.
const (
	// DetailProducts names the products the results were read from, in the order of
	// the results: their ids, separated by commas.
	DetailProducts = "products"
	// DetailUploaded counts the products the scan uploaded content for.
	DetailUploaded = "uploaded"
	// DetailRescanned counts the stale products the scan had BDBA analyse again.
	DetailRescanned = "rescanned"
	// DetailStale counts the products whose analysis is stale and could not be redone:
	// BDBA does not have their content any more, or refused.
	DetailStale = "stale_products"
	// DetailHistorical counts the vulnerabilities left out because they affect other
	// versions of a component than the one BDBA found.
	DetailHistorical = "historical_vulnerabilities"
	// DetailWithoutID counts the vulnerabilities left out because BDBA names no id for
	// them.
	DetailWithoutID = "vulnerabilities_without_id"
	// DetailUnknownVersions counts the vulnerabilities of components BDBA gives no
	// version for. They are reported with the version [UnknownVersion].
	DetailUnknownVersions = "unknown_component_versions"
	// DetailDuplicates counts the entries left out because another entry is about the
	// same component version and vulnerability, or licence.
	DetailDuplicates = "duplicate_findings"
	// DetailWithoutExport counts the products that are reported from what BDBA says
	// about them in its own format, because it gave no CycloneDX export of them, or
	// one that could not be read: a server without the API for it, a report that
	// failed or was not made in time.
	DetailWithoutExport = "products_without_export"
	// DetailWithoutTriageExport counts the products whose findings are read from the
	// export while their triages are read from the format of BDBA itself, because it
	// gave no export of the triages, or one that could not be read.
	DetailWithoutTriageExport = "products_without_triage_export"
)

// details returns the details of the report of the scan.
func (r *scanRun) details(totals counts) map[string]string {
	ids := make([]string, 0, len(r.items))
	for i := range r.items {
		ids = append(ids, strconv.Itoa(r.items[i].id))
	}
	details := map[string]string{DetailProducts: strings.Join(ids, ",")}
	for key, count := range map[string]int{
		DetailUploaded:                    r.uploaded,
		DetailRescanned:                   r.rescanned,
		DetailStale:                       r.stale,
		scan.DetailUnratedVulnerabilities: totals.unrated,
		DetailHistorical:                  totals.historical,
		DetailWithoutID:                   totals.withoutID,
		DetailUnknownVersions:             totals.unversioned,
		DetailDuplicates:                  totals.duplicate,
		DetailWithoutExport:               len(r.withoutExport),
		DetailWithoutTriageExport:         len(r.withoutTriages),
	} {
		if count > 0 {
			details[key] = strconv.Itoa(count)
		}
	}
	return details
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
