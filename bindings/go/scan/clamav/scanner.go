package clamav

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"ocm.software/open-component-model/bindings/go/scan"
	clamavv1alpha1 "ocm.software/open-component-model/bindings/go/scan/clamav/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "clamav"

// FindingTypeMalware is the type of the findings of the scanner.
const FindingTypeMalware scan.FindingType = "finding/malware"

// The severities of the findings of the scanner: the ids of the categorisations Open
// Delivery Gear's malware configuration has for them.
const (
	// SeverityFound is the severity of a file ClamAV has a signature for.
	SeverityFound = "found"
	// SeverityScannerLimitation is the severity of a file ClamAV did not scan, or not to
	// its end: the file exceeds a limit of the scan, or it is an archive ClamAV does
	// not unpack. It is not known to be clean.
	SeverityScannerLimitation = "scanner-limitation"
)

// SignatureRARNotUnpacked is what the scanner reports, in the place of a signature, for
// a RAR archive when the ClamAV it runs cannot unpack RAR archives: ClamAV unpacks them
// with a module of its own licence, libclamunrar, which an installation may lack.
// ClamAV itself says nothing about such a file and takes it for clean. The scanner
// looks for RAR archives among the files it scans; one inside of another archive, and
// one appended to an executable that unpacks itself, it does not see.
const SignatureRARNotUnpacked = "Scanner.Limits.NotUnpacked.RAR"

// The details of a report, in [scan.Report.Details]. A file is a regular file of the
// scanned content; a file of a layer that several platforms share counts once.
const (
	// DetailFilesScanned is the number of files ClamAV scanned to their end.
	DetailFilesScanned = "files_scanned"
	// DetailBytesScanned is the size of those files in bytes.
	DetailBytesScanned = "bytes_scanned"
	// DetailFilesNotScanned is the number of files ClamAV did not scan, or not to their
	// end: they exceed a limit, or they are RAR archives it does not unpack. Each of them
	// is a finding of the severity [SeverityScannerLimitation].
	DetailFilesNotScanned = "files_not_scanned"
	// DetailRARNotUnpacked is the number of RAR archives among them: files the finding
	// [SignatureRARNotUnpacked] is reported for. It is zero when ClamAV unpacks RAR
	// archives.
	DetailRARNotUnpacked = "rar_archives_not_unpacked"
	// DetailInfectedFiles is the number of files ClamAV has a signature for.
	DetailInfectedFiles = "infected_files"
	// DetailSignatureVersion is the version of the daily signatures the scan used.
	DetailSignatureVersion = "signature_version"
	// DetailSignatureTime is when those signatures were published (RFC 3339).
	DetailSignatureTime = "signature_time"
	// DetailSignatures is the number of signatures ClamAV loaded for the scan.
	DetailSignatures = "signatures"
)

// ErrNotReady is matched by the error of a scanner that cannot scan yet, or not any
// more: its signature database is missing, cannot be loaded or is older than the
// maximum age. [Scanner.RefreshDB] and [Scanner.LoadDB] change that. It matches
// [scan.ErrNotReady] as well.
var ErrNotReady error = notReadyError{}

// notReadyError is ErrNotReady: an error of its own text that is a scan.ErrNotReady.
type notReadyError struct{}

func (notReadyError) Error() string { return "clamav is not ready" }

func (notReadyError) Unwrap() error { return scan.ErrNotReady }

// ErrNoExecutable is matched by the error of a scanner whose clamscan or freshclam
// executable cannot be started: it is not installed, not on PATH, or not executable.
// Where the executable was looked up on PATH the error matches ErrNotFound of os/exec
// as well.
var ErrNoExecutable = errors.New("the clamav executable cannot be run")

// Attributes of the span "clamav.scan", which covers the one run of clamscan of a scan.
const (
	spanScan       = "clamav.scan"
	attributeRoots = "clamav.roots"
	attributeFiles = "clamav.files"
)

// Limits bound what ClamAV does with one file of the scanned content. A file that
// exceeds one of them is reported as not scanned.
type Limits struct {
	// MaxFileSize is the size in bytes above which a file is not scanned.
	MaxFileSize int64
	// MaxScanSize is the amount of data in bytes ClamAV scans of one file and of what
	// it unpacks from it.
	MaxScanSize int64
	// MaxRecursion is how deep ClamAV unpacks archives inside of archives.
	MaxRecursion int
	// MaxFiles is the number of files ClamAV unpacks from one file.
	MaxFiles int
	// MaxFileScanTime is how long ClamAV may take for one file.
	MaxFileScanTime time.Duration
}

// Scanner scans with the clamscan command-line tool. It implements [scan.Scanner] and
// is safe for concurrent use.
type Scanner struct {
	binary          string
	freshclam       string
	cacheDir        string
	tempDir         string
	mirror          string
	timeout         time.Duration
	refreshInterval time.Duration
	downloadTimeout time.Duration
	maxAge          time.Duration
	limits          Limits
	// dirErr is why the cache or the temporary directory could not be made absolute,
	// nil when they could.
	dirErr error

	// files guards the database files. A scan holds it shared while clamscan runs, so
	// that it loads one database; a refresh holds it exclusively while it puts a new
	// database in place.
	files sync.RWMutex
	// refreshing serialises refreshes.
	refreshing sync.Mutex
	// database is what is known about the database in place; nil before the first look.
	database atomic.Pointer[database]
}

var _ scan.Scanner = (*Scanner)(nil)

// Option configures a [Scanner].
type Option func(*Scanner)

// WithBinary sets the name or path of the clamscan executable. Default: "clamscan",
// looked up on PATH.
func WithBinary(binary string) Option {
	return func(s *Scanner) {
		if binary != "" {
			s.binary = binary
		}
	}
}

// WithFreshclamBinary sets the name or path of the freshclam executable. Default:
// "freshclam", looked up on PATH.
func WithFreshclamBinary(binary string) Option {
	return func(s *Scanner) {
		if binary != "" {
			s.freshclam = binary
		}
	}
}

// WithCacheDir sets the directory that holds the signature database. The directory
// belongs to this scanner: the database is in its directory "db", a refresh downloads
// into a staging directory beside that and removes staging directories it finds there.
// Default: the directory "clamav" in the system's temporary directory.
func WithCacheDir(dir string) Option {
	return func(s *Scanner) {
		if dir != "" {
			s.cacheDir = dir
		}
	}
}

// WithTempDir sets the directory scan targets are laid out in. Default: the system's.
func WithTempDir(dir string) Option {
	return func(s *Scanner) { s.tempDir = dir }
}

// WithDBMirror sets where the signature database is downloaded from: a host name, with
// a port if needed, or the http or https URL of a private mirror. Default: the mirrors
// of the ClamAV project.
func WithDBMirror(mirror string) Option {
	return func(s *Scanner) { s.mirror = mirror }
}

// WithTimeout bounds the one run of clamscan of a scan. Default: 30 minutes.
func WithTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.timeout = timeout
		}
	}
}

// WithDBRefreshInterval sets how often [Scanner.Run] looks for newer signatures.
// Default: 6 hours.
func WithDBRefreshInterval(interval time.Duration) Option {
	return func(s *Scanner) {
		if interval > 0 {
			s.refreshInterval = interval
		}
	}
}

// WithDBDownloadTimeout bounds one run of freshclam. Default: 30 minutes.
func WithDBDownloadTimeout(timeout time.Duration) Option {
	return func(s *Scanner) {
		if timeout > 0 {
			s.downloadTimeout = timeout
		}
	}
}

// WithDBMaxAge sets the age of the signatures, counted from when the newest of them
// were published, beyond which the scanner is not ready. Default: 7 days.
func WithDBMaxAge(age time.Duration) Option {
	return func(s *Scanner) {
		if age > 0 {
			s.maxAge = age
		}
	}
}

// WithLimits sets the limits of a scan. A limit of zero keeps its value.
func WithLimits(limits Limits) Option {
	return func(s *Scanner) {
		s.limits.MaxFileSize = cmp.Or(limits.MaxFileSize, s.limits.MaxFileSize)
		s.limits.MaxScanSize = cmp.Or(limits.MaxScanSize, s.limits.MaxScanSize)
		s.limits.MaxRecursion = cmp.Or(limits.MaxRecursion, s.limits.MaxRecursion)
		s.limits.MaxFiles = cmp.Or(limits.MaxFiles, s.limits.MaxFiles)
		s.limits.MaxFileScanTime = cmp.Or(limits.MaxFileScanTime, s.limits.MaxFileScanTime)
	}
}

// WithConfig applies a ClamAV scanner configuration: executables, cache directory,
// mirror, timeouts, refresh interval, maximum age and limits. Settings the
// configuration leaves open keep their value.
func WithConfig(cfg *clamavv1alpha1.Config) Option {
	return func(s *Scanner) {
		if cfg == nil {
			return
		}
		WithBinary(cfg.Binary)(s)
		WithFreshclamBinary(cfg.FreshclamBinary)(s)
		WithCacheDir(cfg.CacheDir)(s)
		if cfg.DBMirror != "" {
			s.mirror = cfg.DBMirror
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
		limits := Limits{
			MaxFileSize:  cfg.MaxFileSize,
			MaxScanSize:  cfg.MaxScanSize,
			MaxRecursion: cfg.MaxRecursion,
			MaxFiles:     cfg.MaxFiles,
		}
		if cfg.MaxFileScanTime != nil {
			limits.MaxFileScanTime = time.Duration(*cfg.MaxFileScanTime)
		}
		WithLimits(limits)(s)
	}
}

// New returns a scanner. It is not ready before its database is loaded: see
// [Scanner.RefreshDB], [Scanner.LoadDB] and [Scanner.Run].
func New(opts ...Option) *Scanner {
	s := &Scanner{
		binary:          clamavv1alpha1.DefaultBinary,
		freshclam:       clamavv1alpha1.DefaultFreshclamBinary,
		timeout:         clamavv1alpha1.DefaultScanTimeout,
		refreshInterval: clamavv1alpha1.DefaultDBRefreshInterval,
		downloadTimeout: clamavv1alpha1.DefaultDBDownloadTimeout,
		maxAge:          clamavv1alpha1.DefaultDBMaxAge,
		limits: Limits{
			MaxFileSize:     clamavv1alpha1.DefaultMaxFileSize,
			MaxScanSize:     clamavv1alpha1.DefaultMaxScanSize,
			MaxRecursion:    clamavv1alpha1.DefaultMaxRecursion,
			MaxFiles:        clamavv1alpha1.DefaultMaxFiles,
			MaxFileScanTime: clamavv1alpha1.DefaultMaxFileScanTime,
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	// Resolved once: every path clamscan and freshclam are given is absolute, as
	// freshclam demands and as the report of clamscan is read.
	tempDir, err := filepath.Abs(cmp.Or(s.tempDir, os.TempDir()))
	if err != nil {
		s.dirErr = fmt.Errorf("clamav: temporary directory %q cannot be made absolute: %w", s.tempDir, err)
		return s
	}
	s.tempDir = tempDir
	cacheDir, err := filepath.Abs(cmp.Or(s.cacheDir, filepath.Join(os.TempDir(), Name)))
	if err != nil {
		s.dirErr = fmt.Errorf("clamav: cache directory %q cannot be made absolute: %w", s.cacheDir, err)
		return s
	}
	s.cacheDir = cacheDir
	return s
}

// Capabilities returns what the scanner scans. It fails with an error matching
// [ErrNotReady] without a signature database and with one that is older than the
// maximum age. It runs no command: it answers from what the last look at the database
// found, and from the clock.
//
// The capabilities carry no database time: newer signatures are no reason to scan
// everything again, see the package documentation. Any type of resource is scanned.
func (s *Scanner) Capabilities(context.Context) (scan.Capabilities, error) {
	current, err := s.ready()
	if err != nil {
		return scan.Capabilities{}, err
	}
	return scan.Capabilities{
		Name:         Name,
		Version:      current.version,
		FindingTypes: []scan.FindingType{FindingTypeMalware},
		TargetKinds:  []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
	}, nil
}

// Scan scans the files of the target with one run of clamscan and returns one result
// per image of an OCI layout (attestation manifests are none), and one result for an
// archive and for a file. The platform and the manifest digest of a result come from
// the target, not from ClamAV. No result has an SBOM.
//
// The error matches [scan.ErrUnsupported] for an sbom target and for a target kind that
// does not exist, and [ErrNotReady] without a usable database. A clamscan that fails,
// exceeds the timeout of [WithTimeout] or leaves a report that does not account for
// every file fails the scan with a [*scan.ToolError]; there are no partial reports.
func (s *Scanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	first, err := s.ready()
	if err != nil {
		return nil, err
	}
	started := time.Now()

	switch req.Target.Kind {
	case scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile:
	default:
		return nil, fmt.Errorf("%w: clamav scans content, not %q targets", scan.ErrUnsupported, req.Target.Kind)
	}
	if s.dirErr != nil {
		return nil, s.dirErr
	}
	units, cleanup, err := clitool.Units(ctx, req.Target, s.tempDir)
	defer cleanup()
	if err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}
	work, err := os.MkdirTemp(s.tempDir, "clamav-scan-")
	if err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}
	defer func() { _ = os.RemoveAll(work) }()

	laid, err := layOut(ctx, units, work, !first.rar)
	if err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}

	s.files.RLock()
	defer s.files.RUnlock()
	// The database may have been replaced while the target was laid out.
	current, err := s.ready()
	if err != nil {
		return nil, err
	}

	outcome, err := s.scanRoots(ctx, laid.roots, work)
	if err != nil {
		return nil, err
	}
	results, err := laid.results(outcome)
	if err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}

	return &scan.Report{
		Target:         req.Target.Kind,
		Results:        results,
		ScannerVersion: current.version,
		DBUpdatedAt:    current.published,
		Details: map[string]string{
			DetailFilesScanned:     strconv.FormatInt(laid.files-outcome.notScanned, 10),
			DetailBytesScanned:     strconv.FormatInt(laid.bytes-outcome.notScannedBytes, 10),
			DetailFilesNotScanned:  strconv.FormatInt(outcome.notScanned, 10),
			DetailRARNotUnpacked:   strconv.FormatInt(outcome.notUnpacked, 10),
			DetailInfectedFiles:    strconv.FormatInt(outcome.infected, 10),
			DetailSignatureVersion: strconv.Itoa(current.signatures),
			DetailSignatureTime:    current.published.UTC().Format(time.RFC3339),
			DetailSignatures:       strconv.FormatInt(outcome.summary.signatures, 10),
		},
		StartedAt:  started,
		FinishedAt: time.Now(),
	}, nil
}

// scanRoots runs clamscan on the roots, in a span, and returns what it found.
func (s *Scanner) scanRoots(ctx context.Context, roots []*root, work string) (_ *outcome, err error) {
	var files int64
	for _, r := range roots {
		files += r.files
	}
	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanScan)
	span.SetAttributes(attribute.Int(attributeRoots, len(roots)), attribute.Int64(attributeFiles, files))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	return s.clamscan(ctx, roots, work)
}
