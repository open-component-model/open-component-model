package cache

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stallTimeout = time.Minute

// stallingReadOnly never answers its first stalls fetches, as a registry
// that accepts a request and then goes silent.
type stallingReadOnly struct {
	*fakeReadOnly
	stalls atomic.Int64
}

func newStalling(base *fakeReadOnly, stalls int64) *stallingReadOnly {
	s := &stallingReadOnly{fakeReadOnly: base}
	s.stalls.Store(stalls)
	return s
}

func (s *stallingReadOnly) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	if s.stalls.Add(-1) >= 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.fakeReadOnly.Fetch(ctx, target)
}

// fetchWithDeadline fetches desc attempts times, each under its own
// stallTimeout, and returns the errors of the attempts that failed.
func fetchWithDeadline(parent context.Context, c *BlobCache, upstream ReadOnlyRepository, desc ociImageSpecV1.Descriptor, attempts int) []error {
	var errs []error
	for range attempts {
		ctx, cancel := context.WithTimeout(parent, stallTimeout)
		rc, err := c.Fetch(ctx, upstream, desc)
		cancel()
		if err == nil {
			err = rc.Close()
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func requireOneDeadlineExceeded(t *testing.T, errs []error, msg string) {
	t.Helper()
	require.Len(t, errs, 1, msg)
	require.ErrorIs(t, errs[0], context.DeadlineExceeded)
}

// A flight that stalls must end with the last caller waiting for it, so
// that the retry of that caller reaches upstream again.
func TestCache_Fetch_StalledFlightEndsWithItsLastWaiter(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		base := newFakeReadOnly()
		desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"stalled":"once"}`))
		upstream := newStalling(base, 1)

		requireOneDeadlineExceeded(t, fetchWithDeadline(t.Context(), c, upstream, desc, 3), "only the stalled attempt may fail")
		assert.EqualValues(t, 1, base.fetches.Load())
		assert.True(t, c.Has(desc.Digest))
	})
}

// A caller without a deadline whose upstream stalled must not hold the
// callers that have one: their retry reaches their own upstream.
func TestCache_Fetch_StalledOwnerWithoutDeadlineDoesNotHoldOthers(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		stalledBase, healthy := newFakeReadOnly(), newFakeReadOnly()
		manifest := []byte(`{"stalled":"owner"}`)
		desc := stalledBase.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
		healthy.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var owner sync.WaitGroup
		owner.Go(func() {
			_, ownerErr = c.Fetch(ownerCtx, newStalling(stalledBase, 1), desc)
		})
		synctest.Wait()

		requireOneDeadlineExceeded(t, fetchWithDeadline(t.Context(), c, healthy, desc, 5), "only the attempt that joined the stalled flight may fail")
		assert.EqualValues(t, 1, healthy.fetches.Load())

		stopOwner()
		owner.Wait()
		require.ErrorIs(t, ownerErr, context.Canceled)
	})
}

// Callers whose deadlines overlap must not keep a stalled flight alive
// between them: each of them waits for it once.
func TestCache_Fetch_OverlappingDeadlinesDoNotKeepStalledFlightAlive(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		base := newFakeReadOnly()
		desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"stalled":"overlap"}`))
		upstream := newStalling(base, 1)

		var first, second []error
		var wg sync.WaitGroup
		wg.Go(func() { first = fetchWithDeadline(t.Context(), c, upstream, desc, 10) })
		time.Sleep(stallTimeout / 2)
		wg.Go(func() { second = fetchWithDeadline(t.Context(), c, upstream, desc, 10) })
		wg.Wait()

		requireOneDeadlineExceeded(t, first, "the caller that started the stalled flight fails once")
		requireOneDeadlineExceeded(t, second, "the caller that joined the stalled flight fails once")
		assert.EqualValues(t, 1, base.fetches.Load())
	})
}

// A flight must outlive the caller that started it while others wait for
// it: they are served by its one upstream fetch.
func TestCache_Fetch_FlightOutlivesTheCallerThatStartedIt(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		base := newFakeReadOnly()
		manifest := []byte(`{"owner":"left"}`)
		desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
		blocking := newBlocking(base)

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, ownerErr = c.Fetch(ownerCtx, blocking, desc) })
		synctest.Wait()

		const waiters = 8
		results := make([][]byte, waiters)
		for i := range waiters {
			wg.Go(func() {
				rc, err := c.Fetch(t.Context(), blocking, desc)
				if assert.NoError(t, err) {
					results[i] = readAllAndClose(t, rc)
				}
			})
		}
		synctest.Wait()

		stopOwner()
		synctest.Wait()
		close(blocking.ready)
		wg.Wait()

		require.ErrorIs(t, ownerErr, context.Canceled)
		for i := range results {
			assert.Equal(t, manifest, results[i], "waiter %d", i)
		}
		assert.EqualValues(t, 1, base.fetches.Load(), "the waiters must share one upstream fetch")
	})
}

// A caller must not join the stalled flight of another scope: without a
// deadline of its own it could never leave it.
func TestCache_Fetch_StalledFlightDoesNotHoldOtherScopes(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		stalledBase, healthy := newFakeReadOnly(), newFakeReadOnly()
		manifest := []byte(`{"stalled":"scope"}`)
		desc := stalledBase.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
		healthy.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var owner sync.WaitGroup
		owner.Go(func() {
			_, ownerErr = c.fetch(ownerCtx, "no-timeout", newStalling(stalledBase, 1), desc)
		})
		synctest.Wait()

		rc, err := c.fetch(t.Context(), "timeout", healthy, desc)
		require.NoError(t, err)
		assert.Equal(t, manifest, readAllAndClose(t, rc))
		assert.EqualValues(t, 1, healthy.fetches.Load())

		stopOwner()
		owner.Wait()
		require.ErrorIs(t, ownerErr, context.Canceled)
	})
}

// stalledResolver never answers, as a registry that accepts a request and
// then goes silent.
var stalledResolver = resolverFn(func(ctx context.Context, _ string) (ociImageSpecV1.Descriptor, error) {
	<-ctx.Done()
	return ociImageSpecV1.Descriptor{}, ctx.Err()
})

// A caller must return when its own deadline passes, whatever the caller
// whose resolve it waits for does, and its retry must reach its upstream.
func TestReferenceCache_Resolve_WaiterKeepsItsOwnDeadline(t *testing.T) {
	c := newTestRefCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		ref, err := properties.NewReference("ghcr.io/ns:stalled-owner")
		require.NoError(t, err)
		desc := ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromString("stalled-owner"), Size: 1}
		var healthyCalls atomic.Int64
		healthy := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
			healthyCalls.Add(1)
			return desc, nil
		})

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var owner sync.WaitGroup
		owner.Go(func() { _, ownerErr = c.Resolve(ownerCtx, stalledResolver, ref) })
		synctest.Wait()

		var errs []error
		for range 3 {
			ctx, cancel := context.WithTimeout(t.Context(), stallTimeout)
			got, err := c.Resolve(ctx, healthy, ref)
			cancel()
			if err != nil {
				errs = append(errs, err)
				continue
			}
			assert.Equal(t, desc, got)
		}
		requireOneDeadlineExceeded(t, errs, "only the attempt that joined the stalled resolve may fail")
		assert.EqualValues(t, 2, healthyCalls.Load(), "a tag is resolved upstream on every call")

		stopOwner()
		owner.Wait()
		require.ErrorIs(t, ownerErr, context.Canceled)
	})
}

// A resolve must outlive the caller that started it while others wait for
// it: they are served by its one upstream resolve.
func TestReferenceCache_Resolve_ResolveOutlivesTheCallerThatStartedIt(t *testing.T) {
	c := newTestRefCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		ref, err := properties.NewReference("ghcr.io/ns:owner-left")
		require.NoError(t, err)
		desc := ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromString("owner-left"), Size: 1}
		ready := make(chan struct{})
		var answered atomic.Int64
		upstream := resolverFn(func(ctx context.Context, _ string) (ociImageSpecV1.Descriptor, error) {
			select {
			case <-ctx.Done():
				return ociImageSpecV1.Descriptor{}, ctx.Err()
			case <-ready:
				answered.Add(1)
				return desc, nil
			}
		})

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, ownerErr = c.Resolve(ownerCtx, upstream, ref) })
		synctest.Wait()

		const waiters = 8
		results := make([]ociImageSpecV1.Descriptor, waiters)
		waiterErrs := make([]error, waiters)
		for i := range waiters {
			wg.Go(func() { results[i], waiterErrs[i] = c.Resolve(t.Context(), upstream, ref) })
		}
		synctest.Wait()

		stopOwner()
		synctest.Wait()
		close(ready)
		wg.Wait()

		require.ErrorIs(t, ownerErr, context.Canceled)
		for i := range waiters {
			require.NoError(t, waiterErrs[i], "waiter %d", i)
			assert.Equal(t, desc, results[i], "waiter %d", i)
		}
		assert.EqualValues(t, 1, answered.Load(), "the waiters must share one upstream resolve")
	})
}

// A caller must not join the stalled resolve of another scope: without a
// deadline of its own it could never leave it.
func TestReferenceCache_Resolve_StalledResolveDoesNotHoldOtherScopes(t *testing.T) {
	c := newTestRefCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		ref, err := properties.NewReference("ghcr.io/ns:stalled-scope")
		require.NoError(t, err)
		desc := ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromString("stalled-scope"), Size: 1}
		healthy := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
			return desc, nil
		})

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var ownerErr error
		var owner sync.WaitGroup
		owner.Go(func() { _, ownerErr = c.resolve(ownerCtx, "no-timeout", stalledResolver, ref) })
		synctest.Wait()

		got, err := c.resolve(t.Context(), "timeout", healthy, ref)
		require.NoError(t, err)
		assert.Equal(t, desc, got)

		stopOwner()
		owner.Wait()
		require.ErrorIs(t, ownerErr, context.Canceled)
	})
}
