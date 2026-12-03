package trivy

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// fetching returns a scanner on the fake trivy that fetches from the registry.
func (f *fake) fetching(registry *fetchtest.Registry, more ...Option) *Scanner {
	fetcher := fetch.New(fetch.WithHTTPClient(registry.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))
	return f.ready(append([]Option{WithFetcher(fetcher)}, more...)...)
}

// generatedLayout returns a generated layout of two images and one attestation manifest.
func generatedLayout(t *testing.T) (blob.ReadOnlyBlob, benchdata.Layout) {
	t.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, 2, 0)
	require.NoError(t, err)
	return direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType)), description
}

func referenceRequest(reference string) scan.Request {
	return scan.Request{Resource: resource, Target: scan.Target{
		Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &scan.Reference{OCI: reference}}},
	}}
}

// layerRequests returns the blobs the registry was asked for that are no config: the
// layers.
func layerRequests(registry *fetchtest.Registry, layers ...string) []string {
	var asked []string
	for _, request := range registry.Requests() {
		for _, layer := range layers {
			if strings.HasSuffix(request.Path, "/blobs/"+layer) {
				asked = append(asked, layer)
			}
		}
	}
	return asked
}

// layersOf returns the digests of the layers of the images of a served layout.
func layersOf(t *testing.T, registry *fetchtest.Registry, reference string) []string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "layout")
	fetcher := fetch.New(fetch.WithHTTPClient(registry.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))
	_, err := fetcher.Layout(t.Context(), scan.Reference{OCI: reference}, dir)
	require.NoError(t, err)
	images, err := ocilayout.Images(dir)
	require.NoError(t, err)
	var layers []string
	for _, image := range images {
		ids, err := ocilayout.LayerIDs(dir, image.Digest)
		require.NoError(t, err)
		for _, id := range ids {
			layers = append(layers, id.Descriptor.Digest.String())
		}
	}
	registry.Reset()
	return layers
}

func TestReferenceIsDeclaredByAScannerThatFetches(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)

	without := f.ready()
	capabilities, err := without.Capabilities(t.Context())
	require.NoError(t, err)
	require.False(t, capabilities.FetchesByReference())
	_, err = without.Scan(t.Context(), referenceRequest("registry.example/team/app@sha256:"+strings.Repeat("a", 64)))
	require.ErrorIs(t, err, scan.ErrUnsupported)

	with := f.fetching(registry)
	capabilities, err = with.Capabilities(t.Context())
	require.NoError(t, err)
	require.True(t, capabilities.FetchesByReference())
	require.True(t, capabilities.AcceptsTarget(scan.TargetKindOCILayout), "content is still accepted")
}

func TestReferenceIsScannedLikeTheLayoutItNames(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)
	content, description := generatedLayout(t)
	reference := registry.Host() + "/team/app@" + registry.AddLayoutBlob("team/app", content)
	layers := layersOf(t, registry, reference)
	scanner := f.fetching(registry)

	sent, err := scanner.Scan(t.Context(), scan.Request{Resource: resource, Target: scan.Target{
		Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}},
	}})
	require.NoError(t, err)
	f.reset()

	fetched, err := scanner.Scan(t.Context(), referenceRequest(reference))
	require.NoError(t, err)
	require.Equal(t, scan.TargetKindReference, fetched.Target)
	require.Len(t, fetched.Results, 2)
	for i := range sent.Results {
		require.Equal(t, description.Images[i].Platform, fetched.Results[i].Platform)
		require.Equal(t, description.Images[i].Digest, fetched.Results[i].Digest)
		require.Equal(t, sent.Results[i].Vulnerabilities, fetched.Results[i].Vulnerabilities, "the findings do not depend on how the image arrived")
		require.NotNil(t, fetched.Results[i].SBOM)
	}
	require.ElementsMatch(t, layers, layerRequests(registry, layers...), "every layer was fetched, once")

	// One run per image, on the layout, with the cache of analysed layers of the scan.
	runs := f.commands("image")
	require.Len(t, runs, 2)
	cacheDir := filepath.Join(f.cacheDir, "layers", "0")
	for _, run := range runs {
		require.Equal(t, "--input", run[len(run)-2])
		require.Equal(t, cacheDir, run[slices.Index(run, "--cache-dir")+1])
		require.NotContains(t, run, "memory", "the analysis of the layers is kept")
		require.Contains(t, run, "--skip-db-update")
	}
	// The databases of the scanner are those of the cache directory of the run.
	for _, db := range []string{"db", "java-db"} {
		require.FileExists(t, filepath.Join(cacheDir, db, "metadata.json"))
	}
	f.requireEmptyTemp()

	t.Run("again: no layer is downloaded", func(t *testing.T) {
		registry.Reset()
		f.reset()
		again, err := scanner.Scan(t.Context(), referenceRequest(reference))
		require.NoError(t, err)
		require.Equal(t, fetched.Results, again.Results)
		require.Empty(t, layerRequests(registry, layers...))
		require.NotEmpty(t, registry.Requests(), "the manifests are read, and checked, every time")
		require.Len(t, f.commands("image"), 2)
		f.requireEmptyTemp()
	})
	t.Run("the cache lost its layers: they are fetched and the image is scanned", func(t *testing.T) {
		// What trivy keeps is gone while the record of it is still there, as after a
		// new version of trivy that keeps layers under other names.
		require.NoError(t, os.RemoveAll(filepath.Join(cacheDir, "fanal")))
		registry.Reset()
		f.reset()
		again, err := scanner.Scan(t.Context(), referenceRequest(reference))
		require.NoError(t, err)
		require.Equal(t, fetched.Results, again.Results)
		require.ElementsMatch(t, layers, layerRequests(registry, layers...))
		require.Len(t, f.commands("image"), 3, "the first image is scanned once more after its layers were fetched")
		f.requireEmptyTemp()

		registry.Reset()
		_, err = scanner.Scan(t.Context(), referenceRequest(reference))
		require.NoError(t, err)
		require.Empty(t, layerRequests(registry, layers...), "and the cache knows them again")
	})
	t.Run("a cache beyond its bound is emptied before it is used", func(t *testing.T) {
		small := f.fetching(registry, WithLayerCacheMaxBytes(100))
		registry.Reset()
		_, err := small.Scan(t.Context(), referenceRequest(reference))
		require.NoError(t, err)
		require.ElementsMatch(t, layers, layerRequests(registry, layers...))
		size, err := dirSize(cacheDir)
		require.NoError(t, err)
		require.Greater(t, size, int64(100), "the scan itself fills it again")
	})
}

func TestScansAtTheSameTimeHaveCachesOfTheirOwn(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)
	content, _ := generatedLayout(t)
	reference := registry.Host() + "/team/app@" + registry.AddLayoutBlob("team/app", content)
	scanner := f.fetching(registry)
	// Trivy locks its cache for the length of a run.
	t.Setenv(fakeSleep, "image:300ms")

	var scans sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		scans.Go(func() { _, errs[i] = scanner.Scan(t.Context(), referenceRequest(reference)) })
	}
	scans.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	used := make(map[string]int)
	for _, run := range f.commands("image") {
		used[filepath.Base(run[slices.Index(run, "--cache-dir")+1])]++
	}
	require.Equal(t, map[string]int{"0": 2, "1": 2, "2": 2}, used, "every scan ran its two images on one cache, and no two scans shared one")

	// One after the other they use the first again.
	t.Setenv(fakeSleep, "")
	f.reset()
	_, err := scanner.Scan(t.Context(), referenceRequest(reference))
	require.NoError(t, err)
	for _, run := range f.commands("image") {
		require.Equal(t, "0", filepath.Base(run[slices.Index(run, "--cache-dir")+1]))
	}
}

func TestReferenceWithAnotherDigestIsNotScanned(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)
	content, _ := generatedLayout(t)
	reference := registry.Host() + "/team/app@" + registry.AddLayoutBlob("team/app", content)
	layers := layersOf(t, registry, reference)
	registry.Corrupt(layers[1])

	_, err := f.fetching(registry).Scan(t.Context(), referenceRequest(reference))
	require.ErrorIs(t, err, fetch.ErrDigestMismatch)
	require.ErrorIs(t, err, scan.ErrFetch)
	require.Empty(t, f.commands("image"), "trivy saw nothing")
	f.requireEmptyTemp()
	require.NoDirExists(t, filepath.Join(f.cacheDir, "layers", "0", "known"), "and nothing is recorded as analysed")
}

// handMadeImage serves an image of one layer whose config names diffID for it, and
// returns its reference.
func handMadeImage(t *testing.T, registry *fetchtest.Registry, repository string, layer []byte, mediaType string, diffID digest.Digest) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "layout")
	writer, err := ocilayout.Create(dir)
	require.NoError(t, err)
	add := func(mediaType string, data []byte) ociImageSpecV1.Descriptor {
		desc := ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
		require.NoError(t, writer.WriteBlob(desc, bytes.NewReader(data)))
		return desc
	}
	document := func(v any) []byte {
		data, err := json.Marshal(v, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return data
	}
	layerDesc := add(mediaType, layer)
	config := add(ociImageSpecV1.MediaTypeImageConfig, document(ociImageSpecV1.Image{
		Platform: ociImageSpecV1.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ociImageSpecV1.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
	}))
	manifest := add(ociImageSpecV1.MediaTypeImageManifest, document(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ociImageSpecV1.Descriptor{layerDesc},
	}))
	require.NoError(t, writer.SetRoot(manifest))
	require.NoError(t, writer.Close())
	return registry.Host() + "/" + repository + "@" + registry.AddLayout(repository, dir)
}

func TestLayerIsCheckedAgainstItsDiffIDBeforeItIsRemembered(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)
	scanner := f.fetching(registry)
	layer := []byte("the files of a layer, as a tar")
	someoneElses := digest.FromString("the layer of a base image many images have")

	// An image that names the diff ID of somebody else's layer for content of its own:
	// its analysis would be remembered as that of the other layer.
	lying := handMadeImage(t, registry, "team/lying", layer, ociImageSpecV1.MediaTypeImageLayer, someoneElses)
	_, err := scanner.Scan(t.Context(), referenceRequest(lying))
	require.ErrorIs(t, err, fetch.ErrDigestMismatch)
	require.ErrorIs(t, err, scan.ErrFetch)
	require.ErrorContains(t, err, "is not the layer its image config names")
	require.Empty(t, f.commands("image"), "trivy saw nothing, and remembers nothing")

	honest := handMadeImage(t, registry, "team/honest", layer, ociImageSpecV1.MediaTypeImageLayer, digest.FromBytes(layer))
	_, err = scanner.Scan(t.Context(), referenceRequest(honest))
	require.NoError(t, err)
	require.Len(t, f.commands("image"), 1)

	t.Run("a layer that cannot be checked is scanned without the cache", func(t *testing.T) {
		f.reset()
		// The first bytes of a zstd frame.
		packed := append([]byte{0x28, 0xb5, 0x2f, 0xfd}, layer...)
		unchecked := handMadeImage(t, registry, "team/zstd", packed, "application/vnd.oci.image.layer.v1.tar+zstd", someoneElses)
		_, err := scanner.Scan(t.Context(), referenceRequest(unchecked))
		require.NoError(t, err)
		runs := f.commands("image")
		require.Len(t, runs, 1)
		require.Contains(t, runs[0], "memory", "what trivy finds in the layer is kept nowhere")
		require.Equal(t, f.cacheDir, runs[0][slices.Index(runs[0], "--cache-dir")+1])
	})
}

func TestReferenceWithoutACacheDirectoryOfItsOwn(t *testing.T) {
	f := useFake(t)
	registry := fetchtest.NewRegistry(t)
	content, _ := generatedLayout(t)
	reference := registry.Host() + "/team/app@" + registry.AddLayoutBlob("team/app", content)
	layers := layersOf(t, registry, reference)
	// Trivy's own cache directory is not this scanner's to divide: every layer is
	// fetched, every time, and scanned like a layout that was sent.
	f.seed(fakeBuilt, fakeBuilt)
	t.Setenv(fakeDefaultCache, f.cacheDir)
	fetcher := fetch.New(fetch.WithHTTPClient(registry.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))
	scanner := New(WithBinary(os.Args[0]), WithTempDir(f.tempDir), WithFetcher(fetcher), WithoutDBMaxAge())
	require.NoError(t, scanner.LoadDB(t.Context()))
	for range 2 {
		registry.Reset()
		f.reset()
		_, err := scanner.Scan(t.Context(), referenceRequest(reference))
		require.NoError(t, err)
		require.ElementsMatch(t, layers, layerRequests(registry, layers...))
		for _, run := range f.commands("image") {
			require.Contains(t, run, "memory")
		}
	}
	require.NoDirExists(t, filepath.Join(f.cacheDir, "layers"))
}
