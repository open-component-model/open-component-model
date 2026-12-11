package download

import (
	"context"
	"encoding/json/v2"
	"fmt"

	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/registry/remote"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/helm/internal"
)

// MatchOCIChartDigest checks which digest of an oci:// chart resourceDigest holds: the manifest
// digest (OCM v2) or the chart layer digest (OCM v1). It returns that digest with the normalisation
// resourceDigest uses, for the helm digest processor to verify and complete the resource digest.
func MatchOCIChartDigest(resourceDigest *descriptor.Digest, manifest, layer godigest.Digest) (godigest.Digest, string, error) {
	var layerValue string
	if layer != "" {
		layerValue = layer.Encoded()
	}
	switch resourceDigest.Value {
	case manifest.Encoded(), "": // a digest without a value is completed with the manifest digest
		if resourceDigest.NormalisationAlgorithm == descriptor.OCIArtifactDigestV1 || resourceDigest.NormalisationAlgorithm == "" {
			return manifest, descriptor.OCIArtifactDigestV1, nil
		}
		return "", "", fmt.Errorf("normalisation algorithm mismatch: expected %s, got %s", descriptor.OCIArtifactDigestV1, resourceDigest.NormalisationAlgorithm)
	case layerValue:
		if resourceDigest.NormalisationAlgorithm == descriptor.GenericBlobDigestV1 { // OCM v1
			return layer, descriptor.GenericBlobDigestV1, nil
		}
		return "", "", fmt.Errorf("normalisation algorithm mismatch: a chart layer digest must be labelled %s, got %q", descriptor.GenericBlobDigestV1, resourceDigest.NormalisationAlgorithm)
	}
	if layer == "" {
		return "", "", fmt.Errorf("digest value mismatch: expected %s, got manifest %s, which has no chart layer", resourceDigest.Value, manifest.Encoded())
	}
	// Both digests were compared, so name both: either may be the one the recorder meant.
	return "", "", fmt.Errorf("digest value mismatch: expected %s, got manifest %s and chart layer %s",
		resourceDigest.Value, manifest.Encoded(), layer.Encoded())
}

// readOCIChartDigests fetches only the manifest reference names in repo and reads both
// digests from it.
func readOCIChartDigests(ctx context.Context, repo *remote.Repository, reference string) (manifest, layer godigest.Digest, err error) {
	desc, raw, err := oras.FetchBytes(ctx, repo, reference, oras.DefaultFetchBytesOptions)
	if err != nil {
		return "", "", err
	}
	manifest = desc.Digest
	if err := manifest.Validate(); err != nil {
		return "", "", fmt.Errorf("invalid digest %q: %w", manifest, err)
	}
	if desc.MediaType != ociImageSpecV1.MediaTypeImageManifest {
		// Not a chart manifest, so there is no chart layer to read, only its digest to compare.
		return manifest, "", nil
	}
	var content ociImageSpecV1.Manifest
	if err := json.Unmarshal(raw, &content); err != nil {
		return "", "", fmt.Errorf("error decoding manifest: %w", err)
	}
	for _, l := range content.Layers {
		if l.MediaType == internal.ChartLayerMediaType || l.MediaType == internal.LegacyChartLayerMediaType {
			if err := l.Digest.Validate(); err != nil {
				return "", "", fmt.Errorf("invalid digest %q: %w", l.Digest, err)
			}
			return manifest, l.Digest, nil
		}
	}
	return manifest, "", nil
}
