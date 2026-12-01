package trivy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/scan"
	trivyv1alpha1 "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

// TestErrNotReadyIsTheOneOfTheScanLibrary: what a scanner service looks for to answer
// "not ready" is scan.ErrNotReady, and the error of the driver matches it.
func TestErrNotReadyIsTheOneOfTheScanLibrary(t *testing.T) {
	require.ErrorIs(t, ErrNotReady, scan.ErrNotReady)
	require.Equal(t, "trivy is not ready", ErrNotReady.Error())

	f := useFake(t)
	scanner := New(f.options()...)
	_, err := scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, ErrNotReady)
	require.ErrorIs(t, err, scan.ErrNotReady)
	_, err = scanner.Scan(t.Context(), sbomRequest(t))
	require.ErrorIs(t, err, scan.ErrNotReady)
	require.ErrorIs(t, scanner.LoadDB(t.Context()), scan.ErrNotReady)
}

// TestNotReadyWithAnOldVulnerabilityDatabase: a scanner whose refreshes keep failing
// stops answering with what an old database knows.
func TestNotReadyWithAnOldVulnerabilityDatabase(t *testing.T) {
	old := time.Now().UTC().Add(-121 * time.Hour).Truncate(time.Second)

	t.Run("beyond the default of 120 hours", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(old, time.Now().UTC())
		scanner := New(f.options()...)

		err := scanner.LoadDB(t.Context())
		r.ErrorIs(err, ErrNotReady)
		r.ErrorContains(err, "the vulnerability database in "+f.cacheDir+" was built 121h")
		r.ErrorContains(err, "the maximum age is 120h0m0s")
		_, err = scanner.Capabilities(t.Context())
		r.ErrorIs(err, ErrNotReady)
		_, err = scanner.Scan(t.Context(), sbomRequest(t))
		r.ErrorIs(err, ErrNotReady)
		r.True(scanner.RefreshDue(), "a refresh is what helps")

		// A refresh that brings a database of an acceptable age makes it ready again.
		t.Setenv(fakeUpdatedAt, fakeBuilt.Format(time.RFC3339))
		r.NoError(scanner.RefreshDB(t.Context()))
		capabilities, err := scanner.Capabilities(t.Context())
		r.NoError(err)
		r.Equal(fakeBuilt, capabilities.DBUpdatedAt.UTC())
	})

	t.Run("a database gets too old while the scanner runs", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		built := time.Now().UTC().Add(-time.Hour)
		f.seed(built, time.Now().UTC())
		// The limit is reached a moment after the database was looked at.
		scanner := New(f.options(WithDBMaxAge(time.Hour + 300*time.Millisecond))...)
		if err := scanner.LoadDB(t.Context()); err != nil {
			// A slow machine: the moment has passed already.
			r.ErrorIs(err, ErrNotReady)
		}
		f.reset()
		r.Eventually(func() bool {
			_, err := scanner.Capabilities(t.Context())
			return err != nil
		}, 10*time.Second, 20*time.Millisecond)
		_, err := scanner.Capabilities(t.Context())
		r.ErrorIs(err, scan.ErrNotReady)
		r.Empty(f.runs(), "the age is checked against the clock, not by running trivy")
	})

	t.Run("a refresh that brings an old database leaves the scanner not ready", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		t.Setenv(fakeUpdatedAt, old.Format(time.RFC3339))
		scanner := New(f.options()...)
		r.ErrorIs(scanner.RefreshDB(t.Context()), ErrNotReady)
		r.True(scanner.RefreshDue())
	})

	t.Run("the limit of the configuration", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		f.seed(fakeBuilt, time.Now().UTC())

		cfg, err := trivyv1alpha1.LookupConfig(nil)
		r.NoError(err)
		cfg.Binary = os.Args[0]
		r.Equal(120*time.Hour, time.Duration(*cfg.DBMaxAge))
		r.NoError(New(f.options(WithConfig(cfg))...).LoadDB(t.Context()), "two days are within the default")

		cfg.DBMaxAge = typesv1.NewDuration(24 * time.Hour)
		short := New(f.options(WithConfig(cfg))...)
		r.Equal(24*time.Hour, short.maxAge)
		r.ErrorContains(short.LoadDB(t.Context()), "the maximum age is 24h0m0s")
	})

	t.Run("without a limit a database of any age is scanned with", func(t *testing.T) {
		r := require.New(t)
		f := useFake(t)
		ancient := time.Now().UTC().Add(-10000 * time.Hour).Truncate(time.Second)
		f.seed(ancient, time.Now().UTC())

		cfg, err := trivyv1alpha1.LookupConfig(nil)
		r.NoError(err)
		cfg.Binary = os.Args[0]
		// Whatever the order of the options, and whatever else sets a limit.
		for _, options := range [][]Option{
			{WithoutDBMaxAge()},
			{WithoutDBMaxAge(), WithConfig(cfg)},
			{WithConfig(cfg), WithoutDBMaxAge()},
			{WithoutDBMaxAge(), WithDBMaxAge(time.Hour)},
		} {
			scanner := New(f.options(options...)...)
			r.NoError(scanner.LoadDB(t.Context()))
			report, err := scanner.Scan(t.Context(), sbomRequest(t))
			r.NoError(err)
			r.Equal(ancient, report.DBUpdatedAt.UTC(), "the report says how old the database is")
		}
	})
}

// TestReportNamesTheVersionOfTrivy: the report carries the version its Capabilities
// had when the scan ran.
func TestReportNamesTheVersionOfTrivy(t *testing.T) {
	f := useFake(t)
	scanner := f.ready()
	report, err := scanner.Scan(t.Context(), sbomRequest(t))
	require.NoError(t, err)
	require.Equal(t, fakeVersion, report.ScannerVersion)
	capabilities, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, capabilities.Version, report.ScannerVersion)
}

// TestATemporaryDirectoryIsResolvedOnce: trivy is pointed at absolute paths whatever
// the working directory becomes, as grype is.
func TestATemporaryDirectoryIsResolvedOnce(t *testing.T) {
	r := require.New(t)
	f := useFake(t)
	base := t.TempDir()
	t.Chdir(base)
	r.NoError(os.Mkdir("work", 0o750))
	scanner := f.ready(WithTempDir("work"))
	r.True(filepath.IsAbs(scanner.tempDir), scanner.tempDir)
	r.Equal("work", filepath.Base(scanner.tempDir))
	r.NoError(scanner.tempDirErr)

	// The working directory changes; the scanner keeps the directory it resolved.
	t.Chdir(t.TempDir())
	_, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("an executable"))}}},
	})
	r.NoError(err)
	runs := f.commands("rootfs")
	r.Len(runs, 1)
	path := runs[0][len(runs[0])-1]
	r.True(filepath.IsAbs(path), path)
	entries, err := os.ReadDir(filepath.Join(base, "work"))
	r.NoError(err)
	r.Empty(entries, "a scan removes what it laid out")

	// Without a directory it is the system's, resolved as well.
	r.True(filepath.IsAbs(New().tempDir))

	// A directory that could not be resolved fails every scan, and says why.
	scanner.tempDirErr = os.ErrInvalid
	_, err = scanner.Scan(t.Context(), sbomRequest(t))
	r.ErrorIs(err, os.ErrInvalid)
}
