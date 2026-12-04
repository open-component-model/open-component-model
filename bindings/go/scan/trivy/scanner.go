package trivy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	trivyv1alpha1 "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "trivy"

// ErrNotReady is matched by the error of a scanner that cannot scan yet, or not any
// more: a database is missing, or the vulnerability database is older than the maximum
// age. [Scanner.RefreshDB] and [Scanner.LoadDB] change that. It matches
// [scan.ErrNotReady] as well.
var ErrNotReady error = notReadyError{}

// notReadyError is ErrNotReady: an error of its own text that is a scan.ErrNotReady.
type notReadyError struct{}

func (notReadyError) Error() string { return "trivy is not ready" }

func (notReadyError) Unwrap() error { return scan.ErrNotReady }

// ErrNoExecutable is matched by the error of a scanner whose trivy executable cannot be
// started: it is not installed, not on PATH, or not executable. Where the executable
// was looked up on PATH the error matches ErrNotFound of os/exec as well.
var ErrNoExecutable = errors.New("the trivy executable cannot be run")

// ErrJavaDBRequired is matched by the error of a scan that needs the Java index
// database of Trivy while there is none: the content holds a Java archive. That happens
// to a scanner made with [WithOptionalJavaDB] only; the others are not ready without
// that database.
var ErrJavaDBRequired = errors.New("the scan needs the Java index database of trivy")

// javaDBRequiredOutput is what the error output of trivy contains when a scan needs the
// Java index database and there is none, the scan being run with --skip-java-db-update:
//
//	FATAL Fatal error run error: rootfs scan error: scan error: scan failed: failed
//	analysis: post analysis error: post analysis error: Unable to initialize the Java
//	DB: Java DB update failed: '--skip-java-db-update' cannot be specified on the first run
//
// Verified with Trivy 0.76.2.
const javaDBRequiredOutput = "'--skip-java-db-update' cannot be specified on the first run"

// Attributes of the span "trivy.scan", which covers one run of trivy.
const (
	spanScan            = "trivy.scan"
	attributeSubcommand = "trivy.subcommand"
	attributePlatform   = "scan.platform"
)

// Scanner scans with the trivy command-line tool. It implements [scan.Scanner] and is
// safe for concurrent use.
type Scanner struct {
	binary           string
	cacheDir         string
	tempDir          string
	dbRepository     string
	javaDBRepository string
	timeout          time.Duration
	refreshInterval  time.Duration
	downloadTimeout  time.Duration
	maxAge           time.Duration
	optionalJavaDB   bool
	// tempDirErr is why the temporary directory could not be made absolute, nil when it
	// could.
	tempDirErr error
	// fetcher fetches the content of reference targets; nil for a scanner that is only
	// handed content.
	fetcher *fetch.Fetcher
	// layerCaches are the caches of analysed layers of the images trivy pulls itself.
	layerCaches layerCaches

	// files guards the database files. A scan holds it shared from its first to its
	// last run of trivy, so that it sees one database; a refresh holds it exclusively
	// while it puts new databases in place.
	files sync.RWMutex
	// refreshing serialises refreshes.
	refreshing sync.Mutex
	// databases is what is known about the databases in place; nil before the first
	// look.
	databases atomic.Pointer[databases]
}

var _ scan.Scanner = (*Scanner)(nil)

// Option configures a [Scanner].
type Option func(*Scanner)

// WithBinary sets the name or path of the trivy executable. Default: "trivy", looked up
// on PATH.
func WithBinary(binary string) Option {
	return func(s *Scanner) {
		if binary != "" {
			s.binary = binary
		}
	}
}

// WithCacheDir sets the directory that holds the databases. The directory belongs to
// this scanner: a refresh downloads into a staging directory in it and removes staging
// directories it finds there.
//
// Without a cache directory the scanner uses Trivy's own, as the trivy command does,
// and a refresh is Trivy's own in-place update, which downloads at most once a day.
func WithCacheDir(dir string) Option {
	return func(s *Scanner) { s.cacheDir = dir }
}

// WithTempDir sets the directory scan targets are laid out in. Default: the system's.
// A relative directory is resolved against the working directory when the scanner is
// created: every path trivy is pointed at is absolute. When it cannot be resolved, for
// want of a working directory, every scan fails and says so.
func WithTempDir(dir string) Option {
	return func(s *Scanner) { s.tempDir = dir }
}

// WithDBRepository sets the OCI repository the vulnerability database is downloaded
// from; several are separated by commas. Default: Trivy's own.
func WithDBRepository(repository string) Option {
	return func(s *Scanner) { s.dbRepository = repository }
}

// WithJavaDBRepository sets the OCI repository the Java index database is downloaded
// from; several are separated by commas. Default: Trivy's own.
func WithJavaDBRepository(repository string) Option {
	return func(s *Scanner) { s.javaDBRepository = repository }
}

// WithTimeout bounds one run of trivy on one unit. Default: 10 minutes.
func WithTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.timeout = timeout
		}
	}
}

// WithDBRefreshInterval sets how often [Scanner.Run] downloads the databases. Default:
// 6 hours.
func WithDBRefreshInterval(interval time.Duration) Option {
	return func(s *Scanner) {
		if interval > 0 {
			s.refreshInterval = interval
		}
	}
}

// WithDBDownloadTimeout bounds the download of one database. Default: 30 minutes.
func WithDBDownloadTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.downloadTimeout = timeout
		}
	}
}

// WithDBMaxAge sets the age of the vulnerability database, counted from when it was
// built, beyond which the scanner is not ready. Default: 120 hours. See
// [WithoutDBMaxAge] for a scanner without the limit.
func WithDBMaxAge(age time.Duration) Option {
	return func(s *Scanner) {
		if age > 0 && s.maxAge != noMaxAge {
			s.maxAge = age
		}
	}
}

// WithoutDBMaxAge makes the scanner scan with a vulnerability database of any age. It
// is for a caller that was told to scan with the database that is there, such as
// "ocm scan --skip-db-update"; a scanner service keeps the limit. It overrides
// [WithDBMaxAge] and the maximum age of [WithConfig], whatever the order.
func WithoutDBMaxAge() Option {
	return func(s *Scanner) { s.maxAge = noMaxAge }
}

// noMaxAge is the maximum age of a scanner without one.
const noMaxAge time.Duration = -1

// WithOptionalJavaDB makes the scanner work without the Java index database, for use
// where downloading its gigabyte up front is not acceptable. The scanner is then ready
// with the vulnerability database alone, and a refresh downloads only that one.
//
// A scan that meets a Java archive needs the Java index database and fails with an
// error matching [ErrJavaDBRequired] when there is none. One that is in the cache
// directory all the same, downloaded by a scanner without this option, is used by
// scans but not refreshed.
func WithOptionalJavaDB() Option {
	return func(s *Scanner) { s.optionalJavaDB = true }
}

// WithConfig applies a Trivy scanner configuration: executable, cache directory,
// database repositories, timeouts and refresh interval. Settings the configuration
// leaves open keep their value.
func WithConfig(cfg *trivyv1alpha1.Config) Option {
	return func(s *Scanner) {
		if cfg == nil {
			return
		}
		WithBinary(cfg.Binary)(s)
		if cfg.CacheDir != "" {
			s.cacheDir = cfg.CacheDir
		}
		if cfg.DBRepository != "" {
			s.dbRepository = cfg.DBRepository
		}
		if cfg.JavaDBRepository != "" {
			s.javaDBRepository = cfg.JavaDBRepository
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
		WithLayerCacheMaxBytes(cfg.LayerCacheMaxBytes)(s)
	}
}

// New returns a scanner. It is not ready before its databases are loaded: see
// [Scanner.RefreshDB], [Scanner.LoadDB] and [Scanner.Run].
func New(opts ...Option) *Scanner {
	s := &Scanner{
		binary:          trivyv1alpha1.DefaultBinary,
		timeout:         trivyv1alpha1.DefaultScanTimeout,
		refreshInterval: trivyv1alpha1.DefaultDBRefreshInterval,
		downloadTimeout: trivyv1alpha1.DefaultDBDownloadTimeout,
		maxAge:          trivyv1alpha1.DefaultDBMaxAge,
		layerCaches:     layerCaches{maxBytes: trivyv1alpha1.DefaultLayerCacheMaxBytes},
	}
	for _, opt := range opts {
		opt(s)
	}
	// Resolved once, so that the files of a target have absolute paths whatever the
	// working directory is when trivy runs.
	dir, err := filepath.Abs(cmp.Or(s.tempDir, os.TempDir()))
	if err != nil {
		s.tempDirErr = fmt.Errorf("trivy: temporary directory %q cannot be made absolute: %w", s.tempDir, err)
	} else {
		s.tempDir = dir
	}
	return s
}

// Capabilities returns what the scanner scans and the version of its vulnerability
// database. It fails with an error matching [ErrNotReady] until the databases it needs
// are in place: both, or with [WithOptionalJavaDB] the vulnerability database. It runs
// no command: it answers from what the last refresh found. The target kind reference
// is declared by a scanner that was given a fetcher ([WithFetcher]), and by no other.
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
		DBUpdatedAt:   current.updatedAt,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability},
		ResourceTypes: scan.ContentResourceTypes(),
		TargetKinds:   kinds,
	}, nil
}

// Scan runs trivy once per unit of the target, one after the other: per SBOM document,
// per image of an OCI layout (attestation manifests are none), on an unpacked archive
// or on a file. The platform and the manifest digest of a result come from the target,
// not from Trivy.
//
// A reference target ([WithFetcher]) is scanned like the content it names: an OCI
// reference with one run per image of the artifact, each of which pulls its image from
// the registry; a reference by URL after it was fetched. The report then names the
// target kind reference, and its results are those the content would have.
//
// The details of the report are those of [clitool.Details]: for a scan of content, the
// number of components in the inventories Trivy took, also when it is zero.
//
// The error matches [scan.ErrUnsupported] for a target kind that does not exist, and for
// a reference target without a fetcher, and [ErrNotReady] without databases. A run of
// trivy that fails or exceeds the timeout of [WithTimeout] fails the scan with a
// [*scan.ToolError]; there are no partial reports. The error matches
// [ErrJavaDBRequired] as well when the run failed for want of the Java index database,
// and [scan.ErrFetch] when the content of a reference could not be fetched.
func (s *Scanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	if _, err := s.ready(); err != nil {
		return nil, err
	}
	started := time.Now()

	if s.tempDirErr != nil {
		return nil, s.tempDirErr
	}
	units, shared, cleanup, err := s.units(ctx, req.Target)
	defer cleanup()
	if err != nil {
		return nil, err
	}

	s.files.RLock()
	defer s.files.RUnlock()
	// The databases may have been replaced while the target was laid out.
	current, err := s.ready()
	if err != nil {
		return nil, err
	}

	report := &scan.Report{
		Target:         req.Target.Kind,
		Results:        make([]scan.PlatformResult, 0, len(units)),
		ScannerVersion: current.version,
		DBUpdatedAt:    current.updatedAt,
		StartedAt:      started,
	}
	unrated := 0
	for _, unit := range units {
		result, skipped, err := s.scanUnit(ctx, unit, shared)
		if err != nil {
			return nil, err
		}
		report.Results = append(report.Results, result)
		unrated += skipped
	}
	if report.Details, err = clitool.Details(report.Results, unrated); err != nil {
		return nil, fmt.Errorf("trivy: %w", err)
	}
	report.FinishedAt = time.Now()
	return report, nil
}

// units returns the units of a target and, for the images of an OCI reference, what
// their runs share.
func (s *Scanner) units(ctx context.Context, target scan.Target) ([]clitool.Unit, *fetched, func(), error) {
	if target.Kind != scan.TargetKindReference {
		units, cleanup, err := clitool.Units(ctx, target, s.tempDir)
		if err != nil {
			err = fmt.Errorf("trivy: %w", err)
		}
		return units, nil, cleanup, err
	}
	if s.fetcher == nil {
		return nil, nil, func() {}, fmt.Errorf("trivy: %w: this scanner fetches no content", scan.ErrUnsupported)
	}
	if len(target.Parts) == 1 && target.Parts[0].Reference != nil && target.Parts[0].Reference.OCI != "" {
		if err := target.Parts[0].Reference.Validate(); err != nil {
			return nil, nil, func() {}, fmt.Errorf("trivy: %w", err)
		}
		return s.referenceUnits(ctx, target.Parts[0].Reference)
	}
	units, cleanup, err := s.fetcher.Units(ctx, target, s.tempDir)
	if err != nil {
		err = fmt.Errorf("trivy: %w", err)
	}
	return units, nil, cleanup, err
}

// scanUnit runs trivy on one unit. shared is set for an image of an OCI reference: its
// layout was fetched, and its runs use the cache of analysed layers.
func (s *Scanner) scanUnit(ctx context.Context, unit clitool.Unit, shared *fetched) (_ scan.PlatformResult, unrated int, err error) {
	args := s.scanArgs(unit)
	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanScan, trace.WithAttributes(
		attribute.String(attributeSubcommand, args[0]),
		attribute.String(attributePlatform, unit.Platform),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if err := unit.Activate(); err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("trivy %s: %w", args[0], err)
	}
	var stdout []byte
	if shared != nil {
		stdout, err = s.scanFetched(ctx, unit, shared)
	} else {
		stdout, err = s.run(ctx, s.timeout, args...)
	}
	if err != nil {
		err = fmt.Errorf("trivy %s%s: %w", args[0], onPlatform(unit), err)
		var failed *scan.ToolError
		if errors.As(err, &failed) && strings.Contains(failed.Stderr, javaDBRequiredOutput) {
			err = fmt.Errorf("%w: %w", ErrJavaDBRequired, err)
		}
		return scan.PlatformResult{}, 0, err
	}
	result, unrated, err := clitool.CycloneDXResult(unit, stdout)
	if err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("trivy %s: %w", args[0], err)
	}
	return result, unrated, nil
}

func onPlatform(unit clitool.Unit) string {
	if unit.Platform == "" {
		return ""
	}
	return " (" + unit.Platform + ")"
}

// scanArgs returns the arguments of the run of trivy that scans unit.
//
// Trivy is kept from everything but the scan: no database update (a scan never
// downloads, and never sees a database change under it), no file system cache shared
// between concurrent runs, no version check and no usage report. Its own timeout is set
// because its default of five minutes would end longer scans.
func (s *Scanner) scanArgs(unit clitool.Unit) []string {
	var subcommand string
	switch unit.Kind {
	case scan.TargetKindSBOM:
		subcommand = "sbom"
	case scan.TargetKindOCILayout:
		subcommand = "image"
	default:
		subcommand = "rootfs"
	}
	args := []string{
		subcommand,
		"--format", "cyclonedx",
		"--scanners", "vuln",
		"--skip-db-update",
		"--skip-java-db-update",
		"--cache-backend", "memory",
		"--quiet",
	}
	args = append(args, commonArgs(s.timeout, s.cacheDir)...)
	if unit.Kind == scan.TargetKindOCILayout {
		// The unpacked layout, narrowed to the image of the unit: Trivy takes the first
		// manifest of whatever index it is given.
		return append(args, "--input", unit.Path)
	}
	return append(args, unit.Path)
}

// run runs trivy with args and returns its standard output. A trivy that ran and failed
// is a [*scan.ToolError]; one that could not be started matches [ErrNoExecutable].
func (s *Scanner) run(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	stdout, err := clitool.Run(ctx, timeout, nil, s.binary, args...)
	var failed *scan.ToolError
	if err != nil && !errors.As(err, &failed) {
		return nil, fmt.Errorf("%w: %w", ErrNoExecutable, err)
	}
	return stdout, err
}

// commonArgs returns the arguments every run of a trivy subcommand gets. Without a
// cache directory Trivy uses its own.
func commonArgs(timeout time.Duration, cacheDir string) []string {
	args := []string{"--skip-version-check", "--disable-telemetry", "--timeout", timeout.String()}
	if cacheDir != "" {
		args = append(args, "--cache-dir", cacheDir)
	}
	return args
}
