package trivy

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	ocilayoutspec "ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// The tests and benchmarks below run the real trivy, which must be on PATH, and only
// when asked to. They read their setup from the environment:
const (
	// envE2E enables them when set to "1".
	envE2E = "ODG_TRIVY_E2E"
	// envCacheDir is the cache directory to use and to keep. Databases that are in it
	// are used as they are; without both databases, or without this variable, they are
	// downloaded (about 1.1 GiB).
	envCacheDir = "ODG_TRIVY_CACHE_DIR"
	// envDBRepository and envJavaDBRepository are the repositories to download from,
	// when Trivy's own are out of reach.
	envDBRepository     = "ODG_TRIVY_DB_REPOSITORY"
	envJavaDBRepository = "ODG_TRIVY_JAVA_DB_REPOSITORY"
	// envLayouts names OCI layout tars of real multi-platform images, separated by the
	// path list separator of the system. The first one must have exactly two images.
	envLayouts = "ODG_TRIVY_LAYOUTS"
)

// realScanner returns a scanner that runs the real trivy on databases that are there.
func realScanner(tb testing.TB) *Scanner {
	tb.Helper()
	if os.Getenv(envE2E) != "1" {
		tb.Skip("runs the real trivy: set " + envE2E + "=1")
	}
	cacheDir := os.Getenv(envCacheDir)
	if cacheDir == "" {
		cacheDir = filepath.Join(tb.TempDir(), "cache")
	}
	scanner := New(
		WithCacheDir(cacheDir),
		WithTempDir(tb.TempDir()),
		WithDBRepository(os.Getenv(envDBRepository)),
		WithJavaDBRepository(os.Getenv(envJavaDBRepository)),
	)
	if err := scanner.LoadDB(tb.Context()); err != nil {
		require.ErrorIs(tb, err, ErrNotReady)
		tb.Logf("downloading the databases into %s: %v", cacheDir, err)
		require.NoError(tb, scanner.RefreshDB(tb.Context()))
	}
	return scanner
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

// layoutFile is an OCI layout tar in a file.
type layoutFile string

func (f layoutFile) ReadCloser() (io.ReadCloser, error) { return os.Open(string(f)) }

func (f layoutFile) MediaType() (string, bool) {
	return ocilayoutspec.MediaTypeOCIImageLayoutTarV1, true
}

func TestRealTrivy(t *testing.T) {
	scanner := realScanner(t)

	capabilities, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, capabilities.Version)
	require.False(t, capabilities.DBUpdatedAt.IsZero())
	t.Logf("trivy %s, vulnerability database of %s", capabilities.Version, capabilities.DBUpdatedAt)

	// The scanner contract, on generated inputs and, when given, on a real image: there
	// the suite also compares the findings of the image with those of its inventory.
	fixtures := scantest.NewFixtures(t)
	layouts := realLayouts(t)
	if len(layouts) > 0 {
		fixtures.Layout = layouts[0]
	}
	// A real program: the suite checks that its inventory is not empty.
	fixtures.Executable = scantest.Executable(t)
	scantest.Run(t, func(*testing.T) scan.Scanner { return scanner }, fixtures)

	// The program as a file, and in an archive that says it is one: Trivy takes a file
	// for a program only when it has an executable bit, and finds the module of the
	// program and the standard library it was built with.
	reader, err := fixtures.Executable.ReadCloser()
	require.NoError(t, err)
	program, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	archive := func(mode int64) blob.ReadOnlyBlob {
		var buffer bytes.Buffer
		tarred := tar.NewWriter(&buffer)
		require.NoError(t, tarred.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "bin/program", Mode: mode, Size: int64(len(program))}))
		_, err := tarred.Write(program)
		require.NoError(t, err)
		require.NoError(t, tarred.Close())
		return direct.NewFromBytes(buffer.Bytes(), direct.WithMediaType("application/x-tar"))
	}
	for _, target := range []scan.Target{
		{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: fixtures.Executable}}},
		{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: archive(0o755)}}},
	} {
		report, err := scanner.Scan(t.Context(), scan.Request{Resource: resource, Target: target})
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		require.NotNil(t, report.Results[0].SBOM)
		inventory := string(report.Results[0].SBOM.Document)
		require.Contains(t, inventory, `"stdlib"`, "%s target", target.Kind)
		require.Contains(t, inventory, "example.org/scantest/program", "%s target", target.Kind)
		components, err := strconv.Atoi(report.Details[clitool.DetailComponents])
		require.NoError(t, err)
		require.GreaterOrEqual(t, components, 2, "%s target", target.Kind)
		t.Logf("a program as %s target: %d components", target.Kind, components)
	}
	// Packed without an executable bit, the program is none to Trivy. That is what the
	// archive says, and is not changed here; the scan says that it looked at nothing.
	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target:   scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: archive(0o644)}}},
	})
	require.NoError(t, err)
	t.Logf("a program in an archive without its executable bit: %s components", report.Details[clitool.DetailComponents])
	require.Contains(t, report.Details, clitool.DetailComponents)

	for i, content := range layouts {
		report, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
		})
		require.NoError(t, err)
		require.Equal(t, capabilities.DBUpdatedAt, report.DBUpdatedAt)
		for _, result := range report.Results {
			require.NotEmpty(t, result.Platform)
			require.Regexp(t, `^sha256:[0-9a-f]{64}$`, result.Digest)
			require.NotNil(t, result.SBOM)
			require.NotEmpty(t, result.Vulnerabilities, "a real image of some age has findings")
			for _, vulnerability := range result.Vulnerabilities {
				require.NotEmpty(t, vulnerability.PURL)
			}
			t.Logf("layout %d, %s: %d vulnerabilities, sbom of %d bytes, %s unrated in the scan",
				i, result.Platform, len(result.Vulnerabilities), len(result.SBOM.Document), report.Details[scan.DetailUnratedVulnerabilities])
		}
	}
}

// TestRealTrivyWithoutJavaDB runs the real trivy on a cache directory that holds the
// vulnerability database alone: the one of envCacheDir when that has one, else a
// downloaded one (about 140 MiB).
func TestRealTrivyWithoutJavaDB(t *testing.T) {
	if os.Getenv(envE2E) != "1" {
		t.Skip("runs the real trivy: set " + envE2E + "=1")
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0o750))
	if existing := filepath.Join(os.Getenv(envCacheDir), vulnerabilityDB.dir); os.Getenv(envCacheDir) != "" {
		if _, err := os.Stat(filepath.Join(existing, "metadata.json")); err == nil {
			require.NoError(t, os.Symlink(existing, filepath.Join(cacheDir, vulnerabilityDB.dir)))
		}
	}
	scanner := New(
		WithCacheDir(cacheDir),
		WithTempDir(t.TempDir()),
		WithDBRepository(os.Getenv(envDBRepository)),
		WithOptionalJavaDB(),
	)
	if err := scanner.LoadDB(t.Context()); err != nil {
		require.ErrorIs(t, err, ErrNotReady)
		require.True(t, scanner.RefreshDue())
		require.NoError(t, scanner.RefreshDB(t.Context()))
		// A database that was just downloaded is fresh; one that was there may be due.
		require.False(t, scanner.RefreshDue())
	}
	_, err := os.Stat(filepath.Join(cacheDir, javaDB.dir))
	require.ErrorIs(t, err, os.ErrNotExist, "the Java index database is not downloaded")

	scantest.Run(t, func(*testing.T) scan.Scanner { return scanner }, scantest.NewFixtures(t))

	// An archive with a Java archive in it: the one thing that does not work.
	var jar bytes.Buffer
	zipped := zip.NewWriter(&jar)
	manifest, err := zipped.Create("META-INF/MANIFEST.MF")
	require.NoError(t, err)
	_, err = manifest.Write([]byte("Manifest-Version: 1.0\n"))
	require.NoError(t, err)
	require.NoError(t, zipped.Close())
	var archive bytes.Buffer
	tarred := tar.NewWriter(&archive)
	require.NoError(t, tarred.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "lib/app-1.0.jar", Mode: 0o644, Size: int64(jar.Len())}))
	_, err = tarred.Write(jar.Bytes())
	require.NoError(t, err)
	require.NoError(t, tarred.Close())

	report, err := scanner.Scan(t.Context(), scan.Request{
		Resource: resource,
		Target: scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{
			Content: direct.NewFromBytes(archive.Bytes(), direct.WithMediaType("application/x-tar")),
		}}},
	})
	require.Nil(t, report)
	require.ErrorIs(t, err, ErrJavaDBRequired)
	t.Logf("trivy without its Java index database: %v", err)
}
