package constructor

import (
	"context"
	"errors"
	"log/slog"
	"time"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// Retry defaults for transient network failures during construction, matching
// the transfer graph runtime's transient retry policy. HTTP transport retries
// only cover failures up to the response headers; mid-stream losses (such as
// HTTP/2 RST_STREAM INTERNAL_ERROR or connection drops while reading a body
// for digest calculation or uploading a local blob) surface here instead.
const (
	defaultTransientMaxAttempts = 3
	defaultTransientBackoff     = 2 * time.Second
)

// permanentError matches errors that must never be retried, whatever
// ocmhttp.IsTransientError says (for example a non-idempotent HTTP request
// whose side effects may already have taken place). Mirrors the interface
// convention used by transform/graph/runtime.PermanentError.
type permanentError interface {
	error
	Permanent() bool
}

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p) && p.Permanent()
}

// retryTransient executes fn up to maxAttempts times when it fails with a
// transient network error (as classified by ocmhttp.IsTransientError) that is
// not marked permanent. Backoff starts at initialBackoff and doubles per retry.
// Cancellation of ctx ends the loop immediately and returns the last error.
func retryTransient[T any](
	ctx context.Context,
	logger *slog.Logger,
	op string,
	maxAttempts int,
	initialBackoff time.Duration,
	fn func() (T, error),
) (T, error) {
	if maxAttempts <= 0 {
		maxAttempts = defaultTransientMaxAttempts
	}
	backoff := initialBackoff
	if backoff <= 0 {
		backoff = defaultTransientBackoff
	}

	for attempt := 1; ; attempt++ {
		val, err := fn()
		if err == nil || attempt >= maxAttempts || ctx.Err() != nil || isPermanent(err) || !ocmhttp.IsTransientError(err) {
			return val, err
		}
		logger.WarnContext(ctx, "retrying after transient error",
			"operation", op, "attempt", attempt, "maxAttempts", maxAttempts, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			var zero T
			return zero, err
		case <-timer.C:
		}
		backoff *= 2
	}
}
