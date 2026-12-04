package chartmodel_test

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	helmloader "helm.sh/helm/v4/pkg/chart/v2/loader"
	helmutil "helm.sh/helm/v4/pkg/chart/v2/util"

	"ocm.software/open-component-model/bindings/go/helm/internal/chartmodel"
)

const testdata = "../../testdata"

const validChart = "apiVersion: v2\nname: mychart\nversion: 0.1.0\n"

// write creates dir/name with content, creating parent directories as needed.
func write(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
}

// chartDir builds a chart directory from path/content pairs and returns it.
func chartDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "chart")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, content := range files {
		write(t, dir, name, content)
	}
	return dir
}

// packagedSubchart is the testdata chart archive, used as a packaged subchart.
func packagedSubchart(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testdata, "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	return string(data)
}

// requireSaveParity packages dir with both archivers and compares the bytes.
func requireSaveParity(t *testing.T, dir string) {
	t.Helper()
	r := require.New(t)

	ours, err := chartmodel.LoadDir(dir)
	r.NoError(err)
	ourArchive, err := chartmodel.Save(ours, t.TempDir())
	r.NoError(err)

	theirs, err := helmloader.LoadDir(dir)
	r.NoError(err)
	theirArchive, err := helmutil.Save(theirs, t.TempDir())
	r.NoError(err)

	ourBytes, err := os.ReadFile(ourArchive)
	r.NoError(err)
	theirBytes, err := os.ReadFile(theirArchive)
	r.NoError(err)
	r.Equal(filepath.Base(theirArchive), filepath.Base(ourArchive))
	r.Equal(theirBytes, ourBytes, "archive bytes must match helm's chartutil.Save")
}

// requireLoadParity loads path with both loaders and compares the outcome.
func requireLoadParity(t *testing.T, path string) {
	t.Helper()
	_, ourErr := chartmodel.Load(path)
	_, theirErr := helmloader.Load(path)
	switch {
	case ourErr == nil && theirErr == nil:
	case ourErr != nil && theirErr != nil:
		require.Equal(t, theirErr.Error(), ourErr.Error(), "error message must match helm's")
	default:
		t.Fatalf("outcome differs: ours=%v helm=%v", ourErr, theirErr)
	}
}

// TestSaveByteParity proves that the ported archiver writes the same bytes as Helm's own
// chartutil.Save for the same chart directory, so that OCM resource digests do not change.
func TestSaveByteParity(t *testing.T) {
	cases := map[string]map[string]string{
		"comments and unknown keys in Chart.yaml": {
			"Chart.yaml": "# a comment\napiVersion: v2\nname: mychart\nversion: 0.1.0\n" +
				"description: a chart\nunknownKey: ignored\nannotations:\n  a: b\n",
			"values.yaml":        "foo: bar\n",
			"templates/pod.yaml": "kind: Pod\n",
			"README.md":          "hello\n",
		},
		"with Chart.lock": {
			"Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 0.1.0\n" +
				"dependencies:\n  - name: other\n    version: 1.0.0\n    repository: https://example.com\n",
			"Chart.lock": "dependencies:\n- name: other\n  repository: https://example.com\n  version: 1.0.0\n" +
				"digest: sha256:deadbeef\ngenerated: \"2024-01-02T03:04:05.123456789Z\"\n",
			"values.yaml": "foo: bar\n",
		},
		"with values.schema.json": {
			"Chart.yaml":         validChart,
			"values.yaml":        "foo: bar\n",
			"values.schema.json": "{\n  \"type\": \"object\"\n}\n",
		},
		"UTF-8 BOM": {
			"Chart.yaml":  "\ufeffapiVersion: v2\nname: mychart\nversion: 0.1.0\n",
			"values.yaml": "\ufefffoo: bar\n",
		},
		"apiVersion v1 with dependencies": {
			"Chart.yaml": "apiVersion: v1\nname: mychart\nversion: 0.1.0\n" +
				"dependencies:\n  - name: other\n    version: 1.0.0\n    repository: https://example.com\n",
			"values.yaml":       "foo: bar\n",
			"requirements.yaml": "dependencies:\n- name: other\n  version: 1.0.0\n  repository: https://example.com\n",
		},
		"multi-document values.yaml": {
			"Chart.yaml":  validChart,
			"values.yaml": "foo: bar\n---\nbaz: qux\n",
		},
	}

	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			requireSaveParity(t, chartDir(t, files))
		})
	}

	t.Run("plain testdata chart", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mychart")
		require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join(testdata, "mychart"))))
		requireSaveParity(t, dir)
	})

	t.Run("packaged subchart in charts/", func(t *testing.T) {
		requireSaveParity(t, chartDir(t, map[string]string{
			"Chart.yaml":               "apiVersion: v2\nname: parent\nversion: 1.0.0\n",
			"charts/mychart-0.1.0.tgz": packagedSubchart(t),
		}))
	})
}

// TestLoadValidationParity proves that the ported loader accepts and rejects exactly what
// Helm's loader accepts and rejects.
func TestLoadValidationParity(t *testing.T) {
	cases := map[string]map[string]string{
		"valid chart": {
			"Chart.yaml":         validChart,
			"values.yaml":        "foo: bar\n",
			"templates/pod.yaml": "kind: Pod\n",
		},
		"broken values.yaml": {"Chart.yaml": validChart, "values.yaml": "foo: [\n"},
		"broken Chart.lock":  {"Chart.yaml": validChart, "Chart.lock": "generated: [\n"},
		"invalid values.schema.json": {
			"Chart.yaml": validChart, "values.schema.json": "{not json",
		},
		"duplicate dependency name": {"Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 0.1.0\n" +
			"dependencies:\n  - name: a\n    repository: \"\"\n  - name: a\n    repository: \"\"\n"},
		"duplicate dependency alias": {"Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 0.1.0\n" +
			"dependencies:\n  - name: a\n    alias: x\n    repository: \"\"\n  - name: b\n    alias: x\n    repository: \"\"\n"},
		"dependency alias with illegal characters": {"Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 0.1.0\n" +
			"dependencies:\n  - name: a\n    alias: \"bad/alias\"\n    repository: \"\"\n"},
		"null maintainer":         {"Chart.yaml": validChart + "maintainers:\n  -\n"},
		"null dependency":         {"Chart.yaml": validChart + "dependencies:\n  -\n"},
		"invalid chart type":      {"Chart.yaml": validChart + "type: bogus\n"},
		"missing apiVersion":      {"Chart.yaml": "name: mychart\nversion: 0.1.0\n"},
		"missing name":            {"Chart.yaml": "apiVersion: v2\nversion: 0.1.0\n"},
		"name leaving the chart":  {"Chart.yaml": "apiVersion: v2\nname: ../other\nversion: 0.1.0\n"},
		"name is dot dot":         {"Chart.yaml": "apiVersion: v2\nname: \"..\"\nversion: 0.1.0\n"},
		"missing version":         {"Chart.yaml": "apiVersion: v2\nname: mychart\n"},
		"non-semver version":      {"Chart.yaml": "apiVersion: v2\nname: mychart\nversion: latest\n"},
		"unparseable Chart.yaml":  {"Chart.yaml": "name: ["},
		"missing Chart.yaml":      {"values.yaml": "foo: bar\n"},
		"broken subchart archive": {"Chart.yaml": validChart, "charts/sub-0.1.0.tgz": "not a gzip archive"},
		"invalid subchart Chart.yaml": {
			"Chart.yaml": validChart, "charts/sub/Chart.yaml": "apiVersion: v2\nname: sub\nversion: nope\n",
		},
		"valid subchart directory": {
			"Chart.yaml": validChart, "charts/sub/Chart.yaml": "apiVersion: v2\nname: sub\nversion: 0.2.0\n",
		},
	}

	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			requireLoadParity(t, chartDir(t, files))
		})
	}

	t.Run("valid subchart archive", func(t *testing.T) {
		requireLoadParity(t, chartDir(t, map[string]string{
			"Chart.yaml":               validChart,
			"charts/mychart-0.1.0.tgz": packagedSubchart(t),
		}))
	})

	t.Run("irregular file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fifos are not available on windows")
		}
		dir := chartDir(t, map[string]string{"Chart.yaml": validChart})
		if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
			t.Skipf("cannot create a fifo: %v", err)
		}
		requireLoadParity(t, dir)
	})
}

// TestLoadArchiveValidationParity covers the archive entry point of the loader.
func TestLoadArchiveValidationParity(t *testing.T) {
	valid, err := os.ReadFile(filepath.Join(testdata, "mychart-0.1.0.tgz"))
	require.NoError(t, err)

	cases := map[string][]byte{
		"valid archive":  valid,
		"non-gzip file":  []byte("I am not a gzip stream"),
		"truncated gzip": valid[:len(valid)/2],
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chart.tgz")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			requireLoadParity(t, path)
		})
	}

	for _, entry := range []string{"mychart/values.yaml", "../escape/Chart.yaml"} {
		t.Run("single entry "+entry, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chart.tgz")
			writeArchive(t, path, entry, "foo: bar\n")
			requireLoadParity(t, path)
		})
	}
}

// writeArchive writes a gzipped tar with a single entry to path.
func writeArchive(t *testing.T, path, name, content string) {
	t.Helper()
	file, err := os.Create(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	zipper := gzip.NewWriter(file)
	out := tar.NewWriter(zipper)
	require.NoError(t, out.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    int64(len(content)),
		ModTime: time.Unix(0, 0),
	}))
	_, err = out.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, out.Close())
	require.NoError(t, zipper.Close())
}
