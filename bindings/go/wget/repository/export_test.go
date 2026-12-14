package repository

import "time"

// DefaultRestartAttempts is how often a download is started when its body
// keeps failing transiently and the HTTP configuration sets no retry count.
const DefaultRestartAttempts = defaultRestartAttempts

// RestartAttempts exposes the per-URL restart count.
func RestartAttempts(r *ResourceRepository, rawURL string) int {
	return r.restartAttempts(rawURL)
}

// WithRestartBackoff shortens the wait before a download is restarted in tests.
func WithRestartBackoff(d time.Duration) Option {
	return func(o *Options) {
		o.restartBackoff = &d
	}
}
