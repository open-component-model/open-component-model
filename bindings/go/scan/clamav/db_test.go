package clamav

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
)

// signatureVersion returns the version of the signatures a scan of a clean file used.
func signatureVersion(t *testing.T, scanner *Scanner) string {
	t.Helper()
	report, err := scanner.Scan(t.Context(), request(fileTarget("clean\n")))
	require.NoError(t, err)
	return report.Details[DetailSignatureVersion]
}

func TestParseVersion(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    database
		wantErr string
	}{
		{
			name:   "with signatures",
			output: "ClamAV 1.5.5/28200/Thu Dec  3 06:26:44 2026\n",
			want:   database{version: "1.5.5", signatures: 28200, published: time.Date(2026, 12, 3, 6, 26, 44, 0, time.UTC)},
		},
		{
			name:   "a day of two digits",
			output: "ClamAV 1.4.2/27480/Sat Dec 14 10:36:10 2024",
			want:   database{version: "1.4.2", signatures: 27480, published: time.Date(2024, 12, 14, 10, 36, 10, 0, time.UTC)},
		},
		{name: "without signatures", output: "ClamAV 1.5.5\n", want: database{version: "1.5.5"}},
		{name: "nothing", output: "", wantErr: `unexpected output ""`},
		{name: "another tool", output: "grype 0.122.1", wantErr: "unexpected output"},
		{name: "half a line", output: "ClamAV 1.5.5/28200", wantErr: "unexpected output"},
		{name: "a version that is no number", output: "ClamAV 1.5.5/daily/Thu Dec  3 06:26:44 2026", wantErr: "unexpected output"},
		{name: "a time that is none", output: "ClamAV 1.5.5/28200/yesterday", wantErr: "unexpected output"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersion(tc.output)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, *got)
		})
	}
}

func TestLoadDB(t *testing.T) {
	t.Run("no database", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		err := scanner.LoadDB(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		require.ErrorContains(t, err, "no signature database in "+f.dbDir())
		_, err = scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		require.Len(t, f.runs(), 1, "nothing is loaded when there is nothing")
	})
	t.Run("a database of an earlier process", func(t *testing.T) {
		f := useFake(t)
		f.seed(seededAt())
		scanner := New(f.options()...)
		require.NoError(t, scanner.LoadDB(t.Context()))
		_, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)

		// clamscan was asked for the signatures, in UTC, made to load them, and asked
		// whether it unpacks RAR archives: by a run without a database.
		runs := f.runs()
		require.Len(t, runs, 3)
		require.Equal(t, []string{"--version", "--database=" + f.dbDir()}, runs[0].Args)
		require.Equal(t, "UTC", runs[0].TZ)
		require.Len(t, runs[1].Args, 3)
		require.Equal(t, []string{"--database=" + f.dbDir(), "--no-summary"}, runs[1].Args[:2])
		require.Len(t, runs[2].Args, 4)
		require.Equal(t, "--debug", runs[2].Args[0])
		require.NotEqual(t, "--database="+f.dbDir(), runs[2].Args[1])
		require.False(t, scanner.database.Load().rar)
		require.Empty(t, f.downloads(), "nothing is downloaded")
		f.requireEmptyTemp()
	})
	t.Run("a database that cannot be loaded", func(t *testing.T) {
		f := useFake(t)
		require.NoError(t, writeFakeDB(f.dbDir(), seededAt(), true))
		scanner := New(f.options()...)
		err := scanner.LoadDB(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		require.ErrorContains(t, err, "cannot be loaded")
		require.ErrorContains(t, err, "No supported database files found")
		_, err = scanner.Scan(t.Context(), request(fileTarget("x")))
		require.ErrorIs(t, err, ErrNotReady)
	})
	t.Run("no executable", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options(WithBinary(filepath.Join(t.TempDir(), "no-clamscan-here")))...)
		require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNoExecutable)
	})
}

func TestMaxAge(t *testing.T) {
	f := useFake(t)
	f.seed(time.Now().UTC().Add(-8 * 24 * time.Hour).Truncate(time.Second))

	scanner := New(f.options()...)
	err := scanner.LoadDB(t.Context())
	require.ErrorIs(t, err, ErrNotReady)
	require.ErrorContains(t, err, "the maximum age is 168h0m0s")
	_, err = scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, scan.ErrNotReady)
	_, err = scanner.Scan(t.Context(), request(fileTarget("x")))
	require.ErrorIs(t, err, ErrNotReady)

	patient := New(f.options(WithDBMaxAge(10 * 24 * time.Hour))...)
	require.NoError(t, patient.LoadDB(t.Context()))
	_, err = patient.Capabilities(t.Context())
	require.NoError(t, err)

	// Signatures get too old while the scanner runs: the clock decides, not a command.
	f.reset()
	patient.maxAge = 7 * 24 * time.Hour
	_, err = patient.Capabilities(t.Context())
	require.ErrorIs(t, err, ErrNotReady)
	require.Empty(t, f.runs())
}

func TestRefreshDB(t *testing.T) {
	t.Run("first download", func(t *testing.T) {
		f := useFake(t)
		published := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
		t.Setenv(fakePublished, published.Format(time.RFC3339))
		scanner := New(f.options()...)
		require.NoError(t, scanner.RefreshDB(t.Context()))

		downloads := f.downloads()
		require.Len(t, downloads, 1)
		args := downloads[0].Args
		require.Len(t, args, 2)
		staging := filepath.Join(f.cacheDir, stagingPattern)
		require.Contains(t, args[0], "--config-file="+staging)
		require.Contains(t, args[1], "--datadir="+staging, "freshclam downloads beside the database, not into it")
		// The mirrors of the project, asked the way freshclam asks them.
		require.Equal(t, "DatabaseDirectory "+args[1][len("--datadir="):]+"\nDatabaseMirror database.clamav.net\n", downloads[0].Config)

		f.requireNoStaging()
		require.Equal(t, strconv.Itoa(fakeDailyVersion(published)), signatureVersion(t, scanner))
	})
	t.Run("a private mirror", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options(WithDBMirror("https://mirror.example.org/clamav"))...)
		require.NoError(t, scanner.RefreshDB(t.Context()))
		config := f.downloads()[0].Config
		require.Contains(t, config, "\nDatabaseMirror https://mirror.example.org/clamav\nPrivateMirror https://mirror.example.org/clamav\n")
	})
	t.Run("nothing new", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakePublished, f.published.Format(time.RFC3339))
		marker := filepath.Join(f.dbDir(), "marker")
		require.NoError(t, os.WriteFile(marker, nil, 0o600))

		require.NoError(t, scanner.RefreshDB(t.Context()))
		runs := f.runs()
		require.Len(t, runs, 1, "freshclam ran; the database it left is the one in place, and is not loaded again")
		require.Equal(t, "freshclam", runs[0].Tool)
		_, err := os.Stat(marker)
		require.NoError(t, err, "the database in place stays in place")
		f.requireNoStaging()
	})
	t.Run("newer signatures replace the ones in place", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		before := signatureVersion(t, scanner)
		marker := filepath.Join(f.dbDir(), "marker")
		require.NoError(t, os.WriteFile(marker, nil, 0o600))
		newer := f.published.Add(time.Hour)
		t.Setenv(fakePublished, newer.Format(time.RFC3339))
		f.reset()

		require.NoError(t, scanner.RefreshDB(t.Context()))
		// freshclam started from a copy of the database in place, so that it downloads
		// what has changed only.
		_, err := os.Stat(marker)
		require.NoError(t, err, "the staging directory started as a copy of the database")
		runs := f.runs()
		require.Len(t, runs, 4, "freshclam, then clamscan asked for the signatures, made to load them and asked what it unpacks")
		require.Equal(t, "freshclam", runs[0].Tool)
		require.Contains(t, runs[1].Args[1], stagingPattern, "the new database is examined before it is put in place")
		require.Contains(t, runs[2].Args[0], stagingPattern)
		f.requireNoStaging()

		after := signatureVersion(t, scanner)
		require.NotEqual(t, before, after)
		require.Equal(t, strconv.Itoa(fakeDailyVersion(newer)), after)
	})
	t.Run("a failed download keeps the database", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		before := signatureVersion(t, scanner)
		t.Setenv(fakePublished, f.published.Add(time.Hour).Format(time.RFC3339))
		t.Setenv(fakeFail, "--datadir=")

		err := scanner.RefreshDB(t.Context())
		require.ErrorContains(t, err, "clamav: download the signature database")
		require.ErrorAs(t, err, new(*scan.ToolError))
		f.requireNoStaging()
		t.Setenv(fakeFail, "")
		require.Equal(t, before, signatureVersion(t, scanner))
	})
	t.Run("a download that cannot be loaded keeps the database", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		before := signatureVersion(t, scanner)
		t.Setenv(fakePublished, f.published.Add(time.Hour).Format(time.RFC3339))
		t.Setenv(fakeBroken, "1")

		err := scanner.RefreshDB(t.Context())
		require.ErrorContains(t, err, "freshclam left no usable signature database")
		require.ErrorIs(t, err, ErrNotReady)
		f.requireNoStaging()
		require.Equal(t, before, signatureVersion(t, scanner))
	})
	t.Run("what an interrupted refresh left behind is removed", func(t *testing.T) {
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakePublished, f.published.Format(time.RFC3339))
		for _, leftover := range []string{".staging-1", ".staging-1.old"} {
			require.NoError(t, os.MkdirAll(filepath.Join(f.cacheDir, leftover, "x"), 0o750))
		}
		require.NoError(t, os.WriteFile(filepath.Join(f.cacheDir, ".staging-1.conf"), nil, 0o600))
		require.NoError(t, scanner.RefreshDB(t.Context()))
		f.requireNoStaging()
	})
	t.Run("no executable", func(t *testing.T) {
		f := useFake(t)
		f.seed(seededAt())
		scanner := New(f.options(WithFreshclamBinary(filepath.Join(t.TempDir(), "no-freshclam-here")))...)
		require.ErrorIs(t, scanner.RefreshDB(t.Context()), ErrNoExecutable)
		f.requireNoStaging()
	})
}

func TestRefreshWaitsForScans(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	old := strconv.Itoa(fakeDailyVersion(f.published))
	newer := f.published.Add(time.Hour)
	t.Setenv(fakePublished, newer.Format(time.RFC3339))
	// The scan takes a while; the refresh starts while it runs.
	t.Setenv(fakeSleep, "--log=:1s")

	var (
		wait    sync.WaitGroup
		scanned string
		scanErr error
	)
	wait.Go(func() {
		var report *scan.Report
		if report, scanErr = scanner.Scan(t.Context(), request(fileTarget("clean\n"))); scanErr == nil {
			scanned = report.Details[DetailSignatureVersion]
		}
	})
	require.Eventually(t, func() bool { return len(f.scans()) == 1 }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, scanner.RefreshDB(t.Context()))
	wait.Wait()

	require.NoError(t, scanErr)
	require.Equal(t, old, scanned, "a running scan keeps its database")
	t.Setenv(fakeSleep, "")
	require.Equal(t, strconv.Itoa(fakeDailyVersion(newer)), signatureVersion(t, scanner))
}

func TestRun(t *testing.T) {
	t.Run("adopts the database, refreshes it and ends with the context", func(t *testing.T) {
		f := useFake(t)
		f.seed(seededAt())
		newer := f.published.Add(time.Hour)
		t.Setenv(fakePublished, newer.Format(time.RFC3339))
		scanner := New(f.options(WithDBRefreshInterval(time.Hour))...)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- scanner.Run(ctx) }()
		t.Cleanup(cancel)

		require.Eventually(t, func() bool {
			current := scanner.database.Load()
			return current != nil && current.missing == nil && current.signatures == fakeDailyVersion(newer)
		}, 30*time.Second, 10*time.Millisecond)
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			require.Fail(t, "Run did not end with its context")
		}
		require.Len(t, f.downloads(), 1, "one refresh per interval")
	})
	t.Run("retries a failed refresh", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeFail, "--datadir=")
		scanner := New(f.options(WithDBRefreshInterval(20 * time.Millisecond))...)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- scanner.Run(ctx) }()
		t.Cleanup(cancel)

		require.Eventually(t, func() bool { return len(f.downloads()) >= 2 }, 30*time.Second, 10*time.Millisecond)
		_, err := scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			require.Fail(t, "Run did not end with its context")
		}
	})
	t.Run("ends when clamscan cannot be started", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options(WithBinary(filepath.Join(t.TempDir(), "no-clamscan-here")))...)
		require.ErrorIs(t, scanner.Run(t.Context()), ErrNoExecutable)
	})
	t.Run("ends when freshclam cannot be started", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options(WithFreshclamBinary(filepath.Join(t.TempDir(), "no-freshclam-here")))...)
		require.ErrorIs(t, scanner.Run(t.Context()), ErrNoExecutable)
	})
}
