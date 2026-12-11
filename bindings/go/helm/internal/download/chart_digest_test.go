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

	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
)

// An oci:// reference may point to an image index, not a chart manifest. Then only the index
// digest can be compared: the index has no chart layer.
func TestReadOCIChartDigests_ImageIndex(t *testing.T) {
	r := require.New(t)
	chartManifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Layers: []ociImageSpecV1.Descriptor{{
			MediaType: internal.ChartLayerMediaType,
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

	// Only the index is served: the chart manifest it lists and the blobs are never fetched.
	const manifests = "/v2/charts/mychart/manifests/"
	type content struct {
		mediaType string
		body      []byte
	}
	served := map[string]content{
		manifests + "0.1.0": {ociImageSpecV1.MediaTypeImageIndex, index},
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

	ref, err := looseref.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/charts/mychart:0.1.0")
	r.NoError(err)
	repo, err := newRegistryRepository(ref, srv.Client(), "", "", true)
	r.NoError(err)

	manifest, layer, err := readOCIChartDigests(t.Context(), repo, ref.Tag)
	r.NoError(err)
	r.Equal(indexDigest, manifest)
	r.Empty(layer)
}
