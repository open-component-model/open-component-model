package componentversion_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeOldTrivyDatabase puts a vulnerability database into the cache directory of the fake trivy
// that was built and downloaded the given time ago.
func writeOldTrivyDatabase(t *testing.T, cacheDir string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age).UTC().Format(time.RFC3339)
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "db"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "db", "metadata.json"),
		[]byte(`{"Version":2,"UpdatedAt":"`+at+`","DownloadedAt":"`+at+`"}`), 0o600))
}

// TestScanWithAnOldDatabase: a vulnerability database beyond its maximum age is not
// scanned with, but replaced; --skip-db-update scans with what is there, whatever its
// age.
func TestScanWithAnOldDatabase(t *testing.T) {
	const downloading = "downloading scanner databases, this can take a few minutes databases=vulnerability database scanner=trivy"
	ref := appReferenceInNewRepository(t)

	t.Run("it is downloaded again", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t)
		writeOldTrivyDatabase(t, cacheDir, 30*24*time.Hour)

		document, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg)
		r.NoError(err)
		r.Contains(logged, downloading)
		r.Equal("succeeded", document.Results[0].Status)
		r.WithinDuration(time.Now(), *document.Scanner.DBUpdatedAt, time.Minute)
	})

	t.Run("with --skip-db-update it is used all the same", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t)
		writeOldTrivyDatabase(t, cacheDir, 30*24*time.Hour)

		document, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg, "--skip-db-update")
		r.NoError(err)
		r.NotContains(logged, downloading)
		r.Equal("succeeded", document.Results[0].Status)
		r.Equal("CVE-2024-0001", document.Results[0].Findings[0].Data["cve"])
		r.WithinDuration(time.Now().Add(-30*24*time.Hour), *document.Scanner.DBUpdatedAt, time.Hour, "the scan says how old its database is")
	})

	t.Run("the maximum age is the one of the trivy scanner configuration", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t)
		// Younger than the default of 120h, and fresh enough not to be refreshed.
		writeOldTrivyDatabase(t, cacheDir, time.Hour)
		_, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg)
		r.NoError(err)
		r.NotContains(logged, downloading)
	})
}

// TestDatabaseFlagsHaveNoEffectOnAScannerService: the databases of a scanner service
// are its own; the flags about them say so instead of being silently ignored.
func TestDatabaseFlagsHaveNoEffectOnAScannerService(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)

	_, logged, err := runOCMScanJSONWithLogs(t, appReferenceInNewRepository(t), "--config", cfg, "--skip-db-update", "--java-db")
	r.NoError(err)
	r.Contains(logged, "flag has no effect on a scanner service of the scan configuration flag=--skip-db-update scanner=trivy")
	r.Contains(logged, "flag has no effect on a scanner service of the scan configuration flag=--java-db scanner=trivy")

	_, logged, err = runOCMScanJSONWithLogs(t, appReferenceInNewRepository(t), "--config", cfg)
	r.NoError(err)
	for _, line := range logged {
		r.NotContains(line, "flag has no effect")
	}
}

// TestResourceInTheOutput: a resource is written in the form of the scanner contract. A
// usage that is a resource, which every usage of a component version scan is, has no
// kind.
func TestResourceInTheOutput(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)

	output, err := runOCMScan(t, appReferenceInNewRepository(t), "--config", cfg, "-o", "json")
	r.NoError(err)
	r.Contains(output, `"component_name": "example.org/app"`)
	r.Contains(output, `"component_version": "1.0.0"`)
	r.NotContains(output, `"kind"`)
	r.Equal(1, strings.Count(output, `"resource": {`))
}
