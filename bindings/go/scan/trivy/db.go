package trivy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

const (
	// versionTimeout bounds "trivy --version", which reads two small files.
	versionTimeout = 30 * time.Second
	// stagingPattern names the directories a refresh downloads into.
	stagingPattern = ".staging-"
	// firstRetry is the pause after the first failed refresh of [Scanner.Run]; it
	// doubles with every further failure up to the refresh interval.
	firstRetry = time.Minute
)

// database is one of the two databases of Trivy.
type database struct {
	// name is what messages call it.
	name string
	// dir is its directory below the cache directory.
	dir string
	// download is the flag of "trivy image" that downloads it and nothing else.
	download string
	// repositoryFlag is the flag that says where it is downloaded from.
	repositoryFlag string
}

var (
	vulnerabilityDB = database{name: "vulnerability database", dir: "db", download: "--download-db-only", repositoryFlag: "--db-repository"}
	javaDB          = database{name: "Java index database", dir: "java-db", download: "--download-java-db-only", repositoryFlag: "--java-db-repository"}
)

// databases is what trivy says about itself and the databases of a cache directory.
type databases struct {
	// version is the version of trivy.
	version string
	// updatedAt is when the vulnerability database was built.
	updatedAt time.Time
	// downloadedAt is when the older of the downloads happened that a refresh repeats.
	downloadedAt time.Time
	// missing is nil when the databases the scanner needs are there, else an error
	// matching ErrNotReady.
	missing error
}

// versionInfo is the output of "trivy --version --format json". A database that is not
// in the cache directory has no member.
type versionInfo struct {
	Version         string      `json:"Version"`
	VulnerabilityDB *dbMetadata `json:"VulnerabilityDB"`
	JavaDB          *dbMetadata `json:"JavaDB"`
}

// dbMetadata is the metadata.json Trivy keeps beside a database.
type dbMetadata struct {
	UpdatedAt    time.Time `json:"UpdatedAt"`
	DownloadedAt time.Time `json:"DownloadedAt"`
}

// ready returns what is known about the databases, or an error matching ErrNotReady.
//
// A database gets too old without anything happening to it, so its age is checked
// here.
func (s *Scanner) ready() (*databases, error) {
	current := s.databases.Load()
	switch {
	case current == nil:
		return nil, fmt.Errorf("%w: its databases have not been loaded yet", ErrNotReady)
	case current.missing != nil:
		return nil, current.missing
	}
	if age := time.Since(current.updatedAt); s.maxAge != noMaxAge && age > s.maxAge {
		return nil, fmt.Errorf("%w: the %s%s was built %s ago, the maximum age is %s",
			ErrNotReady, vulnerabilityDB.name, s.where(), age.Round(time.Minute), s.maxAge)
	}
	return current, nil
}

// LoadDB looks at the databases that are in the cache directory, without downloading
// anything: afterwards the scanner is ready when those it needs are there (both, or
// with [WithOptionalJavaDB] the vulnerability database) and the vulnerability database
// is not older than the maximum age. A scanner whose databases are provided by other
// means, or were downloaded by an earlier process, is made ready this way.
//
// The error matches [ErrNotReady] when a database is missing or too old, and
// [ErrNoExecutable] when trivy cannot be started.
func (s *Scanner) LoadDB(ctx context.Context) error {
	s.files.Lock()
	defer s.files.Unlock()
	return s.load(ctx)
}

// load asks trivy for its version and its databases and remembers the answer. The
// caller holds the files lock, so that what is remembered is what scans find.
func (s *Scanner) load(ctx context.Context) error {
	args := []string{"--version", "--format", "json"}
	if s.cacheDir != "" {
		args = append(args, "--cache-dir", s.cacheDir)
	}
	stdout, err := s.run(ctx, versionTimeout, args...)
	if err != nil {
		return fmt.Errorf("trivy --version: %w", err)
	}
	var info versionInfo
	if err := json.Unmarshal(stdout, &info); err != nil {
		return fmt.Errorf("trivy --version: unexpected output: %w", err)
	}

	current := &databases{version: info.Version}
	switch {
	case info.VulnerabilityDB == nil:
		current.missing = fmt.Errorf("%w: there is no %s%s", ErrNotReady, vulnerabilityDB.name, s.where())
	case info.JavaDB == nil && !s.optionalJavaDB:
		// Without it trivy fails on the first Java archive it meets.
		current.missing = fmt.Errorf("%w: there is no %s%s", ErrNotReady, javaDB.name, s.where())
	default:
		current.updatedAt = info.VulnerabilityDB.UpdatedAt
		current.downloadedAt = info.VulnerabilityDB.DownloadedAt
		// A Java index database the scanner does not refresh does not make a refresh due.
		if !s.optionalJavaDB && info.JavaDB.DownloadedAt.Before(current.downloadedAt) {
			current.downloadedAt = info.JavaDB.DownloadedAt
		}
	}
	s.databases.Store(current)
	_, err = s.ready()
	return err
}

func (s *Scanner) where() string {
	if s.cacheDir == "" {
		return " in the cache directory of trivy"
	}
	return " in " + s.cacheDir
}

// RefreshDB downloads the databases and makes the scanner use them: both, or with
// [WithOptionalJavaDB] the vulnerability database alone.
//
// With a cache directory ([WithCacheDir]) every call downloads: into a staging directory
// first, so that running scans keep their database, and a failed download leaves the
// databases in place untouched. The new databases are then moved into place while no
// scan runs; scans that start meanwhile wait for that moment. Asking Trivy to update
// the databases in place would do nothing until a day after the database was built.
//
// Without a cache directory it is that in-place update of Trivy's own cache.
//
// When a download fails, RefreshDB returns the error and the scanner keeps the state it
// had: ready with the databases it has, or not ready.
func (s *Scanner) RefreshDB(ctx context.Context) error {
	s.refreshing.Lock()
	defer s.refreshing.Unlock()

	if s.cacheDir == "" {
		return s.refreshInPlace(ctx)
	}

	if err := os.MkdirAll(s.cacheDir, 0o750); err != nil {
		return fmt.Errorf("trivy: cache directory: %w", err)
	}
	// What an interrupted refresh left behind is of no use.
	leftovers, err := filepath.Glob(filepath.Join(s.cacheDir, stagingPattern+"*"))
	if err != nil {
		return fmt.Errorf("trivy: cache directory: %w", err)
	}
	for _, leftover := range leftovers {
		if err := os.RemoveAll(leftover); err != nil {
			return fmt.Errorf("trivy: cache directory: %w", err)
		}
	}
	staging, err := os.MkdirTemp(s.cacheDir, stagingPattern)
	if err != nil {
		return fmt.Errorf("trivy: cache directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	// A database that was downloaded is used even when the other one failed: a scanner
	// starting up gets the one it has got.
	var (
		downloaded []database
		errs       []error
	)
	for _, db := range s.refreshed() {
		if err := s.download(ctx, db, staging); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := os.Stat(filepath.Join(staging, db.dir, "metadata.json")); err != nil {
			errs = append(errs, fmt.Errorf("trivy: the %s was not downloaded: %w", db.name, err))
			continue
		}
		downloaded = append(downloaded, db)
	}
	if len(downloaded) == 0 {
		return errors.Join(errs...)
	}

	s.files.Lock()
	defer s.files.Unlock()
	for _, db := range downloaded {
		if err := clitool.ReplaceDir(filepath.Join(staging, db.dir), filepath.Join(s.cacheDir, db.dir), filepath.Join(staging, db.dir+".old")); err != nil {
			errs = append(errs, fmt.Errorf("trivy: put the %s in place: %w", db.name, err))
		}
	}
	if err := s.load(ctx); err != nil && len(errs) == 0 {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// refreshInPlace lets Trivy update the databases of its own cache directory.
func (s *Scanner) refreshInPlace(ctx context.Context) error {
	s.files.Lock()
	defer s.files.Unlock()
	var errs []error
	for _, db := range s.refreshed() {
		errs = append(errs, s.download(ctx, db, ""))
	}
	if err := s.load(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// download runs the trivy command that downloads db into cacheDir.
func (s *Scanner) download(ctx context.Context, db database, cacheDir string) error {
	args := []string{"image", db.download, "--quiet"}
	args = append(args, commonArgs(s.downloadTimeout, cacheDir)...)
	if repository := s.repository(db); repository != "" {
		args = append(args, db.repositoryFlag, repository)
	}
	if _, err := s.run(ctx, s.downloadTimeout, args...); err != nil {
		return fmt.Errorf("trivy: download the %s: %w", db.name, err)
	}
	return nil
}

func (s *Scanner) repository(db database) string {
	if db == javaDB {
		return s.javaDBRepository
	}
	return s.dbRepository
}

// refreshed returns the databases a refresh downloads.
func (s *Scanner) refreshed() []database {
	if s.optionalJavaDB {
		return []database{vulnerabilityDB}
	}
	return []database{vulnerabilityDB, javaDB}
}

// RefreshDue reports whether it is time for [Scanner.RefreshDB]: a database the scanner
// needs is missing, the databases have not been looked at yet ([Scanner.LoadDB]), or
// the interval of [WithDBRefreshInterval] has passed since they were downloaded, or the
// vulnerability database is older than the maximum age.
//
// It is for callers that refresh on their own account instead of having [Scanner.Run]
// do it, and that do not want to download what is fresh: with a cache directory every
// RefreshDB downloads.
func (s *Scanner) RefreshDue() bool {
	current, err := s.ready()
	return err != nil || s.untilRefresh(current) <= 0
}

// untilRefresh returns how long the databases in place are still fresh, at least zero.
func (s *Scanner) untilRefresh(current *databases) time.Duration {
	return max(0, s.refreshInterval-time.Since(current.downloadedAt))
}

// Run keeps the databases fresh until ctx is done, and returns nil then.
//
// It first looks at the databases that are in the cache directory, so that a scanner
// started on databases a previous process downloaded is ready at once. It downloads them
// when one is missing, and otherwise when the interval of [WithDBRefreshInterval] has
// passed since they were downloaded, and from then on at that interval. A refresh that
// fails is logged and tried again, after a minute at first and after twice as long each
// further time, up to the interval; the scanner keeps scanning with the databases it
// has.
//
// The only error is a trivy executable that cannot be started: that does not get better
// by itself.
func (s *Scanner) Run(ctx context.Context) error {
	wait := time.Duration(0)
	switch err := s.LoadDB(ctx); {
	case err == nil:
		wait = s.untilRefresh(s.databases.Load())
		slog.InfoContext(ctx, "trivy databases found", "cache_dir", s.cacheDir, "next_refresh_in", wait.String())
	case errors.Is(err, ErrNoExecutable):
		return err
	case ctx.Err() != nil:
		return nil
	case !errors.Is(err, ErrNotReady):
		slog.WarnContext(ctx, "trivy databases could not be examined", "cache_dir", s.cacheDir, "error", err)
	}

	retry := min(firstRetry, s.refreshInterval)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		started := time.Now()
		err := s.RefreshDB(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrNoExecutable):
			return err
		case err != nil:
			slog.ErrorContext(ctx, "trivy database refresh failed", "error", err, "retry_in", retry.String())
			timer.Reset(retry)
			retry = min(2*retry, s.refreshInterval)
			continue
		}
		current := s.databases.Load()
		slog.InfoContext(ctx, "trivy databases refreshed", "db_updated_at", current.updatedAt.Format(time.RFC3339),
			"took", time.Since(started).Round(time.Millisecond).String())
		retry = min(firstRetry, s.refreshInterval)
		timer.Reset(s.refreshInterval)
	}
}
