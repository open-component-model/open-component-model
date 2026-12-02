// Package cached holds a value that is read from the database at most once per interval,
// however often it is asked for. It is what the observable gauges of a role read
// through, so that a scrape costs at most one set of queries.
package cached

import (
	"context"
	"sync"
	"time"
)

// Value is a value that is loaded when it is asked for and older than its time to live.
// It is safe for concurrent use; callers that ask while it is being loaded wait for that
// load.
type Value[T any] struct {
	ttl  time.Duration
	load func(ctx context.Context) (T, error)

	mu       sync.Mutex
	value    T
	loadedAt time.Time
}

// New returns a value that load reads and that is kept for ttl.
func New[T any](ttl time.Duration, load func(ctx context.Context) (T, error)) *Value[T] {
	return &Value[T]{ttl: ttl, load: load}
}

// Get returns the value, loading it when there is none yet or the one there is older
// than the time to live. A load that fails is not kept: the next call loads again.
func (v *Value[T]) Get(ctx context.Context) (T, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.loadedAt.IsZero() && time.Since(v.loadedAt) < v.ttl {
		return v.value, nil
	}
	value, err := v.load(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	v.value, v.loadedAt = value, time.Now()
	return value, nil
}
