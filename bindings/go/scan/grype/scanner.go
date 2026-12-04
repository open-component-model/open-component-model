package grype

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	grypev1alpha1 "ocm.software/open-component-model/bindings/go/scan/grype/spec/config/v1alpha1"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "grype"

// ErrNotReady is matched by the error of a scanner that cannot scan yet, or not any
// more: its database is missing or older than the maximum age. [Scanner.RefreshDB] and
// [Scanner.LoadDB] change that. It matches [scan.ErrNotReady] as well.
var ErrNotReady error = notReadyError{}

// notReadyError is ErrNotReady: an error of its own text that is a scan.ErrNotReady.
type notReadyError struct{}

func (notReadyError) Error() string { return "grype is not ready" }

func (notReadyError) Unwrap() error { return scan.ErrNotReady }

// ErrNoExecutable is matched by the error of a scanner whose grype executable cannot be
// started: it is not installed, not on PATH, or not executable. Where the executable
// was looked up on PATH the error matches ErrNotFound of os/exec as well.
var ErrNoExecutable = errors.New("the grype executable cannot be run")

// Attributes of the span "grype.scan", which covers one run of grype.
const (
	spanScan          = "grype.scan"
	attributeSource   = "grype.source"
	attributePlatform = "scan.platform"
)

// The schemes of what grype is pointed at.
const (
	sourceSBOM      = "sbom"
	sourceOCILayout = "oci-dir"
	sourceDirectory = "dir"
	sourceFile      = "file"
)

// Scanner scans with the grype command-line tool. It implements [scan.Scanner] and is
// safe for concurrent use.
type Scanner struct {
	binary          string
	cacheDir        string
	tempDir         string
	updateURL       string
	timeout         time.Duration
	refreshInterval time.Duration
	downloadTimeout time.Duration
	maxAge          time.Duration
	// tempDirErr is why the temporary directory could not be made absolute, nil when it
	// could.
	tempDirErr error
	// fetcher fetches the content of reference targets; nil for a scanner that is only
	// handed content.
	fetcher *fetch.Fetcher

	// files guards the database files. A scan holds it shared from its first to its
	// last run of grype, so that it sees one database; a refresh holds it exclusively
	// while it puts a new database in place.
	files sync.RWMutex
	// refreshing serialises refreshes.
	refreshing sync.Mutex
	// database is what is known about the database in place; nil before the first look.
	database atomic.Pointer[database]
	// checked is when this process last made sure that the database in place is the
	// newest, in nanoseconds since the Unix epoch; zero when it has not yet.
	checked atomic.Int64
}

var _ scan.Scanner = (*Scanner)(nil)

// Option configures a [Scanner].
type Option func(*Scanner)

// WithBinary sets the name or path of the grype executable. Default: "grype", looked up
// on PATH.
func WithBinary(binary string) Option {
	return func(s *Scanner) {
		if binary != "" {
			s.binary = binary
		}
	}
}

// WithCacheDir sets the directory that holds the database. The directory belongs to
// this scanner: a refresh downloads into a staging directory in it and removes staging
// directories it finds there.
//
// Without a cache directory the scanner uses Grype's own, as the grype command does,
// and a refresh is Grype's own update of it.
func WithCacheDir(dir string) Option {
	return func(s *Scanner) { s.cacheDir = dir }
}

// WithTempDir sets the directory scan targets are laid out in. Default: the system's.
// A relative directory is resolved against the working directory when the scanner is
// created: every path grype is pointed at is absolute. When it cannot be resolved, for
// want of a working directory, every scan fails and says so.
func WithTempDir(dir string) Option {
	return func(s *Scanner) { s.tempDir = dir }
}

// WithDBUpdateURL sets the URL the database is listed at and downloaded from. Default:
// Grype's own.
func WithDBUpdateURL(url string) Option {
	return func(s *Scanner) { s.updateURL = url }
}

// WithTimeout bounds one run of grype on one unit. Default: 10 minutes.
func WithTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.timeout = timeout
		}
	}
}

// WithDBRefreshInterval sets how often [Scanner.Run] looks for a newer database.
// Default: 6 hours.
func WithDBRefreshInterval(interval time.Duration) Option {
	return func(s *Scanner) {
		if interval > 0 {
			s.refreshInterval = interval
		}
	}
}

// WithDBDownloadTimeout bounds the download of the database. Default: 30 minutes.
func WithDBDownloadTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.downloadTimeout = timeout
		}
	}
}

// WithDBMaxAge sets the age of the database, counted from when it was built, beyond
// which Grype refuses to scan with it and the scanner is not ready. Default: 120 hours,
// which is Grype's own limit.
func WithDBMaxAge(age time.Duration) Option {
	return func(s *Scanner) {
		if age > 0 {
			s.maxAge = age
		}
	}
}

// WithConfig applies a Grype scanner configuration: executable, cache directory,
// database URL, timeouts, refresh interval and maximum age. Settings the configuration
// leaves open keep their value.
func WithConfig(cfg *grypev1alpha1.Config) Option {
	return func(s *Scanner) {
		if cfg == nil {
			return
		}
		WithBinary(cfg.Binary)(s)
		if cfg.CacheDir != "" {
			s.cacheDir = cfg.CacheDir
		}
		if cfg.DBUpdateURL != "" {
			s.updateURL = cfg.DBUpdateURL
		}
		if cfg.ScanTimeout != nil {
			WithTimeout(time.Duration(*cfg.ScanTimeout))(s)
		}
		if cfg.DBRefreshInterval != nil {
			WithDBRefreshInterval(time.Duration(*cfg.DBRefreshInterval))(s)
		}
		if cfg.DBDownloadTimeout != nil {
			WithDBDownloadTimeout(time.Duration(*cfg.DBDownloadTimeout))(s)
		}
		if cfg.DBMaxAge != nil {
			WithDBMaxAge(time.Duration(*cfg.DBMaxAge))(s)
		}
	}
}

// New returns a scanner. It is not ready before its database is loaded: see
// [Scanner.RefreshDB], [Scanner.LoadDB] and [Scanner.Run].
func New(opts ...Option) *Scanner {
	s := &Scanner{
		binary:          grypev1alpha1.DefaultBinary,
		timeout:         grypev1alpha1.DefaultScanTimeout,
		refreshInterval: grypev1alpha1.DefaultDBRefreshInterval,
		downloadTimeout: grypev1alpha1.DefaultDBDownloadTimeout,
		maxAge:          grypev1alpha1.DefaultDBMaxAge,
	}
	for _, opt := range opts {
		opt(s)
	}
	// Resolved once, so that the files the scanner writes for grype have absolute
	// paths like the units of a target.
	dir, err := filepath.Abs(cmp.Or(s.tempDir, os.TempDir()))
	if err != nil {
		s.tempDirErr = fmt.Errorf("grype: temporary directory %q cannot be made absolute: %w", s.tempDir, err)
	} else {
		s.tempDir = dir
	}
	return s
}

// Capabilities returns what the scanner scans and when its vulnerability database was
// built. It fails with an error matching [ErrNotReady] without a database and with one
// that is older than the maximum age. It runs no command: it answers from what the last
// look at the database found, and from the clock. The target kind reference is
// declared by a scanner that was given a fetcher ([WithFetcher]), and by no other.
func (s *Scanner) Capabilities(context.Context) (scan.Capabilities, error) {
	current, err := s.ready()
	if err != nil {
		return scan.Capabilities{}, err
	}
	kinds := []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile}
	if s.fetcher != nil {
		kinds = append(kinds, scan.TargetKindReference)
	}
	return scan.Capabilities{
		Name:          Name,
		Version:       current.version,
		DBUpdatedAt:   current.built,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability},
		ResourceTypes: scan.ContentResourceTypes(),
		TargetKinds:   kinds,
	}, nil
}

// WithFetcher makes the scanner fetch content itself: it declares the target kind
// reference, fetches what a reference names through f, which checks everything against
// its digest, and scans it like content that was sent. The report then names the
// target kind reference; its results are those the content would have.
func WithFetcher(f *fetch.Fetcher) Option {
	return func(s *Scanner) { s.fetcher = f }
}

// units lays the target out: content as it was sent, the content of a reference after
// it was fetched.
func (s *Scanner) units(ctx context.Context, target scan.Target) ([]clitool.Unit, func(), error) {
	if target.Kind != scan.TargetKindReference {
		return clitool.Units(ctx, target, s.tempDir)
	}
	if s.fetcher == nil {
		return nil, func() {}, fmt.Errorf("%w: this scanner fetches no content", scan.ErrUnsupported)
	}
	return s.fetcher.Units(ctx, target, s.tempDir)
}

// Scan scans the units of the target one after the other: every SBOM document, every
// image of an OCI layout (attestation manifests are none), an unpacked archive or a
// file. The platform and the manifest digest of a result come from the target, not
// from Grype.
//
// An SBOM document takes one run of grype. Content takes two: the first takes the
// inventory, which becomes the SBOM of the result, and the second matches that
// inventory, which gives the findings of the result.
//
// The details of the report are those of [clitool.Details]: for a scan of content, the
// number of components in the inventories Grype took, also when it is zero.
//
// The error matches [scan.ErrUnsupported] for a target kind that does not exist, and for
// a reference target without a fetcher, [ErrNotReady] without a usable database and
// [scan.ErrFetch] when the content of a reference could not be fetched. A run of grype
// that fails or exceeds the timeout of [WithTimeout] fails the scan with a
// [*scan.ToolError]; there are no partial reports.
func (s *Scanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	if _, err := s.ready(); err != nil {
		return nil, err
	}
	started := time.Now()

	if s.tempDirErr != nil {
		return nil, s.tempDirErr
	}
	units, cleanup, err := s.units(ctx, req.Target)
	defer cleanup()
	if err != nil {
		return nil, fmt.Errorf("grype: %w", err)
	}

	s.files.RLock()
	defer s.files.RUnlock()
	// The database may have been replaced while the target was laid out.
	current, err := s.ready()
	if err != nil {
		return nil, err
	}

	report := &scan.Report{
		Target:         req.Target.Kind,
		Results:        make([]scan.PlatformResult, 0, len(units)),
		ScannerVersion: current.version,
		DBUpdatedAt:    current.built,
		StartedAt:      started,
	}
	unrated := 0
	for _, unit := range units {
		result, skipped, err := s.scanUnit(ctx, unit)
		if err != nil {
			return nil, err
		}
		report.Results = append(report.Results, result)
		unrated += skipped
	}
	if report.Details, err = clitool.Details(report.Results, unrated); err != nil {
		return nil, fmt.Errorf("grype: %w", err)
	}
	report.FinishedAt = time.Now()
	return report, nil
}

// scanUnit scans one unit. A unit of content is first reduced to its inventory.
func (s *Scanner) scanUnit(ctx context.Context, unit clitool.Unit) (_ scan.PlatformResult, unrated int, err error) {
	if err := unit.Activate(); err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("grype %s: %w", source(unit), err)
	}
	if unit.Kind == scan.TargetKindSBOM {
		return s.match(ctx, unit)
	}

	stdout, err := s.grype(ctx, unit)
	if err != nil {
		return scan.PlatformResult{}, 0, err
	}
	// What Grype matched while it took the inventory is not reported: see the package
	// documentation.
	inventory, err := cyclonedx.StripVulnerabilities(stdout)
	if err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("grype %s: output for %s%s: %w", source(unit), unit.Kind, onPlatform(unit), err)
	}
	path, remove, err := s.store(inventory)
	if err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("grype %s: %w", source(unit), err)
	}
	defer remove()

	result, unrated, err := s.match(ctx, clitool.Unit{Kind: scan.TargetKindSBOM, Platform: unit.Platform, Digest: unit.Digest, Path: path})
	if err != nil {
		return scan.PlatformResult{}, 0, err
	}
	result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: inventory}
	return result, unrated, nil
}

// match runs grype on an SBOM document and returns its findings as the result of the
// document's platform.
func (s *Scanner) match(ctx context.Context, sbom clitool.Unit) (scan.PlatformResult, int, error) {
	stdout, err := s.grype(ctx, sbom)
	if err != nil {
		return scan.PlatformResult{}, 0, err
	}
	result, unrated, err := clitool.CycloneDXResult(sbom, stdout)
	if err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("grype %s: %w", source(sbom), err)
	}
	return result, unrated, nil
}

// grype runs grype on a unit, in a span, and returns the CycloneDX document it writes.
func (s *Scanner) grype(ctx context.Context, unit clitool.Unit) (stdout []byte, err error) {
	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanScan, trace.WithAttributes(
		attribute.String(attributeSource, source(unit)),
		attribute.String(attributePlatform, unit.Platform),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	stdout, err = s.run(ctx, s.timeout, s.cacheDir, scanArgs(unit)...)
	if err != nil {
		return nil, fmt.Errorf("grype %s%s: %w", source(unit), onPlatform(unit), err)
	}
	return stdout, nil
}

// store writes an inventory into a file for grype to read. remove deletes the file.
func (s *Scanner) store(inventory []byte) (path string, remove func(), err error) {
	file, err := os.CreateTemp(s.tempDir, "grype-inventory-*.json")
	if err != nil {
		return "", nil, fmt.Errorf("store the inventory: %w", err)
	}
	remove = func() { _ = os.Remove(file.Name()) }
	_, err = file.Write(inventory)
	if err = errors.Join(err, file.Close()); err != nil {
		remove()
		return "", nil, fmt.Errorf("store the inventory: %w", err)
	}
	return file.Name(), remove, nil
}

func onPlatform(unit clitool.Unit) string {
	if unit.Platform == "" {
		return ""
	}
	return " (" + unit.Platform + ")"
}

// source returns the scheme under which grype is pointed at a unit.
func source(unit clitool.Unit) string {
	switch unit.Kind {
	case scan.TargetKindSBOM:
		return sourceSBOM
	case scan.TargetKindOCILayout:
		return sourceOCILayout
	case scan.TargetKindArchive:
		return sourceDirectory
	default:
		return sourceFile
	}
}

// scanArgs returns the arguments of the run of grype that scans unit.
//
// An OCI layout is the unpacked layout, narrowed to the image of the unit: of an index
// with several images Grype takes the one of the machine it runs on. --by-cve makes
// Grype name a vulnerability by its CVE where it knows one, instead of by the id of the
// advisory it matched. Grype is not told to be quiet: it would keep the reason of a
// failure to itself, and its report is the only thing it writes to standard output
// either way.
//
// The path of a unit is absolute. That matters: given a relative directory, Grype can
// end up reading files outside of it when the working directory is reached through a
// symbolic link.
func scanArgs(unit clitool.Unit) []string {
	return []string{source(unit) + ":" + unit.Path, "--by-cve", "-o", "cyclonedx-json"}
}

// run runs grype with args on the database in cacheDir and returns its standard output.
// A grype that ran and failed is a [*scan.ToolError]; one that could not be started
// matches [ErrNoExecutable].
func (s *Scanner) run(ctx context.Context, timeout time.Duration, cacheDir string, args ...string) ([]byte, error) {
	stdout, err := clitool.Run(ctx, timeout, s.env(cacheDir), s.binary, args...)
	var failed *scan.ToolError
	if err != nil && !errors.As(err, &failed) {
		return nil, fmt.Errorf("%w: %w", ErrNoExecutable, err)
	}
	return stdout, err
}

// env returns the environment every run of grype gets on top of the one of the process.
//
// Grype is kept from everything but what it is run for: it updates the database only
// when told to, so that a scan never downloads and never sees the database change under
// it, and it does not look for a newer version of itself. The maximum age of the
// database is set even to its default, so that Grype and [Scanner.Capabilities] apply
// the same limit whatever configuration Grype finds by itself. Without a cache
// directory Grype uses its own.
func (s *Scanner) env(cacheDir string) []string {
	env := []string{
		"GRYPE_DB_AUTO_UPDATE=false",
		"GRYPE_CHECK_FOR_APP_UPDATE=false",
		"GRYPE_DB_MAX_ALLOWED_BUILT_AGE=" + s.maxAge.String(),
		"GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT=" + s.downloadTimeout.String(),
	}
	if cacheDir != "" {
		env = append(env, "GRYPE_DB_CACHE_DIR="+cacheDir)
	}
	if s.updateURL != "" {
		env = append(env, "GRYPE_DB_UPDATE_URL="+s.updateURL)
	}
	return env
}
