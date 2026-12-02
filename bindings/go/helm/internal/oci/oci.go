package oci

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/blob/compression/gzippool"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Result holds both the OCI layout blob and the manifest descriptor produced by CopyChartToOCILayout.
type Result struct {
	Blob *filesystem.Blob
	Desc *ociImageSpecV1.Descriptor
}

// CopyChartToOCILayout takes a ChartData helper object and creates an OCI layout from it.
// Three OCI layers are expected: config, tgz contents and optionally a provenance file.
// The result is tagged with the helm chart version.
//
// The manifest carries no creation date, so its digest depends only on the chart and its
// .prov file: the same chart always gives the same digest.
//
// The OCI layout is written to the file at path, which is created or truncated, and
// returned as a blob backed by it. Intermediate data is buffered in the directory of path.
// The caller owns the file: it removes it when this call fails or the blob is no longer read.
// See also: https://github.com/helm/community/blob/main/hips/hip-0006.md#2-support-for-provenance-files
func CopyChartToOCILayout(ctx context.Context, chart *internal.ChartData, path string) (*Result, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open file for OCI layout: %w", err)
	}

	imgDesc, err := writeOCILayout(ctx, chart, file, filepath.Dir(path))
	// The file is closed before it is handed out: an open file can be neither
	// removed nor have its directory removed on windows.
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}

	blob, err := filesystem.GetBlobFromOSPath(path)
	if err != nil {
		return nil, fmt.Errorf("failed to create blob from OCI layout file: %w", err)
	}
	blob.SetMediaType(layout.MediaTypeOCIImageLayoutTarGzipV1)

	return &Result{Blob: blob, Desc: &imgDesc}, nil
}

// ManifestDescriptor returns the manifest descriptor CopyChartToOCILayout gives for the
// same chart, without keeping the layout. Intermediate data is
// buffered in tempDir and removed before the call returns.
func ManifestDescriptor(ctx context.Context, chart *internal.ChartData, tempDir string) (ociImageSpecV1.Descriptor, error) {
	return writeOCILayout(ctx, chart, io.Discard, tempDir)
}

// VerifyChartDigest rebuilds the manifest of the chart and checks
// that its digest is want. want must be an ociArtifactDigest/v1 digest with SHA-256, the
// only digest a chart manifest built here can have.
func VerifyChartDigest(ctx context.Context, chart *internal.ChartData, tempDir string, want *descruntime.Digest) error {
	if want == nil {
		return errors.New("no digest to verify the helm chart manifest against")
	}
	if want.NormalisationAlgorithm != ociArtifactDigestV1 {
		return fmt.Errorf("normalisation algorithm mismatch: expected %s, got %s", ociArtifactDigestV1, want.NormalisationAlgorithm)
	}
	if want.HashAlgorithm != hashAlgorithmSHA256 {
		return fmt.Errorf("hash algorithm mismatch: expected %s, got %s", hashAlgorithmSHA256, want.HashAlgorithm)
	}

	desc, err := ManifestDescriptor(ctx, chart, tempDir)
	if err != nil {
		return fmt.Errorf("failed to rebuild helm chart OCI manifest: %w", err)
	}
	if got := desc.Digest.Encoded(); got != want.Value {
		return fmt.Errorf("digest value mismatch: expected %s, got %s", want.Value, got)
	}
	return nil
}

const (
	ociArtifactDigestV1 = "ociArtifactDigest/v1"
	hashAlgorithmSHA256 = "SHA-256"
)

// writeOCILayout writes the chart as a gzipped OCI layout tagged with the chart version
// to out, buffering the layout in dir.
func writeOCILayout(ctx context.Context, chart *internal.ChartData, out io.Writer, dir string) (_ ociImageSpecV1.Descriptor, err error) {
	zippedBuf := gzippool.Get(out)
	defer gzippool.Put(zippedBuf)

	target, err := tar.NewOCILayoutWriterWithTempFile(zippedBuf, dir)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to create OCI layout writer: %w", err)
	}
	// Releases the buffer file on failure; after the explicit Close below this is a no-op.
	defer func() {
		err = errors.Join(err, target.Close())
	}()

	// Generate and push layers based on the chart to the OCI layout.
	configLayer, chartLayer, provLayer, err := pushChartAndGenerateLayers(ctx, chart, target)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to push chart layers: %w", err)
	}

	layers := []ociImageSpecV1.Descriptor{*chartLayer}
	if provLayer != nil {
		layers = append(layers, *provLayer)
	}

	// The manifest is built by hand: oras.PackManifest always writes the current time as
	// org.opencontainers.image.created, and the digest would change on every build.
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    *configLayer,
		Layers:    layers,
	}, runtime.JSONOptions)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to marshal OCI image manifest: %w", err)
	}
	imgDesc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	if err := target.Push(ctx, imgDesc, bytes.NewReader(manifest)); err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to push OCI image manifest: %w", err)
	}

	if err := target.Tag(ctx, imgDesc, chart.Version); err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to tag OCI image: %w", err)
	}

	if err := errors.Join(target.Close(), zippedBuf.Close()); err != nil {
		return ociImageSpecV1.Descriptor{}, fmt.Errorf("failed to finalize OCI layout: %w", err)
	}

	return imgDesc, nil
}

func pushChartAndGenerateLayers(ctx context.Context, chart *internal.ChartData, target oras.Target) (
	configLayer *ociImageSpecV1.Descriptor,
	chartLayer *ociImageSpecV1.Descriptor,
	provLayer *ociImageSpecV1.Descriptor,
	err error,
) {
	// Create config OCI layer.
	if configLayer, err = pushConfigLayer(ctx, chart.Name, chart.Version, target); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create and push helm chart config layer: %w", err)
	}

	// Create Helm Chart OCI layer.
	if chartLayer, err = pushChartLayer(ctx, chart.ChartBlob, target); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create and push helm chart content layer: %w", err)
	}

	// Create Provenance OCI layer (optional).
	if chart.ProvBlob != nil {
		if provLayer, err = pushProvenanceLayer(ctx, chart.ProvBlob, target); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to create and push helm chart provenance: %w", err)
		}
	}
	return configLayer, chartLayer, provLayer, err
}

func pushConfigLayer(ctx context.Context, name, version string, target oras.Target) (_ *ociImageSpecV1.Descriptor, err error) {
	type chartConfig struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}

	config := chartConfig{Name: name, Version: version}
	jsonConfig, err := json.Marshal(config, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal helm chart config to JSON: %w", err)
	}

	configLayer := &ociImageSpecV1.Descriptor{
		MediaType: registry.ConfigMediaType,
		Digest:    digest.FromBytes(jsonConfig),
		Size:      int64(len(jsonConfig)),
	}
	if err = target.Push(ctx, *configLayer, bytes.NewReader(jsonConfig)); err != nil {
		return nil, fmt.Errorf("failed to push helm chart config layer: %w", err)
	}
	return configLayer, nil
}

func pushProvenanceLayer(ctx context.Context, provenance *filesystem.Blob, target oras.Target) (_ *ociImageSpecV1.Descriptor, err error) {
	provDigStr, known := provenance.Digest()
	if !known {
		return nil, fmt.Errorf("unknown digest for helm provenance")
	}
	provenanceReader, err := provenance.ReadCloser()
	if err != nil {
		return nil, fmt.Errorf("failed to get a reader for helm chart provenance: %w", err)
	}
	defer func() {
		err = errors.Join(err, provenanceReader.Close())
	}()

	provenanceLayer := ociImageSpecV1.Descriptor{
		MediaType: registry.ProvLayerMediaType,
		Digest:    digest.Digest(provDigStr),
		Size:      provenance.Size(),
	}
	if err = target.Push(ctx, provenanceLayer, provenanceReader); err != nil {
		return nil, fmt.Errorf("failed to push helm chart provenance layer: %w", err)
	}

	return &provenanceLayer, nil
}

func pushChartLayer(ctx context.Context, chart *filesystem.Blob, target oras.Target) (_ *ociImageSpecV1.Descriptor, err error) {
	if chart == nil {
		return nil, fmt.Errorf("chart blob must not be nil")
	}
	// We get the reader first because Digest only returns a boolean and no error.
	// This hides errors like, "file not found" or "permission denied" on downloaded content.
	chartReader, err := chart.ReadCloser()
	if err != nil {
		return nil, fmt.Errorf("failed to get a reader for helm chart blob: %w", err)
	}
	defer func() {
		err = errors.Join(err, chartReader.Close())
	}()

	chartDigStr, known := chart.Digest()
	if !known {
		return nil, fmt.Errorf("unknown digest for helm chart")
	}

	chartLayer := ociImageSpecV1.Descriptor{
		MediaType: registry.ChartLayerMediaType,
		Digest:    digest.Digest(chartDigStr),
		Size:      chart.Size(),
	}
	if err = target.Push(ctx, chartLayer, chartReader); err != nil {
		return nil, fmt.Errorf("failed to push helm chart content layer: %w", err)
	}

	return &chartLayer, nil
}
