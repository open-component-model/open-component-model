package download

import (
	"context"
	"fmt"

	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/registry/remote"

	"ocm.software/open-component-model/bindings/go/repository/integrity"
)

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
	chart, _, err := integrity.OCIChartLayer(raw)
	if err != nil {
		return "", "", err
	}
	return manifest, chart.Digest, nil
}
