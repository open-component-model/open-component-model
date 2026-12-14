package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

func TestWithout(t *testing.T) {
	t.Parallel()
	readErr := errors.New("stream error: stream ID 3; INTERNAL_ERROR; received from peer")
	closeErr := errors.New("close: connection reset")

	t.Run("nil error yields nil", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, without(nil, readErr))
		require.NoError(t, without(nil, nil))
	})

	t.Run("nil target keeps the error", func(t *testing.T) {
		t.Parallel()
		assert.Same(t, closeErr, without(closeErr, nil))
	})

	t.Run("the repeated error itself is removed", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, without(readErr, readErr))
	})

	t.Run("the repeated error is removed from a join", func(t *testing.T) {
		t.Parallel()
		// Close of a download reader: its terminal error joined with a nil body close error.
		require.NoError(t, without(errors.Join(readErr, nil), readErr))
	})

	t.Run("the repeated error is removed from nested joins", func(t *testing.T) {
		t.Parallel()
		nested := errors.Join(errors.Join(readErr, errors.Join(readErr)), readErr)
		require.NoError(t, without(nested, readErr))
	})

	t.Run("an independent close error is kept alongside the read error", func(t *testing.T) {
		t.Parallel()
		got := without(errors.Join(readErr, closeErr), readErr)
		require.Error(t, got)
		require.ErrorIs(t, got, closeErr)
		require.NotErrorIs(t, got, readErr)

		joined := errors.Join(readErr, got)
		assert.Equal(t, readErr.Error()+"\n"+closeErr.Error(), joined.Error(), "each failure is reported once")
	})

	t.Run("a close error nested in joins is kept", func(t *testing.T) {
		t.Parallel()
		got := without(errors.Join(errors.Join(readErr, closeErr), readErr), readErr)
		require.ErrorIs(t, got, closeErr)
		require.NotErrorIs(t, got, readErr)
		assert.Equal(t, closeErr.Error(), got.Error())
	})

	t.Run("a wrapper around the repeated error is kept for its context", func(t *testing.T) {
		t.Parallel()
		wrapped := fmt.Errorf("closing body: %w", readErr)
		assert.Same(t, wrapped, without(wrapped, readErr))
	})

	t.Run("an error that is not a join and not the target is kept", func(t *testing.T) {
		t.Parallel()
		// The copy succeeded, so the close error stands alone.
		assert.Same(t, closeErr, without(closeErr, readErr))
	})
}

func TestRetryableBodyError(t *testing.T) {
	t.Parallel()
	streamReset := errors.New("stream error: stream ID 3; INTERNAL_ERROR; received from peer")

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"body unexpected EOF", &download.BodyError{Err: io.ErrUnexpectedEOF}, true},
		{"body wrapped unexpected EOF", &download.BodyError{Err: fmt.Errorf("read: %w", io.ErrUnexpectedEOF)}, true},
		{"body canceled", &download.BodyError{Err: context.Canceled}, false},
		{"body deadline exceeded", &download.BodyError{Err: context.DeadlineExceeded}, false},
		{"body canceled joined with unexpected EOF", &download.BodyError{Err: errors.Join(context.Canceled, io.ErrUnexpectedEOF)}, false},
		{"bare unexpected EOF", io.ErrUnexpectedEOF, false},
		{"wrapped body stream reset", fmt.Errorf("x: %w", &download.BodyError{Err: streamReset}), true},
		{"bare stream reset", streamReset, false},
		{"digest mismatch", errors.New("digest mismatch"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, retryableBodyError(tc.err))
		})
	}
}

func TestRestartPolicyWait(t *testing.T) {
	t.Parallel()
	waits := func(p restartPolicy, n int) []time.Duration {
		out := make([]time.Duration, n)
		for i := range out {
			out[i] = p.wait(i + 1)
		}
		return out
	}

	t.Run("defaults double from 1s and stop at 3s", func(t *testing.T) {
		t.Parallel()
		p := (&ResourceRepository{}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}, waits(p, 4))
	})

	t.Run("maxWait of the host caps the wait", func(t *testing.T) {
		t.Parallel()
		maxWait := typesv1.Duration(10 * time.Second)
		cfg := &httpv1alpha1.Config{Hosts: map[string]*httpv1alpha1.HostConfig{
			"repo.example.com": {Retry: &httpv1alpha1.RetryConfig{MaxWait: &maxWait}},
		}}
		p := (&ResourceRepository{httpConfig: cfg}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{1, 2, 4, 8, 10, 10}, scale(waits(p, 6), time.Second))
	})

	t.Run("minWait raises the first wait", func(t *testing.T) {
		t.Parallel()
		minWait, maxWait := typesv1.Duration(2*time.Second), typesv1.Duration(5*time.Second)
		cfg := &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{MinWait: &minWait, MaxWait: &maxWait}}
		p := (&ResourceRepository{httpConfig: cfg}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{2, 2, 4, 5}, scale(waits(p, 4), time.Second))
	})

	t.Run("maxWait wins over a larger minWait", func(t *testing.T) {
		t.Parallel()
		p := restartPolicy{minWait: 5 * time.Second, maxWait: 3 * time.Second}
		assert.Equal(t, 3*time.Second, p.wait(1))
	})

	t.Run("unlimited restarts never wait longer than maxWait", func(t *testing.T) {
		t.Parallel()
		p := restartPolicy{attempts: math.MaxInt, minWait: defaultRestartMinWait, maxWait: defaultRestartMaxWait}
		assert.Equal(t, defaultRestartMaxWait, p.wait(1_000_000))
		assert.Equal(t, "unlimited", p.attemptsString())
	})
}

// scale divides every duration by unit, so expectations read as plain numbers.
func scale(ds []time.Duration, unit time.Duration) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = d / unit
	}
	return out
}
