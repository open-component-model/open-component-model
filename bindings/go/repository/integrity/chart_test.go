package integrity

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

func TestMatchOCIChartDigest(t *testing.T) {
	manifest := digest.FromString("helm manifest")
	layer := digest.FromString("chart archive")
	other := digest.FromString("other")
	for _, test := range []struct {
		name           string
		resourceDigest *descriptor.Digest
		// layer is the chart layer digest of the manifest; empty if it has none.
		layer             digest.Digest
		wantDigest        digest.Digest
		wantNormalisation string
		wantError         string
	}{
		{
			name:              "hash algorithm only",
			resourceDigest:    &descriptor.Digest{HashAlgorithm: "SHA-256"},
			layer:             layer,
			wantDigest:        manifest,
			wantNormalisation: descriptor.OCIArtifactDigestV1,
		},
		{
			name:           "generic blob label only",
			resourceDigest: &descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1},
			layer:          layer,
			wantError:      "normalisation algorithm mismatch: expected ociArtifactDigest/v1, got genericBlobDigest/v1",
		},
		{
			name:              "manifest digest labelled as generic blob, as OCM v2 before v0.21.0 records it",
			resourceDigest:    &descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: manifest.Encoded()},
			layer:             layer,
			wantDigest:        manifest,
			wantNormalisation: descriptor.GenericBlobDigestV1,
		},
		{
			name:              "manifest digest without label",
			resourceDigest:    &descriptor.Digest{Value: manifest.Encoded()},
			layer:             layer,
			wantDigest:        manifest,
			wantNormalisation: descriptor.OCIArtifactDigestV1,
		},
		{
			name:           "manifest digest with another normalisation",
			resourceDigest: &descriptor.Digest{NormalisationAlgorithm: "jsonNormalisation/v1", Value: manifest.Encoded()},
			layer:          layer,
			wantError:      "normalisation algorithm mismatch: expected ociArtifactDigest/v1, got jsonNormalisation/v1",
		},
		{
			name:           "chart layer digest without label",
			resourceDigest: &descriptor.Digest{Value: layer.Encoded()},
			layer:          layer,
			wantError:      "a chart layer digest must be labelled genericBlobDigest/v1",
		},
		{
			name:           "other digest, manifest without chart layer",
			resourceDigest: &descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: other.Encoded()},
			wantError:      "digest value mismatch: expected " + other.Encoded() + ", got manifest " + manifest.Encoded() + ", which has no chart layer",
		},
		{
			name:              "manifest digest, manifest without chart layer",
			resourceDigest:    &descriptor.Digest{NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: manifest.Encoded()},
			wantDigest:        manifest,
			wantNormalisation: descriptor.OCIArtifactDigestV1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := require.New(t)
			gotDigest, gotNormalisation, err := MatchOCIChartDigest(test.resourceDigest, manifest, test.layer)
			if test.wantError != "" {
				r.ErrorContains(err, test.wantError)
				return
			}
			r.NoError(err)
			r.Equal(test.wantDigest, gotDigest)
			r.Equal(test.wantNormalisation, gotNormalisation)
		})
	}
}
