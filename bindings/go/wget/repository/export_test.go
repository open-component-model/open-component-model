package repository

import "time"

// DigestMaxAttempts is the number of downloads the digest processor makes for
// one resource whose body keeps failing transiently.
const DigestMaxAttempts = digestMaxAttempts

// WithDigestRetryBackoff shortens the digest processor's retry backoff in tests.
func WithDigestRetryBackoff(d time.Duration) Option {
	return func(o *Options) {
		o.digestRetryBackoff = &d
	}
}
