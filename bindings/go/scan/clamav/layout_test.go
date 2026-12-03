package clamav

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// testLayer is a layer of a test image: a blob and the media type its manifest gives it.
type testLayer struct {
	mediaType string
	content   []byte
}

func (l testLayer) digest() string {
	return digestOf(l.content)
}

// testImage is an image of a test layout.
type testImage struct {
	os, architecture string
	layers           []testLayer
}

func digestOf(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// tarOf returns a tar archive with the files, in the order of their names.
func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name]))}))
		_, err := writer.Write([]byte(files[name]))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return archive.Bytes()
}

func gzipOf(t *testing.T, content []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return compressed.Bytes()
}

// tarLayer is an uncompressed tar layer with the files.
func tarLayer(t *testing.T, files map[string]string) testLayer {
	t.Helper()
	return testLayer{mediaType: ociImageSpecV1.MediaTypeImageLayer, content: tarOf(t, files)}
}

// gzipLayer is a gzip-compressed tar layer with the files.
func gzipLayer(t *testing.T, files map[string]string) testLayer {
	t.Helper()
	return testLayer{mediaType: ociImageSpecV1.MediaTypeImageLayerGzip, content: gzipOf(t, tarOf(t, files))}
}

// layoutOf returns an OCI layout as tar whose index lists the images, and the digests
// of their manifests in the order of the images.
func layoutOf(t *testing.T, images ...testImage) (blob.ReadOnlyBlob, []string) {
	t.Helper()
	blobs := map[string][]byte{}
	add := func(mediaType string, content []byte) ociImageSpecV1.Descriptor {
		d := digest.Digest(digestOf(content))
		blobs[d.Encoded()] = content
		return ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(content))}
	}
	document := func(mediaType string, value any) ociImageSpecV1.Descriptor {
		data, err := json.Marshal(value, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return add(mediaType, data)
	}

	index := ociImageSpecV1.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociImageSpecV1.MediaTypeImageIndex}
	manifests := make([]string, 0, len(images))
	for _, image := range images {
		platform := ociImageSpecV1.Platform{OS: image.os, Architecture: image.architecture}
		manifest := ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    document(ociImageSpecV1.MediaTypeImageConfig, ociImageSpecV1.Image{Platform: platform}),
		}
		for _, layer := range image.layers {
			manifest.Layers = append(manifest.Layers, add(layer.mediaType, layer.content))
		}
		descriptor := document(ociImageSpecV1.MediaTypeImageManifest, manifest)
		descriptor.Platform = &platform
		index.Manifests = append(index.Manifests, descriptor)
		manifests = append(manifests, descriptor.Digest.String())
	}
	indexData, err := json.Marshal(index, ocmruntime.JSONOptions)
	require.NoError(t, err)

	files := map[string]string{
		ociImageSpecV1.ImageLayoutFile: `{"imageLayoutVersion":"1.0.0"}`,
		ociImageSpecV1.ImageIndexFile:  string(indexData),
	}
	for encoded, content := range blobs {
		files["blobs/sha256/"+encoded] = string(content)
	}
	return direct.NewFromBytes(tarOf(t, files)), manifests
}

// layoutTarget is an oci_layout target of the images.
func layoutTarget(t *testing.T, images ...testImage) (scan.Target, []string) {
	t.Helper()
	layout, manifests := layoutOf(t, images...)
	return scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: layout}}}, manifests
}

func archiveTarget(t *testing.T, files map[string]string) scan.Target {
	t.Helper()
	return scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: direct.NewFromBytes(gzipOf(t, tarOf(t, files)))}}}
}

func fileTarget(content string) scan.Target {
	return scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte(content))}}}
}

// request is a scan request for the target.
func request(target scan.Target) scan.Request {
	return scan.Request{Resource: scan.Resource{Name: "image", Version: "1.0.0", Type: "ociImage"}, Target: target}
}

// findingJSON is the data of a malware finding as the scanner reports it.
func findingJSON(filename, content, signature, context, severity string) string {
	parts := []string{
		`"filename":"` + filename + `"`,
		`"content_digest":"` + digestOf([]byte(content)) + `"`,
		`"malware":"` + signature + `"`,
	}
	if context != "" {
		parts = append(parts, `"context":"`+context+`"`)
	}
	return `{"finding":{` + strings.Join(parts, ",") + `},"octets_count":` + strconv.Itoa(len(content)) + `,"severity":"` + severity + `"}`
}
