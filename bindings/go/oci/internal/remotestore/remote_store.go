package remotestore

import (
	"context"
	"io"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"

	"ocm.software/open-component-model/bindings/go/oci/redact"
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
		return nil, redact.Error(err)
	}
	return rc, nil
}
