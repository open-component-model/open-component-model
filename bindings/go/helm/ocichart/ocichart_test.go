package ocichart

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

func TestMatchDigest(t *testing.T) {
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
			name:              "manifest digest labelled as generic blob, as OCM v2 before v0.22.0 records it",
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
			gotDigest, gotNormalisation, err := MatchDigest(test.resourceDigest, manifest, test.layer)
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

// chartStore holds an image manifest with config media type config and layers in memory.
func chartStore(t *testing.T, config string, layers ...[2]string) (*memory.Store, ociImageSpecV1.Descriptor) {
	t.Helper()
	r := require.New(t)
	store := memory.New()
	push := func(mediaType string, data []byte) ociImageSpecV1.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, data)
		r.NoError(store.Push(t.Context(), desc, bytes.NewReader(data)))
		return desc
	}
	m := ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    push(config, []byte(`{"name":"mychart","version":"0.1.0"}`)),
	}
	for _, l := range layers {
		m.Layers = append(m.Layers, push(l[0], []byte(l[1])))
	}
	raw, err := json.Marshal(m)
	r.NoError(err)
	return store, push(ociImageSpecV1.MediaTypeImageManifest, raw)
}

func TestVerifyLayerDigest(t *testing.T) {
	const (
		chartMediaType  = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
		legacyMediaType = "application/tar+gzip"
		configMediaType = "application/vnd.cncf.helm.config.v1+json"
	)
	chart := digest.FromString("chart archive")
	other := digest.FromString("other chart")
	for _, tc := range []struct {
		name      string
		config    string
		layers    [][2]string
		want      digest.Digest
		wantError string
	}{
		{name: "chart layer", config: configMediaType, layers: [][2]string{{chartMediaType, "chart archive"}}, want: chart},
		{name: "legacy chart layer", config: configMediaType, layers: [][2]string{{legacyMediaType, "chart archive"}}, want: chart},
		{name: "SHA-512 chart layer", config: configMediaType, layers: [][2]string{{chartMediaType, "chart archive"}}, want: digest.SHA512.FromString("chart archive")},
		{name: "other chart", config: configMediaType, layers: [][2]string{{chartMediaType, "other chart"}}, want: chart, wantError: "digest value mismatch"},
		{name: "SHA-512 of other chart", config: configMediaType, layers: [][2]string{{chartMediaType, "other chart"}}, want: digest.SHA512.FromString("chart archive"), wantError: "digest value mismatch"},
		{
			// helm installs the last chart layer, so an earlier one must not vouch for it.
			name: "recorded chart is not the layer helm installs", config: configMediaType,
			layers: [][2]string{{legacyMediaType, "chart archive"}, {chartMediaType, "other chart"}},
			want:   chart, wantError: "chart layer " + other.Encoded(),
		},
		{name: "not a helm chart", config: "application/vnd.oci.image.config.v1+json", layers: [][2]string{{legacyMediaType, "chart archive"}}, want: chart, wantError: "which has no chart layer"},
		{name: "no chart layer", config: configMediaType, want: chart, wantError: "which has no chart layer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root := chartStore(t, tc.config, tc.layers...)
			err := VerifyLayerDigest(t.Context(), store, root, tc.want)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestVerifyLayerDigest_InvalidLayerDigest(t *testing.T) {
	r := require.New(t)
	store := memory.New()
	raw, err := json.Marshal(ociImageSpecV1.Manifest{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    ociImageSpecV1.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json"},
		Layers:    []ociImageSpecV1.Descriptor{{MediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip", Digest: "bogus"}},
	})
	r.NoError(err)
	root := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageManifest, raw)
	r.NoError(store.Push(t.Context(), root, bytes.NewReader(raw)))
	r.ErrorContains(VerifyLayerDigest(t.Context(), store, root, digest.FromString("chart archive")), `invalid digest "bogus"`)
}
