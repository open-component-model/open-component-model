package constructor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type testPermanentError struct{ err error }

func (e *testPermanentError) Error() string   { return e.err.Error() }
func (e *testPermanentError) Unwrap() error   { return e.err }
func (e *testPermanentError) Permanent() bool { return true }

type staticDigestProcessorProvider struct {
	proc ResourceDigestProcessor
}

func (p *staticDigestProcessorProvider) GetDigestProcessor(_ context.Context, _ *descriptor.Resource) (ResourceDigestProcessor, error) {
	return p.proc, nil
}

func newFastConstructor(c *DefaultConstructor) *DefaultConstructor {
	c.retryBackoff = 5 * time.Millisecond
	return c
}

func TestRetryTransient(t *testing.T) {
	t.Parallel()

	transientErr := errors.New("stream error: stream ID 43; INTERNAL_ERROR; received from peer")
	nonTransientErr := errors.New("digest mismatch")

	t.Run("succeeds after transient failures", func(t *testing.T) {
		t.Parallel()
		var calls int
		val, err := retryTransient(t.Context(), slog.Default(), "test", 3, time.Millisecond, func() (string, error) {
			calls++
			if calls < 3 {
				return "", transientErr
			}
			return "ok", nil
		})
		require.NoError(t, err)
		require.Equal(t, "ok", val)
		require.Equal(t, 3, calls)
	})

	t.Run("does not retry non-transient error", func(t *testing.T) {
		t.Parallel()
		var calls int
		_, err := retryTransient(t.Context(), slog.Default(), "test", 3, time.Millisecond, func() (string, error) {
			calls++
			return "", nonTransientErr
		})
		require.ErrorIs(t, err, nonTransientErr)
		require.Equal(t, 1, calls)
	})

	t.Run("does not retry permanent transient error", func(t *testing.T) {
		t.Parallel()
		var calls int
		permErr := fmt.Errorf("wrapped: %w", &testPermanentError{err: transientErr})
		_, err := retryTransient(t.Context(), slog.Default(), "test", 3, time.Millisecond, func() (string, error) {
			calls++
			return "", permErr
		})
		require.ErrorIs(t, err, permErr)
		require.Equal(t, 1, calls)
	})

	t.Run("stops immediately when context is canceled during backoff", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var calls int
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := retryTransient(ctx, slog.Default(), "test", 3, 10*time.Second, func() (string, error) {
			calls++
			return "", transientErr
		})
		require.ErrorIs(t, err, transientErr)
		require.Equal(t, 1, calls)
		require.Less(t, time.Since(start), time.Second)
	})
}

type flakyDigestProcessor struct {
	failCount atomic.Int32
	calls     atomic.Int32
	err       error
}

func (f *flakyDigestProcessor) GetResourceDigestProcessorCredentialConsumerIdentity(_ context.Context, _ *descriptor.Resource) (runtime.Identity, error) {
	return nil, nil
}

func (f *flakyDigestProcessor) ProcessResourceDigest(_ context.Context, resource *descriptor.Resource, _ runtime.Typed) (*descriptor.Resource, error) {
	n := f.calls.Add(1)
	if n <= f.failCount.Load() {
		return nil, f.err
	}
	out := resource.DeepCopy()
	out.Digest = &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "genericBlobDigest/v1",
		Value:                  "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	return out, nil
}

func TestConstruct_CallbacksRunOnceAcrossRetries(t *testing.T) {
	t.Parallel()

	proc := &flakyDigestProcessor{
		err: errors.New("stream error: stream ID 43; INTERNAL_ERROR; received from peer"),
	}
	proc.failCount.Store(2)

	comp := setupTestComponent(t, `
      - name: res-a
        type: maven
        version: "1.0.0"
        relation: external
        access:
          type: mock/v1
`)

	var starts, ends atomic.Int32
	c := newFastConstructor(NewDefaultConstructor(comp, Options{
		TargetRepositoryProvider:        &mockTargetRepositoryProvider{repo: newMockTargetRepository()},
		ResourceDigestProcessorProvider: &staticDigestProcessorProvider{proc: proc},
		ComponentConstructionCallbacks: ComponentConstructionCallbacks{
			OnStartResourceConstruct: func(_ context.Context, _ *constructorruntime.Resource) error {
				starts.Add(1)
				return nil
			},
			OnEndResourceConstruct: func(_ context.Context, _ *descriptor.Resource, err error) error {
				ends.Add(1)
				return err
			},
		},
	}).(*DefaultConstructor))

	require.NoError(t, c.Construct(t.Context()))
	require.Equal(t, int32(3), proc.calls.Load())
	require.Equal(t, int32(1), starts.Load(), "OnStartResourceConstruct must be called once")
	require.Equal(t, int32(1), ends.Load(), "OnEndResourceConstruct must be called once")
}

type flakySourceInputMethod struct {
	failCount atomic.Int32
	calls     atomic.Int32
	err       error
}

func (f *flakySourceInputMethod) GetSourceCredentialConsumerIdentity(_ context.Context, _ *constructorruntime.Source) (runtime.Identity, error) {
	return nil, nil
}

func (f *flakySourceInputMethod) ProcessSource(_ context.Context, src *constructorruntime.Source, _ runtime.Typed) (*SourceInputMethodResult, error) {
	if f.calls.Add(1) <= f.failCount.Load() {
		return nil, f.err
	}
	out := constructorruntime.ConvertToDescriptorSource(src)
	out.Access = &v2.LocalBlob{MediaType: "application/octet-stream"}
	return &SourceInputMethodResult{ProcessedSource: out}, nil
}

func TestConstruct_RetriesSourceInputOnTransientError(t *testing.T) {
	t.Parallel()

	srcMethod := &flakySourceInputMethod{
		err: errors.New("http2: client connection lost"),
	}
	srcMethod.failCount.Store(1)

	comp := &constructorruntime.ComponentConstructor{
		Components: []constructorruntime.Component{
			{
				ComponentMeta: constructorruntime.ComponentMeta{
					ObjectMeta: constructorruntime.ObjectMeta{
						Name:    "ocm.software/test-component",
						Version: "v1.0.0",
					},
				},
				Provider: constructorruntime.Provider{Name: "test-provider"},
				Sources: []constructorruntime.Source{
					{
						ElementMeta: constructorruntime.ElementMeta{
							ObjectMeta: constructorruntime.ObjectMeta{
								Name:    "src-a",
								Version: "v1.0.0",
							},
						},
						Type: "blob",
						AccessOrInput: constructorruntime.AccessOrInput{
							Input: &runtime.Raw{Type: runtime.NewVersionedType("mock", "v1")},
						},
					},
				},
			},
		},
	}

	c := newFastConstructor(NewDefaultConstructor(comp, Options{
		TargetRepositoryProvider:  &mockTargetRepositoryProvider{repo: newMockTargetRepository()},
		SourceInputMethodProvider: &mockSourceInputMethodProvider{methods: map[runtime.Type]SourceInputMethod{runtime.NewVersionedType("mock", "v1"): srcMethod}},
	}).(*DefaultConstructor))

	require.NoError(t, c.Construct(t.Context()))
	require.Equal(t, int32(2), srcMethod.calls.Load())
}
