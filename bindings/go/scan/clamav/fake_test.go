package clamav

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// The tests run fakes of clamscan and freshclam: the test binary itself, started with
// fakeMode set. It takes the arguments of the real tools and behaves as ClamAV 1.5.5
// was seen to behave, including what it does without a word when the driver forgets an
// argument: it does not descend into directories without --recursive, leaves out what
// lies deeper than --max-dir-recursion (15 by default, everything at 0), takes a file
// above --max-filesize for clean without --alert-exceeds-max, and reports one signature
// per file without --allmatch.
//
// Its "signatures" are in the files it scans, one line each:
//
//	MALWARE <signature>   the file has that signature
//	LIMIT <name>          unpacking the file exceeds the limit <name>
//	UNREADABLE            the file cannot be read
//
// A file that starts as a RAR archive does is unpacked only by a fake that has the
// module for it (fakeRAR): without it the fake takes the file for clean whatever its
// lines say, as the real tool does, and says which it is only among its debug messages.
//
// Its database is a directory with the files of a real one. The daily file holds the
// version and the time of the signatures.
const (
	// fakeMode makes the test binary act as clamscan or freshclam.
	fakeMode = "CLAMAV_TEST_FAKE"
	// fakeLog is the file the fake appends its runs to, one JSON object per line.
	fakeLog = "CLAMAV_TEST_FAKE_LOG"
	// fakeFail makes a run fail whose arguments contain this text.
	fakeFail = "CLAMAV_TEST_FAKE_FAIL"
	// fakeSleep makes a run whose arguments contain the text before the colon sleep for
	// the duration after it, for example "--log=:300ms".
	fakeSleep = "CLAMAV_TEST_FAKE_SLEEP"
	// fakePublished is the time of the signatures the fake freshclam can download
	// (RFC 3339). Default: an hour ago.
	fakePublished = "CLAMAV_TEST_FAKE_PUBLISHED"
	// fakeBroken makes the fake freshclam leave a database clamscan cannot load.
	fakeBroken = "CLAMAV_TEST_FAKE_BROKEN"
	// fakeReport is written by a scan instead of its own report; fakeExit is the exit
	// status of that scan.
	fakeReport = "CLAMAV_TEST_FAKE_REPORT"
	fakeExit   = "CLAMAV_TEST_FAKE_EXIT"
	// fakeRAR gives the fake clamscan the module that unpacks RAR archives.
	fakeRAR = "CLAMAV_TEST_FAKE_RAR"

	fakeVersion = "1.5.5"
	fakeDaily   = "daily.cvd"
	fakeMain    = "main.cvd"
	// fakeKnown is the number of signatures the fake says it loaded.
	fakeKnown = 3628218
)

// fakeExitError is how a fake tool ends: what it writes to its error output and the
// status it exits with.
type fakeExitError struct {
	message string
	status  int
}

func (f *fakeExitError) Error() string { return f.message }

func TestMain(m *testing.M) {
	if os.Getenv(fakeMode) == "" {
		os.Exit(m.Run())
	}
	err := fakeTool(os.Args[1:])
	var failure *fakeExitError
	switch {
	case err == nil:
		os.Exit(0)
	case errors.As(err, &failure):
		if failure.message != "" {
			_, _ = os.Stderr.WriteString(failure.message + "\n")
		}
		os.Exit(failure.status)
	default:
		_, _ = os.Stderr.WriteString("ERROR: " + err.Error() + "\n")
		os.Exit(2)
	}
}

// fakeRun is one run of a fake tool.
type fakeRun struct {
	// Tool is "clamscan" or "freshclam".
	Tool string   `json:"tool"`
	Args []string `json:"args"`
	// TZ is the time zone the run was given.
	TZ string `json:"tz"`
	// Config is the configuration file a freshclam was pointed at.
	Config string `json:"config,omitempty"`
}

// fakeFlags are the arguments of a run: options by name, and what is no option.
type fakeFlags struct {
	options map[string]string
	paths   []string
}

func parseFlags(args []string) fakeFlags {
	flags := fakeFlags{options: map[string]string{}}
	for _, arg := range args {
		if !strings.HasPrefix(arg, "--") {
			flags.paths = append(flags.paths, arg)
			continue
		}
		name, value, _ := strings.Cut(arg, "=")
		flags.options[name] = value
	}
	return flags
}

func (f fakeFlags) has(name string) bool {
	_, ok := f.options[name]
	return ok
}

func (f fakeFlags) number(name string, def int64) (int64, error) {
	value, ok := f.options[name]
	if !ok {
		return def, nil
	}
	return strconv.ParseInt(value, 10, 64)
}

func fakeTool(args []string) error {
	flags := parseFlags(args)
	run := fakeRun{Tool: "clamscan", Args: args, TZ: os.Getenv("TZ")}
	if flags.has("--config-file") {
		run.Tool = "freshclam"
		config, err := os.ReadFile(flags.options["--config-file"])
		if err != nil {
			return err
		}
		run.Config = string(config)
	}
	if path := os.Getenv(fakeLog); path != "" {
		entry, err := json.Marshal(run, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if _, err := file.Write(append(entry, '\n')); err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	line := strings.Join(args, " ")
	if text, pause, ok := strings.Cut(os.Getenv(fakeSleep), ":"); ok && strings.Contains(line, text) {
		duration, err := time.ParseDuration(pause)
		if err != nil {
			return err
		}
		time.Sleep(duration)
	}
	if text := os.Getenv(fakeFail); text != "" && strings.Contains(line, text) {
		return errors.New("fake failure of " + run.Tool)
	}

	switch {
	case run.Tool == "freshclam":
		return fakeFreshclam(flags, run.Config)
	case flags.has("--version"):
		return fakeVersionLine(flags.options["--database"])
	default:
		return fakeScan(flags)
	}
}

// fakeSignatures is what the daily file of a fake database says.
type fakeSignatures struct {
	version   int
	published time.Time
}

// fakeDailyVersion is the version of the daily signatures published at a time: one per
// second, so that newer signatures have a higher version.
func fakeDailyVersion(published time.Time) int {
	return int(published.Unix() % 100000000)
}

func readFakeDaily(dir string) (fakeSignatures, error) {
	info, err := os.Stat(filepath.Join(dir, fakeDaily))
	if err != nil {
		return fakeSignatures{}, err
	}
	// A real database is hundreds of megabytes: it is not read.
	if info.Size() > 64 {
		return fakeSignatures{}, fmt.Errorf("%s is no database of the fake clamscan", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, fakeDaily))
	if err != nil {
		return fakeSignatures{}, err
	}
	version, published, ok := strings.Cut(strings.TrimSpace(string(data)), " ")
	if !ok {
		return fakeSignatures{}, fmt.Errorf("%s is no database of the fake clamscan", dir)
	}
	var signatures fakeSignatures
	if signatures.version, err = strconv.Atoi(version); err != nil {
		return fakeSignatures{}, err
	}
	if signatures.published, err = time.Parse(time.RFC3339, published); err != nil {
		return fakeSignatures{}, err
	}
	return signatures, nil
}

// writeFakeDB writes a database into dir as the fake freshclam does: the signature
// files, the file that names the version of the daily signatures, and what freshclam
// notes for itself.
func writeFakeDB(dir string, published time.Time, broken bool) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	stale, err := filepath.Glob(filepath.Join(dir, "daily-*.cvd.sign"))
	if err != nil {
		return err
	}
	for _, path := range stale {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	version := fakeDailyVersion(published)
	content := "main\n"
	if broken {
		content = "broken\n"
	}
	files := map[string]string{
		fakeDaily: fmt.Sprintf("%d %s\n", version, published.UTC().Format(time.RFC3339)),
		fmt.Sprintf("daily-%d.cvd.sign", version): "signature\n",
		fakeMain: content,
	}
	if _, err := os.Stat(filepath.Join(dir, clientState)); errors.Is(err, os.ErrNotExist) {
		files[clientState] = "client\n"
	}
	for name, content := range files {
		// As freshclam: written beside its place, then moved there.
		temp := filepath.Join(dir, "tmp."+name)
		if err := os.WriteFile(temp, []byte(content), 0o600); err != nil {
			return err
		}
		if err := os.Rename(temp, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// fakeVersionLine prints what "clamscan --version --database=dir" prints. The time is in
// the time zone of the process, as the real tool's is: without TZ=UTC it is off.
func fakeVersionLine(dir string) error {
	signatures, err := readFakeDaily(dir)
	if errors.Is(err, fs.ErrNotExist) {
		_, err = fmt.Fprintf(os.Stdout, "ClamAV %s\n", fakeVersion)
		return err
	}
	if err != nil {
		return err
	}
	local := signatures.published.UTC()
	if os.Getenv("TZ") != "UTC" {
		local = local.Add(time.Hour)
	}
	_, err = fmt.Fprintf(os.Stdout, "ClamAV %s/%d/%s\n", fakeVersion, signatures.version, local.Format(signatureTimeLayout))
	return err
}

func fakePublishedAt() (time.Time, error) {
	if value := os.Getenv(fakePublished); value != "" {
		return time.Parse(time.RFC3339, value)
	}
	return time.Now().UTC().Add(-time.Hour).Truncate(time.Second), nil
}

// fakeFreshclam downloads the signatures of fakePublished into the directory of
// --datadir when it has older ones or none, as freshclam does.
func fakeFreshclam(flags fakeFlags, config string) error {
	dir := flags.options["--datadir"]
	switch {
	case !filepath.IsAbs(dir):
		return fmt.Errorf("--datadir %q is not an absolute path", dir)
	case !strings.Contains(config, "DatabaseDirectory "+dir+"\n"):
		return fmt.Errorf("the configuration does not name %s as DatabaseDirectory", dir)
	case !strings.Contains(config, "DatabaseMirror "):
		return errors.New("the configuration names no DatabaseMirror")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("can't change dir to %s", dir)
	}
	published, err := fakePublishedAt()
	if err != nil {
		return err
	}
	if installed, err := readFakeDaily(dir); err == nil && !installed.published.Before(published) {
		_, err = fmt.Fprintf(os.Stdout, "daily.cvd database is up-to-date (version: %d)\n", installed.version)
		return err
	}
	if err := writeFakeDB(dir, published, os.Getenv(fakeBroken) != ""); err != nil {
		return err
	}
	_, err = fmt.Fprintf(os.Stdout, "daily.cvd updated (version: %d)\n", fakeDailyVersion(published))
	return err
}

// fakeScan is a run of clamscan that scans.
func fakeScan(flags fakeFlags) error {
	if flags.has("--debug") {
		message := "LibClamAV debug: Cannot dlopen libclamunrar_iface: cannot open shared object file - unrar support unavailable\n"
		if os.Getenv(fakeRAR) != "" {
			message = "LibClamAV debug: unrar support loaded from /usr/lib/libclamunrar_iface.so.12.1.0\n"
		}
		_, _ = os.Stderr.WriteString("LibClamAV debug: searching for unrar, user-searchpath: /usr/lib\n" + message)
	}
	dir := flags.options["--database"]
	content, err := os.ReadFile(filepath.Join(dir, fakeMain))
	if _, dailyErr := readFakeDaily(dir); err != nil || dailyErr != nil || string(content) != "main\n" {
		return &fakeExitError{
			message: "LibClamAV Error: cli_loaddbdir: No supported database files found in " + dir + "\nERROR: Can't open file or directory",
			status:  exitErrors,
		}
	}
	if temp, ok := flags.options["--tempdir"]; ok {
		if info, err := os.Stat(temp); err != nil || !info.IsDir() {
			return fmt.Errorf("can't use the temporary directory %s", temp)
		}
	}

	scanner := fakeScanner{flags: flags}
	if scanner.maxFileSize, err = flags.number("--max-filesize", 100<<20); err != nil {
		return err
	}
	if scanner.maxDirRecursion, err = flags.number("--max-dir-recursion", 15); err != nil {
		return err
	}
	for _, name := range []string{"--max-scansize", "--max-recursion", "--max-files", "--max-scantime"} {
		if _, err := flags.number(name, 0); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, path := range flags.paths {
		if err := scanner.scan(path, 0); err != nil {
			return err
		}
	}

	report := strings.Join(scanner.lines, "")
	if !flags.has("--no-summary") {
		report += "\n" + summaryMarker + "\n" +
			fmt.Sprintf("Known viruses: %d\nEngine version: %s\nScanned directories: %d\nScanned files: %d\nInfected files: %d\n",
				fakeKnown, fakeVersion, scanner.directories, scanner.scanned, scanner.infected)
		if scanner.errors > 0 {
			report += fmt.Sprintf("Total errors: %d\n", scanner.errors)
		}
		report += "Data scanned: 0 B\nData read: 0 B (ratio 0.00:1)\nTime: 0.001 sec (0 m 0 s)\n"
	}
	status := 0
	switch {
	case scanner.infected > 0:
		status = exitInfected
	case scanner.errors > 0:
		status = exitErrors
	}
	if forged, ok := os.LookupEnv(fakeReport); ok && flags.has("--log") {
		report = forged
		if status, err = strconv.Atoi(os.Getenv(fakeExit)); err != nil {
			return err
		}
	}

	if _, err := os.Stdout.WriteString(report); err != nil {
		return err
	}
	if path, ok := flags.options["--log"]; ok {
		header := "\n-------------------------------------------------------------------------------\n\n"
		if err := os.WriteFile(path, []byte(header+report), 0o600); err != nil {
			return err
		}
	}
	if status != 0 {
		return &fakeExitError{status: status}
	}
	return nil
}

// fakeScanner walks what clamscan is pointed at and counts as clamscan counts.
type fakeScanner struct {
	flags                                  fakeFlags
	maxFileSize, maxDirRecursion           int64
	lines                                  []string
	directories, scanned, infected, errors int
}

func (s *fakeScanner) scan(path string, depth int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		_, _ = os.Stderr.WriteString(path + ": No such file or directory\n")
		s.errors++
		return nil
	}
	if info.IsDir() {
		if depth > 0 && s.flags.options["--recursive"] != "yes" {
			return nil
		}
		if depth > s.maxDirRecursion || s.maxDirRecursion == 0 {
			// The real tool leaves out what lies deeper, and says nothing.
			return nil
		}
		s.directories++
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := s.scan(filepath.Join(path, entry.Name()), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	all := !s.flags.has("--infected")
	alert := s.flags.options["--alert-exceeds-max"] == "yes"
	switch {
	case info.Size() == 0:
		if all {
			s.lines = append(s.lines, path+": Empty file\n")
		}
		return nil
	case s.maxFileSize > 0 && info.Size() > s.maxFileSize:
		if alert {
			s.lines = append(s.lines, path+": "+limitSignature+".MaxFileSize FOUND\n")
			s.errors++
			return nil
		}
		// Without the alert the real tool takes the file for clean.
		s.scanned++
		if all {
			s.lines = append(s.lines, path+": OK\n")
		}
		return nil
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.HasPrefix(string(content), rarMagic) && os.Getenv(fakeRAR) == "" {
		// Not unpacked, and not a word about it.
		content = nil
	}
	var verdicts []string
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSpace(line)
		if signature, ok := strings.CutPrefix(line, "MALWARE "); ok {
			// The real tool reports a signature more than once at times.
			verdicts = append(verdicts, signature, signature)
		}
		if limit, ok := strings.CutPrefix(line, "LIMIT "); ok && alert {
			verdicts = append(verdicts, limitSignature+"."+limit)
		}
		if line == "UNREADABLE" {
			_, _ = os.Stderr.WriteString(path + ": Permission denied\n")
			s.errors++
			return nil
		}
	}
	s.scanned++
	if len(verdicts) == 0 {
		if all {
			s.lines = append(s.lines, path+": OK\n")
		}
		return nil
	}
	s.infected++
	if s.flags.options["--allmatch"] != "yes" {
		verdicts = verdicts[:1]
	}
	for _, verdict := range verdicts {
		s.lines = append(s.lines, path+": "+verdict+" FOUND\n")
	}
	return nil
}

// fake is the fake ClamAV of one test.
type fake struct {
	t        *testing.T
	logPath  string
	cacheDir string
	tempDir  string
	// published is the time of the signatures seed put in place.
	published time.Time
}

// useFake makes the scanners of the test run the fake tools. The test cannot run in
// parallel with others: the fake is chosen through the environment.
func useFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{
		t:        t,
		logPath:  filepath.Join(t.TempDir(), "clamav.log"),
		cacheDir: filepath.Join(t.TempDir(), "cache"),
		tempDir:  t.TempDir(),
	}
	// Settings of the fake in the environment of the test run would reach it.
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); strings.HasPrefix(name, fakeMode) {
			t.Setenv(name, "")
			require.NoError(t, os.Unsetenv(name))
		}
	}
	t.Setenv(fakeMode, "1")
	t.Setenv(fakeLog, f.logPath)
	return f
}

// options are the options of a scanner that runs the fakes on the test's directories.
func (f *fake) options(more ...Option) []Option {
	return append([]Option{
		WithBinary(os.Args[0]), WithFreshclamBinary(os.Args[0]), WithCacheDir(f.cacheDir), WithTempDir(f.tempDir),
	}, more...)
}

// dbDir is the directory of the database in place.
func (f *fake) dbDir() string {
	return filepath.Join(f.cacheDir, databaseDir)
}

// seed puts a database into the cache directory, as an earlier download would have.
func (f *fake) seed(published time.Time) {
	f.t.Helper()
	require.NoError(f.t, writeFakeDB(f.dbDir(), published, false))
	f.published = published
}

// ready returns a scanner on a seeded database that is ready to scan.
func (f *fake) ready(more ...Option) *Scanner {
	f.t.Helper()
	f.seed(seededAt())
	scanner := New(f.options(more...)...)
	require.NoError(f.t, scanner.LoadDB(f.t.Context()))
	f.reset()
	return scanner
}

// seededAt is the time of seeded signatures: two hours ago, to the second.
func seededAt() time.Time {
	return time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
}

// runs returns every run of the fakes since the last reset.
func (f *fake) runs() []fakeRun {
	f.t.Helper()
	data, err := os.ReadFile(f.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(f.t, err)
	var runs []fakeRun
	for line := range strings.Lines(string(data)) {
		var run fakeRun
		require.NoError(f.t, json.Unmarshal([]byte(line), &run))
		runs = append(runs, run)
	}
	return runs
}

// scans returns the arguments of the runs of clamscan that scan content, in order: the
// runs that write a report.
func (f *fake) scans() [][]string {
	f.t.Helper()
	var scans [][]string
	for _, run := range f.runs() {
		if run.Tool == "clamscan" && slices.ContainsFunc(run.Args, func(arg string) bool { return strings.HasPrefix(arg, "--log=") }) {
			scans = append(scans, run.Args)
		}
	}
	return scans
}

// downloads returns the runs of freshclam, in order.
func (f *fake) downloads() []fakeRun {
	f.t.Helper()
	var downloads []fakeRun
	for _, run := range f.runs() {
		if run.Tool == "freshclam" {
			downloads = append(downloads, run)
		}
	}
	return downloads
}

func (f *fake) reset() {
	f.t.Helper()
	err := os.Remove(f.logPath)
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(f.t, err)
	}
}

// requireEmptyTemp checks that a scan left nothing behind.
func (f *fake) requireEmptyTemp() {
	f.t.Helper()
	entries, err := os.ReadDir(f.tempDir)
	require.NoError(f.t, err)
	require.Empty(f.t, entries, "a scan removes what it laid out")
}

// requireNoStaging checks that a refresh left only the database in the cache directory.
func (f *fake) requireNoStaging() {
	f.t.Helper()
	entries, err := os.ReadDir(f.cacheDir)
	require.NoError(f.t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.Equal(f.t, []string{databaseDir}, names, "a refresh leaves the database and nothing else")
}
