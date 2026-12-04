package cache

import (
	"context"
	"io"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry"

	"ocm.software/open-component-model/bindings/go/oci/internal/remotestore"
	"ocm.software/open-component-model/bindings/go/oci/spec"
)

// CachedStore is a store decorator that stacks optional [BlobCache] and
// [ReferenceCache] layers over a backing [*remotestore.RemoteStore].
//
// Embedding RemoteStore preserves chunked push and the backing store's other
// capabilities when caching is enabled.
//
// Either cache may be nil; construct via [Wrap].
type CachedStore struct {
	*remotestore.RemoteStore
	BlobCache      *BlobCache
	ReferenceCache *ReferenceCache
	// FlightScope is set by [WithFlightScope].
	FlightScope string
}

// WrapOption configures the [CachedStore] built by [Wrap].
type WrapOption func(*CachedStore)

// WithFlightScope makes a store share upstream calls only with stores of the same scope.
// A waiting store depends on the calling store's client, so different timeouts need different scopes.
func WithFlightScope(scope string) WrapOption {
	return func(s *CachedStore) { s.FlightScope = scope }
}

var (
	_ spec.Store       = (*CachedStore)(nil)
	_ content.Untagger = (*CachedStore)(nil)
	// FetchReference is promoted from the remote repository. Tag-based
	// version listing relies on it to fetch a manifest with one GET by tag
	// instead of a resolve and a fetch. A resolve by tag always reaches the
	// registry (the reference cache serves digests only). The GET does not
	// fill the blob cache, so a later fetch of the same manifest by digest
	// reaches the registry once.
	_ registry.ReferenceFetcher = (*CachedStore)(nil)
)

func (r *CachedStore) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	return r.BlobCache.fetch(ctx, r.FlightScope, r.Repository, target)
}

// Resolve namespaces references through ParseReference before consulting
// [ReferenceCache.Resolve], preventing collisions between repositories.
func (r *CachedStore) Resolve(ctx context.Context, reference string) (ociImageSpecV1.Descriptor, error) {
	if r.ReferenceCache == nil {
		return r.Repository.Resolve(ctx, reference)
	}
	ref, err := r.ParseReference(reference)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	return r.ReferenceCache.resolve(ctx, r.FlightScope, r.Repository, ref)
}

// Unwrap exposes the backing [*remotestore.RemoteStore] so oci/internal/pack's
// global-store detection can see through the cache decorator while keeping the
// chunked-push-capable store in the chain.
func (r *CachedStore) Unwrap() content.Storage {
	return r.RemoteStore
}

// Untag invalidates the reference cache after successful remote deletion so
// stale tag mappings cannot reappear after restart.
func (r *CachedStore) Untag(ctx context.Context, reference string) error {
	if err := r.RemoteStore.Untag(ctx, reference); err != nil {
		return err
	}
	if r.ReferenceCache != nil {
		ref, err := r.ParseReference(reference)
		if err != nil {
			return err
		}
		r.ReferenceCache.Invalidate(ref)
	}
	return nil
}

// Tag refreshes the reference cache after a successful remote tag update so
// mutable tags do not retain stale digests until TTL expiry.
func (r *CachedStore) Tag(ctx context.Context, desc ociImageSpecV1.Descriptor, reference string) error {
	if err := r.Repository.Tag(ctx, desc, reference); err != nil {
		return err
	}
	if r.ReferenceCache != nil {
		ref, err := r.ParseReference(reference)
		if err != nil {
			return err
		}
		r.ReferenceCache.Add(ref, desc)
	}
	return nil
}

// Wrap returns backing unchanged when both caches are nil, otherwise
// wrapping it in a [CachedStore].
func Wrap(backing *remotestore.RemoteStore, blob *BlobCache, refs *ReferenceCache, opts ...WrapOption) spec.Store {
	if blob == nil && refs == nil {
		return backing
	}
	store := &CachedStore{RemoteStore: backing, BlobCache: blob, ReferenceCache: refs}
	for _, opt := range opts {
		opt(store)
	}
	return store
}
