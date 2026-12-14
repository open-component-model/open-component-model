package repository

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithout(t *testing.T) {
	t.Parallel()
	readErr := errors.New("stream error: stream ID 3; INTERNAL_ERROR; received from peer")
	closeErr := errors.New("close: connection reset")

	t.Run("nil error yields nil", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, without(nil, readErr))
		assert.NoError(t, without(nil, nil))
	})

	t.Run("nil target keeps the error", func(t *testing.T) {
		t.Parallel()
		assert.Same(t, closeErr, without(closeErr, nil))
	})

	t.Run("the repeated error itself is removed", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, without(readErr, readErr))
	})

	t.Run("the repeated error is removed from a join", func(t *testing.T) {
		t.Parallel()
		// Close of a download reader: its terminal error joined with a nil body close error.
		assert.NoError(t, without(errors.Join(readErr, nil), readErr))
	})

	t.Run("the repeated error is removed from nested joins", func(t *testing.T) {
		t.Parallel()
		nested := errors.Join(errors.Join(readErr, errors.Join(readErr)), readErr)
		assert.NoError(t, without(nested, readErr))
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
