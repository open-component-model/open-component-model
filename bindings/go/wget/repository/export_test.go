package repository

import "time"

// DefaultDigestMaxAttempts is the number of downloads the digest processor
// makes for one resource whose body keeps failing transiently, when the HTTP
// configuration sets no retry count.
const DefaultDigestMaxAttempts = defaultDigestMaxAttempts

// DigestMaxAttempts exposes the per-URL attempt count of the digest processor.
func DigestMaxAttempts(r *ResourceRepository, rawURL string) int {
	return r.digestMaxAttempts(rawURL)
}

// WithDigestRetryBackoff shortens the digest processor's retry backoff in tests.
func WithDigestRetryBackoff(d time.Duration) Option {
	return func(o *Options) {
		o.digestRetryBackoff = &d
	}
}
