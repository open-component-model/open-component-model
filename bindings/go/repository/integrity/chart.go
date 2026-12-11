package integrity

import (
	"encoding/json/v2"
	"fmt"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

// Media types of the chart layer of a helm chart stored as an OCI artifact, as declared
// by helm.sh/helm/v4/pkg/registry.
const (
	helmChartLayerMediaType       = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	legacyHelmChartLayerMediaType = "application/tar+gzip"
)

// OCIChartLayer returns the chart layer listed in manifest, the raw image manifest of an
// oci:// chart. It reports false if manifest has no chart layer.
func OCIChartLayer(manifest []byte) (ociImageSpecV1.Descriptor, bool, error) {
	var m ociImageSpecV1.Manifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return ociImageSpecV1.Descriptor{}, false, fmt.Errorf("error decoding manifest: %w", err)
	}
	for _, layer := range m.Layers {
		if layer.MediaType != helmChartLayerMediaType && layer.MediaType != legacyHelmChartLayerMediaType {
			continue
		}
		// The digest comes from a registry: an invalid one would panic when it is compared.
		if err := layer.Digest.Validate(); err != nil {
			return ociImageSpecV1.Descriptor{}, false, fmt.Errorf("invalid digest %q: %w", layer.Digest, err)
		}
		return layer, true, nil
	}
	return ociImageSpecV1.Descriptor{}, false, nil
}

// MatchOCIChartDigest checks which digest of an oci:// chart resourceDigest holds: the manifest
// digest (OCM v2) or the chart layer digest (OCM v1). It returns that digest with the normalisation
// resourceDigest uses, to verify the resource digest and, in the helm digest processor, complete it.
// OCM v2 before v0.21.0 labels the manifest digest genericBlobDigest/v1; that label is kept, because
// the digest may be signed.
func MatchOCIChartDigest(resourceDigest *descriptor.Digest, manifest, layer digest.Digest) (digest.Digest, string, error) {
	var layerValue string
	if layer != "" {
		layerValue = layer.Encoded()
	}
	switch resourceDigest.Value {
	case manifest.Encoded(), "": // a digest without a value is completed with the manifest digest
		switch resourceDigest.NormalisationAlgorithm {
		case descriptor.OCIArtifactDigestV1, "":
			return manifest, descriptor.OCIArtifactDigestV1, nil
		case descriptor.GenericBlobDigestV1:
			if resourceDigest.Value != "" {
				return manifest, descriptor.GenericBlobDigestV1, nil
			}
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
