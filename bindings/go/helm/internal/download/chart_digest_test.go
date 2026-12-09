package download

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

func TestMatchOCIChartDigest(t *testing.T) {
	manifest := godigest.FromString("helm manifest")
	layer := godigest.FromString("chart archive")
	other := godigest.FromString("other")
	for _, test := range []struct {
		name           string
		resourceDigest *descriptor.Digest
		// layer is the chart layer digest of the manifest; empty if it has none.
		layer             godigest.Digest
		wantDigest        godigest.Digest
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
			name:           "manifest digest labelled as generic blob",
			resourceDigest: &descriptor.Digest{NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: manifest.Encoded()},
			layer:          layer,
			wantError:      "normalisation algorithm mismatch: expected ociArtifactDigest/v1, got genericBlobDigest/v1",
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

// An oci:// reference may point to an image index, not a chart manifest. Then only the index
// digest can be compared: the index has no chart layer.
func TestReadOCIChartDigests_ImageIndex(t *testing.T) {
	r := require.New(t)
	chartManifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Layers: []ociImageSpecV1.Descriptor{{
			MediaType: registry.ChartLayerMediaType,
			Digest:    godigest.FromString("chart archive"),
			Size:      int64(len("chart archive")),
		}},
	})
	r.NoError(err)
	index, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: []ociImageSpecV1.Descriptor{{
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Digest:    godigest.FromBytes(chartManifest),
			Size:      int64(len(chartManifest)),
		}},
	})
	r.NoError(err)
	indexDigest := godigest.FromBytes(index)

	// oras walks the index entries before the media type filter skips them, so the registry
	// serves the chart manifest too. Blobs are never fetched.
	const manifests = "/v2/charts/mychart/manifests/"
	type content struct {
		mediaType string
		body      []byte
	}
	served := map[string]content{
		manifests + "0.1.0":                                    {ociImageSpecV1.MediaTypeImageIndex, index},
		manifests + indexDigest.String():                       {ociImageSpecV1.MediaTypeImageIndex, index},
		manifests + godigest.FromBytes(chartManifest).String(): {ociImageSpecV1.MediaTypeImageManifest, chartManifest},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, ok := served[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", c.mediaType)
		w.Header().Set("Docker-Content-Digest", godigest.FromBytes(c.body).String())
		_, _ = w.Write(c.body)
	}))
	t.Cleanup(srv.Close)

	client, err := registry.NewClient(registry.ClientOptPlainHTTP())
	r.NoError(err)

	manifest, layer, err := readOCIChartDigests(client, strings.TrimPrefix(srv.URL, "http://")+"/charts/mychart:0.1.0")
	r.NoError(err)
	r.Equal(indexDigest, manifest)
	r.Empty(layer)
}
