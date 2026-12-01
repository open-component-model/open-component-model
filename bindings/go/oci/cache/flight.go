package cache

import (
	"context"
	"errors"

	"golang.org/x/sync/singleflight"
)

// shareFlight collapses concurrent calls for key into one call of lead and
// reports whether its result was shared. The call belongs to the caller
// that started it: lead must run under the ctx of that caller, so a stalled
// upstream never outlives its caller. Every other caller waits under its own
// ctx and starts over if the call ended because its owner left.
func shareFlight(ctx context.Context, sf *singleflight.Group, key string, lead func() (any, error)) (any, bool, error) {
	for {
		ch := sf.DoChan(key, func() (any, error) {
			v, err := lead()
			if err != nil && ctx.Err() != nil {
				return nil, &ownerLeftError{err: err}
			}
			return v, err
		})
		select {
		case <-ctx.Done():
			// The call outlasted a whole deadline and its owner may have
			// none, so the next caller must not join it.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				sf.Forget(key)
			}
			return nil, false, ctx.Err()
		case res := <-ch:
			var left *ownerLeftError
			if !errors.As(res.Err, &left) {
				return res.Val, res.Shared, res.Err
			}
			if ctx.Err() != nil {
				return nil, false, left.err
			}
		}
	}
}

// ownerLeftError is the result of a shared call that ended because the
// context of the caller that started it did.
type ownerLeftError struct{ err error }

func (e *ownerLeftError) Error() string { return e.err.Error() }

func (e *ownerLeftError) Unwrap() error { return e.err }
