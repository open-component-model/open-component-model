package trivy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// seedVulnerabilityDB puts the vulnerability database alone into the cache directory.
func (f *fake) seedVulnerabilityDB(updatedAt, downloadedAt time.Time) {
	f.t.Helper()
	require.NoError(f.t, writeFakeDB(f.cacheDir, "db", "trivy.db", updatedAt, downloadedAt))
}

func sbomRequest(t *testing.T) scan.Request {
	t.Helper()
	return scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	}
}

func TestOptionalJavaDBConformance(t *testing.T) {
	f := useFake(t)
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		f.seedVulnerabilityDB(fakeBuilt, time.Now().UTC())
		scanner := New(f.options(WithOptionalJavaDB())...)
		require.NoError(t, scanner.LoadDB(t.Context()))
		return scanner
	}, scantest.NewFixtures(t))
}

func TestOptionalJavaDB(t *testing.T) {
	t.Run("the scanner is ready with the vulnerability database alone", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seedVulnerabilityDB(fakeBuilt, time.Now().UTC())

		scanner := New(f.options(WithOptionalJavaDB())...)
		r.NoError(scanner.LoadDB(t.Context()))
		capabilities, err := scanner.Capabilities(t.Context())
		r.NoError(err)
		r.Equal(fakeBuilt, capabilities.DBUpdatedAt.UTC())
		report, err := scanner.Scan(t.Context(), sbomRequest(t))
		r.NoError(err)
		r.Len(report.Results, 1)

		// Without the option the same cache directory is not enough.
		required := New(f.options()...)
		r.ErrorIs(required.LoadDB(t.Context()), ErrNotReady)
		_, err = required.Capabilities(t.Context())
		r.ErrorContains(err, "there is no Java index database in "+f.cacheDir)
	})

	t.Run("a refresh downloads the vulnerability database only", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		t.Setenv(fakeUpdatedAt, fakeBuilt.Format(time.RFC3339))
		scanner := New(f.options(WithOptionalJavaDB())...)

		r.NoError(scanner.RefreshDB(t.Context()))

		runs := downloads(f.runs())
		r.Len(runs, 1)
		r.Equal("--download-db-only", runs[0][1])
		entries, err := os.ReadDir(f.cacheDir)
		r.NoError(err)
		r.Len(entries, 1)
		r.Equal("db", entries[0].Name())
		_, err = scanner.Capabilities(t.Context())
		r.NoError(err)
	})

	t.Run("a refresh of trivy's own cache downloads the vulnerability database only", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		t.Setenv(fakeDefaultCache, f.cacheDir)
		scanner := New(WithBinary(os.Args[0]), WithTempDir(f.tempDir), WithOptionalJavaDB())

		r.NoError(scanner.RefreshDB(t.Context()))

		runs := downloads(f.runs())
		r.Len(runs, 1)
		r.Equal("--download-db-only", runs[0][1])
		r.NotContains(runs[0], "--cache-dir")
		_, err := scanner.Capabilities(t.Context())
		r.NoError(err)
	})

	t.Run("a scan that needs the Java index database says so", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seedVulnerabilityDB(fakeBuilt, time.Now().UTC())
		scanner := New(f.options(WithOptionalJavaDB())...)
		r.NoError(scanner.LoadDB(t.Context()))
		t.Setenv(fakeJavaArchive, "1")

		report, err := scanner.Scan(t.Context(), sbomRequest(t))
		r.Nil(report)
		r.ErrorIs(err, ErrJavaDBRequired)
		var toolError *scan.ToolError
		r.ErrorAs(err, &toolError)
		r.Contains(toolError.Stderr, "Unable to initialize the Java DB")
		r.ErrorContains(err, "trivy sbom")
		f.requireEmptyTemp()
	})

	t.Run("another failure of trivy is not taken for a missing Java index database", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seedVulnerabilityDB(fakeBuilt, time.Now().UTC())
		scanner := New(f.options(WithOptionalJavaDB())...)
		r.NoError(scanner.LoadDB(t.Context()))
		t.Setenv(fakeFail, "sbom")

		_, err := scanner.Scan(t.Context(), sbomRequest(t))
		var toolError *scan.ToolError
		r.ErrorAs(err, &toolError)
		r.NotErrorIs(err, ErrJavaDBRequired)
	})

	t.Run("a Java index database that is there is used and left alone", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt, time.Now().UTC())
		scanner := New(f.options(WithOptionalJavaDB())...)
		r.NoError(scanner.LoadDB(t.Context()))
		t.Setenv(fakeJavaArchive, "1")

		_, err := scanner.Scan(t.Context(), sbomRequest(t))
		r.NoError(err)

		later := fakeBuilt.Add(24 * time.Hour)
		t.Setenv(fakeUpdatedAt, later.Format(time.RFC3339))
		f.reset()
		r.NoError(scanner.RefreshDB(t.Context()))
		r.Len(downloads(f.runs()), 1)
		r.Equal(later.Format(time.RFC3339), f.inPlace("db", "trivy.db"))
		r.Equal(fakeBuilt.Format(time.RFC3339), f.inPlace("java-db", "trivy-java.db"))
		f.requireNoStaging()
	})
}

func TestRefreshDue(t *testing.T) {
	hours := func(n int) time.Time { return time.Now().UTC().Add(-time.Duration(n) * time.Hour) }
	tests := []struct {
		name string
		// vulnerabilityDB and javaDB say when the database was downloaded; zero: it is
		// not there.
		vulnerabilityDB, javaDB time.Time
		options                 []Option
		notLoaded               bool
		due                     bool
	}{
		{name: "databases that were not looked at", vulnerabilityDB: hours(1), javaDB: hours(1), notLoaded: true, due: true},
		{name: "no database", due: true},
		{name: "no Java index database", vulnerabilityDB: hours(1), due: true},
		{name: "both downloaded within the interval", vulnerabilityDB: hours(1), javaDB: hours(5)},
		{name: "vulnerability database downloaded before the interval", vulnerabilityDB: hours(7), javaDB: hours(1), due: true},
		{name: "Java index database downloaded before the interval", vulnerabilityDB: hours(1), javaDB: hours(7), due: true},
		{
			name:            "a shorter interval",
			vulnerabilityDB: hours(2), javaDB: hours(2),
			options: []Option{WithDBRefreshInterval(time.Hour)},
			due:     true,
		},
		{
			name:            "a longer interval",
			vulnerabilityDB: hours(7), javaDB: hours(7),
			options: []Option{WithDBRefreshInterval(24 * time.Hour)},
		},
		{
			name:            "optional Java index database: not there",
			vulnerabilityDB: hours(1),
			options:         []Option{WithOptionalJavaDB()},
		},
		{
			name:            "optional Java index database: an old one does not count",
			vulnerabilityDB: hours(1), javaDB: hours(1000),
			options: []Option{WithOptionalJavaDB()},
		},
		{
			name:            "optional Java index database: vulnerability database downloaded before the interval",
			vulnerabilityDB: hours(7),
			options:         []Option{WithOptionalJavaDB()},
			due:             true,
		},
		{name: "optional Java index database: no database", options: []Option{WithOptionalJavaDB()}, due: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := useFake(t)
			if !tt.vulnerabilityDB.IsZero() {
				require.NoError(t, writeFakeDB(f.cacheDir, "db", "trivy.db", fakeBuilt, tt.vulnerabilityDB))
			}
			if !tt.javaDB.IsZero() {
				require.NoError(t, writeFakeDB(f.cacheDir, "java-db", "trivy-java.db", fakeBuilt, tt.javaDB))
			}
			scanner := New(f.options(tt.options...)...)
			if !tt.notLoaded {
				// Whether the databases are complete is not the question here.
				_ = scanner.LoadDB(t.Context())
			}
			f.reset()

			require.Equal(t, tt.due, scanner.RefreshDue())
			require.Empty(t, f.runs(), "RefreshDue runs no command")
		})
	}

	t.Run("not due after a refresh", func(t *testing.T) {
		f := useFake(t)
		scanner := New(f.options()...)
		require.True(t, scanner.RefreshDue())
		require.NoError(t, scanner.RefreshDB(t.Context()))
		require.False(t, scanner.RefreshDue())
		_, err := os.Stat(filepath.Join(f.cacheDir, "java-db", "metadata.json"))
		require.NoError(t, err)
	})
}
