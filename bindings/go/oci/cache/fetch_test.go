package cache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeReadOnly is a minimal in-memory [ReadOnlyRepository] used to
// drive Fetch tests without pulling in a full registry.
type fakeReadOnly struct {
	ref     properties.Reference
	mu      sync.Mutex
	blobs   map[digest.Digest][]byte
	media   map[digest.Digest]string
	fetches atomic.Int64
	exists  atomic.Int64
}

func newFakeReadOnly() *fakeReadOnly {
	return newFakeRepository("registry.example", "repo")
}

func newFakeRepository(host, repository string) *fakeReadOnly {
	return &fakeReadOnly{
		ref:   properties.Reference{Registry: host, Repository: repository},
		blobs: map[digest.Digest][]byte{},
		media: map[digest.Digest]string{},
	}
}

func (s *fakeReadOnly) ParseReference(reference string) (properties.Reference, error) {
	ref := s.ref
	if _, err := digest.Parse(reference); err == nil {
		ref.Digest = reference
	} else {
		ref.Tag = reference
	}
	return ref, nil
}

func (s *fakeReadOnly) put(mt string, data []byte) ociImageSpecV1.Descriptor {
	d := digest.FromBytes(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobs[d] = data
	s.media[d] = mt
	return ociImageSpecV1.Descriptor{MediaType: mt, Digest: d, Size: int64(len(data))}
}

func (s *fakeReadOnly) Fetch(_ context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	s.fetches.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.blobs[target.Digest]
	if !ok {
		return nil, fmt.Errorf("not found: %s", target.Digest)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s *fakeReadOnly) Exists(_ context.Context, target ociImageSpecV1.Descriptor) (bool, error) {
	s.exists.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.blobs[target.Digest]
	return ok, nil
}

// remove deletes a blob from the fake store, simulating registry removal.
func (s *fakeReadOnly) remove(dgst digest.Digest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blobs, dgst)
	delete(s.media, dgst)
}

var _ ReadOnlyRepository = (*fakeReadOnly)(nil)

func readAllAndClose(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer rc.Close()
	got, err := io.ReadAll(rc)
	assert.NoError(t, err)
	return got
}

func TestCache_Fetch_NilReceiver_Passthrough(t *testing.T) {
	var c *BlobCache
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte("p"))
	rc, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_ = readAllAndClose(t, rc)
	assert.EqualValues(t, 1, base.fetches.Load())
}

func TestCache_Fetch_ManifestCachesAcrossCalls(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := []byte(`{"schemaVersion":2}`)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

	rc1, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	assert.Equal(t, manifest, readAllAndClose(t, rc1))
	assert.EqualValues(t, 1, base.fetches.Load())

	rc2, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	assert.Equal(t, manifest, readAllAndClose(t, rc2))
	assert.EqualValues(t, 1, base.fetches.Load(), "second call must hit cache")
}

func TestCache_Fetch_LayerSkipsCache(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	layer := []byte("layer")
	desc := base.put(ociImageSpecV1.MediaTypeImageLayerGzip, layer)

	rc1, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_ = readAllAndClose(t, rc1)
	rc2, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_ = readAllAndClose(t, rc2)

	assert.EqualValues(t, 2, base.fetches.Load())
	assert.False(t, c.Has(desc.Digest))
}

func TestCache_Fetch_OversizeSkipsCache(t *testing.T) {
	c := newTestCache(t, Options{MaxBlobSize: 4})
	base := newFakeReadOnly()
	manifest := []byte("0123456789")
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

	rc1, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_ = readAllAndClose(t, rc1)
	rc2, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_ = readAllAndClose(t, rc2)

	assert.EqualValues(t, 2, base.fetches.Load())
	assert.False(t, c.Has(desc.Digest))
}

func TestCache_Fetch_ConcurrentReadersGetEqualBytes(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := bytes.Repeat([]byte("m"), 4096)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

	const N = 8
	results := make([][]byte, N)
	var wg sync.WaitGroup
	for i := range N {
		wg.Go(func() {
			rc, err := c.Fetch(t.Context(), base, desc)
			require.NoError(t, err)
			results[i] = readAllAndClose(t, rc)
		})
	}
	wg.Wait()

	for i := range results {
		assert.Equal(t, manifest, results[i], "reader %d", i)
	}
}

// gatedReadOnly blocks inside Fetch until release is closed. It
// signals on blocked (buffered, cap N) each time a caller enters the
// gate, so tests can wait for a precise number of goroutines to be
// parked before releasing.
type gatedReadOnly struct {
	*fakeReadOnly
	blocked chan struct{}
	release chan struct{}
}

func newGated(base *fakeReadOnly, capacity int) *gatedReadOnly {
	return &gatedReadOnly{
		fakeReadOnly: base,
		blocked:      make(chan struct{}, capacity),
		release:      make(chan struct{}),
	}
}

func (s *gatedReadOnly) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	s.blocked <- struct{}{}
	<-s.release
	return s.fakeReadOnly.Fetch(ctx, target)
}

// waitBlocked drains n tokens from s.blocked, confirming n goroutines
// have entered the gate.
func (s *gatedReadOnly) waitBlocked(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-s.blocked:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for goroutine %d/%d to block", n, n)
		}
	}
}

func TestCache_Fetch_ConcurrentMissesFetchIndependently(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := bytes.Repeat([]byte("m"), 4096)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

	const N = 8
	gated := newGated(base, N)
	results := make([][]byte, N)
	var wg sync.WaitGroup
	for i := range N {
		wg.Go(func() {
			rc, err := c.Fetch(t.Context(), gated, desc)
			if assert.NoError(t, err) {
				results[i] = readAllAndClose(t, rc)
			}
		})
	}
	// Every caller reaches upstream on its own, none waits for another.
	gated.waitBlocked(t, N)
	close(gated.release)
	wg.Wait()

	for i := range results {
		assert.Equal(t, manifest, results[i], "reader %d", i)
	}
	assert.EqualValues(t, N, base.fetches.Load(), "one upstream fetch per caller")
	require.True(t, c.Has(desc.Digest), "blob must be persisted after the concurrent misses")

	before := base.fetches.Load()
	rc, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	_, isFile := rc.(*os.File)
	assert.True(t, isFile, "a later call must be served from disk")
	assert.Equal(t, manifest, readAllAndClose(t, rc))
	assert.Equal(t, before, base.fetches.Load(), "a later call must not reach upstream")
}

// A caller that finds the digest stored by the time its own fetch returns must not write it again.
func TestCache_Fetch_SkipsPopulateWhenStoredMeanwhile(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := bytes.Repeat([]byte("s"), 4096)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
	gated := newGated(base, 1)

	var got []byte
	var fetchErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		var rc io.ReadCloser
		if rc, fetchErr = c.Fetch(t.Context(), gated, desc); fetchErr == nil {
			got = readAllAndClose(t, rc)
		}
	})
	gated.waitBlocked(t, 1)

	_, err := c.populate(t.Context(), desc.Digest, desc.Size, bytes.NewReader(manifest))
	require.NoError(t, err)
	stored, err := os.Stat(pathFor(c.opts.Dir, desc.Digest))
	require.NoError(t, err)

	close(gated.release)
	wg.Wait()
	require.NoError(t, fetchErr)
	assert.Equal(t, manifest, got)

	after, err := os.Stat(pathFor(c.opts.Dir, desc.Digest))
	require.NoError(t, err)
	assert.True(t, os.SameFile(stored, after), "a rename would have replaced the stored file")
}

// Racing populates of one digest must leave one valid file and no temp files,
// also while a reader holds the file open, which Windows refuses to rename over.
func TestCache_Populate_ConcurrentSameDigestLeavesOneValidFile(t *testing.T) {
	c := newTestCache(t, Options{})
	manifest := bytes.Repeat([]byte("p"), 4096)
	dgst := digest.FromBytes(manifest)
	_, err := c.populate(t.Context(), dgst, int64(len(manifest)), bytes.NewReader(manifest))
	require.NoError(t, err)
	open, hit, err := c.Get(dgst)
	require.NoError(t, err)
	require.True(t, hit)
	defer open.Close()

	const N = 16
	errs := make([]error, N)
	var wg sync.WaitGroup
	for i := range N {
		wg.Go(func() {
			_, errs[i] = c.populate(t.Context(), dgst, int64(len(manifest)), bytes.NewReader(manifest))
		})
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "populate %d", i)
	}

	entries, err := os.ReadDir(filepath.Dir(pathFor(c.opts.Dir, dgst)))
	require.NoError(t, err)
	require.Len(t, entries, 1, "one file and no leftover temp files")
	assert.Equal(t, dgst.Encoded(), entries[0].Name())
	onDisk, err := os.ReadFile(pathFor(c.opts.Dir, dgst))
	require.NoError(t, err)
	assert.Equal(t, dgst, digest.FromBytes(onDisk))
	assert.Equal(t, manifest, readAllAndClose(t, open), "an open reader keeps valid bytes")
}

func TestCache_Fetch_UpstreamErrorPropagates(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes([]byte("nope")),
		Size:      4,
	}
	_, err := c.Fetch(t.Context(), base, desc)
	require.Error(t, err)
	assert.False(t, c.Has(desc.Digest))
}

func TestDefaultAccept_AllBranches(t *testing.T) {
	tests := []struct {
		mt   string
		want bool
	}{
		{ociImageSpecV1.MediaTypeImageManifest, true},
		{ociImageSpecV1.MediaTypeImageIndex, true},
		{"application/vnd.docker.distribution.manifest.v2+json", true},
		{"application/vnd.docker.distribution.manifest.list.v2+json", true},
		{"application/vnd.ocm.software.component.config.v1+json", true},
		{"application/vnd.ocm.software.component-descriptor.v2+json", true},
		{"application/vnd.ocm.software.component-descriptor.v1+yaml+tar", true},
		{ociImageSpecV1.MediaTypeImageLayerGzip, false},
		{"application/octet-stream", false},
		{"", false},
	}
	for _, tc := range tests {
		t.Run(tc.mt, func(t *testing.T) {
			assert.Equal(t, tc.want, DefaultAccept(ociImageSpecV1.Descriptor{MediaType: tc.mt}))
		})
	}
}

// blockingReadOnly blocks inside Fetch until ready is closed. It
// signals on blocked (capacity 1) when it enters the wait, so the
// test can synchronise without sleeping.
type blockingReadOnly struct {
	*fakeReadOnly
	blocked chan struct{}
	ready   chan struct{}
}

func newBlocking(base *fakeReadOnly) *blockingReadOnly {
	return &blockingReadOnly{
		fakeReadOnly: base,
		blocked:      make(chan struct{}, 1),
		ready:        make(chan struct{}),
	}
}

func (s *blockingReadOnly) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	select {
	case s.blocked <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ready:
	}
	return s.fakeReadOnly.Fetch(ctx, target)
}

func (s *blockingReadOnly) waitBlocked(t *testing.T) {
	t.Helper()
	select {
	case <-s.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fetch goroutine to block")
	}
}

// TestCache_Fetch_CanceledCallerDoesNotAffectLaterCaller verifies that
// a caller canceled during its upstream fetch returns its cancellation
// and a later caller fetches the blob itself.
func TestCache_Fetch_CanceledCallerDoesNotAffectLaterCaller(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := []byte(`{"schemaVersion":2,"leader":true}`)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
	blocking := newBlocking(base)

	leaderCtx, leaderCancel := context.WithCancel(t.Context())

	var leaderErr error
	leaderDone := make(chan struct{})
	t.Log("leader: starting Fetch")
	go func() {
		defer close(leaderDone)
		_, leaderErr = c.Fetch(leaderCtx, blocking, desc)
		t.Logf("leader: Fetch returned: %v", leaderErr)
	}()

	// blockingReadOnly.Fetch signals on blocked before parking; this
	// confirms the leader is inside the upstream call and won't complete
	// until blocking.ready is closed.
	t.Log("waiting for the leader to park inside upstream Fetch")
	blocking.waitBlocked(t)
	t.Log("leader parked; canceling leader context")
	leaderCancel()
	<-leaderDone
	require.ErrorIs(t, leaderErr, context.Canceled, "leader must return its cancellation")
	t.Log("leader returned context.Canceled")

	type fetchResult struct {
		data []byte
		err  error
	}
	followerCh := make(chan fetchResult, 1)
	t.Log("follower: starting Fetch after the leader returned")
	go func() {
		rc, err := c.Fetch(t.Context(), blocking, desc)
		if err != nil {
			t.Logf("follower: Fetch returned error: %v", err)
			followerCh <- fetchResult{err: err}
			return
		}
		data := readAllAndClose(t, rc)
		t.Logf("follower: Fetch succeeded (%d bytes)", len(data))
		followerCh <- fetchResult{data: data}
	}()
	t.Log("unblocking the follower's fetch by closing ready")
	close(blocking.ready)

	res := <-followerCh
	require.NoError(t, res.err, "follower must succeed even after leader canceled")
	assert.Equal(t, manifest, res.data)
	assert.True(t, c.Has(desc.Digest), "blob must be persisted for the follower")
	t.Logf("blob persisted: %v", c.Has(desc.Digest))
}

// TestCache_Fetch_CanceledFollowerDoesNotAffectOthers verifies that a
// follower whose context is canceled while the leader's fetch is in
// progress returns [context.Canceled] while the leader still succeeds.
func TestCache_Fetch_CanceledFollowerDoesNotAffectOthers(t *testing.T) {
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	manifest := []byte(`{"schemaVersion":2,"follower":true}`)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
	blocking := newBlocking(base)

	type leaderResult struct {
		data []byte
		err  error
	}
	leaderCh := make(chan leaderResult, 1)
	t.Log("leader: starting Fetch — will block inside upstream until ready is closed")
	go func() {
		rc, err := c.Fetch(t.Context(), blocking, desc)
		if err != nil {
			t.Logf("leader: Fetch returned error: %v", err)
			leaderCh <- leaderResult{err: err}
			return
		}
		data := readAllAndClose(t, rc)
		t.Logf("leader: Fetch succeeded (%d bytes)", len(data))
		leaderCh <- leaderResult{data: data}
	}()

	t.Log("waiting for the leader to park inside upstream Fetch")
	blocking.waitBlocked(t)
	t.Log("leader parked; follower fetching with a pre-canceled context")
	followerCtx, followerCancel := context.WithCancel(t.Context())
	followerCancel()
	_, followerErr := c.Fetch(followerCtx, blocking, desc)
	t.Logf("follower: Fetch returned: %v (leader still running)", followerErr)
	require.ErrorIs(t, followerErr, context.Canceled, "follower must return its cancellation")

	t.Log("unblocking the leader by closing ready")
	close(blocking.ready)
	result := <-leaderCh
	require.NoError(t, result.err, "leader must succeed after follower canceled")
	assert.Equal(t, manifest, result.data)
	assert.True(t, c.Has(desc.Digest))
	t.Logf("blob persisted: %v; upstream fetch count: %d", c.Has(desc.Digest), base.fetches.Load())
}

func TestCache_Fetch_GetErrorFallsThrough(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not block root or windows")
	}
	c := newTestCache(t, Options{})
	manifest := []byte(`{"schemaVersion":2}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	_, err := c.populate(t.Context(), desc.Digest, desc.Size, bytes.NewReader(manifest))
	require.NoError(t, err)

	// Block read access to the algorithm dir so c.Get returns a non-
	// NotExist error and Fetch must fall through to upstream.
	algo := filepath.Dir(pathFor(c.opts.Dir, desc.Digest))
	require.NoError(t, os.Chmod(algo, 0))
	t.Cleanup(func() { _ = os.Chmod(algo, 0o700) })

	base := newFakeReadOnly()
	_ = base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

	rc, err := c.Fetch(t.Context(), base, desc)
	require.NoError(t, err)
	got := readAllAndClose(t, rc)
	assert.Equal(t, manifest, got)
	assert.EqualValues(t, 1, base.fetches.Load())
}
