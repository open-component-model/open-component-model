package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A waiter whose deadline passes must only forget the flight it joined:
// a newer flight for the same key keeps collapsing its callers.
func TestFlightGroup_TimedOutWaiterKeepsNewerFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		var starts atomic.Int64
		stalled := func(ctx context.Context) (any, error) {
			starts.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		slow := func(context.Context) (any, error) {
			starts.Add(1)
			time.Sleep(90 * time.Second)
			return "ok", nil
		}

		ownerCtx, stopOwner := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() { _, _, _ = g.do(ownerCtx, "key", stalled) })
		synctest.Wait()
		for _, deadline := range []time.Duration{time.Minute, 2 * time.Minute} {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				_, _, err := g.do(ctx, "key", stalled)
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			})
		}
		synctest.Wait()

		// The first waiter has forgotten the stalled flight, the second still waits for it.
		time.Sleep(time.Minute + time.Second)
		results := make([]any, 2)
		errs := make([]error, 2)
		wg.Go(func() { results[0], _, errs[0] = g.do(t.Context(), "key", slow) })
		synctest.Wait()

		// The second waiter has timed out while the newer flight is still running.
		time.Sleep(time.Minute)
		var shared bool
		wg.Go(func() { results[1], shared, errs[1] = g.do(t.Context(), "key", slow) })
		synctest.Wait()
		assert.EqualValues(t, 2, starts.Load(), "the late caller must join the newer flight")

		stopOwner()
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		assert.Equal(t, []any{"ok", "ok"}, results)
		assert.True(t, shared)
	})
}

// A flight must be canceled when its last waiter leaves, and not before.
func TestFlightGroup_CanceledWithLastWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g flightGroup
		canceled := make(chan struct{})
		stalled := func(ctx context.Context) (any, error) {
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		}

		firstCtx, stopFirst := context.WithCancel(t.Context())
		secondCtx, stopSecond := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for _, ctx := range []context.Context{firstCtx, secondCtx} {
			wg.Go(func() {
				_, _, err := g.do(ctx, "key", stalled)
				assert.ErrorIs(t, err, context.Canceled)
			})
			synctest.Wait()
		}

		stopFirst()
		synctest.Wait()
		select {
		case <-canceled:
			require.Fail(t, "the flight was canceled while a caller still waited for it")
		default:
		}

		stopSecond()
		wg.Wait()
		<-canceled
	})
}
