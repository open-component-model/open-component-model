package auth

import (
	"context"
	"sync"
	"time"
)

// cached holds something a provider says and reads it again when it is old: what the
// provider says about itself, and the keys it signs with.
//
// Nothing is read while the lock is held, and nothing that is known is waited for: a
// request gets what was read last at once, also while it is being read again, also when
// reading it again fails. A request waits only when nothing was read yet, or when it
// asks for a new read because what is known does not answer its question ([cached.renew]),
// and then for the one read that is under way, however many requests wait with it.
//
// Reads are apart by at least pause, counted from the end of the last one: a provider
// that is down is not asked once per request, and neither is one whose answer a
// request does not like.
type cached[T any] struct {
	// read asks the provider. It is given a context that outlives the request that
	// caused the read: the answer is for everybody.
	read func(ctx context.Context) (T, error)
	now  func() time.Time
	// lifetime is how old the value may get before it is read again.
	lifetime time.Duration
	pause    time.Duration
	// failed is told when a value that is in use could not be read again.
	failed func(ctx context.Context, err error)

	mu sync.Mutex
	// value is what was read last; known says that something was.
	value T
	known bool
	// reads counts the reads that succeeded.
	reads   int
	readAt  time.Time
	triedAt time.Time
	// failure is the error of the last read, nil when it succeeded.
	failure error
	// reading is closed when the read that is under way has ended; nil when none is.
	reading chan struct{}
}

// start begins a read unless one is under way, and returns what is closed when the
// read ends. It returns nil when no read may begin yet. The caller holds the lock.
func (c *cached[T]) start(ctx context.Context) chan struct{} {
	if c.reading != nil {
		return c.reading
	}
	if !c.triedAt.IsZero() && c.now().Sub(c.triedAt) < c.pause {
		return nil
	}
	done := make(chan struct{})
	c.reading = done
	// Whoever caused the read may go away before it ends.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerTimeout)
	go func() {
		defer cancel()
		value, err := c.read(readCtx)
		c.mu.Lock()
		// The pause counts from when the attempt ended, however long it took.
		now := c.now()
		c.triedAt, c.failure = now, err
		stale := err != nil && c.known
		if err == nil {
			c.value, c.known, c.readAt = value, true, now
			c.reads++
		}
		c.reading = nil
		c.mu.Unlock()
		if stale && c.failed != nil {
			c.failed(readCtx, err)
		}
		close(done)
	}()
	return done
}

// wait waits for a read to end, or for the request to be given up.
func wait(ctx context.Context, done chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// get returns the value. A value that is known is returned at once; when it is old, a
// read is begun for the requests to come. Without a known value the request waits for
// one read; its error is the one of that read, or of the read that failed less than
// the pause ago.
func (c *cached[T]) get(ctx context.Context) (T, error) {
	c.mu.Lock()
	if c.known {
		if c.now().Sub(c.readAt) >= c.lifetime {
			c.start(ctx)
		}
		value := c.value
		c.mu.Unlock()
		return value, nil
	}
	done := c.start(ctx)
	if done == nil {
		err := c.failure
		c.mu.Unlock()
		var none T
		return none, err
	}
	c.mu.Unlock()
	if err := wait(ctx, done); err != nil {
		var none T
		return none, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known {
		var none T
		return none, c.failure
	}
	return c.value, nil
}

// peek returns the value when it is known, and whether it is. It neither waits nor
// has anything read: whoever only wants to know what is known costs the provider
// nothing.
func (c *cached[T]) peek() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value, c.known
}

// renew asks for the value to be read again and waits for that read. It returns the
// value as it is known afterwards, and whether it was read anew since the request
// asked: not when the last read is less than the pause ago, when the read failed, or
// when the request was given up while it waited.
func (c *cached[T]) renew(ctx context.Context) (T, bool) {
	c.mu.Lock()
	before := c.reads
	done := c.start(ctx)
	c.mu.Unlock()
	if done != nil {
		_ = wait(ctx, done)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value, c.reads > before
}
