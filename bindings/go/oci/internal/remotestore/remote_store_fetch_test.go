package remotestore

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/stretchr/testify/require"
)

// A registry may redirect a blob to a presigned URL; a failed fetch of it must
// not put the signature into the error.
func TestFetchRedactsTheRedirectTarget(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, deadURL+"/blob?X-Amz-Signature="+secret, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)

	repo, err := remote.NewRepository(strings.TrimPrefix(registry.URL, "http://") + "/repo")
	r.NoError(err)
	repo.Registry.PlainHTTP = true
	store := &RemoteStore{Repository: repo}

	_, err = store.Fetch(t.Context(), ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromString("layer"),
		Size:      5,
	})
	r.Error(err)
	r.NotContains(err.Error(), secret)
	r.Contains(err.Error(), "X-Amz-Signature=REDACTED")
	var urlErr *url.Error
	r.ErrorAs(err, &urlErr)
}

// The redirect target answers, but with an error status: oras returns an
// *errcode.ErrorResponse whose URL is the presigned target.
func TestFetchRedactsTheRedirectTargetOfAnErrorResponse(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(target.Close)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL+"/blob?X-Amz-Signature="+secret, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)

	repo, err := remote.NewRepository(strings.TrimPrefix(registry.URL, "http://") + "/repo")
	r.NoError(err)
	repo.Registry.PlainHTTP = true

	_, err = (&RemoteStore{Repository: repo}).Fetch(t.Context(), ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromString("layer"),
		Size:      5,
	})
	r.Error(err)
	r.NotContains(err.Error(), secret)
	r.Contains(err.Error(), "X-Amz-Signature=REDACTED")
}
