package download

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/stretchr/testify/require"
)

// A registry may redirect the chart layer to a presigned URL; a failed fetch of
// it must not put the signature into the error.
func TestFetchLayerRedactsTheRedirectTarget(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, deadURL+"/b?X-Amz-Signature="+secret, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)

	repo, err := remote.NewRepository(strings.TrimPrefix(registry.URL, "http://") + "/chart")
	r.NoError(err)
	repo.Registry.PlainHTTP = true

	err = fetchLayer(t.Context(), repo, ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromString("chart"),
		Size:      5,
	}, filepath.Join(t.TempDir(), "chart.tgz"))
	r.Error(err)
	r.NotContains(err.Error(), secret)
	r.Contains(err.Error(), "X-Amz-Signature=REDACTED")
}

func TestFetchLayerRedactsTheRedirectTargetOfAnErrorResponse(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(target.Close)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL+"/b?X-Amz-Signature="+secret, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)

	repo, err := remote.NewRepository(strings.TrimPrefix(registry.URL, "http://") + "/chart")
	r.NoError(err)
	repo.Registry.PlainHTTP = true

	err = fetchLayer(t.Context(), repo, ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromString("chart"),
		Size:      5,
	}, filepath.Join(t.TempDir(), "chart.tgz"))
	r.Error(err)
	r.NotContains(err.Error(), secret)
	r.Contains(err.Error(), "X-Amz-Signature=REDACTED")
}
