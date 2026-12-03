package clamav

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

const (
	// exitInfected is the exit status of a clamscan that has a signature for a file.
	exitInfected = 1
	// exitErrors is the exit status of a clamscan that has no signature for any file
	// and could not scan everything: a file it did not get to read, or one above the
	// file size limit.
	exitErrors = 2

	// limitSignature is the prefix of what clamscan reports, in the place of a
	// signature, for a file it did not scan to its end because of a limit, for example
	// Heuristics.Limits.Exceeded.MaxFileSize.
	limitSignature = "Heuristics.Limits.Exceeded"

	// foundSuffix ends the line of the report of clamscan that names a file and a signature.
	foundSuffix = " FOUND"
	// summaryMarker is the line of the report after which the summary follows.
	summaryMarker = "----------- SCAN SUMMARY -----------"

	// maxDirRecursion is the directory depth clamscan is allowed. Its own default is
	// 15, and it leaves out what lies deeper without a word. A depth of zero would make
	// it scan nothing.
	maxDirRecursion = 1 << 20
	// maxReportSize bounds the report of clamscan that is read. It holds a line per
	// reported file and signature only.
	maxReportSize = 256 << 20
)

// toolEnv is what every run of clamscan and freshclam gets on top of the environment
// of the process: clamscan prints the time of the signatures in the local time zone.
var toolEnv = []string{"TZ=UTC"}

// severity returns the severity of a finding with the signature.
func severity(signature string) string {
	if isNotScanned(signature) {
		return SeverityScannerLimitation
	}
	return SeverityFound
}

// isNotScanned reports whether what is reported for a file is not a signature, but
// that the file was not scanned to its end: clamscan says that it exceeds a limit, or
// the scanner that it is an archive clamscan does not unpack.
func isNotScanned(signature string) bool {
	if signature == SignatureRARNotUnpacked {
		return true
	}
	return len(signature) >= len(limitSignature) && strings.EqualFold(signature[:len(limitSignature)], limitSignature)
}

// summary is the summary at the end of the report of clamscan.
type summary struct {
	// present is whether the report has a summary.
	present bool
	// signatures is the number of signatures clamscan loaded.
	signatures int64
	// scanned is the number of files clamscan read: every file but those without
	// content and those it counts as errors.
	scanned int64
	// infected is the number of files clamscan has a signature for, and of files it
	// did not unpack to their end because of a limit.
	infected int64
	// errors is the number of files clamscan could not read or left out for their size.
	errors int64
}

// outcome is what a run of clamscan found.
type outcome struct {
	// findings are the reported files and signatures by the root they are in.
	findings map[*root][]finding
	// infected is the number of files with a signature.
	infected int64
	// notScanned and notScannedBytes count the files that were not scanned to their
	// end: those that exceed a limit and the archives that were not unpacked.
	notScanned, notScannedBytes int64
	// notUnpacked counts the RAR archives among them.
	notUnpacked int64
	summary     summary
}

// scanArgs returns the arguments of the run of clamscan that scans the roots with the
// database in dbDir.
//
//   - --recursive and --max-dir-recursion make it scan every file below a directory.
//   - --infected keeps the report to the files that have a verdict.
//   - --allmatch makes it go on after the first signature that matches a file, so that
//     every signature is reported.
//   - --alert-exceeds-max makes it report a file that exceeds a limit. Without it such a
//     file counts as clean.
//   - The report is taken from the file of --log: it is complete also when clamscan
//     exits with a status other than zero, which is what it does when it finds something.
//
// Links are not followed; the unpacked content has none.
func (s *Scanner) scanArgs(dbDir, report, temp string, roots []*root) []string {
	args := []string{
		"--database=" + dbDir,
		"--tempdir=" + temp,
		"--log=" + report,
		"--recursive=yes",
		"--infected",
		"--allmatch=yes",
		"--alert-exceeds-max=yes",
		"--max-filesize=" + strconv.FormatInt(s.limits.MaxFileSize, 10),
		"--max-scansize=" + strconv.FormatInt(s.limits.MaxScanSize, 10),
		"--max-recursion=" + strconv.Itoa(s.limits.MaxRecursion),
		"--max-files=" + strconv.Itoa(s.limits.MaxFiles),
		"--max-scantime=" + strconv.FormatInt(s.limits.MaxFileScanTime.Milliseconds(), 10),
		"--max-dir-recursion=" + strconv.Itoa(maxDirRecursion),
		"--follow-dir-symlinks=0",
		"--follow-file-symlinks=0",
	}
	for _, r := range roots {
		args = append(args, r.path)
	}
	return args
}

// clamscan runs clamscan once on all roots and returns what it reports.
//
// A clamscan that finds something exits with a status other than zero; that is no
// failure. What it reports is checked against its own summary and against the files
// that are there, so that a file it left out for any reason fails the scan instead of
// passing for clean:
//
//   - every file the report names is a file of the content;
//   - the report names as many files as the summary counts infected files and errors;
//   - the files it read, those without content and those it counts as errors are all
//     files of the content.
func (s *Scanner) clamscan(ctx context.Context, roots []*root, work string) (*outcome, error) {
	report := filepath.Join(work, "clamscan.log")
	temp := filepath.Join(work, "tmp")
	if err := os.MkdirAll(temp, 0o700); err != nil {
		return nil, fmt.Errorf("clamav: %w", err)
	}

	_, runErr := s.run(ctx, s.timeout, s.binary, s.scanArgs(s.dbDir(), report, temp, roots)...)
	exit := 0
	if runErr != nil {
		var exited *exec.ExitError
		if errors.Is(runErr, ErrNoExecutable) || !errors.As(runErr, &exited) {
			return nil, fmt.Errorf("clamav: clamscan: %w", runErr)
		}
		if exit = exited.ExitCode(); exit != exitInfected && exit != exitErrors {
			return nil, fmt.Errorf("clamav: clamscan: %w", runErr)
		}
	}
	// fail is the error of a run whose report cannot be relied on.
	fail := func(format string, args ...any) error {
		reason := fmt.Sprintf(format, args...)
		if runErr != nil {
			return fmt.Errorf("clamav: clamscan %s: %w", reason, runErr)
		}
		return fmt.Errorf("clamav: clamscan: %w", scan.NewToolError(errors.New(reason), nil))
	}

	data, err := readReport(report)
	if err != nil {
		return nil, fail("left no report that can be read (%v)", err)
	}
	verdicts, sum := parseReport(data)
	if !sum.present {
		return nil, fail("left a report without a summary")
	}

	expected := 0
	switch {
	case sum.infected > 0:
		expected = exitInfected
	case sum.errors > 0:
		expected = exitErrors
	}
	switch {
	case exit != expected:
		return nil, fail("exited with status %d, which does not fit its summary of %d infected files and %d errors", exit, sum.infected, sum.errors)
	case sum.infected+sum.errors != int64(len(verdicts)):
		return nil, fail("reports %d files, but counts %d infected files and %d errors: not every file could be scanned", len(verdicts), sum.infected, sum.errors)
	}
	var files, empty int64
	for _, r := range roots {
		files += r.files
		empty += r.empty
	}
	if accounted := sum.scanned + sum.errors + empty; accounted != files {
		return nil, fail("accounts for %d of the %d files of the content (%d scanned, %d left out, %d without content)", accounted, files, sum.scanned, sum.errors, empty)
	}

	// What clamscan does not say: it takes an archive it cannot unpack for clean.
	result := &outcome{findings: map[*root][]finding{}, summary: sum}
	for _, r := range roots {
		for _, path := range r.rar {
			verdicts[path] = append(verdicts[path], SignatureRARNotUnpacked)
			result.notUnpacked++
		}
	}
	for _, path := range slices.Sorted(maps.Keys(verdicts)) {
		r, name, ok := owner(roots, path)
		if !ok {
			return nil, fail("reports %q, which is no file of the scanned content", path)
		}
		digest, size, err := measure(path)
		if err != nil {
			return nil, fail("reports %q, which is no file of the scanned content (%v)", path, err)
		}
		signatures := verdicts[path]
		slices.Sort(signatures)
		signatures = slices.Compact(signatures)
		limited, infected := false, false
		for _, signature := range signatures {
			result.findings[r] = append(result.findings[r], finding{filename: name, digest: digest, size: size, signature: signature})
			if isNotScanned(signature) {
				limited = true
			} else {
				infected = true
			}
		}
		if limited {
			result.notScanned++
			result.notScannedBytes += size
		}
		if infected {
			result.infected++
		}
	}
	return result, nil
}

// readReport reads the report clamscan wrote.
func readReport(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxReportSize {
		return nil, fmt.Errorf("the report has %d bytes, more than %d", info.Size(), maxReportSize)
	}
	return os.ReadFile(path)
}

// parseReport reads the report of clamscan: the signatures it reports by file, and its
// summary.
//
// A file with a verdict has a line "<path>: <signature> FOUND", one per signature and
// at times the same one more than once. A signature has no blanks; a path may contain
// anything, also ": ", so the signature is what follows the last ": ". A path that
// contains a line break is not read back as the path it is, which the caller notices:
// it is no file of the content. The summary follows the last line that is the summary
// marker.
func parseReport(report []byte) (verdicts map[string][]string, sum summary) {
	lines := strings.Split(string(report), "\n")
	marker := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == summaryMarker {
			marker = i
			sum.present = true
			break
		}
	}

	verdicts = map[string][]string{}
	for _, line := range lines[:marker] {
		verdict, ok := strings.CutSuffix(line, foundSuffix)
		if !ok {
			continue
		}
		split := strings.LastIndex(verdict, ": ")
		if split <= 0 {
			continue
		}
		path, signature := verdict[:split], verdict[split+2:]
		if signature == "" || strings.ContainsAny(signature, " \t") {
			continue
		}
		verdicts[path] = append(verdicts[path], signature)
	}
	if !sum.present {
		return verdicts, sum
	}
	for _, line := range lines[marker+1:] {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		var target *int64
		switch key {
		case "Known viruses":
			target = &sum.signatures
		case "Scanned files":
			target = &sum.scanned
		case "Infected files":
			target = &sum.infected
		case "Total errors":
			target = &sum.errors
		default:
			continue
		}
		if number, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			*target = number
		}
	}
	return verdicts, sum
}

// run runs a ClamAV executable and returns its standard output. An executable that ran
// and failed is a [*scan.ToolError]; one that could not be started matches
// [ErrNoExecutable].
func (s *Scanner) run(ctx context.Context, timeout time.Duration, binary string, args ...string) ([]byte, error) {
	stdout, err := clitool.Run(ctx, timeout, toolEnv, binary, args...)
	var failed *scan.ToolError
	if err != nil && !errors.As(err, &failed) {
		return nil, fmt.Errorf("%w: %w", ErrNoExecutable, err)
	}
	return stdout, err
}
