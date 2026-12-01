package grype

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

const (
	// statusTimeout bounds "grype version" and "grype db status", which read the
	// database file to check it against its recorded hash.
	statusTimeout = 5 * time.Minute
	// checkTimeout bounds "grype db check", which downloads the listing of the
	// databases that can be downloaded.
	checkTimeout = 2 * time.Minute
	// importTime is what a "grype db update" is given on top of the download timeout:
	// Grype unpacks the database it has downloaded and builds its indexes.
	importTime = 30 * time.Minute
	// stagingPattern names the directories a refresh downloads into.
	stagingPattern = ".staging-"
	// firstRetry is the pause after the first failed refresh of [Scanner.Run]; it
	// doubles with every further failure up to the refresh interval.
	firstRetry = time.Minute
	// exitUpdateAvailable is the exit status with which "grype db check" says that
	// there is a newer database to download.
	exitUpdateAvailable = 100
)

// database is what grype says about itself and the database of a cache directory.
type database struct {
	// version is the version of grype.
	version string
	// built is when the database was built.
	built time.Time
	// checkedAt is when it was last made sure that the database is the newest there is,
	// as far as files tell; zero when they do not.
	checkedAt time.Time
	// missing is nil when there is a database Grype accepts, else an error matching
	// ErrNotReady.
	missing error
}

// versionInfo is the output of "grype version -o json".
type versionInfo struct {
	Version string `json:"version"`
}

// statusInfo is the output of "grype db status -o json" for a database Grype accepts.
type statusInfo struct {
	Built time.Time `json:"built"`
	Path  string    `json:"path"`
	Valid bool      `json:"valid"`
}

const (
	// updateCheckFile is the file beside its database in which Grype notes when
	// "grype db update" last looked for a newer one, as an RFC 3339 time. Verified with
	// Grype v0.122.1; "grype db check" does not write it.
	updateCheckFile = "last_update_check"
	// checkedFile is the file in the cache directory of the scanner in which it notes,
	// in the same form, when "grype db check" last found nothing newer.
	checkedFile = ".last-check"
)

// ready returns what is known about the database, or an error matching ErrNotReady.
//
// A database gets too old without anything happening to it, so its age is checked
// here, against the limit Grype is run with.
func (s *Scanner) ready() (*database, error) {
	current := s.database.Load()
	switch {
	case current == nil:
		return nil, fmt.Errorf("%w: its vulnerability database has not been loaded yet", ErrNotReady)
	case current.missing != nil:
		return nil, current.missing
	}
	if age := time.Since(current.built); age > s.maxAge {
		return nil, fmt.Errorf("%w: the vulnerability database%s was built %s ago, the maximum age is %s",
			ErrNotReady, s.where(), age.Round(time.Minute), s.maxAge)
	}
	return current, nil
}

// LoadDB looks at the database that is in the cache directory, without downloading
// anything: afterwards the scanner is ready when there is one Grype accepts. A scanner
// whose database is provided by other means, or was downloaded by an earlier process,
// is made ready this way.
//
// The error matches [ErrNotReady] when the database is missing, damaged or older than
// the maximum age, and [ErrNoExecutable] when grype cannot be started.
func (s *Scanner) LoadDB(ctx context.Context) error {
	s.files.Lock()
	defer s.files.Unlock()
	return s.load(ctx)
}

// load asks grype for its version and its database and remembers the answer. The caller
// holds the files lock, so that what is remembered is what scans find.
func (s *Scanner) load(ctx context.Context) error {
	stdout, err := s.run(ctx, statusTimeout, s.cacheDir, "version", "-o", "json")
	if err != nil {
		return fmt.Errorf("grype version: %w", err)
	}
	var version versionInfo
	if err := json.Unmarshal(stdout, &version); err != nil {
		return fmt.Errorf("grype version: unexpected output: %w", err)
	}

	current := &database{version: version.Version}
	stdout, err = s.run(ctx, statusTimeout, s.cacheDir, "db", "status", "-o", "json")
	var failed *scan.ToolError
	switch {
	case errors.As(err, &failed) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled):
		// Grype exits with an error for a database it does not accept, and says why:
		// there is none, it is damaged, or it is too old.
		current.missing = fmt.Errorf("%w: no usable vulnerability database%s: %w", ErrNotReady, s.where(), err)
	case err != nil:
		return fmt.Errorf("grype db status: %w", err)
	default:
		var status statusInfo
		if err := json.Unmarshal(stdout, &status); err != nil {
			return fmt.Errorf("grype db status: unexpected output: %w", err)
		}
		if !status.Valid || status.Built.IsZero() {
			return fmt.Errorf("grype db status: unexpected output: %s", stdout)
		}
		current.built = status.Built
		current.checkedAt = s.recordedCheck(status.Path)
	}
	s.database.Store(current)
	return current.missing
}

func (s *Scanner) where() string {
	if s.cacheDir == "" {
		return " in the cache directory of grype"
	}
	return " in " + s.cacheDir
}

// RefreshDB makes the scanner use the newest database there is.
//
// With a cache directory ([WithCacheDir]) it first asks Grype whether there is a newer
// database than the one in place, and downloads nothing when there is none. A newer
// database is downloaded into a staging directory, so that running scans keep their
// database and a failed download leaves the one in place untouched. It is then moved
// into place while no scan runs; scans that start meanwhile wait for that moment.
//
// Without a cache directory it is Grype's own update of its own cache, during which no
// scan runs.
//
// When the refresh fails, RefreshDB returns the error and the scanner keeps the state
// it had: ready with the database it has, or not ready.
func (s *Scanner) RefreshDB(ctx context.Context) error {
	s.refreshing.Lock()
	defer s.refreshing.Unlock()

	if s.cacheDir == "" {
		return s.refreshInPlace(ctx)
	}

	if err := os.MkdirAll(s.cacheDir, 0o750); err != nil {
		return fmt.Errorf("grype: cache directory: %w", err)
	}
	// What an interrupted refresh left behind is of no use.
	leftovers, err := filepath.Glob(filepath.Join(s.cacheDir, stagingPattern+"*"))
	if err != nil {
		return fmt.Errorf("grype: cache directory: %w", err)
	}
	for _, leftover := range leftovers {
		if err := os.RemoveAll(leftover); err != nil {
			return fmt.Errorf("grype: cache directory: %w", err)
		}
	}

	available, err := s.updateAvailable(ctx)
	if err != nil {
		return err
	}
	if !available {
		s.noteChecked(ctx)
		if current := s.database.Load(); current != nil && current.missing == nil {
			return nil
		}
		// The newest database is in place and has not been looked at yet.
		return s.LoadDB(ctx)
	}

	staging, err := os.MkdirTemp(s.cacheDir, stagingPattern)
	if err != nil {
		return fmt.Errorf("grype: cache directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	// A staging directory has no database: Grype downloads the newest one into it.
	if _, err := s.run(ctx, s.downloadTimeout+importTime, staging, "db", "update"); err != nil {
		return fmt.Errorf("grype: download the vulnerability database: %w", err)
	}
	// Grype keeps the database in a directory named after its schema.
	downloaded, err := os.ReadDir(staging)
	if err != nil {
		return fmt.Errorf("grype: the vulnerability database was not downloaded: %w", err)
	}
	if len(downloaded) == 0 {
		return errors.New("grype: the vulnerability database was not downloaded: grype db update left nothing behind")
	}

	s.files.Lock()
	defer s.files.Unlock()
	var errs []error
	for _, entry := range downloaded {
		name := entry.Name()
		if err := clitool.ReplaceDir(filepath.Join(staging, name), filepath.Join(s.cacheDir, name), filepath.Join(staging, name+".old")); err != nil {
			errs = append(errs, fmt.Errorf("grype: put the vulnerability database in place: %w", err))
		}
	}
	if err := s.load(ctx); err != nil && len(errs) == 0 {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		s.checked.Store(time.Now().UnixNano())
	}
	return errors.Join(errs...)
}

// updateAvailable asks Grype whether there is a newer database to download than the one
// in the cache directory. Without one in the cache directory there always is.
func (s *Scanner) updateAvailable(ctx context.Context) (bool, error) {
	_, err := s.run(ctx, checkTimeout, s.cacheDir, "db", "check")
	if err == nil {
		return false, nil
	}
	if exited := new(exec.ExitError); errors.As(err, &exited) && exited.ExitCode() == exitUpdateAvailable {
		return true, nil
	}
	return false, fmt.Errorf("grype: look for a newer vulnerability database: %w", err)
}

// refreshInPlace lets Grype update the database of its own cache directory.
func (s *Scanner) refreshInPlace(ctx context.Context) error {
	s.files.Lock()
	defer s.files.Unlock()
	var errs []error
	if _, err := s.run(ctx, s.downloadTimeout+importTime, "", "db", "update"); err != nil {
		errs = append(errs, fmt.Errorf("grype: update the vulnerability database: %w", err))
	}
	if err := s.load(ctx); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		s.checked.Store(time.Now().UnixNano())
	}
	return errors.Join(errs...)
}

// recordedCheck returns when it was last made sure that the database at dbPath is the
// newest, as files tell it: the note Grype leaves beside a database it updated, and the
// note of the scanner in its cache directory. The zero time when there is neither.
func (s *Scanner) recordedCheck(dbPath string) time.Time {
	var latest time.Time
	paths := make([]string, 0, 2)
	if dbPath != "" {
		paths = append(paths, filepath.Join(filepath.Dir(dbPath), updateCheckFile))
	}
	if s.cacheDir != "" {
		paths = append(paths, filepath.Join(s.cacheDir, checkedFile))
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if noted, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil && noted.After(latest) {
			latest = noted
		}
	}
	return latest
}

// noteChecked remembers that the database in the cache directory is the newest right
// now, in this process and in the cache directory for the next one.
func (s *Scanner) noteChecked(ctx context.Context) {
	now := time.Now()
	s.checked.Store(now.UnixNano())
	if err := os.WriteFile(filepath.Join(s.cacheDir, checkedFile), []byte(now.UTC().Format(time.RFC3339)), 0o600); err != nil {
		// The next process looks for a newer database sooner than it had to.
		slog.WarnContext(ctx, "grype: the check for a newer database could not be noted", "cache_dir", s.cacheDir, "error", err)
	}
}

// RefreshDue reports whether it is time for [Scanner.RefreshDB]: the database is
// missing, too old or has not been looked at yet ([Scanner.LoadDB]), or the interval of
// [WithDBRefreshInterval] has passed since it was last made sure that the database is
// the newest there is. That was when this scanner last refreshed, or, as far as files
// tell, an earlier process did: Grype notes its own updates beside the database, the
// scanner notes its checks in its cache directory.
//
// It is for callers that refresh on their own account instead of having [Scanner.Run]
// do it, and that do not want to ask for a newer database with every start.
func (s *Scanner) RefreshDue() bool {
	current, err := s.ready()
	if err != nil {
		return true
	}
	checked := current.checkedAt
	if here := s.checked.Load(); here != 0 && time.Unix(0, here).After(checked) {
		checked = time.Unix(0, here)
	}
	return time.Since(checked) >= s.refreshInterval
}

// Run keeps the database fresh until ctx is done, and returns nil then.
//
// It first looks at the database that is in the cache directory, so that a scanner
// started on a database a previous process downloaded is ready at once. It then looks
// for a newer database right away, which costs one small request, and from then on at
// the interval of [WithDBRefreshInterval]. A refresh that fails is logged and tried
// again, after a minute at first and after twice as long each further time, up to the
// interval; the scanner keeps scanning with the database it has for as long as Grype
// accepts its age.
//
// The only error is a grype executable that cannot be started: that does not get better
// by itself.
func (s *Scanner) Run(ctx context.Context) error {
	switch err := s.LoadDB(ctx); {
	case err == nil:
		slog.InfoContext(ctx, "grype database found", "cache_dir", s.cacheDir,
			"db_updated_at", s.database.Load().built.Format(time.RFC3339))
	case errors.Is(err, ErrNoExecutable):
		return err
	case ctx.Err() != nil:
		return nil
	case !errors.Is(err, ErrNotReady):
		slog.WarnContext(ctx, "grype database could not be examined", "cache_dir", s.cacheDir, "error", err)
	}

	retry := min(firstRetry, s.refreshInterval)
	timer := time.NewTimer(0)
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
			slog.ErrorContext(ctx, "grype database refresh failed", "error", err, "retry_in", retry.String())
			timer.Reset(retry)
			retry = min(2*retry, s.refreshInterval)
			continue
		}
		slog.InfoContext(ctx, "grype database is the newest", "db_updated_at", s.database.Load().built.Format(time.RFC3339),
			"took", time.Since(started).Round(time.Millisecond).String())
		retry = min(firstRetry, s.refreshInterval)
		timer.Reset(s.refreshInterval)
	}
}
