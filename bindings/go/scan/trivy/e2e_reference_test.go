package trivy

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// envMeasure names two OCI layout tars of real images that share layers, separated by
// the path list separator of the system: TestRealTrivyFetchModes scans them one after
// the other, as content and by reference, and logs what each way costs.
const envMeasure = "ODG_TRIVY_MEASURE_LAYOUTS"

const (
	e2eUser   = "puller"
	e2eSecret = "long-lived-registry-login"
)

// realFetchingScanner returns a scanner that runs the real trivy and pulls images
// itself, with a cache directory of its own that holds the databases of realScanner by
// links: the caches of analysed layers start empty with every test.
func realFetchingScanner(tb testing.TB, registry *fetchtest.Registry) *Scanner {
	tb.Helper()
	loaded := realScanner(tb)
	cacheDir := filepath.Join(tb.TempDir(), "cache")
	require.NoError(tb, os.MkdirAll(cacheDir, 0o750))
	for _, db := range []string{vulnerabilityDB.dir, javaDB.dir} {
		require.NoError(tb, os.Symlink(filepath.Join(loaded.cacheDir, db), filepath.Join(cacheDir, db)))
	}
	scanner := New(
		WithCacheDir(cacheDir),
		WithTempDir(tb.TempDir()),
		WithFetcher(fetch.New(fetch.WithHTTPClient(registry.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))),
	)
	require.NoError(tb, scanner.LoadDB(tb.Context()))
	return scanner
}

// pullToken asks the token service of the registry for a token to pull a repository.
func pullToken(tb testing.TB, registry *fetchtest.Registry, repository string) *scan.Credential {
	tb.Helper()
	request, err := http.NewRequestWithContext(tb.Context(), http.MethodGet, registry.URL()+"/v2/", nil)
	require.NoError(tb, err)
	answer, err := registry.Client().Do(request)
	require.NoError(tb, err)
	require.NoError(tb, answer.Body.Close())
	require.Equal(tb, http.StatusUnauthorized, answer.StatusCode)
	issued, err := fetch.RequestToken(tb.Context(), registry.Client(), fetch.TokenRequest{
		Challenge: fetch.ParseChallenge(answer.Header), Scope: fetch.PullScope(repository),
		Username: e2eUser, Secret: e2eSecret, PlainHTTP: true,
	})
	require.NoError(tb, err)
	return &scan.Credential{BearerToken: issued.Value, ExpiresAt: issued.ExpiresAt}
}

func findingKeys(result scan.PlatformResult) []string {
	keys := make([]string, 0, len(result.Vulnerabilities))
	for _, finding := range result.Vulnerabilities {
		keys = append(keys, finding.Key())
	}
	slices.Sort(keys)
	return keys
}

// TestRealTrivyByReference: trivy pulls an image by reference from a registry that
// wants a token, and finds what it finds in the same image sent as a layout.
func TestRealTrivyByReference(t *testing.T) {
	layouts := realLayouts(t)
	if len(layouts) == 0 {
		realScanner(t)
		t.Skip("needs layouts of real images: set " + envLayouts)
	}
	registry := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, e2eUser, e2eSecret))
	scanner := realFetchingScanner(t, registry)
	capabilities, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.True(t, capabilities.FetchesByReference())

	for i, content := range layouts {
		repository := fmt.Sprintf("demo/image-%d", i)
		root := registry.AddLayoutBlob(repository, content)
		reference := &scan.Reference{OCI: registry.Host() + "/" + repository + "@" + root, Credential: pullToken(t, registry, repository)}
		request := scan.Request{Resource: resource, Target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}}}

		sent, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource, Target: scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
		})
		require.NoError(t, err)

		registry.Reset()
		pulled, err := scanner.Scan(t.Context(), request)
		require.NoError(t, err)
		cold := registry.Served()
		require.Equal(t, scan.TargetKindReference, pulled.Target)
		require.Len(t, pulled.Results, len(sent.Results))
		total := 0
		for j := range sent.Results {
			require.Equal(t, sent.Results[j].Platform, pulled.Results[j].Platform)
			require.Equal(t, sent.Results[j].Digest, pulled.Results[j].Digest)
			require.Equal(t, findingKeys(sent.Results[j]), findingKeys(pulled.Results[j]), "the findings of %s do not depend on how the image arrived", sent.Results[j].Platform)
			require.NotNil(t, pulled.Results[j].SBOM)
			total += len(pulled.Results[j].Vulnerabilities)
		}
		for _, request := range registry.Requests() {
			require.Contains(t, []string{"", "bearer"}, request.Authorization)
		}

		// Again: the layers are known, and are not downloaded.
		registry.Reset()
		again, err := scanner.Scan(t.Context(), request)
		require.NoError(t, err)
		warm := registry.Served()
		for j := range pulled.Results {
			require.Equal(t, findingKeys(pulled.Results[j]), findingKeys(again.Results[j]))
		}
		require.Less(t, warm, cold, "a second scan downloads less")
		t.Logf("layout %d: %d images, %d findings, identical as layout and by reference; registry sent %d bytes cold, %d bytes warm",
			i, len(pulled.Results), total, cold, warm)
	}

	t.Run("a refused token fails the scan as a fetch, and stays out of the error", func(t *testing.T) {
		root := registry.AddLayoutBlob("demo/refused", layouts[0])
		reference := &scan.Reference{OCI: registry.Host() + "/demo/refused@" + root, Credential: pullToken(t, registry, "demo/other")}
		_, err := scanner.Scan(t.Context(), scan.Request{
			Resource: resource, Target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}},
		})
		require.ErrorIs(t, err, scan.ErrFetch)
		require.NotContains(t, err.Error(), reference.Credential.BearerToken)
	})
	t.Run("why trivy does not pull itself: it scans a layer that is not the one its manifest names", func(t *testing.T) {
		root := registry.AddLayoutBlob("demo/own-pull", layouts[0])
		reference := &scan.Reference{OCI: registry.Host() + "/demo/own-pull@" + root, Credential: pullToken(t, registry, "demo/own-pull")}
		units, cleanup, err := scanner.fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}}, t.TempDir())
		require.NoError(t, err)
		layers, err := ocilayout.Layers(units[0].Path, units[0].Digest)
		require.NoError(t, err)
		original, err := os.ReadFile(layers[0].Path)
		require.NoError(t, err)
		cleanup()
		// One byte of the gzip header differs: the same size, the same files, another
		// digest.
		altered := bytes.Clone(original)
		altered[9] ^= 0xff
		registry.Substitute(layers[0].Digest, altered)
		// The registry serves a layer under one digest in every repository.
		defer registry.Substitute(layers[0].Digest, nil)

		cacheDir := filepath.Join(t.TempDir(), "cache")
		require.NoError(t, os.MkdirAll(cacheDir, 0o750))
		for _, db := range []string{vulnerabilityDB.dir, javaDB.dir} {
			require.NoError(t, os.Symlink(filepath.Join(scanner.cacheDir, db), filepath.Join(cacheDir, db)))
		}
		_, err = clitool.Run(t.Context(), time.Minute,
			[]string{"TRIVY_REGISTRY_TOKEN=" + reference.Credential.BearerToken, "DOCKER_CONFIG=" + t.TempDir()}, scanner.binary,
			"image", "--format", "cyclonedx", "--scanners", "vuln", "--skip-db-update", "--skip-java-db-update", "--quiet",
			"--image-src", "remote", "--skip-version-check", "--disable-telemetry", "--cache-dir", cacheDir,
			registry.Host()+"/demo/own-pull@"+units[0].Digest)
		if err != nil {
			t.Logf("this trivy notices the altered layer; the driver could let it pull: %v", err)
			return
		}
		t.Log("trivy pulled and scanned an image with a layer whose content does not have the digest the manifest names")
	})
	t.Run("a layer with another digest is not scanned", func(t *testing.T) {
		root := registry.AddLayoutBlob("demo/corrupt", layouts[0])
		reference := &scan.Reference{OCI: registry.Host() + "/demo/corrupt@" + root, Credential: pullToken(t, registry, "demo/corrupt")}
		// A scanner whose caches know nothing, so that trivy asks for the layer.
		fresh := realFetchingScanner(t, registry)
		units, cleanup, err := fresh.fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}}, t.TempDir())
		require.NoError(t, err)
		layers, err := ocilayout.Layers(units[0].Path, units[0].Digest)
		require.NoError(t, err)
		// The same files in a layer of the same size that trivy can read, with another
		// digest than the manifest names: one byte of the gzip header differs, the one
		// that names the operating system the layer was packed on.
		original, err := os.ReadFile(layers[0].Path)
		require.NoError(t, err)
		cleanup()
		altered := bytes.Clone(original)
		altered[9] ^= 0xff
		unpacked, err := gzip.NewReader(bytes.NewReader(altered))
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, unpacked)
		require.NoError(t, err, "the altered layer still unpacks")
		registry.Substitute(layers[0].Digest, altered)

		_, err = fresh.Scan(t.Context(), scan.Request{
			Resource: resource, Target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}},
		})
		require.Error(t, err, "trivy scanned a layer that is not the one the manifest names")
		t.Logf("trivy said: %v", err)
		require.ErrorIs(t, err, fetch.ErrDigestMismatch)
		require.ErrorIs(t, err, scan.ErrFetch)
	})
}

// TestRealTrivyFetchModes measures what scanning two images that share layers costs
// when they are sent as content and when trivy pulls them by reference, each from a
// scanner that has seen nothing and from one that has seen the first image.
//
// As content, an image is downloaded from the registry by the service (here: by the
// fetcher, which downloads what the service does), handed over, unpacked and analysed,
// every layer every time. By reference trivy downloads and analyses the layers its
// cache does not know.
func TestRealTrivyFetchModes(t *testing.T) {
	paths := filepath.SplitList(os.Getenv(envMeasure))
	if len(paths) != 2 {
		realScanner(t)
		t.Skip("needs two layouts of real images that share layers: set " + envMeasure)
	}
	registry := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, e2eUser, e2eSecret))
	scanner := realFetchingScanner(t, registry)
	references := make([]*scan.Reference, len(paths))
	for i, path := range paths {
		repository := fmt.Sprintf("demo/image-%d", i)
		root := registry.AddLayoutBlob(repository, blob.ReadOnlyBlob(layoutFile(path)))
		references[i] = &scan.Reference{OCI: registry.Host() + "/" + repository + "@" + root, Credential: pullToken(t, registry, repository)}
	}

	type measured struct {
		mode     string
		image    int
		duration time.Duration
		bytes    int64
		findings []string
	}
	var rows []measured
	keysOf := func(report *scan.Report) []string {
		var keys []string
		for _, result := range report.Results {
			for _, key := range findingKeys(result) {
				keys = append(keys, result.Platform+"|"+key)
			}
		}
		return keys
	}
	// As content: downloaded whole, then scanned from the layout.
	for i, reference := range references {
		registry.Reset()
		started := time.Now()
		units, cleanup, err := scanner.fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}}, t.TempDir())
		require.NoError(t, err)
		report := &scan.Report{}
		for _, unit := range units {
			result, _, err := scanner.scanUnit(t.Context(), unit, nil)
			require.NoError(t, err)
			report.Results = append(report.Results, result)
		}
		cleanup()
		rows = append(rows, measured{"content", i, time.Since(started), registry.Served(), keysOf(report)})
	}
	// By reference, twice: the second round finds every layer in the cache.
	for _, round := range []string{"reference", "reference, again"} {
		for i, reference := range references {
			registry.Reset()
			started := time.Now()
			report, err := scanner.Scan(t.Context(), scan.Request{
				Resource: resource, Target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: reference}}},
			})
			require.NoError(t, err)
			rows = append(rows, measured{round, i, time.Since(started), registry.Served(), keysOf(report)})
		}
	}

	var table strings.Builder
	fmt.Fprintf(&table, "\n%-18s %-6s %10s %14s %9s\n", "mode", "image", "wall", "bytes pulled", "findings")
	for _, row := range rows {
		fmt.Fprintf(&table, "%-18s %-6d %10s %14d %9d\n", row.mode, row.image, row.duration.Round(time.Millisecond), row.bytes, len(row.findings))
		require.Equal(t, rows[row.image].findings, row.findings, "image %d: the findings do not depend on the mode", row.image)
	}
	t.Log(table.String())
	size, err := dirSize(filepath.Join(scanner.cacheDir, layerCachesDir))
	require.NoError(t, err)
	t.Logf("cache of analysed layers after the run: %d bytes", size)
}
