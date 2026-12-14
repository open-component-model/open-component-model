package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"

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
