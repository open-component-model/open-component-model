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

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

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

	t.Run("unlimited restarts never wait longer than maxWait", func(t *testing.T) {
		t.Parallel()
		p := restartPolicy{attempts: math.MaxInt, maxWait: defaultRestartMaxWait}
		assert.Equal(t, defaultRestartMaxWait, p.wait(1_000_000))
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
