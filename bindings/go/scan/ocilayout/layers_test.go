package ocilayout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// writeBlob adds a blob to the layout at dir and returns its descriptor.
func writeBlob(t *testing.T, dir, mediaType string, content []byte) ociImageSpecV1.Descriptor {
	t.Helper()
	sum := sha256.Sum256(content)
	encoded := hex.EncodeToString(sum[:])
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blobs", "sha256", encoded), content, 0o644))
	return ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: digest.NewDigestFromEncoded(digest.SHA256, encoded), Size: int64(len(content))}
}

// writeManifest adds an image manifest with the given layers to the layout at dir.
func writeManifest(t *testing.T, dir string, layers ...ociImageSpecV1.Descriptor) ociImageSpecV1.Descriptor {
	t.Helper()
	data, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    writeBlob(t, dir, ociImageSpecV1.MediaTypeImageConfig, []byte("{}")),
		Layers:    layers,
	}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	return writeBlob(t, dir, ociImageSpecV1.MediaTypeImageManifest, data)
}

func TestLayersOfAGeneratedLayout(t *testing.T) {
	dir, _ := extracted(t, 2)
	images, err := Images(dir)
	require.NoError(t, err)
	require.Len(t, images, 2)

	seen := map[string]bool{}
	for _, image := range images {
		layers, err := Layers(dir, image.Digest)
		require.NoError(t, err)
		require.Len(t, layers, 1, "a generated image has one layer")
		layer := layers[0]
		require.Equal(t, ociImageSpecV1.MediaTypeImageLayer, layer.MediaType)
		require.False(t, seen[layer.Digest], "every generated image has a layer of its own")
		seen[layer.Digest] = true

		content, err := os.ReadFile(layer.Path)
		require.NoError(t, err)
		require.Equal(t, layer.Digest, digest.FromBytes(content).String(), "the path is the file of the blob")
		require.Equal(t, int64(len(content)), layer.Size)
		require.True(t, filepath.IsAbs(layer.Path), "an absolute directory gives absolute paths")

		// What Layers names is what Extract unpacks.
		blob, err := filesystem.GetBlobFromOSPath(layer.Path)
		require.NoError(t, err)
		unpacked := filepath.Join(t.TempDir(), "layer")
		require.NoError(t, Extract(t.Context(), blob, unpacked))
		entries, err := os.ReadDir(unpacked)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
	}
}

func TestLayersInManifestOrderAndShared(t *testing.T) {
	dir := t.TempDir()
	base := writeBlob(t, dir, ociImageSpecV1.MediaTypeImageLayerGzip, []byte("base"))
	first := writeBlob(t, dir, ociImageSpecV1.MediaTypeImageLayer, []byte("first"))
	second := writeBlob(t, dir, "application/vnd.example.thing", []byte("second"))
	one := writeManifest(t, dir, base, first)
	other := writeManifest(t, dir, second, base)

	layers, err := Layers(dir, one.Digest.String())
	require.NoError(t, err)
	require.Equal(t, []Layer{
		{Digest: base.Digest.String(), MediaType: base.MediaType, Size: 4, Path: filepath.Join(dir, "blobs", "sha256", base.Digest.Encoded())},
		{Digest: first.Digest.String(), MediaType: first.MediaType, Size: 5, Path: filepath.Join(dir, "blobs", "sha256", first.Digest.Encoded())},
	}, layers)

	layers, err = Layers(dir, other.Digest.String())
	require.NoError(t, err)
	require.Len(t, layers, 2)
	require.Equal(t, second.Digest.String(), layers[0].Digest)
	require.Equal(t, "application/vnd.example.thing", layers[0].MediaType)
	require.Equal(t, filepath.Join(dir, "blobs", "sha256", base.Digest.Encoded()), layers[1].Path, "a shared layer is one file")
}

func TestLayersErrors(t *testing.T) {
	t.Run("no layout", func(t *testing.T) {
		_, err := Layers(filepath.Join(t.TempDir(), "missing"), digest.FromString("x").String())
		require.ErrorContains(t, err, "open oci layout")
	})
	t.Run("not a digest", func(t *testing.T) {
		_, err := Layers(t.TempDir(), "../../etc/hosts")
		require.ErrorContains(t, err, "read image manifest ../../etc/hosts of oci layout")
	})
	t.Run("manifest is not in the layout", func(t *testing.T) {
		missing := digest.FromString("missing").String()
		_, err := Layers(t.TempDir(), missing)
		require.ErrorContains(t, err, "read image manifest "+missing+" of oci layout")
	})
	t.Run("manifest names no layers", func(t *testing.T) {
		dir := t.TempDir()
		manifest := writeManifest(t, dir)
		_, err := Layers(dir, manifest.Digest.String())
		require.EqualError(t, err, "image manifest "+manifest.Digest.String()+" names no layers")
	})
	t.Run("layer is not in the layout", func(t *testing.T) {
		dir := t.TempDir()
		layer := writeBlob(t, dir, ociImageSpecV1.MediaTypeImageLayer, []byte("layer"))
		manifest := writeManifest(t, dir, layer)
		require.NoError(t, os.Remove(filepath.Join(dir, "blobs", "sha256", layer.Digest.Encoded())))
		_, err := Layers(dir, manifest.Digest.String())
		require.ErrorContains(t, err, "layer "+layer.Digest.String()+" of image manifest "+manifest.Digest.String()+" is not in the oci layout")
	})
	t.Run("layer with a digest that is none", func(t *testing.T) {
		dir := t.TempDir()
		manifest := writeManifest(t, dir, ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageLayer, Digest: "nonsense"})
		_, err := Layers(dir, manifest.Digest.String())
		require.ErrorContains(t, err, "layer of image manifest "+manifest.Digest.String())
	})
}
