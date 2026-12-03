package clamav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	clamavv1alpha1 "ocm.software/open-component-model/bindings/go/scan/clamav/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

const (
	// examineTimeout bounds the runs of clamscan that look at a database: one that
	// prints its version, and one that loads it.
	examineTimeout = 10 * time.Minute
	// databaseDir is the directory of the database below the cache directory.
	databaseDir = "db"
	// stagingPattern names the directories a refresh downloads into.
	stagingPattern = ".staging-"
	// clientState is the file in which freshclam keeps what the mirrors know it by. It
	// is part of the database directory and no part of the database.
	clientState = "freshclam.dat"
	// firstRetry is the pause after the first failed refresh of [Scanner.Run]; it
	// doubles with every further failure up to the refresh interval.
	firstRetry = time.Minute
	// versionPrefix starts the line "clamscan --version" prints.
	versionPrefix = "ClamAV "
	// signatureTimeLayout is how that line gives the time of the signatures.
	signatureTimeLayout = "Mon Jan _2 15:04:05 2006"
)

// database is what clamscan says about itself and the database of a directory.
type database struct {
	// version is the version of ClamAV.
	version string
	// signatures is the version of the daily signatures.
	signatures int
	// published is when the daily signatures were published.
	published time.Time
	// rar is whether ClamAV unpacks RAR archives: it has loaded its module for them.
	rar bool
	// missing is nil when there is a database ClamAV loads, else an error matching
	// ErrNotReady.
	missing error
}

// dbDir returns the directory of the database in place.
func (s *Scanner) dbDir() string {
	return filepath.Join(s.cacheDir, databaseDir)
}

// ready returns what is known about the database, or an error matching ErrNotReady.
//
// Signatures get too old without anything happening to them, so their age is checked
// here.
func (s *Scanner) ready() (*database, error) {
	current := s.database.Load()
	switch {
	case current == nil:
		return nil, fmt.Errorf("%w: its signature database has not been loaded yet", ErrNotReady)
	case current.missing != nil:
		return nil, current.missing
	}
	if age := time.Since(current.published); age > s.maxAge {
		return nil, fmt.Errorf("%w: the signatures in %s were published %s ago, the maximum age is %s",
			ErrNotReady, s.dbDir(), age.Round(time.Minute), s.maxAge)
	}
	return current, nil
}

// LoadDB looks at the database that is in the cache directory, without downloading
// anything: afterwards the scanner is ready when there is one ClamAV loads. A scanner
// whose database is provided by other means, or was downloaded by an earlier process,
// is made ready this way.
//
// The error matches [ErrNotReady] when the database is missing, cannot be loaded or is
// older than the maximum age, and [ErrNoExecutable] when clamscan cannot be started.
func (s *Scanner) LoadDB(ctx context.Context) error {
	if s.dirErr != nil {
		return s.dirErr
	}
	s.files.Lock()
	defer s.files.Unlock()
	current, err := s.examine(ctx, s.dbDir())
	if err != nil {
		return err
	}
	s.database.Store(current)
	if current.missing != nil {
		return current.missing
	}
	_, err = s.ready()
	return err
}

// examine asks clamscan for its version and for the signatures in dir, and has it load
// them. The result says whether there is a database ClamAV loads; the error is for a
// clamscan that could not be asked.
func (s *Scanner) examine(ctx context.Context, dir string) (*database, error) {
	stdout, err := s.run(ctx, examineTimeout, s.binary, "--version", "--database="+dir)
	if err != nil {
		return nil, fmt.Errorf("clamav: clamscan --version: %w", err)
	}
	current, err := parseVersion(string(stdout))
	if err != nil {
		return nil, fmt.Errorf("clamav: clamscan --version: %w", err)
	}
	if current.published.IsZero() {
		current.missing = fmt.Errorf("%w: no signature database in %s", ErrNotReady, dir)
		return current, nil
	}

	// The version line is read from the head of one database file. Whether ClamAV loads
	// the database is known once it has: it scans a file made for that.
	probe, err := os.CreateTemp(s.tempDir, "clamav-probe-")
	if err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}
	defer func() { _ = os.Remove(probe.Name()) }()
	_, err = probe.WriteString("probe\n")
	if err = errors.Join(err, probe.Close()); err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}
	_, err = s.run(ctx, examineTimeout, s.binary, "--database="+dir, "--no-summary", probe.Name())
	switch {
	case err == nil:
	case errors.Is(err, ErrNoExecutable), ctx.Err() != nil:
		return nil, fmt.Errorf("clamav: load the signature database: %w", err)
	default:
		current.missing = fmt.Errorf("%w: the signature database in %s cannot be loaded: %w", ErrNotReady, dir, err)
		return current, nil
	}
	if current.rar, err = s.unpacksRAR(ctx, probe.Name()); err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}
	return current, nil
}

// rarLoaded is in what clamscan writes about itself when it has loaded the module that
// unpacks RAR archives.
const rarLoaded = "unrar support loaded"

// unpacksRAR reports whether clamscan unpacks RAR archives. It does when it finds its
// module for them, libclamunrar, and says so only among its debug messages, on its
// error output. Those are read from a run that fails right away: one without a
// database. Without the sentence that the module was loaded, RAR archives count as not
// unpacked.
func (s *Scanner) unpacksRAR(ctx context.Context, probe string) (bool, error) {
	empty, err := os.MkdirTemp(s.tempDir, "clamav-no-database-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(empty) }()
	_, err = s.run(ctx, examineTimeout, s.binary, "--debug", "--database="+empty, "--no-summary", probe)
	var failed *scan.ToolError
	switch {
	case errors.Is(err, ErrNoExecutable), ctx.Err() != nil:
		return false, err
	case errors.As(err, &failed):
		return strings.Contains(failed.Stderr, rarLoaded), nil
	default:
		return false, nil
	}
}

// parseVersion reads the line "clamscan --version" prints: "ClamAV <version>" without a
// database, "ClamAV <version>/<daily version>/<time of the daily signatures>" with one.
// The time is in the time zone of clamscan, which is run in UTC.
func parseVersion(output string) (*database, error) {
	line := strings.TrimSpace(output)
	rest, ok := strings.CutPrefix(line, versionPrefix)
	if !ok || rest == "" {
		return nil, fmt.Errorf("unexpected output %q", line)
	}
	parts := strings.SplitN(rest, "/", 3)
	current := &database{version: parts[0]}
	if len(parts) == 1 {
		return current, nil
	}
	if len(parts) != 3 {
		return nil, fmt.Errorf("unexpected output %q", line)
	}
	signatures, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("unexpected output %q: %w", line, err)
	}
	published, err := time.ParseInLocation(signatureTimeLayout, parts[2], time.UTC)
	if err != nil {
		return nil, fmt.Errorf("unexpected output %q: %w", line, err)
	}
	current.signatures, current.published = signatures, published
	return current, nil
}

// RefreshDB makes the scanner use the newest signatures there are.
//
// freshclam works on a staging directory beside the database in place, which starts as
// a copy of it: so freshclam downloads only what has changed, running scans keep their
// database, and a failed download leaves the one in place untouched. What freshclam
// leaves in the staging directory is loaded by clamscan once, to be sure that it can
// be. Only when it differs from the database in place is it moved there, while no scan
// runs; scans that start meanwhile wait for that moment.
//
// When the refresh fails, RefreshDB returns the error and the scanner keeps the state
// it had: ready with the database it has, or not ready.
func (s *Scanner) RefreshDB(ctx context.Context) error {
	if s.dirErr != nil {
		return s.dirErr
	}
	s.refreshing.Lock()
	defer s.refreshing.Unlock()

	if err := os.MkdirAll(s.cacheDir, 0o750); err != nil {
		return fmt.Errorf("clamav: cache directory: %w", err)
	}
	// What an interrupted refresh left behind is of no use.
	leftovers, err := filepath.Glob(filepath.Join(s.cacheDir, stagingPattern+"*"))
	if err != nil {
		return fmt.Errorf("clamav: cache directory: %w", err)
	}
	for _, leftover := range leftovers {
		if err := os.RemoveAll(leftover); err != nil {
			return fmt.Errorf("clamav: cache directory: %w", err)
		}
	}

	staging, err := os.MkdirTemp(s.cacheDir, stagingPattern)
	if err != nil {
		return fmt.Errorf("clamav: cache directory: %w", err)
	}
	// Both names match the staging pattern, so that a later refresh removes what this
	// one could not.
	config, aside := staging+".conf", staging+".old"
	defer func() {
		_ = os.RemoveAll(staging)
		_ = os.RemoveAll(aside)
		_ = os.Remove(config)
	}()

	live := s.dbDir()
	if err := copyFiles(ctx, live, staging); err != nil {
		return fmt.Errorf("clamav: copy the signature database: %w", err)
	}
	if err := os.WriteFile(config, []byte(s.freshclamConfig(staging)), 0o600); err != nil {
		return fmt.Errorf("clamav: cache directory: %w", err)
	}
	if _, err := s.run(ctx, s.downloadTimeout, s.freshclam, "--config-file="+config, "--datadir="+staging); err != nil {
		return fmt.Errorf("clamav: download the signature database: %w", err)
	}

	same, err := sameFiles(staging, live)
	if err != nil {
		return fmt.Errorf("clamav: cache directory: %w", err)
	}
	if same {
		// Nothing new. A database in place that has not been looked at yet is looked at
		// now.
		if current := s.database.Load(); current != nil && current.missing == nil {
			return nil
		}
		return s.LoadDB(ctx)
	}

	next, err := s.examine(ctx, staging)
	if err != nil {
		return err
	}
	if next.missing != nil {
		return fmt.Errorf("clamav: freshclam left no usable signature database: %w", next.missing)
	}

	s.files.Lock()
	defer s.files.Unlock()
	if err := clitool.ReplaceDir(staging, live, aside); err != nil {
		return fmt.Errorf("clamav: put the signature database in place: %w", err)
	}
	s.database.Store(next)
	return nil
}

// freshclamConfig returns the configuration file of the freshclam that downloads into
// dir. freshclam takes the mirror from a configuration file only.
//
// A configured mirror is a private one: freshclam asks it for the database files
// themselves, and does not ask the name service of the ClamAV project which versions
// are current.
func (s *Scanner) freshclamConfig(dir string) string {
	var config strings.Builder
	config.WriteString("DatabaseDirectory " + dir + "\n")
	if s.mirror == "" {
		config.WriteString("DatabaseMirror " + clamavv1alpha1.DefaultDBMirror + "\n")
	} else {
		config.WriteString("DatabaseMirror " + s.mirror + "\n")
		config.WriteString("PrivateMirror " + s.mirror + "\n")
	}
	return config.String()
}

// copyFiles copies the regular files of the directory from into the directory to. A
// directory from that does not exist has none.
func copyFiles(ctx context.Context, from, to string) error {
	entries, err := os.ReadDir(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyFile(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string) (err error) {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, source.Close()) }()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, target.Close()) }()
	_, err = io.Copy(target, source)
	return err
}

// sameFiles reports whether two database directories hold the same database: regular
// files of the same names and contents. What freshclam notes for itself does not count.
func sameFiles(a, b string) (bool, error) {
	left, err := databaseFiles(a)
	if err != nil {
		return false, err
	}
	right, err := databaseFiles(b)
	if err != nil {
		return false, err
	}
	return maps.Equal(left, right), nil
}

// databaseFiles returns the digests of the database files in dir by name; none for a
// directory that does not exist.
func databaseFiles(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || entry.Name() == clientState {
			continue
		}
		digest, _, err := measure(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = digest
	}
	return files, nil
}

// Run keeps the signatures fresh until ctx is done, and returns nil then.
//
// It first looks at the database that is in the cache directory, so that a scanner
// started on a database a previous process downloaded is ready at once. It then looks
// for newer signatures right away, and from then on at the interval of
// [WithDBRefreshInterval]. A refresh that fails is logged and tried again, after a
// minute at first and after twice as long each further time, up to the interval; the
// scanner keeps scanning with the signatures it has until they reach the maximum age.
//
// The only error is an executable that cannot be started: that does not get better by
// itself.
func (s *Scanner) Run(ctx context.Context) error {
	switch err := s.LoadDB(ctx); {
	case err == nil:
		slog.InfoContext(ctx, "clamav signature database found", "cache_dir", s.cacheDir,
			"signature_time", s.database.Load().published.Format(time.RFC3339))
	case errors.Is(err, ErrNoExecutable):
		return err
	case ctx.Err() != nil:
		return nil
	case !errors.Is(err, ErrNotReady):
		slog.WarnContext(ctx, "clamav signature database could not be examined", "cache_dir", s.cacheDir, "error", err)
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
			slog.ErrorContext(ctx, "clamav signature database refresh failed", "error", err, "retry_in", retry.String())
			timer.Reset(retry)
			retry = min(2*retry, s.refreshInterval)
			continue
		}
		current := s.database.Load()
		slog.InfoContext(ctx, "clamav signatures are the newest", "signature_version", current.signatures,
			"signature_time", current.published.Format(time.RFC3339), "took", time.Since(started).Round(time.Millisecond).String())
		retry = min(firstRetry, s.refreshInterval)
		timer.Reset(s.refreshInterval)
	}
}
