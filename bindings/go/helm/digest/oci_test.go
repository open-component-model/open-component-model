package digest_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/helm/digest"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestProcessResourceDigest_OCIExistingDigest(t *testing.T) {
	tgz, err := os.ReadFile("../testdata/mychart-0.1.0.tgz")
	require.NoError(t, err)
	srv, manifest := newPlainChartRegistry(t, "charts/mychart", "0.1.0", tgz)
	helmRepository := "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/charts"
	layer := godigest.FromBytes(tgz)

	for _, test := range []struct {
		name      string
		existing  descruntime.Digest
		wantError string
	}{
		{
			name:     "manifest digest",
			existing: descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: manifest.Encoded()},
		},
		{
			name:     "historical manifest digest labelled as generic blob",
			existing: descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: manifest.Encoded()},
		},
		{
			name:     "chart archive digest as OCM v1 records it",
			existing: descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: layer.Encoded()},
		},
		{
			name:      "chart archive digest labelled as OCI artifact",
			existing:  descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: layer.Encoded()},
			wantError: "digest value mismatch",
		},
		{
			name:      "generic blob digest of other content",
			existing:  descruntime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: godigest.FromString("other").Encoded()},
			wantError: "digest value mismatch: expected " + godigest.FromString("other").Encoded() +
				", got manifest " + manifest.Encoded() + " and chart layer " + layer.Encoded(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := require.New(t)
			resource := helmAccessResource(t, helmRepository, "mychart:0.1.0")
			resource.Digest = &test.existing
			want := test.existing

			processed, err := digest.NewDigestProcessor(t.TempDir(), digest.WithHTTPConfig(plainHTTPConfig())).
				ProcessResourceDigest(t.Context(), resource, nil)
			if test.wantError != "" {
				r.ErrorContains(err, test.wantError)
				return
			}
			r.NoError(err)
			r.Equal(want, *processed.Digest, "an accepted digest must stay as recorded: it is signed")
		})
	}
}

// newPlainChartRegistry serves tgz as a helm chart at repo:tag from a read-only OCI distribution
// endpoint over plain HTTP and returns the server and the chart's manifest digest.
func newPlainChartRegistry(t *testing.T, repo, tag string, tgz []byte) (*httptest.Server, godigest.Digest) {
	t.Helper()
	config := []byte(`{"apiVersion":"v2","name":"mychart","version":"0.1.0"}`)
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config: ociImageSpecV1.Descriptor{
			MediaType: registry.ConfigMediaType,
			Digest:    godigest.FromBytes(config),
			Size:      int64(len(config)),
		},
		Layers: []ociImageSpecV1.Descriptor{{
			MediaType: registry.ChartLayerMediaType,
			Digest:    godigest.FromBytes(tgz),
			Size:      int64(len(tgz)),
		}},
	}, runtime.JSONOptions)
	require.NoError(t, err)
	manifestDigest := godigest.FromBytes(manifest)

	manifests := map[string][]byte{tag: manifest, manifestDigest.String(): manifest}
	blobs := map[string][]byte{
		godigest.FromBytes(config).String(): config,
		godigest.FromBytes(tgz).String():    tgz,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		rest, ok := strings.CutPrefix(req.URL.Path, "/v2/"+repo+"/")
		if !ok {
			http.NotFound(w, req)
			return
		}
		var data []byte
		mediaType := "application/octet-stream"
		if ref, isManifest := strings.CutPrefix(rest, "manifests/"); isManifest {
			data, mediaType = manifests[ref], ociImageSpecV1.MediaTypeImageManifest
		} else if ref, isBlob := strings.CutPrefix(rest, "blobs/"); isBlob {
			data = blobs[ref]
		}
		if data == nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Docker-Content-Digest", godigest.FromBytes(data).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if req.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv, manifestDigest
}
