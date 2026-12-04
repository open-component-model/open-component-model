package chartfile_test

import (
	"archive/tar"
	"compress/gzip"
	"io"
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
			meta, err := chartfile.Load(filepath.Join(testdata, path))
			r.NoError(err)
			r.Equal(&chartfile.Metadata{Name: "mychart", Version: "0.1.0"}, meta)
		})
	}

	t.Run("archive from a reader", func(t *testing.T) {
		r := require.New(t)
		file, err := os.Open(filepath.Join(testdata, "mychart-0.1.0.tgz"))
		r.NoError(err)
		t.Cleanup(func() { _ = file.Close() })
		meta, err := chartfile.LoadArchive(file)
		r.NoError(err)
		r.Equal("mychart", meta.Name)
	})

	t.Run("file that is no archive", func(t *testing.T) {
		_, err := chartfile.Load(filepath.Join(testdata, "mychart", "values.yaml"))
		require.ErrorContains(t, err, "expected a gzipped archive")
	})

	invalid := map[string]struct{ chartYAML, wantErr string }{
		"missing name":              {"version: 1.0.0\n", "chart.metadata.name is required"},
		"name leaving the chart":    {"name: ../other\nversion: 1.0.0\n", `chart.metadata.name "../other" is invalid`},
		"missing version":           {"name: mychart\n", "chart.metadata.version is required"},
		"version that is no semver": {"name: mychart\nversion: latest\n", `chart.metadata.version "latest" is invalid`},
		"no YAML":                   {"name: [", "cannot load Chart.yaml"},
	}
	for name, tc := range invalid {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, chartfile.Name), []byte(tc.chartYAML), 0o600))
			_, err := chartfile.Load(dir)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("directory without Chart.yaml", func(t *testing.T) {
		_, err := chartfile.Load(t.TempDir())
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// TestPackage checks the archive against helm's own loader: helm must read the chart with
// exactly the files of the directory, minus those .helmignore excludes.
func TestPackage(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "source")
	r.NoError(os.CopyFS(dir, os.DirFS(filepath.Join(testdata, "mychart"))))
	written := []byte("# kept as written\nname: mychart\nversion: 0.1.0+build.1\n")
	r.NoError(os.WriteFile(filepath.Join(dir, chartfile.Name), written, 0o600))
	r.NoError(os.WriteFile(filepath.Join(dir, ".helmignore"), []byte("*.bak\nci/\n"), 0o600))
	r.NoError(os.WriteFile(filepath.Join(dir, "values.yaml.bak"), []byte("ignored"), 0o600))
	r.NoError(os.MkdirAll(filepath.Join(dir, "ci"), 0o700))
	r.NoError(os.WriteFile(filepath.Join(dir, "ci", "values.yaml"), []byte("ignored: true\n"), 0o600))
	r.NoError(os.MkdirAll(filepath.Join(dir, "files", "nested"), 0o700))
	r.NoError(os.WriteFile(filepath.Join(dir, "files", "nested", "data.txt"), []byte("data"), 0o600))
	// A link contributes the file it points to, also from outside the chart.
	shared := filepath.Join(t.TempDir(), "shared.txt")
	r.NoError(os.WriteFile(shared, []byte("shared"), 0o600))
	if err := os.Symlink(shared, filepath.Join(dir, "files", "linked.txt")); err != nil {
		t.Skipf("symlink creation failed (may not be supported on this system): %v", err)
	}

	meta, err := chartfile.Load(dir)
	r.NoError(err)
	out := t.TempDir()
	archive, err := chartfile.Package(dir, meta, out)
	r.NoError(err)
	r.Equal(filepath.Join(out, "mychart-0.1.0+build.1.tgz"), archive)

	r.Equal([]string{
		"mychart/Chart.yaml",
		"mychart/.helmignore",
		"mychart/files/linked.txt",
		"mychart/files/nested/data.txt",
		"mychart/templates/pod.yaml",
		"mychart/values.yaml",
	}, entryNames(t, archive))

	chart, err := loader.Load(archive)
	r.NoError(err)
	r.Equal("mychart", chart.Name())
	r.Equal("0.1.0+build.1", chart.Metadata.Version)
	r.Len(chart.Templates, 1)
	r.Equal("templates/pod.yaml", chart.Templates[0].Name)
	files := map[string][]byte{}
	for _, file := range chart.Raw {
		files[file.Name] = file.Data
	}
	r.Equal(written, files[chartfile.Name], "Chart.yaml is archived byte for byte")
	r.Equal([]byte("shared"), files["files/linked.txt"])
	r.Equal([]byte("data"), files["files/nested/data.txt"])

	repackaged, err := chartfile.Load(archive)
	r.NoError(err)
	r.Equal(meta, repackaged)
}

// TestPackage_PackagedSubchart checks that a chart packaged in charts/ is archived as it is
// and that helm reads it as a dependency of the packaged chart. Helm's own packaging unpacked
// such a subchart and wrote it back from its chart model.
func TestPackage_PackagedSubchart(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "parent")
	r.NoError(os.MkdirAll(filepath.Join(dir, "charts"), 0o700))
	r.NoError(os.WriteFile(filepath.Join(dir, chartfile.Name), []byte("apiVersion: v2\nname: parent\nversion: 1.0.0\n"), 0o600))
	subchart, err := os.ReadFile(filepath.Join(testdata, "mychart-0.1.0.tgz"))
	r.NoError(err)
	r.NoError(os.WriteFile(filepath.Join(dir, "charts", "mychart-0.1.0.tgz"), subchart, 0o600))

	meta, err := chartfile.Load(dir)
	r.NoError(err)
	archive, err := chartfile.Package(dir, meta, t.TempDir())
	r.NoError(err)
	r.Equal([]string{
		"parent/Chart.yaml",
		"parent/charts/mychart-0.1.0.tgz",
	}, entryNames(t, archive))
	r.Equal(subchart, entryData(t, archive, "parent/charts/mychart-0.1.0.tgz"))

	chart, err := loader.Load(archive)
	r.NoError(err)
	dependencies := chart.Dependencies()
	r.Len(dependencies, 1)
	r.Equal("mychart", dependencies[0].Name())
	r.Equal("0.1.0", dependencies[0].Metadata.Version)
}

func TestPackage_FailureLeavesNoArchive(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(dir, chartfile.Name), []byte("name: mychart\nversion: 0.1.0\n"), 0o600))
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "dangling")); err != nil {
		t.Skipf("symlink creation failed (may not be supported on this system): %v", err)
	}

	meta, err := chartfile.Load(dir)
	r.NoError(err)
	out := t.TempDir()
	_, err = chartfile.Package(dir, meta, out)
	r.ErrorIs(err, os.ErrNotExist)
	entries, err := os.ReadDir(out)
	r.NoError(err)
	r.Empty(entries)
}

func entryNames(t *testing.T, archive string) []string {
	t.Helper()
	file, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	unzipped, err := gzip.NewReader(file)
	require.NoError(t, err)
	var names []string
	for tr := tar.NewReader(unzipped); ; {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, hdr.Name)
	}
	return names
}

func entryData(t *testing.T, archive, name string) []byte {
	t.Helper()
	file, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	unzipped, err := gzip.NewReader(file)
	require.NoError(t, err)
	for tr := tar.NewReader(unzipped); ; {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Name == name {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			return data
		}
	}
	t.Fatalf("%s is not in %s", name, archive)
	return nil
}
