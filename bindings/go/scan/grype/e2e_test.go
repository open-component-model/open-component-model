package grype

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	ocilayoutspec "ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// The test below runs the real grype, and only when asked to. It reads its setup from
// the environment:
const (
	// envE2E enables it when set to "1".
	envE2E = "ODG_GRYPE_E2E"
	// envBinary is the grype executable. Default: grype, looked up on PATH.
	envBinary = "ODG_GRYPE_BINARY"
	// envCacheDir is the cache directory to use and to keep. A database that is in it
	// is used when Grype accepts its age; without one, or without this variable, the
	// database is downloaded (about 200 MiB, 3.5 GiB on disk).
	envCacheDir = "ODG_GRYPE_CACHE_DIR"
	// envRefresh makes the test look for a newer database first when set to "1".
	envRefresh = "ODG_GRYPE_REFRESH"
	// envLayouts names OCI layout tars of real images, separated by the path list
	// separator of the system. The first one must have exactly two images.
	envLayouts = "ODG_GRYPE_LAYOUTS"
)

// realScanner returns a scanner that runs the real grype on a database that is there.
func realScanner(tb testing.TB) *Scanner {
	tb.Helper()
	if os.Getenv(envE2E) != "1" {
		tb.Skip("runs the real grype: set " + envE2E + "=1")
	}
	cacheDir := os.Getenv(envCacheDir)
	if cacheDir == "" {
		cacheDir = filepath.Join(tb.TempDir(), "cache")
	}
	scanner := New(WithBinary(os.Getenv(envBinary)), WithCacheDir(cacheDir), WithTempDir(tb.TempDir()))
	err := scanner.LoadDB(tb.Context())
	if err != nil {
		require.ErrorIs(tb, err, ErrNotReady)
	}
	if err != nil || os.Getenv(envRefresh) == "1" {
		tb.Logf("refreshing the database in %s (loaded: %v)", cacheDir, err)
		require.NoError(tb, scanner.RefreshDB(tb.Context()))
	}
	return scanner
}

// layoutFile is an OCI layout tar in a file.
type layoutFile string

func (f layoutFile) ReadCloser() (io.ReadCloser, error) { return os.Open(string(f)) }

func (f layoutFile) MediaType() (string, bool) {
	return ocilayoutspec.MediaTypeOCIImageLayoutTarV1, true
}

// realLayouts returns the layouts of envLayouts.
func realLayouts(tb testing.TB) []blob.ReadOnlyBlob {
	tb.Helper()
	var layouts []blob.ReadOnlyBlob
	for _, path := range filepath.SplitList(os.Getenv(envLayouts)) {
		_, err := os.Stat(path)
		require.NoError(tb, err)
		layouts = append(layouts, layoutFile(path))
	}
	return layouts
}

func TestRealGrype(t *testing.T) {
	scanner := realScanner(t)

	capabilities, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, capabilities.Version)
	require.False(t, capabilities.DBUpdatedAt.IsZero())
	t.Logf("grype %s, vulnerability database of %s", capabilities.Version, capabilities.DBUpdatedAt)

	// The scanner contract, on generated inputs and, when given, on a real image: there
	// the suite also compares the findings of the image with those of its inventory.
	fixtures := scantest.NewFixtures(t)
	layouts := realLayouts(t)
	if len(layouts) > 0 {
		fixtures.Layout = layouts[0]
	}
	scantest.Run(t, func(*testing.T) scan.Scanner { return scanner }, fixtures)

	for i, content := range layouts {
		report, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
		})
		require.NoError(t, err)
		require.Equal(t, capabilities.DBUpdatedAt, report.DBUpdatedAt)

		rematch := scan.Target{Kind: scan.TargetKindSBOM}
		for _, result := range report.Results {
			require.Regexp(t, `^sha256:[0-9a-f]{64}$`, result.Digest)
			require.NotNil(t, result.SBOM)
			require.NotEmpty(t, result.Vulnerabilities, "a real image of some age has findings")
			for _, vulnerability := range result.Vulnerabilities {
				require.NotEmpty(t, vulnerability.PURL)
				require.NotContains(t, vulnerability.PURL, "package-id=", "the package URL is the one of the component")
			}
			rematch.Parts = append(rematch.Parts, scan.Part{
				Platform:  result.Platform,
				MediaType: result.SBOM.MediaType(),
				Content:   direct.NewFromBytes(result.SBOM.Document),
			})
		}

		// The inventories the scan returned, scanned again, give its findings.
		matched, err := scanner.Scan(t.Context(), scan.Request{Resource: resource, Target: rematch})
		require.NoError(t, err)
		require.Len(t, matched.Results, len(report.Results))
		for j, result := range report.Results {
			require.Equal(t, keys(result), keys(matched.Results[j]), "layout %d, %s", i, result.Platform)
			t.Logf("layout %d, %q: %d vulnerabilities, the same %d for its inventory of %d bytes, %s unrated in the scan",
				i, result.Platform, len(result.Vulnerabilities), len(matched.Results[j].Vulnerabilities),
				len(result.SBOM.Document), report.Details[scan.DetailUnratedVulnerabilities])
		}
	}
}
