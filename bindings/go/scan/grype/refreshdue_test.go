package grype

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// noteUpdateCheck writes the note Grype leaves beside a database when "grype db update"
// has looked for a newer one.
func (f *fake) noteUpdateCheck(at time.Time) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(filepath.Join(f.cacheDir, fakeSchema, updateCheckFile),
		[]byte(at.UTC().Format(time.RFC3339)+"\n"), 0o600))
}

// TestErrNotReadyIsTheOneOfTheScanLibrary: what a scanner service looks for to answer
// "not ready" is scan.ErrNotReady, and the error of the driver matches it.
func TestErrNotReadyIsTheOneOfTheScanLibrary(t *testing.T) {
	require.ErrorIs(t, ErrNotReady, scan.ErrNotReady)
	require.Equal(t, "grype is not ready", ErrNotReady.Error())

	f := useFake(t)
	scanner := New(f.options()...)
	_, err := scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, ErrNotReady)
	require.ErrorIs(t, err, scan.ErrNotReady)
	require.ErrorIs(t, scanner.LoadDB(t.Context()), scan.ErrNotReady)

	// A database that passes the maximum age while the scanner runs.
	f.seed(time.Now().UTC().Add(-time.Hour))
	aging := New(f.options(WithDBMaxAge(time.Hour + 300*time.Millisecond))...)
	if err := aging.LoadDB(t.Context()); err != nil {
		require.ErrorIs(t, err, scan.ErrNotReady)
	}
	request := scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	}
	require.Eventually(t, func() bool {
		_, err := aging.Scan(t.Context(), request)
		return errors.Is(err, scan.ErrNotReady)
	}, 10*time.Second, 20*time.Millisecond)
}

func TestRefreshDue(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().UTC().Add(-d) }

	t.Run("before the database was looked at, and without one", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := New(f.options()...)
		r.True(scanner.RefreshDue())
		r.ErrorIs(scanner.LoadDB(t.Context()), ErrNotReady)
		f.reset()
		r.True(scanner.RefreshDue())
		r.Empty(f.runs(), "RefreshDue runs no command")
	})

	t.Run("a database nothing is known about", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		scanner := f.ready()
		r.True(scanner.RefreshDue(), "nobody says when it was last made sure that it is the newest")
	})

	t.Run("a database that is older than the maximum age", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(ago(121 * time.Hour))
		f.noteUpdateCheck(ago(time.Minute))
		scanner := New(f.options()...)
		r.ErrorIs(scanner.LoadDB(t.Context()), ErrNotReady)
		r.True(scanner.RefreshDue())
	})

	t.Run("grype noted an update within the interval", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt())
		f.noteUpdateCheck(ago(5 * time.Hour))
		scanner := New(f.options()...)
		r.NoError(scanner.LoadDB(t.Context()))
		f.reset()
		r.False(scanner.RefreshDue())
		r.Empty(f.runs(), "RefreshDue runs no command")

		r.True(New(f.options(WithDBRefreshInterval(time.Hour))...).RefreshDue(), "not loaded")
		shorter := New(f.options(WithDBRefreshInterval(time.Hour))...)
		r.NoError(shorter.LoadDB(t.Context()))
		r.True(shorter.RefreshDue(), "a shorter interval has passed")
	})

	t.Run("grype noted an update before the interval", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt())
		f.noteUpdateCheck(ago(7 * time.Hour))
		scanner := New(f.options()...)
		r.NoError(scanner.LoadDB(t.Context()))
		r.True(scanner.RefreshDue())
	})

	t.Run("not due after a refresh that found nothing newer, in this process and in the next", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt())
		publish(t, f.built)
		scanner := New(f.options()...)
		r.NoError(scanner.LoadDB(t.Context()))
		r.True(scanner.RefreshDue())

		r.NoError(scanner.RefreshDB(t.Context()))
		r.False(scanner.RefreshDue())

		// The next process finds the note of the check in the cache directory, and does
		// not ask again.
		next := New(f.options()...)
		r.NoError(next.LoadDB(t.Context()))
		f.reset()
		r.False(next.RefreshDue())
		r.Empty(f.runs())

		// Until the interval has passed.
		r.NoError(os.WriteFile(filepath.Join(f.cacheDir, checkedFile), []byte(ago(7*time.Hour).Format(time.RFC3339)), 0o600))
		later := New(f.options()...)
		r.NoError(later.LoadDB(t.Context()))
		r.True(later.RefreshDue())
	})

	t.Run("not due after a refresh that downloaded", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		publish(t, fakeBuilt())
		scanner := New(f.options()...)
		r.True(scanner.RefreshDue())
		r.NoError(scanner.RefreshDB(t.Context()))
		r.False(scanner.RefreshDue())
	})

	t.Run("a refresh that fails stays due", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt())
		scanner := New(f.options()...)
		r.NoError(scanner.LoadDB(t.Context()))
		t.Setenv(fakeFail, "db check")
		r.Error(scanner.RefreshDB(t.Context()))
		r.True(scanner.RefreshDue())
	})

	t.Run("without a cache directory it is the note of grype that counts", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		t.Setenv(fakeDefaultCache, f.cacheDir)
		f.seed(fakeBuilt())
		f.noteUpdateCheck(ago(time.Hour))
		scanner := New(WithBinary(os.Args[0]), WithTempDir(f.tempDir))
		r.NoError(scanner.LoadDB(t.Context()))
		r.False(scanner.RefreshDue())

		f.noteUpdateCheck(ago(7 * time.Hour))
		r.NoError(scanner.LoadDB(t.Context()))
		r.True(scanner.RefreshDue())
		publish(t, f.built)
		r.NoError(scanner.RefreshDB(t.Context()))
		r.False(scanner.RefreshDue(), "the update of this process counts")
		_, err := os.Stat(filepath.Join(f.cacheDir, checkedFile))
		r.ErrorIs(err, os.ErrNotExist, "nothing is written into the cache directory of grype")
	})
}

// TestReportNamesTheVersionOfGrype: the report carries the version its Capabilities
// had when the scan ran.
func TestReportNamesTheVersionOfGrype(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	require.NoError(t, err)
	require.Equal(t, fakeVersion, report.ScannerVersion)

	// A directory that could not be resolved fails every scan, and says why.
	scanner.tempDirErr = os.ErrInvalid
	_, err = scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts[:1]},
	})
	require.ErrorIs(t, err, os.ErrInvalid)
}
