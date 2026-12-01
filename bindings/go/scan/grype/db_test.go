package grype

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
func (f *fake) inPlace() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.cacheDir, fakeSchema, fakeDBFile))
	require.NoError(f.t, err)
	return string(data)
}

// requireNoStaging checks that a refresh left only the database in the cache directory.
func (f *fake) requireNoStaging() {
	f.t.Helper()
	entries, err := os.ReadDir(f.cacheDir)
	require.NoError(f.t, err)
	var names []string
	for _, entry := range entries {
		// The note of the last check for a newer database is no leftover.
		if entry.Name() != checkedFile {
			names = append(names, entry.Name())
		}
	}
	require.Equal(f.t, []string{fakeSchema}, names)
}

// publish makes the fake offer a database built at the given time for download.
func publish(t *testing.T, built time.Time) {
	t.Helper()
	t.Setenv(fakePublished, built.Format(time.RFC3339))
}

func TestRefreshDBDownloadsANewerDatabaseIntoStagingAndSwaps(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	first := fakeBuilt()
	publish(t, first)
	scanner := New(f.options(WithDBUpdateURL("https://mirror.example.org/databases"))...)

	r.NoError(scanner.RefreshDB(t.Context()), "the cache directory is created")

	runs := f.runs()
	r.Len(runs, 4)
	// Grype is asked whether there is something newer than what is in place.
	r.Equal([]string{"db", "check"}, runs[0].Args)
	r.Equal(f.cacheDir, runs[0].Env["GRYPE_DB_CACHE_DIR"])
	// The download goes to a fresh directory inside the cache directory, never to the
	// cache directory itself: there a scan could meet a database that is half replaced.
	r.Equal([]string{"db", "update"}, runs[1].Args)
	staging := runs[1].Env["GRYPE_DB_CACHE_DIR"]
	r.Equal(f.cacheDir, filepath.Dir(staging))
	r.True(strings.HasPrefix(filepath.Base(staging), ".staging-"))
	r.Equal(map[string]string{
		"GRYPE_DB_AUTO_UPDATE":             "false",
		"GRYPE_CHECK_FOR_APP_UPDATE":       "false",
		"GRYPE_DB_MAX_ALLOWED_BUILT_AGE":   "120h0m0s",
		"GRYPE_DB_UPDATE_DOWNLOAD_TIMEOUT": "30m0s",
		"GRYPE_DB_CACHE_DIR":               staging,
		"GRYPE_DB_UPDATE_URL":              "https://mirror.example.org/databases",
	}, runs[1].Env)
	// What is in place afterwards is looked at.
	r.Equal([]string{"version", "-o", "json"}, runs[2].Args)
	r.Equal([]string{"db", "status", "-o", "json"}, runs[3].Args)
	r.Equal(f.cacheDir, runs[3].Env["GRYPE_DB_CACHE_DIR"])

	f.requireNoStaging()
	r.Equal(first.Format(time.RFC3339), f.inPlace())
	capabilities, err := scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(first, capabilities.DBUpdatedAt.UTC())
	r.Equal(fakeVersion, capabilities.Version)

	// Without a newer database nothing is downloaded, and nothing is looked at again.
	f.reset()
	r.NoError(scanner.RefreshDB(t.Context()))
	r.Equal([][]string{{"db", "check"}}, f.commands())
	f.requireNoStaging()

	// A newer database replaces the one in place.
	second := first.Add(time.Hour)
	publish(t, second)
	// What an interrupted refresh left behind goes away.
	r.NoError(os.MkdirAll(filepath.Join(f.cacheDir, ".staging-123", fakeSchema), 0o750))
	f.reset()
	r.NoError(scanner.RefreshDB(t.Context()))
	r.Len(f.commands("db", "update"), 1)

	f.requireNoStaging()
	r.Equal(second.Format(time.RFC3339), f.inPlace())
	capabilities, err = scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(second, capabilities.DBUpdatedAt.UTC())
}

func TestRefreshDBLooksAtADatabaseThatIsAlreadyTheNewest(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	f.seed(fakeBuilt())
	publish(t, f.built)
	scanner := New(f.options()...)

	r.NoError(scanner.RefreshDB(t.Context()))
	r.Equal([][]string{{"db", "check"}, {"version", "-o", "json"}, {"db", "status", "-o", "json"}}, f.commands())
	capabilities, err := scanner.Capabilities(t.Context())
	r.NoError(err)
	r.Equal(f.built, capabilities.DBUpdatedAt.UTC())
}

func TestAFailedRefreshKeepsWhatIsThere(t *testing.T) {
	tests := []struct {
		name    string
		fail    string
		wantErr string
		updates int
	}{
		{name: "the download fails", fail: "db update", wantErr: "download the vulnerability database", updates: 1},
		{name: "the listing cannot be read", fail: "db check", wantErr: "look for a newer vulnerability database"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			f := useFake(t)
			scanner := f.ready()
			t.Setenv(fakeFail, tc.fail)

			err := scanner.RefreshDB(t.Context())
			var toolError *scan.ToolError
			r.ErrorAs(err, &toolError)
			r.ErrorContains(err, tc.wantErr)
			r.Len(f.commands("db", "update"), tc.updates)

			f.requireNoStaging()
			r.Equal(f.built.Format(time.RFC3339), f.inPlace())
			capabilities, err := scanner.Capabilities(t.Context())
			r.NoError(err)
			r.Equal(f.built, capabilities.DBUpdatedAt.UTC())
			_, err = scanner.Scan(t.Context(), scan.Request{
				Resource: resource,
				Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts},
			})
			r.NoError(err)
		})
	}

	t.Run("a scanner starting up stays not ready", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := New(f.options()...)
		t.Setenv(fakeFail, "db update")

		r.ErrorContains(scanner.RefreshDB(t.Context()), "download the vulnerability database")
		_, err := scanner.Capabilities(t.Context())
		r.ErrorIs(err, ErrNotReady)

		// The next refresh gets it.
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
	later := f.built.Add(time.Hour)
	publish(t, later)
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
	r.Eventually(func() bool { return len(f.scans()) == 1 }, 10*time.Second, 5*time.Millisecond)

	r.NoError(scanner.RefreshDB(t.Context()))
	refreshed := time.Now()

	first := <-scans
	r.NoError(first.err)
	r.False(refreshed.Before(first.at), "the database is swapped after the running scan has ended")
	// The scan saw one database from its first run to its last, and says which.
	r.Equal(f.built, first.report.DBUpdatedAt.UTC())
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
	t.Run("downloads the database when there is none", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := scanner.Capabilities(t.Context())
			assert.NoError(c, err)
		}, 20*time.Second, 10*time.Millisecond)
		require.NoError(t, stop())
		require.Len(t, f.commands("db", "update"), 1)
		f.requireNoStaging()
	})

	t.Run("is ready at once on a database an earlier process downloaded, and downloads nothing while it is the newest", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt())
		publish(t, f.built)
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			capabilities, err := scanner.Capabilities(t.Context())
			if assert.NoError(c, err) {
				assert.Equal(c, f.built, capabilities.DBUpdatedAt.UTC())
			}
			// It has asked for a newer one right away.
			assert.Len(c, f.commands("db", "check"), 1)
		}, 20*time.Second, 10*time.Millisecond)
		require.NoError(t, stop())
		require.Empty(t, f.commands("db", "update"))
	})

	t.Run("looks for a newer database at the interval, and downloads one that appears", func(t *testing.T) {
		f := useFake(t)
		f.seed(fakeBuilt())
		publish(t, f.built)
		scanner := New(f.options(WithDBRefreshInterval(100 * time.Millisecond))...)
		stop := run(t, scanner)

		require.Eventually(t, func() bool { return len(f.commands("db", "check")) >= 3 }, 20*time.Second, 20*time.Millisecond)
		require.Empty(t, f.commands("db", "update"))

		later := f.built.Add(time.Hour)
		publish(t, later)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			capabilities, err := scanner.Capabilities(t.Context())
			if assert.NoError(c, err) {
				assert.Equal(c, later, capabilities.DBUpdatedAt.UTC())
			}
		}, 20*time.Second, 20*time.Millisecond)
		require.NoError(t, stop())
		require.Len(t, f.commands("db", "update"), 1)
	})

	t.Run("tries again after a failed refresh", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeFail, "db update")
		// The first retry comes after the interval when that is shorter than a minute.
		scanner := New(f.options(WithDBRefreshInterval(50 * time.Millisecond))...)
		stop := run(t, scanner)

		require.Eventually(t, func() bool { return len(f.commands("db", "update")) >= 2 }, 20*time.Second, 10*time.Millisecond)
		_, err := scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)

		t.Setenv(fakeFail, "")
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := scanner.Capabilities(t.Context())
			assert.NoError(c, err)
		}, 20*time.Second, 10*time.Millisecond)
		require.NoError(t, stop())
	})

	t.Run("ends with its context while a download runs", func(t *testing.T) {
		f := useFake(t)
		t.Setenv(fakeSleep, "db update:1m")
		scanner := New(f.options()...)
		stop := run(t, scanner)

		require.Eventually(t, func() bool { return len(f.commands("db", "update")) == 1 }, 20*time.Second, 10*time.Millisecond)
		started := time.Now()
		require.NoError(t, stop())
		require.Less(t, time.Since(started), 20*time.Second)
	})

	t.Run("fails without a grype executable", func(t *testing.T) {
		for name, binary := range map[string]string{
			"a path":         filepath.Join(t.TempDir(), "no-grype-here"),
			"a name on PATH": "no-grype-with-this-name-is-installed",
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
