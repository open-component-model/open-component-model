package cache

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/oci/internal/remotestore"
	"ocm.software/open-component-model/bindings/go/oci/spec"
)

func newCachedStore(inner *remote.Repository, blob *BlobCache, refs *ReferenceCache) *CachedStore {
	return &CachedStore{
		RemoteStore:    &remotestore.RemoteStore{Repository: inner},
		BlobCache:      blob,
		ReferenceCache: refs,
	}
}

func TestCachedStore_Fetch_DelegatesToBlobCache(t *testing.T) {
	c := newTestCache(t, Options{})
	manifest := []byte(`{"schemaVersion":2}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	_, err := c.populate(t.Context(), desc.Digest, desc.Size, bytes.NewReader(manifest))
	require.NoError(t, err)

	// Cache hit serves the file; the embedded *remote.Repository is
	// never reached, so an empty value is fine.
	repo := newCachedStore(&remote.Repository{}, c, nil)
	rc, err := repo.Fetch(t.Context(), desc)
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, manifest, got)
}

func TestCachedStore_Resolve_DelegatesToReferenceCache(t *testing.T) {
	rc := newTestRefCache(t, Options{})
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes([]byte("x")),
		Size:      1,
	}
	// Use a fully-qualified Reference so the wrapper computes a stable
	// per-repository namespace; the cache pre-populate must use the
	// same namespace ("registry/repository") to be considered a hit.
	// The reference itself is a digest, the only form the cache may
	// answer without upstream.
	inner := &remote.Repository{
		Registry:       &remote.Registry{Reference: properties.Reference{Registry: "ghcr.io"}},
		RepositoryName: "owner/repo",
	}
	ref := desc.Digest.String()
	rc.Add(properties.Reference{Registry: "ghcr.io", Repository: "owner/repo", Digest: ref}, desc)

	repo := newCachedStore(inner, nil, rc)
	got, err := repo.Resolve(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, desc, got)
}

func TestCachedStore_Resolve_WithFullReferenceAndNormalization(t *testing.T) {
	rc := newTestRefCache(t, Options{})
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes([]byte("normalized-test")),
		Size:      15,
	}
	inner := &remote.Repository{
		Registry:       &remote.Registry{Reference: properties.Reference{Registry: "ghcr.io"}},
		RepositoryName: "owner/repo",
	}
	repo := newCachedStore(inner, nil, rc)

	// 1. Add as normalized digest reference to cache
	rc.Add(properties.Reference{
		Registry:   "ghcr.io",
		Repository: "owner/repo",
		Digest:     desc.Digest.String(),
	}, desc)

	// 2. Resolve using fully-qualified reference (should hit, since ParseReference normalizes it to the bare digest)
	gotFull, err := repo.Resolve(t.Context(), "ghcr.io/owner/repo@"+desc.Digest.String())
	require.NoError(t, err)
	assert.Equal(t, desc, gotFull)
}

// TestCachedStore_Fetch_Always_HitsAreBoundToTheRepository drives the real
// [*remote.Repository]: two repositories of one registry, one of which claims to
// hold every blob but cannot serve the bytes.
func TestCachedStore_Fetch_Always_HitsAreBoundToTheRepository(t *testing.T) {
	r := require.New(t)
	manifest := []byte(`{"schemaVersion":2,"private":true}`)
	forged := []byte(`{"schemaVersion":2,"private":nil_}`)
	r.Len(forged, len(manifest))
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}

	manifestPath := func(repo string) string { return "/v2/" + repo + "/manifests/" + desc.Digest.String() }

	var mu sync.Mutex
	requests := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests[req.Method+" "+req.URL.Path]++
		mu.Unlock()
		body := manifest
		if req.URL.Path == manifestPath("attacker") {
			body = forged
		} else if req.URL.Path != manifestPath("victim") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", desc.MediaType)
		w.Header().Set("Docker-Content-Digest", desc.Digest.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if req.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(srv.Close)

	repoAt := func(name string) *remote.Repository {
		repo, err := remote.NewRepository(srv.Listener.Addr().String() + "/" + name)
		r.NoError(err)
		repo.Registry.PlainHTTP = true
		repo.Registry.Client = &http.Client{}
		return repo
	}
	c := newTestCache(t, Options{RemotePolicy: RemotePolicyAlways})
	victim := newCachedStore(repoAt("victim"), c, nil)
	attacker := newCachedStore(repoAt("attacker"), c, nil)

	for range 2 {
		rc, err := victim.Fetch(t.Context(), desc)
		r.NoError(err)
		r.Equal(manifest, readAllAndClose(t, rc))
	}
	r.Equal(1, requests["GET "+manifestPath("victim")], "the second read must be served from the cache")
	r.Equal(1, requests["HEAD "+manifestPath("victim")], "the second read must ask the registry")

	_, err := attacker.Fetch(t.Context(), desc)
	r.Error(err, "the attacker must not get the cached blob")
	r.Equal(1, requests["GET "+manifestPath("attacker")], "the attacker must have to serve the blob itself")
	r.Zero(requests["HEAD "+manifestPath("attacker")])
}

func TestCachedStore_Unwrap_ReturnsEmbedded(t *testing.T) {
	inner := &remotestore.RemoteStore{Repository: &remote.Repository{}}
	repo := &CachedStore{RemoteStore: inner, BlobCache: newTestCache(t, Options{})}
	assert.Same(t, inner, repo.Unwrap())
}

func TestWrap_NilCachesReturnBase(t *testing.T) {
	inner := &remote.Repository{}
	backing := &remotestore.RemoteStore{Repository: inner}
	got := Wrap(backing, nil, nil)
	// All-nil caches: Wrap must hand the backing store through so chunked
	// push and other RemoteStore features survive.
	assert.Same(t, backing, got)
}

func TestWrap_BlobCacheOnlyWraps(t *testing.T) {
	inner := &remote.Repository{}
	// A chunk-configured backing must survive wrapping (same pointer), so a
	// configured cache cannot silently disable chunked push.
	backing := &remotestore.RemoteStore{Repository: inner, ChunkSize: 4 << 20, ChunkThreshold: 8 << 20}
	c := newTestCache(t, Options{})
	got := Wrap(backing, c, nil)
	wrapped, ok := got.(*CachedStore)
	require.True(t, ok)
	assert.Same(t, backing, wrapped.RemoteStore)
	assert.Same(t, inner, wrapped.Repository)
	assert.Same(t, c, wrapped.BlobCache)
	assert.Nil(t, wrapped.ReferenceCache)
}

func TestWrap_ReferenceCacheOnlyWraps(t *testing.T) {
	inner := &remote.Repository{}
	rc := newTestRefCache(t, Options{})
	got := Wrap(&remotestore.RemoteStore{Repository: inner}, nil, rc)
	wrapped, ok := got.(*CachedStore)
	require.True(t, ok)
	assert.Same(t, inner, wrapped.Repository)
	assert.Nil(t, wrapped.BlobCache)
	assert.Same(t, rc, wrapped.ReferenceCache)
}

func TestWrap_BothCachesWrap(t *testing.T) {
	inner := &remote.Repository{}
	c := newTestCache(t, Options{})
	rc := newTestRefCache(t, Options{})
	got := Wrap(&remotestore.RemoteStore{Repository: inner}, c, rc)
	wrapped, ok := got.(*CachedStore)
	require.True(t, ok)
	assert.Same(t, inner, wrapped.Repository)
	assert.Same(t, c, wrapped.BlobCache)
	assert.Same(t, rc, wrapped.ReferenceCache)
}

// plainHTTPRepo builds a *remote.Repository pointed at srv over plain
// HTTP with the standard "<addr>/test-repo" reference.
func plainHTTPRepo(t *testing.T, srv *httptest.Server) *remote.Repository {
	t.Helper()
	repo, err := remote.NewRepository(srv.Listener.Addr().String() + "/test-repo")
	require.NoError(t, err)
	repo.Registry.PlainHTTP = true
	repo.Registry.Client = &http.Client{}
	return repo
}

func TestCachedStore_KeepsStreamingChunkedPush(t *testing.T) {
	r := require.New(t)

	var mu sync.Mutex
	var methods []string
	var uploaded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		methods = append(methods, req.Method)
		uploaded = append(uploaded, body...)
		mu.Unlock()
		w.Header().Set("Location", "/v2/test-repo/blobs/uploads/session")
		if req.Method == http.MethodPut {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	var store spec.Store = &CachedStore{
		RemoteStore: &remotestore.RemoteStore{Repository: plainHTTPRepo(t, srv), ChunkSize: 4},
		BlobCache:   newTestCache(t, Options{}),
	}
	pusher, ok := store.(remotestore.StreamingPusher)
	r.True(ok, "the cache decorator must keep streaming push")

	data := []byte("streamed-blob")
	desc, err := pusher.PushStreaming(t.Context(), ociImageSpecV1.Descriptor{MediaType: "application/octet-stream"}, bytes.NewReader(data))
	r.NoError(err)
	r.Equal(digest.FromBytes(data), desc.Digest)
	r.Equal(int64(len(data)), desc.Size)
	r.Equal([]string{http.MethodPost, http.MethodPatch, http.MethodPatch, http.MethodPatch, http.MethodPatch, http.MethodPut}, methods)
	r.Equal(data, uploaded)
}

func TestCachedStore_Untag_SuccessInvalidatesCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	inner := plainHTTPRepo(t, srv)
	rc := newTestRefCache(t, Options{})
	repo := newCachedStore(inner, nil, rc)

	ref := properties.Reference{
		Registry:   inner.Reference().Registry,
		Repository: inner.Reference().Repository,
		Tag:        "latest",
	}

	desc := ociImageSpecV1.Descriptor{Digest: digest.FromBytes([]byte("x")), Size: 1}
	rc.Add(ref, desc)
	_, ok := rc.Lookup(ref)
	require.True(t, ok)

	require.NoError(t, repo.Untag(t.Context(), "latest"))
	_, ok = rc.Lookup(ref)
	assert.False(t, ok, "successful Untag must invalidate the cached mapping")
}

func TestCachedStore_Untag_FailureKeepsCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	t.Cleanup(srv.Close)

	inner := plainHTTPRepo(t, srv)
	rc := newTestRefCache(t, Options{})
	repo := newCachedStore(inner, nil, rc)

	ref := properties.Reference{
		Registry:   inner.Reference().Registry,
		Repository: inner.Reference().Repository,
		Tag:        "latest",
	}

	desc := ociImageSpecV1.Descriptor{Digest: digest.FromBytes([]byte("x")), Size: 1}
	rc.Add(ref, desc)

	require.Error(t, repo.Untag(t.Context(), "latest"))
	_, ok := rc.Lookup(ref)
	assert.True(t, ok, "a failed Untag must not invalidate the cached mapping")
}

func TestCachedStore_Untag_NilReferenceCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	repo := newCachedStore(plainHTTPRepo(t, srv), nil, nil)
	require.NoError(t, repo.Untag(t.Context(), "latest"))
}

func TestCachedStore_Tag_SuccessRefreshesCache(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/test-repo/manifests/"+desc.Digest.String():
			w.Header().Set("Content-Type", desc.MediaType)
			w.Header().Set("Docker-Content-Digest", desc.Digest.String())
			_, _ = w.Write(manifest)
		case r.Method == http.MethodPut && r.URL.Path == "/v2/test-repo/manifests/latest":
			w.Header().Set("Docker-Content-Digest", desc.Digest.String())
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	inner := plainHTTPRepo(t, srv)
	rc := newTestRefCache(t, Options{})
	repo := newCachedStore(inner, nil, rc)

	ref := properties.Reference{
		Registry:   inner.Reference().Registry,
		Repository: inner.Reference().Repository,
		Tag:        "latest",
	}

	require.NoError(t, repo.Tag(t.Context(), desc, "latest"))
	got, ok := rc.Lookup(ref)
	require.True(t, ok, "successful Tag must populate the reference cache")
	assert.Equal(t, desc, got)
}

func TestCachedStore_Tag_FailureLeavesCacheEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	inner := plainHTTPRepo(t, srv)
	rc := newTestRefCache(t, Options{})
	repo := newCachedStore(inner, nil, rc)

	ref := properties.Reference{
		Registry:   inner.Reference().Registry,
		Repository: inner.Reference().Repository,
		Tag:        "latest",
	}

	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes([]byte("x")),
		Size:      1,
	}
	require.Error(t, repo.Tag(t.Context(), desc, "latest"))
	_, ok := rc.Lookup(ref)
	assert.False(t, ok, "a failed Tag must not populate the reference cache")
}

// A cache miss reads through the backing RemoteStore, whose Fetch redacts a
// registry redirect to a presigned URL; the embedded oras repository would not.
func TestCachedStore_Fetch_RedactsTheRedirectTargetOnMiss(t *testing.T) {
	const secret = "S3CR3T-canary"
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, deadURL+"/b?X-Amz-Signature="+secret, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)

	inner, err := remote.NewRepository(strings.TrimPrefix(registry.URL, "http://") + "/repo")
	require.NoError(t, err)
	inner.Registry.PlainHTTP = true
	manifest := []byte(`{"schemaVersion":2}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}

	_, err = newCachedStore(inner, newTestCache(t, Options{}), nil).Fetch(t.Context(), desc)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	assert.Contains(t, err.Error(), "X-Amz-Signature=REDACTED")
}
