package trivy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// inPlace returns the build time written into the database file that is in place.
func (f *fake) inPlace(dir, file string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.cacheDir, dir, file))
	require.NoError(f.t, err)
	return string(data)
}

// requireNoStaging checks that a refresh left only the databases in the cache directory.
func (f *fake) requireNoStaging() {
	f.t.Helper()
	entries, err := os.ReadDir(f.cacheDir)
	require.NoError(f.t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(f.t, []string{"db", "java-db"}, names)
}

func downloads(runs [][]string) [][]string {
	var result [][]string
	for _, run := range runs {
		if len(run) > 1 && strings.HasPrefix(run[1], "--download-") {
			result = append(result, run)
		}
	}
	return result
}

func TestRefreshDBDownloadsIntoStagingAndSwaps(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	first := time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC)
	t.Setenv(fakeUpdatedAt, first.Format(time.RFC3339))
	scanner := New(f.options(
		WithDBRepository("registry.example.org/trivy-db:2"),
		WithJavaDBRepository("registry.example.org/trivy-java-db:1"),
	)...)

	r.NoError(scanner.RefreshDB(t.Context()), "the cache directory is created")

	runs := f.runs()
	r.Len(runs, 3)
	// Both downloads go to the same fresh directory inside the cache directory, never
	// to the cache directory itself: there Trivy would skip them for a day.
	staging := runs[0][len(runs[0])-3]
	r.Equal(f.cacheDir, filepath.Dir(staging))
	r.True(strings.HasPrefix(filepath.Base(staging), ".staging-"))
	r.Equal([]string{
		"image", "--download-db-only", "--quiet", "--skip-version-check", "--disable-telemetry",
		"--timeout", "30m0s", "--cache-dir", staging, "--db-repository", "registry.example.org/trivy-db:2",
	}, runs[0])
	r.Equal([]string{
		"image", "--download-java-db-only", "--quiet", "--skip-version-check", "--disable-telemetry",
		"--timeout", "30m0s", "--cache-dir", staging, "--java-db-repository", "registry.example.org/trivy-java-db:1",
	}, runs[1])
	r.Equal([]string{"--version", "--format", "json", "--cache-dir", f.cacheDir}, runs[2])

	f.requireNoStaging()
	r.Equal(first.Format(time.RFC3339), f.inPlace("db", "trivy.db"))
	r.Equal(first.Format(time.RFC3339), f.inPlace("java-db", "trivy-java.db"))
	capabilities, err := scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(first, capabilities.DBUpdatedAt.UTC())
	r.Equal(fakeVersion, capabilities.Version)

	// A later refresh replaces both, also when Trivy would consider them fresh.
	second := first.Add(6 * time.Hour)
	t.Setenv(fakeUpdatedAt, second.Format(time.RFC3339))
	// What an interrupted refresh left behind goes away.
	r.NoError(os.MkdirAll(filepath.Join(f.cacheDir, ".staging-123", "db"), 0o750))
	r.NoError(scanner.RefreshDB(t.Context()))

	f.requireNoStaging()
	r.Equal(second.Format(time.RFC3339), f.inPlace("db", "trivy.db"))
	r.Equal(second.Format(time.RFC3339), f.inPlace("java-db", "trivy-java.db"))
	capabilities, err = scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(second, capabilities.DBUpdatedAt.UTC())
}

func TestAFailedRefreshKeepsWhatIsThere(t *testing.T) {
	t.Run("the scanner stays ready on the databases it has", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := f.ready()
		t.Setenv(fakeFail, "--download-")

		err := scanner.RefreshDB(t.Context())
		var toolError *scan.ToolError
		r.ErrorAs(err, &toolError)
		r.ErrorContains(err, "download the vulnerability database")
		r.ErrorContains(err, "download the Java index database")
		r.Len(downloads(f.runs()), 2)

		f.requireNoStaging()
		r.Equal(fakeBuilt.Format(time.RFC3339), f.inPlace("db", "trivy.db"))
		capabilities, err := scanner.Capabilities(t.Context())
		r.NoError(err)
		r.Equal(fakeBuilt, capabilities.DBUpdatedAt.UTC())
		_, err = scanner.Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
		})
		r.NoError(err)
	})

	t.Run("a scanner starting up keeps the database it could get", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := New(f.options()...)
		t.Setenv(fakeFail, "--download-java-db-only")

		err := scanner.RefreshDB(t.Context())
		r.ErrorContains(err, "download the Java index database")
		r.NotContains(err.Error(), "vulnerability database")

		_, err = os.Stat(filepath.Join(f.cacheDir, "db", "metadata.json"))
		r.NoError(err)
		_, err = scanner.Capabilities(t.Context())
		r.ErrorIs(err, ErrNotReady)
		r.ErrorContains(err, "there is no Java index database")

		// The next refresh completes it.
		t.Setenv(fakeFail, "")
		r.NoError(scanner.RefreshDB(t.Context()))
		_, err = scanner.Capabilities(t.Context())
		r.NoError(err)
		f.requireNoStaging()
	})
}

func TestRefreshDBSwapsWhileNoScanRuns(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	scanner := f.ready()
	later := fakeBuilt.Add(6 * time.Hour)
	t.Setenv(fakeUpdatedAt, later.Format(time.RFC3339))
	t.Setenv(fakeSleep, "sbom:700ms")

	type scanned struct {
		report *scan.Report
		err    error
		at     time.Time
	}
	scans := make(chan scanned, 1)
	go func() {
		report, err := scanner.Scan(context.Background(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
		})
		scans <- scanned{report: report, err: err, at: time.Now()}
	}()
	// The scan has started its first of two runs.
	r.Eventually(func() bool { return len(f.commands("sbom")) == 1 }, 10*time.Second, 5*time.Millisecond)

	r.NoError(scanner.RefreshDB(t.Context()))
	refreshed := time.Now()

	first := <-scans
	r.NoError(first.err)
	r.False(refreshed.Before(first.at), "the databases are swapped after the running scan has ended")
	// The scan saw one database from its first run to its last, and says which.
	r.Equal(fakeBuilt, first.report.DBUpdatedAt.UTC())
	r.Len(first.report.Results, 2)

	t.Setenv(fakeSleep, "")
	second, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
	})
	r.NoError(err)
	r.Equal(later, second.DBUpdatedAt.UTC())
}

// run starts Run and returns the function that stops it and gives its result.
func run(t *testing.T, scanner *Scanner) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- scanner.Run(ctx) }()
	stopped := false
	stop = func() error {
		stopped = true
		cancel()
		select {
		case err := <-result:
			return err
		case <-time.After(30 * time.Second):
			t.Error("Run did not end with its context")
			return nil
		}
	}
	t.Cleanup(func() {
		if !stopped {
			_ = stop()
		}
	})
	return stop
}

func TestRun(t *testing.T) {
	t.Run("downloads the databases when there are none", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := scanner.Capabilities(t.Context())
			assert.NoError(c, err)
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, stop())
		require.Len(t, downloads(f.runs()), 2)
		f.requireNoStaging()
	})

	t.Run("is ready at once on databases an earlier process downloaded, and leaves them until they are due", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt, time.Now().Add(-time.Hour))
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			capabilities, err := scanner.Capabilities(t.Context())
			if assert.NoError(c, err) {
				assert.Equal(c, fakeBuilt, capabilities.DBUpdatedAt.UTC())
			}
		}, 10*time.Second, 10*time.Millisecond)
		time.Sleep(100 * time.Millisecond)
		require.NoError(t, stop())
		// Downloaded an hour ago, refreshed every six: nothing to do yet.
		require.Empty(t, downloads(f.runs()))
	})

	t.Run("downloads again what was downloaded longer ago than the interval, and then at the interval", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt, time.Now().Add(-7*time.Hour))
		later := fakeBuilt.Add(24 * time.Hour)
		t.Setenv(fakeUpdatedAt, later.Format(time.RFC3339))
		scanner := New(f.options(WithDBRefreshInterval(200 * time.Millisecond))...)
		stop := run(t, scanner)

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			capabilities, err := scanner.Capabilities(t.Context())
			if assert.NoError(c, err) {
				assert.Equal(c, later, capabilities.DBUpdatedAt.UTC())
			}
			// Two databases per refresh: at least three refreshes.
			assert.GreaterOrEqual(c, len(downloads(f.runs())), 6)
		}, 20*time.Second, 20*time.Millisecond)
		require.NoError(t, stop())
	})

	t.Run("tries again after a failed refresh", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeFail, "--download-")
		// The first retry comes after the interval when that is shorter than a minute.
		scanner := New(f.options(WithDBRefreshInterval(50 * time.Millisecond))...)
		stop := run(t, scanner)

		require.Eventually(t, func() bool { return len(downloads(f.runs())) >= 4 }, 20*time.Second, 10*time.Millisecond)
		_, err := scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)

		require.NoError(t, os.Unsetenv(fakeFail))
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := scanner.Capabilities(t.Context())
			assert.NoError(c, err)
		}, 20*time.Second, 10*time.Millisecond)
		require.NoError(t, stop())
	})

	t.Run("ends with its context while a download runs", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeSleep, "--download-db-only:1m")
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.Eventually(t, func() bool { return len(downloads(f.runs())) == 1 }, 10*time.Second, 10*time.Millisecond)
		started := time.Now()
		require.NoError(t, stop())
		require.Less(t, time.Since(started), 20*time.Second)
	})

	t.Run("fails without a trivy executable", func(t *testing.T) {
		for name, binary := range map[string]string{
			"a path":         filepath.Join(t.TempDir(), "no-trivy-here"),
			"a name on PATH": "no-trivy-with-this-name-is-installed",
		} {
			t.Run(name, func(t *testing.T) {
				scanner := New(WithBinary(binary), WithCacheDir(t.TempDir()))
				err := scanner.Run(t.Context())
				require.ErrorIs(t, err, ErrNoExecutable)
				if !strings.ContainsRune(binary, filepath.Separator) {
					require.ErrorIs(t, err, exec.ErrNotFound)
				}

				require.ErrorIs(t, scanner.LoadDB(t.Context()), ErrNoExecutable)
				require.ErrorIs(t, scanner.RefreshDB(t.Context()), ErrNoExecutable)
				_, err = scanner.Capabilities(t.Context())
				require.ErrorIs(t, err, ErrNotReady)
			})
		}
	})
}
