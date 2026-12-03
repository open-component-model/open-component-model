package clamav

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// data returns the data of the findings of a result.
func data(t *testing.T, result scan.PlatformResult) []string {
	t.Helper()
	require.Empty(t, result.Vulnerabilities)
	require.Nil(t, result.SBOM, "a malware scan has no SBOM")
	out := make([]string, 0, len(result.Other))
	for _, finding := range result.Other {
		require.Equal(t, FindingTypeMalware, finding.Type)
		require.Nil(t, finding.Assessment)
		out = append(out, string(finding.Data))
	}
	return out
}

// requireFindings checks that a result has exactly the findings, in order.
func requireFindings(t *testing.T, result scan.PlatformResult, want ...string) {
	t.Helper()
	got := data(t, result)
	require.Len(t, got, len(want), "findings: %v", got)
	for i := range want {
		require.JSONEq(t, want[i], got[i])
	}
}

// roots returns what a scan pointed clamscan at: the arguments that are no options.
func roots(args []string) []string {
	var paths []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "--") {
			paths = append(paths, arg)
		}
	}
	return paths
}

func TestConformance(t *testing.T) {
	f := useFake(t)
	f.seed(seededAt())
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		scanner := New(f.options()...)
		require.NoError(t, scanner.LoadDB(t.Context()))
		return scanner
	}, scantest.NewFixtures(t))
}

func TestCapabilities(t *testing.T) {
	f := useFake(t)
	scanner := New(f.options()...)
	_, err := scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, ErrNotReady)
	require.ErrorIs(t, err, scan.ErrNotReady)

	scanner = f.ready()
	declared, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, scan.Capabilities{
		Name:         "clamav",
		Version:      fakeVersion,
		FindingTypes: []scan.FindingType{"finding/malware"},
		TargetKinds:  []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
	}, declared)
	require.True(t, declared.DBUpdatedAt.IsZero(), "newer signatures start no wave of scans")
	require.True(t, declared.AcceptsResourceType("helmChart"), "any type of resource is scanned")
	require.Empty(t, f.runs(), "the capabilities are answered without running a tool")
}

func TestScanLayout(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()

	const infected, other = "MALWARE Win.Test.EICAR_HDB-1\n", "MALWARE Unix.Trojan.Example-1\nMALWARE Eicar-Signature\n"
	base := gzipLayer(t, map[string]string{
		"etc/os-release":       "ID=test\n",
		"usr/bin/dropper":      infected,
		"usr/share/doc/README": "",
	})
	amd64 := tarLayer(t, map[string]string{"usr/bin/app": "amd64\n"})
	arm64 := tarLayer(t, map[string]string{"usr/bin/app": "arm64\n", "opt/odd: name FOUND": other})
	target, manifests := layoutTarget(t,
		testImage{os: "linux", architecture: "arm64", layers: []testLayer{base, arm64}},
		testImage{os: "linux", architecture: "amd64", layers: []testLayer{base, amd64}},
	)

	report, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	require.Equal(t, scan.TargetKindOCILayout, report.Target)
	require.Equal(t, fakeVersion, report.ScannerVersion)
	require.Equal(t, f.published, report.DBUpdatedAt.UTC())
	require.False(t, report.FinishedAt.Before(report.StartedAt))

	// One result per image, sorted by platform, each with the findings of its layers.
	require.Len(t, report.Results, 2)
	require.Equal(t, "linux/amd64", report.Results[0].Platform)
	require.Equal(t, manifests[1], report.Results[0].Digest)
	require.Equal(t, "linux/arm64", report.Results[1].Platform)
	require.Equal(t, manifests[0], report.Results[1].Digest)

	shared := findingJSON("usr/bin/dropper", infected, "Win.Test.EICAR_HDB-1", base.digest(), SeverityFound)
	requireFindings(t, report.Results[0], shared)
	requireFindings(t, report.Results[1], shared,
		findingJSON("opt/odd: name FOUND", other, "Eicar-Signature", arm64.digest(), SeverityFound),
		findingJSON("opt/odd: name FOUND", other, "Unix.Trojan.Example-1", arm64.digest(), SeverityFound),
	)

	// Six files in three layers, one of them without content; the shared layer once.
	require.Equal(t, map[string]string{
		DetailFilesScanned:     "6",
		DetailBytesScanned:     strconv.Itoa(len("ID=test\n") + len(infected) + len("amd64\n") + len("arm64\n") + len(other)),
		DetailFilesNotScanned:  "0",
		DetailRARNotUnpacked:   "0",
		DetailInfectedFiles:    "2",
		DetailSignatureVersion: strconv.Itoa(fakeDailyVersion(f.published)),
		DetailSignatureTime:    f.published.Format(time.RFC3339),
		DetailSignatures:       strconv.Itoa(fakeKnown),
	}, report.Details)

	// One run of clamscan for the whole artifact, on three layers: the shared one once.
	scans := f.scans()
	require.Len(t, scans, 1)
	require.Len(t, roots(scans[0]), 3)
	f.requireEmptyTemp()

	// The same content gives the same findings: nothing in them depends on the scan.
	again, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	require.Equal(t, report.Results, again.Results)
}

func TestScanArguments(t *testing.T) {
	f := useFake(t)
	scanner := f.ready(WithLimits(Limits{
		MaxFileSize: 1000, MaxScanSize: 2000, MaxRecursion: 7, MaxFiles: 11, MaxFileScanTime: 90 * time.Second,
	}))
	_, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"a.txt": "clean\n"})))
	require.NoError(t, err)

	runs := f.runs()
	require.Len(t, runs, 1)
	require.Equal(t, "UTC", runs[0].TZ)
	args := runs[0].Args
	require.Len(t, args, 16)
	require.Equal(t, "--database="+f.dbDir(), args[0])
	require.True(t, strings.HasPrefix(args[1], "--tempdir="+f.tempDir+string(filepath.Separator)), args[1])
	require.True(t, strings.HasPrefix(args[2], "--log="+f.tempDir+string(filepath.Separator)), args[2])
	require.Equal(t, []string{
		"--recursive=yes",
		"--infected",
		"--allmatch=yes",
		"--alert-exceeds-max=yes",
		"--max-filesize=1000",
		"--max-scansize=2000",
		"--max-recursion=7",
		"--max-files=11",
		"--max-scantime=90000",
		"--max-dir-recursion=1048576",
		"--follow-dir-symlinks=0",
		"--follow-file-symlinks=0",
	}, args[3:15])
	require.True(t, filepath.IsAbs(args[15]), "clamscan is pointed at absolute paths")
	require.True(t, strings.HasPrefix(args[15], f.tempDir+string(filepath.Separator)), args[15])
}

func TestScanDefaults(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	_, err := scanner.Scan(t.Context(), request(fileTarget("clean\n")))
	require.NoError(t, err)
	args := f.scans()[0]
	for _, want := range []string{
		"--max-filesize=2147483647", "--max-scansize=21474836480", "--max-recursion=50", "--max-files=1000000", "--max-scantime=1800000",
	} {
		require.Contains(t, args, want)
	}
}

func TestScanClean(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	target, _ := layoutTarget(t, testImage{os: "linux", architecture: "amd64", layers: []testLayer{
		gzipLayer(t, map[string]string{"bin/sh": "shell\n", "empty": ""}),
	}})
	report, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	require.Len(t, report.Results, 1, "a clean image has a result, and no findings")
	require.Empty(t, report.Results[0].Other)
	require.Equal(t, "2", report.Details[DetailFilesScanned], "a file without content counts as scanned")
	require.Equal(t, "6", report.Details[DetailBytesScanned])
	require.Equal(t, "0", report.Details[DetailInfectedFiles])
	require.Equal(t, "0", report.Details[DetailFilesNotScanned])
}

func TestScanArchiveAndFile(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	const infected = "MALWARE Eicar-Signature\n"

	t.Run("archive", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{
			"docs/readme.txt":     "clean\n",
			"bin/nested/tool.exe": infected,
		})))
		require.NoError(t, err)
		require.Equal(t, scan.TargetKindArchive, report.Target)
		require.Len(t, report.Results, 1)
		require.Empty(t, report.Results[0].Platform)
		requireFindings(t, report.Results[0], findingJSON("bin/nested/tool.exe", infected, "Eicar-Signature", "", SeverityFound))
	})
	t.Run("file", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(fileTarget(infected)))
		require.NoError(t, err)
		require.Equal(t, scan.TargetKindFile, report.Target)
		require.Len(t, report.Results, 1)
		// The file has no name but its digest.
		requireFindings(t, report.Results[0], findingJSON(digestOf([]byte(infected)), infected, "Eicar-Signature", "", SeverityFound))
		require.Equal(t, "1", report.Details[DetailInfectedFiles])
	})
	t.Run("file without content", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(fileTarget("")))
		require.NoError(t, err)
		require.Empty(t, report.Results[0].Other)
		require.Equal(t, "1", report.Details[DetailFilesScanned])
	})
	f.requireEmptyTemp()
}

func TestScanLayerThatIsNoArchive(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	const infected = "MALWARE Eicar-Signature\n"
	module := testLayer{mediaType: "application/vnd.example.module.v1+wasm", content: []byte(infected)}
	target, _ := layoutTarget(t, testImage{os: "linux", architecture: "amd64", layers: []testLayer{
		module, gzipLayer(t, map[string]string{"a": "clean\n"}),
	}})
	report, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	// The blob is scanned as the file it is, and named by its digest.
	requireFindings(t, report.Results[0], findingJSON(module.digest(), infected, "Eicar-Signature", module.digest(), SeverityFound))
}

func TestScanSameFileInTwoLayers(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	const infected = "MALWARE Eicar-Signature\n"
	first := gzipLayer(t, map[string]string{"bin/tool": infected})
	second := tarLayer(t, map[string]string{"bin/tool": infected, "bin/other": "clean\n"})
	target, _ := layoutTarget(t, testImage{os: "linux", architecture: "amd64", layers: []testLayer{first, second, first}})
	report, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	// One finding: what identifies it is the file, its name and the signature. It
	// carries the first layer that has it.
	requireFindings(t, report.Results[0], findingJSON("bin/tool", infected, "Eicar-Signature", first.digest(), SeverityFound))
	require.Equal(t, "2", report.Details[DetailInfectedFiles], "the file is in two layers")
	require.Len(t, roots(f.scans()[0]), 2, "a layer listed twice is scanned once")
}

func TestScanLimits(t *testing.T) {
	f := useFake(t)
	scanner := f.ready(WithLimits(Limits{MaxFileSize: 64}))
	big := strings.Repeat("0123456789abcdef", 8) // 128 bytes
	const nested, both = "LIMIT MaxRecursion\n", "MALWARE Eicar-Signature\nLIMIT MaxScanSize\n"

	t.Run("a file above the size limit is not clean", func(t *testing.T) {
		// clamscan exits as for an error when this is all it has to report.
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"big.bin": big, "small.txt": "ok\n"})))
		require.NoError(t, err)
		requireFindings(t, report.Results[0],
			findingJSON("big.bin", big, "Heuristics.Limits.Exceeded.MaxFileSize", "", SeverityScannerLimitation))
		require.Equal(t, "1", report.Details[DetailFilesNotScanned])
		require.Equal(t, "1", report.Details[DetailFilesScanned])
		require.Equal(t, "3", report.Details[DetailBytesScanned])
		require.Equal(t, "0", report.Details[DetailInfectedFiles])
	})
	t.Run("limits inside of files, beside signatures", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{
			"big.bin": big, "deep.zip": nested, "half.tar": both, "small.txt": "ok\n",
		})))
		require.NoError(t, err)
		requireFindings(t, report.Results[0],
			findingJSON("big.bin", big, "Heuristics.Limits.Exceeded.MaxFileSize", "", SeverityScannerLimitation),
			findingJSON("deep.zip", nested, "Heuristics.Limits.Exceeded.MaxRecursion", "", SeverityScannerLimitation),
			findingJSON("half.tar", both, "Eicar-Signature", "", SeverityFound),
			findingJSON("half.tar", both, "Heuristics.Limits.Exceeded.MaxScanSize", "", SeverityScannerLimitation),
		)
		require.Equal(t, "3", report.Details[DetailFilesNotScanned])
		require.Equal(t, "1", report.Details[DetailFilesScanned])
		require.Equal(t, "1", report.Details[DetailInfectedFiles])
	})
}

func TestScanRAR(t *testing.T) {
	// What a RAR archive starts with, and what the fake finds in it when it unpacks it.
	const archive = rarMagic + "\x01\x00\nMALWARE Eicar-Signature\n"
	content := map[string]string{
		"data/packed.rar": archive,
		"data/plain.txt":  "clean\n",
		"data/Rar":        "Rar!",
		"data/almost.rar": "Rar! is no archive\n",
	}

	t.Run("a clamscan that does not unpack RAR archives", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		// clamscan takes the archive for clean. The scanner does not.
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, content)))
		require.NoError(t, err)
		requireFindings(t, report.Results[0],
			findingJSON("data/packed.rar", archive, SignatureRARNotUnpacked, "", SeverityScannerLimitation))
		require.Equal(t, "1", report.Details[DetailRARNotUnpacked])
		require.Equal(t, "1", report.Details[DetailFilesNotScanned])
		require.Equal(t, "3", report.Details[DetailFilesScanned])
		require.Equal(t, "0", report.Details[DetailInfectedFiles])

		t.Run("a file target", func(t *testing.T) {
			report, err := scanner.Scan(t.Context(), request(fileTarget(archive)))
			require.NoError(t, err)
			requireFindings(t, report.Results[0],
				findingJSON(digestOf([]byte(archive)), archive, SignatureRARNotUnpacked, "", SeverityScannerLimitation))
		})
		t.Run("beside a limit", func(t *testing.T) {
			limited := f.ready(WithLimits(Limits{MaxFileSize: 16}))
			report, err := limited.Scan(t.Context(), request(fileTarget(archive)))
			require.NoError(t, err)
			requireFindings(t, report.Results[0],
				findingJSON(digestOf([]byte(archive)), archive, "Heuristics.Limits.Exceeded.MaxFileSize", "", SeverityScannerLimitation),
				findingJSON(digestOf([]byte(archive)), archive, SignatureRARNotUnpacked, "", SeverityScannerLimitation))
			require.Equal(t, "1", report.Details[DetailFilesNotScanned], "one file, not scanned for two reasons")
		})
	})
	t.Run("a clamscan that unpacks RAR archives", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeRAR, "1")
		scanner := f.ready()
		require.True(t, scanner.database.Load().rar)
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, content)))
		require.NoError(t, err)
		requireFindings(t, report.Results[0], findingJSON("data/packed.rar", archive, "Eicar-Signature", "", SeverityFound))
		require.Equal(t, "0", report.Details[DetailRARNotUnpacked])
		require.Equal(t, "0", report.Details[DetailFilesNotScanned])
		require.Equal(t, "1", report.Details[DetailInfectedFiles])
	})
}

func TestScanFindsFilesDeepDown(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	const infected = "MALWARE Eicar-Signature\n"
	// clamscan stops at 15 directories unless told otherwise.
	name := strings.Repeat("d/", 40) + "tool"
	report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{name: infected})))
	require.NoError(t, err)
	requireFindings(t, report.Results[0], findingJSON(name, infected, "Eicar-Signature", "", SeverityFound))
}

func TestScanFailures(t *testing.T) {
	archive := func(t *testing.T) scan.Request {
		t.Helper()
		return request(archiveTarget(t, map[string]string{"a.txt": "clean\n", "b.txt": "clean too\n"}))
	}
	toolError := func(t *testing.T, err error) *scan.ToolError {
		t.Helper()
		var failed *scan.ToolError
		require.ErrorAs(t, err, &failed)
		return failed
	}

	t.Run("clamscan fails", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakeFail, "--log=")
		_, err := scanner.Scan(t.Context(), archive(t))
		failed := toolError(t, err)
		require.Contains(t, failed.Stderr, "fake failure of clamscan")
		var exited *exec.ExitError
		require.ErrorAs(t, err, &exited)
		f.requireEmptyTemp()
	})
	t.Run("a file cannot be read", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		_, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"a.txt": "clean\n", "b.txt": "UNREADABLE\n"})))
		failed := toolError(t, err)
		require.ErrorContains(t, err, "reports 0 files, but counts 0 infected files and 1 errors: not every file could be scanned")
		require.Contains(t, failed.Stderr, "Permission denied")
	})
	t.Run("a file cannot be read beside an infected one", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		_, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"a.txt": "MALWARE Eicar-Signature\n", "b.txt": "UNREADABLE\n"})))
		toolError(t, err)
		require.ErrorContains(t, err, "reports 1 files, but counts 1 infected files and 1 errors")
	})
	t.Run("the signature database cannot be loaded any more", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		require.NoError(t, os.Remove(filepath.Join(f.dbDir(), fakeMain)))
		_, err := scanner.Scan(t.Context(), archive(t))
		failed := toolError(t, err)
		require.Contains(t, failed.Stderr, "No supported database files found")
	})
	t.Run("the timeout", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready(WithTimeout(100 * time.Millisecond))
		t.Setenv(fakeSleep, "--log=:30s")
		started := time.Now()
		_, err := scanner.Scan(t.Context(), archive(t))
		toolError(t, err)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(started), 20*time.Second)
		f.requireEmptyTemp()
	})
	t.Run("no executable", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		scanner.binary = filepath.Join(t.TempDir(), "no-clamscan-here")
		_, err := scanner.Scan(t.Context(), archive(t))
		require.ErrorIs(t, err, ErrNoExecutable)
		require.NotErrorAs(t, err, new(*scan.ToolError), "a tool that did not start did not fail")
	})

	// Reports that cannot be relied on: every one of them fails the scan.
	summary := func(scanned, infected, errors int) string {
		text := "\n" + summaryMarker + "\nKnown viruses: 1\nScanned files: " + strconv.Itoa(scanned) + "\nInfected files: " + strconv.Itoa(infected) + "\n"
		if errors > 0 {
			text += "Total errors: " + strconv.Itoa(errors) + "\n"
		}
		return text
	}
	forged := []struct {
		name   string
		report string
		exit   int
		want   string
	}{
		{name: "no summary", report: "", exit: 0, want: "left a report without a summary"},
		{name: "fewer files than there are", report: summary(1, 0, 0), exit: 0, want: "accounts for 1 of the 2 files of the content"},
		{name: "a file that is not there", report: "/somewhere/else: Eicar-Signature FOUND\n" + summary(2, 1, 0), exit: 1, want: `reports "/somewhere/else", which is no file of the scanned content`},
		{name: "an infected file the report does not name", report: summary(2, 1, 0), exit: 1, want: "reports 0 files, but counts 1 infected files and 0 errors"},
		{name: "a status that does not fit", report: summary(2, 0, 0), exit: 1, want: "exited with status 1, which does not fit its summary"},
		{name: "errors and the status of a clean scan", report: summary(1, 0, 1), exit: 0, want: "exited with status 0, which does not fit its summary"},
	}
	for _, tc := range forged {
		t.Run("report: "+tc.name, func(t *testing.T) {
			f := useFake(t)
			scanner := f.ready()
			t.Setenv(fakeReport, tc.report)
			t.Setenv(fakeExit, strconv.Itoa(tc.exit))
			_, err := scanner.Scan(t.Context(), archive(t))
			toolError(t, err)
			require.ErrorContains(t, err, tc.want)
			f.requireEmptyTemp()
		})
	}
}

func TestScanFileNameWithLineBreak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name has no line break on Windows")
	}
	f := useFake(t)
	scanner := f.ready()
	// clamscan prints the name as it is: its line cannot be read back as the file. The
	// scan fails; the file is not dropped from the report.
	_, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"bin/line\nbreak.com": "MALWARE Eicar-Signature\n"})))
	require.ErrorContains(t, err, `reports "break.com", which is no file of the scanned content`)
	require.ErrorAs(t, err, new(*scan.ToolError))

	// A clean file of such a name is of no concern.
	report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"bin/line\nbreak.txt": "clean\n"})))
	require.NoError(t, err)
	require.Empty(t, report.Results[0].Other)
}

func TestScanRefusals(t *testing.T) {
	f := useFake(t)
	fixtures := scantest.NewFixtures(t)

	notReady := New(f.options()...)
	_, err := notReady.Scan(t.Context(), request(fileTarget("x")))
	require.ErrorIs(t, err, ErrNotReady)

	scanner := f.ready()
	_, err = scanner.Scan(t.Context(), request(scan.Target{Kind: scan.TargetKindSBOM, Parts: fixtures.SBOMParts}))
	require.ErrorIs(t, err, scan.ErrUnsupported)
	_, err = scanner.Scan(t.Context(), request(scan.Target{Kind: "reference"}))
	require.ErrorIs(t, err, scan.ErrUnsupported)
	require.Empty(t, f.runs())

	t.Run("a layer that cannot be unpacked", func(t *testing.T) {
		// Its blob is not handed to ClamAV instead: that would call content clean that
		// was never read.
		target, _ := layoutTarget(t, testImage{os: "linux", architecture: "amd64", layers: []testLayer{
			{mediaType: "application/vnd.oci.image.layer.v1.tar+zstd", content: []byte("\x28\xb5\x2f\xfd not a tar")},
		}})
		_, err := scanner.Scan(t.Context(), request(target))
		require.ErrorContains(t, err, "clamav: unpack layer sha256:")
		require.ErrorContains(t, err, "tar+zstd")
		require.Empty(t, f.scans())
		f.requireEmptyTemp()
	})
	t.Run("an image without its layer", func(t *testing.T) {
		_, err := scanner.Scan(t.Context(), request(scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: fixtures.SBOMParts[0].Content}}}))
		require.ErrorContains(t, err, "clamav: lay out oci layout")
	})
}

func TestParseReport(t *testing.T) {
	// What clamscan 1.5.5 wrote for a directory with: a clean file, an infected file, an
	// archive with two infected members, a file above the size limit, and infected
	// files whose names contain ": " and a line break.
	recorded, err := os.ReadFile(filepath.Join("testdata", "clamscan-1.5.5.log"))
	require.NoError(t, err)
	verdicts, sum := parseReport(recorded)
	require.Equal(t, summary{present: true, signatures: 3628218, scanned: 5, infected: 4, errors: 1}, sum)

	for path := range verdicts {
		slices.Sort(verdicts[path])
		verdicts[path] = slices.Compact(verdicts[path])
	}
	require.Equal(t, map[string][]string{
		"/tmp/t/a/sample.com":      {"Eicar-Signature", "Eicar-Test-Signature"},
		"/tmp/t/a/nested.tgz":      {"Eicar-Signature", "Eicar-Test-Signature"},
		"/tmp/t/a/odd: name FOUND": {"Eicar-Signature", "Eicar-Test-Signature"},
		"/tmp/t/a/big.bin":         {"Heuristics.Limits.Exceeded.MaxFileSize"},
		"break.com":                {"Eicar-Signature", "Eicar-Test-Signature"},
	}, verdicts)

	t.Run("lines that are no verdict", func(t *testing.T) {
		verdicts, sum := parseReport([]byte(strings.Join([]string{
			"/a/b: OK",
			"/a/c: Empty file",
			"/a/d: Can't access file ERROR",
			" FOUND",
			"no separator FOUND",
			"/a/e: two words FOUND",
			"/a/f:  FOUND",
			"/a/g: Sig.Name-1 FOUND",
			summaryMarker,
			"Scanned files: many",
			"Infected files: 1",
			"/a/h: After.Summary FOUND",
		}, "\n")))
		require.Equal(t, map[string][]string{"/a/g": {"Sig.Name-1"}}, verdicts)
		require.Equal(t, summary{present: true, infected: 1}, sum)
	})
	t.Run("the summary is what follows the last marker", func(t *testing.T) {
		verdicts, sum := parseReport([]byte("/a/x\n" + summaryMarker + "\nInfected files: 9\n: Sig FOUND\n" + summaryMarker + "\nInfected files: 1\n"))
		require.Equal(t, int64(1), sum.infected)
		require.Empty(t, verdicts)
	})
}

func TestSeverity(t *testing.T) {
	require.Equal(t, "found", severity("Win.Test.EICAR_HDB-1"))
	require.Equal(t, "found", severity("Heuristics.Encrypted.Zip"))
	require.Equal(t, "scanner-limitation", severity("Heuristics.Limits.Exceeded.MaxFileSize"))
	require.Equal(t, "scanner-limitation", severity("heuristics.limits.exceeded.maxscantime"))
	require.Equal(t, "scanner-limitation", severity("Heuristics.Limits.Exceeded"))
}

func TestOptions(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		s := New()
		require.Equal(t, "clamscan", s.binary)
		require.Equal(t, "freshclam", s.freshclam)
		require.Equal(t, filepath.Join(os.TempDir(), "clamav"), s.cacheDir)
		require.True(t, filepath.IsAbs(s.tempDir))
		require.Equal(t, 30*time.Minute, s.timeout)
		require.Equal(t, 6*time.Hour, s.refreshInterval)
		require.Equal(t, 7*24*time.Hour, s.maxAge)
		require.Equal(t, Limits{MaxFileSize: 1<<31 - 1, MaxScanSize: 20 << 30, MaxRecursion: 50, MaxFiles: 1_000_000, MaxFileScanTime: 30 * time.Minute}, s.limits)
	})
	t.Run("zero and negative values keep the defaults", func(t *testing.T) {
		s := New(WithBinary(""), WithFreshclamBinary(""), WithCacheDir(""), WithTimeout(0), WithDBRefreshInterval(-1),
			WithDBDownloadTimeout(0), WithDBMaxAge(0), WithLimits(Limits{MaxRecursion: 3}), WithConfig(nil))
		require.Equal(t, "clamscan", s.binary)
		require.Equal(t, 30*time.Minute, s.timeout)
		require.Equal(t, 30*time.Minute, s.downloadTimeout)
		require.Equal(t, Limits{MaxFileSize: 1<<31 - 1, MaxScanSize: 20 << 30, MaxRecursion: 3, MaxFiles: 1_000_000, MaxFileScanTime: 30 * time.Minute}, s.limits)
	})
	t.Run("relative directories are made absolute", func(t *testing.T) {
		s := New(WithCacheDir("cache"), WithTempDir("tmp"))
		require.True(t, filepath.IsAbs(s.cacheDir))
		require.True(t, filepath.IsAbs(s.tempDir))
		require.Equal(t, filepath.Join(s.cacheDir, "db"), s.dbDir())
	})
}
