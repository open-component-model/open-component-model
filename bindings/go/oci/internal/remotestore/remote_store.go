package remotestore

import (
	"context"
	"errors"
	"io"
	"net/url"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	"ocm.software/open-component-model/bindings/go/oci/spec"
)

// RemoteStore wraps *remote.Repository, overrides Push to optionally upload
// large blobs in chunks, adds PushStreaming and redacts URLs in Fetch errors.
type RemoteStore struct {
	*remote.Repository

	// ChunkSize is the target size in bytes for each PATCH chunk. If <= 0,
	// chunked upload is disabled and Push always delegates to the embedded
	// monolithic push. The registry-advertised OCI-Chunk-Min-Length (from the
	// session POST response) raises this floor for all but the final chunk.
	ChunkSize int64

	// ChunkThreshold is the minimum blob size in bytes for chunked upload to
	// engage. Blobs of Size < ChunkThreshold (and all manifests) use the
	// embedded monolithic Push. If <= 0, DefaultChunkThreshold is used. The
	// effective threshold is never below ChunkSize, so a blob that fits in a
	// single chunk is always pushed monolithically.
	ChunkThreshold int64
}

var (
	_ spec.Store       = (*RemoteStore)(nil) // general store spec
	_ content.Untagger = (*RemoteStore)(nil) // content.Untagger opt-in
)

// Fetch fetches target and redacts the URL of a failed request. A registry may
// redirect a blob to a presigned URL, which the transport error and the
// registry error response both carry with its query. Copies, layer reads and descriptor fetches all read through here.
func (r *RemoteStore) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	rc, err := r.Repository.Fetch(ctx, target)
	if err != nil {
		return nil, redactError(err)
	}
	return rc, nil
}

// redactError redacts the request URL of a failed registry request in place
// and returns err: the *url.Error of a transport failure (see
// [ocmhttp.RedactError]) and the URL of an oras *errcode.ErrorResponse. A
// registry may redirect a blob to a presigned URL, and both carry the redirect
// target. Call it on the error oras returns, before wrapping it.
//
// go-containerregistry covers the same two cases: redact.Error on the
// *url.Error right after client.Do, and its own transport.Error, which redacts
// the URL when it renders the message. oras redacts URLs only in its
// LoggingTransport; ErrorResponse.Error() prints the URL as is. We can't change
// that type, so the URL field is rewritten after the fact. If oras redacts
// ErrorResponse itself, this reduces to ocmhttp.RedactError.
// Kept in sync with the copy in helm/internal/download (registry.go).
func redactError(err error) error {
	err = ocmhttp.RedactError(err)
	var resp *errcode.ErrorResponse
	if errors.As(err, &resp) && resp.URL != nil {
		if u, perr := url.Parse(ocmhttp.RedactURL(resp.URL.String())); perr == nil {
			resp.URL = u
		}
	}
	return err
}
