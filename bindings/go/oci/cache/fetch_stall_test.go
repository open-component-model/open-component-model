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

// stalledResolver never answers, as a registry that accepts a request and
// then goes silent.
var stalledResolver = resolverFn(func(ctx context.Context, _ string) (ociImageSpecV1.Descriptor, error) {
	<-ctx.Done()
	return ociImageSpecV1.Descriptor{}, ctx.Err()
})

// runStalledWithoutDeadline starts call under a context without deadline and
// returns a function that cancels it and reports what call returned.
func runStalledWithoutDeadline(t *testing.T, call func(context.Context) error) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var err error
	var wg sync.WaitGroup
	wg.Go(func() { err = call(ctx) })
	synctest.Wait()
	return func() error {
		cancel()
		wg.Wait()
		return err
	}
}

func TestCache_Fetch_StalledCallerDoesNotBlockOthers(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		stalledBase, healthy := newFakeReadOnly(), newFakeReadOnly()
		manifest := []byte(`{"stalled":"first"}`)
		desc := stalledBase.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
		healthy.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

		stopStalled := runStalledWithoutDeadline(t, func(ctx context.Context) error {
			_, err := c.Fetch(ctx, newStalling(stalledBase, 1), desc)
			return err
		})

		ctx, cancel := context.WithTimeout(t.Context(), stallTimeout)
		defer cancel()
		rc, err := c.Fetch(ctx, healthy, desc)
		require.NoError(t, err, "a healthy caller must not wait for a stalled one")
		assert.Equal(t, manifest, readAllAndClose(t, rc))
		assert.EqualValues(t, 1, healthy.fetches.Load())
		assert.True(t, c.Has(desc.Digest))

		require.ErrorIs(t, stopStalled(), context.Canceled)
	})
}

func TestReferenceCache_Resolve_StalledCallerDoesNotBlockOthers(t *testing.T) {
	c := newTestRefCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		ref, err := properties.NewReference("ghcr.io/ns:stalled-first")
		require.NoError(t, err)
		desc := ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromString("stalled-first"), Size: 1}
		healthy := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) { return desc, nil })

		stopStalled := runStalledWithoutDeadline(t, func(ctx context.Context) error {
			_, err := c.Resolve(ctx, stalledResolver, ref)
			return err
		})

		ctx, cancel := context.WithTimeout(t.Context(), stallTimeout)
		defer cancel()
		got, err := c.Resolve(ctx, healthy, ref)
		require.NoError(t, err, "a healthy caller must not wait for a stalled one")
		assert.Equal(t, desc, got)

		require.ErrorIs(t, stopStalled(), context.Canceled)
	})
}

// contextCases are concurrent callers of one stalled upstream, each ending at
// its own time with its own error.
var contextCases = []struct {
	name string
	ctx  func(context.Context) (context.Context, context.CancelFunc)
	ends time.Duration
	want error
}{
	{
		name: "deadline",
		ctx: func(p context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(p, stallTimeout)
		},
		ends: stallTimeout,
		want: context.DeadlineExceeded,
	},
	{
		name: "later deadline",
		ctx: func(p context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(p, 2*stallTimeout)
		},
		ends: 2 * stallTimeout,
		want: context.DeadlineExceeded,
	},
	{
		name: "cancellation",
		ctx: func(p context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(p)
			time.AfterFunc(stallTimeout/2, cancel)
			return ctx, cancel
		},
		ends: stallTimeout / 2,
		want: context.Canceled,
	},
}

func requireEachContextHonoured(t *testing.T, call func(context.Context) error) {
	t.Helper()
	start := time.Now()
	errs := make([]error, len(contextCases))
	ended := make([]time.Duration, len(contextCases))
	var wg sync.WaitGroup
	for i, tc := range contextCases {
		ctx, cancel := tc.ctx(t.Context())
		wg.Go(func() {
			defer cancel()
			errs[i] = call(ctx)
			ended[i] = time.Since(start)
		})
	}
	wg.Wait()
	for i, tc := range contextCases {
		require.ErrorIs(t, errs[i], tc.want, tc.name)
		assert.Equal(t, tc.ends, ended[i], tc.name)
	}
}

func TestCache_Fetch_EachCallerHonoursItsOwnContext(t *testing.T) {
	c := newTestCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		base := newFakeReadOnly()
		desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"stalled":"all"}`))
		upstream := newStalling(base, int64(len(contextCases)))

		requireEachContextHonoured(t, func(ctx context.Context) error {
			_, err := c.Fetch(ctx, upstream, desc)
			return err
		})
		assert.False(t, c.Has(desc.Digest), "errors must not be cached")
	})
}

func TestReferenceCache_Resolve_EachCallerHonoursItsOwnContext(t *testing.T) {
	c := newTestRefCache(t, Options{})
	synctest.Test(t, func(t *testing.T) {
		ref, err := properties.NewReference("ghcr.io/ns:stalled-all")
		require.NoError(t, err)

		requireEachContextHonoured(t, func(ctx context.Context) error {
			_, err := c.Resolve(ctx, stalledResolver, ref)
			return err
		})
		_, ok := c.Lookup(ref)
		assert.False(t, ok, "errors must not be cached")
	})
}

func TestCache_Fetch_FailingCallerDoesNotAffectAnother(t *testing.T) {
	manifest := []byte(`{"caller":"healthy"}`)
	tests := []struct {
		name    string
		failing func(desc ociImageSpecV1.Descriptor) *fakeReadOnly
	}{
		{
			name:    "upstream error",
			failing: func(ociImageSpecV1.Descriptor) *fakeReadOnly { return newFakeReadOnly() },
		},
		{
			name: "digest mismatch",
			failing: func(desc ociImageSpecV1.Descriptor) *fakeReadOnly {
				corrupt := newFakeReadOnly()
				corrupt.blobs[desc.Digest] = []byte(`{"caller":"corrupt"}`)
				return corrupt
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCache(t, Options{})
			healthyBase := newFakeReadOnly()
			desc := healthyBase.put(ociImageSpecV1.MediaTypeImageManifest, manifest)

			// Both callers must be inside upstream at once, so neither can serve the other.
			blocked, release := make(chan struct{}, 2), make(chan struct{})
			healthy := &gatedReadOnly{fakeReadOnly: healthyBase, blocked: blocked, release: release}
			failing := &gatedReadOnly{fakeReadOnly: tc.failing(desc), blocked: blocked, release: release}

			var failingErr, healthyErr error
			var got []byte
			var wg sync.WaitGroup
			wg.Go(func() { _, failingErr = c.Fetch(t.Context(), failing, desc) })
			wg.Go(func() {
				var rc io.ReadCloser
				if rc, healthyErr = c.Fetch(t.Context(), healthy, desc); healthyErr == nil {
					got = readAllAndClose(t, rc)
				}
			})
			healthy.waitBlocked(t, 2)
			close(release)
			wg.Wait()

			require.Error(t, failingErr)
			require.NoError(t, healthyErr)
			assert.Equal(t, manifest, got)
			assert.True(t, c.Has(desc.Digest), "the healthy caller must still populate the cache")
		})
	}
}
