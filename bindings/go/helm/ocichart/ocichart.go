// Package ocichart checks the digests a component descriptor records for a helm chart stored
// as an OCI artifact (an oci:// chart). OCM v2 records the digest of the chart manifest, OCM v1
// the digest of the chart archive, the chart layer of that manifest. Which layer is the chart
// archive is the helm client's rule, so this package keeps it out of the shared digest code.
package ocichart

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/helm/internal"
)

// ChartLayer returns the chart layer of manifest, the raw image manifest of an oci:// chart.
// It reports false if manifest is not a helm chart manifest or has no chart layer.
// It picks the layer the helm client installs: helm requires the helm config media type and,
// of several chart layers, uses the last one.
func ChartLayer(manifest []byte) (ociImageSpecV1.Descriptor, bool, error) {
	var m ociImageSpecV1.Manifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return ociImageSpecV1.Descriptor{}, false, fmt.Errorf("error decoding manifest: %w", err)
	}
	if m.Config.MediaType != internal.ConfigMediaType {
		return ociImageSpecV1.Descriptor{}, false, nil
	}
	var chart ociImageSpecV1.Descriptor
	var found bool
	for _, layer := range m.Layers {
		if layer.MediaType == internal.ChartLayerMediaType || layer.MediaType == internal.LegacyChartLayerMediaType {
			chart, found = layer, true
		}
	}
	if !found {
		return ociImageSpecV1.Descriptor{}, false, nil
	}
	// The digest comes from a registry: an invalid one would panic when it is compared.
	if err := chart.Digest.Validate(); err != nil {
		return ociImageSpecV1.Descriptor{}, false, fmt.Errorf("invalid digest %q: %w", chart.Digest, err)
	}
	return chart, true, nil
}

// MatchDigest checks which digest of an oci:// chart resourceDigest holds: the manifest
// digest (OCM v2) or the chart layer digest (OCM v1). It returns that digest with the normalisation
// resourceDigest uses, to verify the resource digest and, in the helm digest processor, complete it.
// OCM v2 before v0.22.0 labels the manifest digest genericBlobDigest/v1; that label is kept, because
// the digest may be signed.
func MatchDigest(resourceDigest *descriptor.Digest, manifest, layer digest.Digest) (digest.Digest, string, error) {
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
	return "", "", mismatch(resourceDigest.Value, manifest, layer)
}

// VerifyLayerDigest checks that want, the genericBlobDigest/v1 an OCM v1 component version
// records for an oci:// chart, is the digest of the chart layer of root in store. A chart layer
// listed with another algorithm than want is read and hashed with the algorithm of want.
func VerifyLayerDigest(ctx context.Context, store content.Fetcher, root ociImageSpecV1.Descriptor, want digest.Digest) error {
	if root.MediaType != ociImageSpecV1.MediaTypeImageManifest {
		return mismatch(want.Encoded(), root.Digest, "")
	}
	raw, err := content.FetchAll(ctx, store, root)
	if err != nil {
		return fmt.Errorf("fetch manifest %s: %w", root.Digest, err)
	}
	layer, found, err := ChartLayer(raw)
	if err != nil {
		return fmt.Errorf("manifest %s: %w", root.Digest, err)
	}
	if !found {
		return mismatch(want.Encoded(), root.Digest, "")
	}
	got := layer.Digest
	if got.Algorithm() != want.Algorithm() {
		if got, err = hashLayer(ctx, store, layer, want.Algorithm()); err != nil {
			return err
		}
	}
	if got != want {
		return mismatch(want.Encoded(), root.Digest, got)
	}
	return nil
}

// hashLayer reads layer and returns its digest with algorithm. The read is checked against
// the digest of layer, so the returned digest is of the content the manifest names.
func hashLayer(ctx context.Context, store content.Fetcher, layer ociImageSpecV1.Descriptor, algorithm digest.Algorithm) (_ digest.Digest, err error) {
	rc, err := store.Fetch(ctx, layer)
	if err != nil {
		return "", fmt.Errorf("fetch chart layer %s: %w", layer.Digest, err)
	}
	defer func() { err = errors.Join(err, rc.Close()) }()
	verified := content.NewVerifyReader(rc, layer)
	hashed, err := algorithm.FromReader(verified)
	if err != nil {
		return "", fmt.Errorf("read chart layer %s: %w", layer.Digest, err)
	}
	if err := verified.Verify(); err != nil {
		return "", fmt.Errorf("verify chart layer %s: %w", layer.Digest, err)
	}
	return hashed, nil
}

func mismatch(want string, manifest, layer digest.Digest) error {
	if layer == "" {
		return fmt.Errorf("digest value mismatch: expected %s, got manifest %s, which has no chart layer", want, manifest.Encoded())
	}
	// Both digests were compared, so name both: either may be the one the recorder meant.
	return fmt.Errorf("digest value mismatch: expected %s, got manifest %s and chart layer %s", want, manifest.Encoded(), layer.Encoded())
}
