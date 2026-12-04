package cache

import (
	"context"
	"errors"
	"sync"
)

// flightGroup collapses concurrent calls for a key into one flight. A flight is
// canceled when its last waiter leaves, so a stalled upstream never outlives its callers.
type flightGroup struct {
	mu      sync.Mutex
	flights map[string]*flight
}

// flight is one shared call and the callers waiting for it.
type flight struct {
	cancel  context.CancelFunc
	waiters int
	shared  bool
	done    chan struct{}
	val     any
	err     error
}

// do returns the result of the flight for key, starting one with fn if there is none, and
// reports whether the result was shared. fn gets the values of ctx, not its cancellation.
func (g *flightGroup) do(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, bool, error) {
	g.mu.Lock()
	f, joined := g.flights[key]
	if !joined {
		f = g.start(ctx, key, fn)
	}
	f.waiters++
	f.shared = f.shared || joined
	g.mu.Unlock()

	select {
	case <-f.done:
		return f.val, f.shared, f.err
	case <-ctx.Done():
		g.leave(key, f, errors.Is(ctx.Err(), context.DeadlineExceeded))
		return nil, false, ctx.Err()
	}
}

// start runs fn as the flight for key. The caller holds g.mu.
func (g *flightGroup) start(ctx context.Context, key string, fn func(context.Context) (any, error)) *flight {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &flight{cancel: cancel, done: make(chan struct{})}
	if g.flights == nil {
		g.flights = make(map[string]*flight)
	}
	g.flights[key] = f
	go func() {
		defer close(f.done)
		defer cancel()
		f.val, f.err = fn(ctx)
		g.mu.Lock()
		g.forget(key, f)
		g.mu.Unlock()
	}()
	return f
}

// leave takes one waiter off f. A waiter whose deadline passed also forgets f: the
// waiters left may have no deadline, so the next caller must not join a call that may be stalled.
func (g *flightGroup) leave(key string, f *flight, deadlineExceeded bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f.waiters--
	if f.waiters == 0 {
		f.cancel()
	}
	if f.waiters == 0 || deadlineExceeded {
		g.forget(key, f)
	}
}

// forget keeps later callers from joining f. The caller holds g.mu.
func (g *flightGroup) forget(key string, f *flight) {
	// A newer flight may have taken the key since f was forgotten.
	if g.flights[key] == f {
		delete(g.flights, key)
	}
}
