package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// TakeToken takes one token from the token bucket key, which every process of the
// service shares, and reports whether there was one. The bucket holds at most burst
// tokens and gains perSecond tokens per second; it starts full.
//
// The rate is the caller's argument, not a property of the bucket: callers of one key
// pass the same values.
func (q Queries) TakeToken(ctx context.Context, key string, perSecond, burst float64) (bool, error) {
	if perSecond <= 0 || burst < 1 {
		return false, fmt.Errorf("taking a token of %q: the rate must be positive and the burst at least 1, got %v/s and %v", key, perSecond, burst)
	}
	// The casts are needed: without them the burst is inferred as an integer and a
	// fractional one is truncated.
	var tokens float64
	err := q.db.QueryRow(ctx, `
INSERT INTO rate_limits AS l (key, tokens, updated_at) VALUES ($1, $3::float8 - 1, now())
ON CONFLICT (key) DO UPDATE
	SET tokens = LEAST($3::float8, l.tokens + EXTRACT(EPOCH FROM now() - l.updated_at)::float8 * $2::float8) - 1,
	    updated_at = now()
	WHERE LEAST($3::float8, l.tokens + EXTRACT(EPOCH FROM now() - l.updated_at)::float8 * $2::float8) >= 1
RETURNING tokens`, key, perSecond, burst).Scan(&tokens)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("taking a token of %q: %w", key, err)
	}
	return true, nil
}
