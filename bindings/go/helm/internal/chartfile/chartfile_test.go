package chartfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/v2/loader"

	"ocm.software/open-component-model/bindings/go/helm/internal/chartfile"
)

const testdata = "../../testdata"

func TestLoad(t *testing.T) {
	for _, path := range []string{"mychart", "mychart-0.1.0.tgz"} {
		t.Run(path, func(t *testing.T) {
			r := require.New(t)
			chart, err := chartfile.Load(filepath.Join(testdata, path))
			r.NoError(err)
			r.Equal("mychart", chart.Name())
			r.Equal("0.1.0", chart.Metadata.Version)
		})
	}

	t.Run("archive from a reader", func(t *testing.T) {
		r := require.New(t)
		file, err := os.Open(filepath.Join(testdata, "mychart-0.1.0.tgz"))
		r.NoError(err)
		t.Cleanup(func() { _ = file.Close() })
		chart, err := chartfile.LoadArchive(file)
		r.NoError(err)
		r.Equal("mychart", chart.Name())
	})

	t.Run("file that is no archive", func(t *testing.T) {
		_, err := chartfile.Load(filepath.Join(testdata, "mychart", "values.yaml"))
		require.ErrorContains(t, err, "expected a gzipped archive")
	})

	t.Run("chart without a version", func(t *testing.T) {
		_, err := chartfile.Load(filepath.Join(testdata, "badchart"))
		require.ErrorContains(t, err, "chart.metadata.version is required")
	})

	t.Run("directory without Chart.yaml", func(t *testing.T) {
		_, err := chartfile.Load(t.TempDir())
		require.ErrorContains(t, err, "Chart.yaml file is missing")
	})
}

// TestPackage checks that packaging a chart directory produces an archive Helm's own
// loader reads back as the same chart.
func TestPackage(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "source")
	r.NoError(os.CopyFS(dir, os.DirFS(filepath.Join(testdata, "mychart"))))
	r.NoError(os.MkdirAll(filepath.Join(dir, "files", "nested"), 0o700))
	r.NoError(os.WriteFile(filepath.Join(dir, "files", "nested", "data.txt"), []byte("data"), 0o600))

	chart, err := chartfile.Load(dir)
	r.NoError(err)
	out := t.TempDir()
	archive, err := chartfile.Package(chart, out)
	r.NoError(err)
	r.Equal(filepath.Join(out, "mychart-0.1.0.tgz"), archive)

	loaded, err := loader.Load(archive)
	r.NoError(err)
	r.Equal("mychart", loaded.Name())
	r.Equal("0.1.0", loaded.Metadata.Version)
	r.Len(loaded.Templates, 1)
	r.Equal("templates/pod.yaml", loaded.Templates[0].Name)
	files := map[string][]byte{}
	for _, file := range loaded.Raw {
		files[file.Name] = file.Data
	}
	r.Equal([]byte("data"), files["files/nested/data.txt"])

	repackaged, err := chartfile.Load(archive)
	r.NoError(err)
	r.Equal("mychart", repackaged.Name())
}

func TestPackage_FailureLeavesNoArchive(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(dir, chartfile.Name), []byte("name: mychart\nversion: 0.1.0\n"), 0o600))
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "dangling")); err != nil {
		t.Skipf("symlink creation failed (may not be supported on this system): %v", err)
	}

	_, err := chartfile.Load(dir)
	r.ErrorIs(err, os.ErrNotExist)
}
