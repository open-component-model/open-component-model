package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// OIDCFlow is a login that was sent to an OpenID Connect provider and has not come back
// yet.
type OIDCFlow struct {
	// State is the state parameter of the authorisation request and the key of the flow.
	State    string
	Provider string
	Nonce    string
	// Verifier is the PKCE code verifier.
	Verifier string
	// Redirect is where the browser goes after the login.
	Redirect  string
	ExpiresAt time.Time
}

// CreateOIDCFlow stores a flow.
func (q Queries) CreateOIDCFlow(ctx context.Context, flow OIDCFlow) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO oidc_flows (state, provider, nonce, verifier, redirect, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		flow.State, flow.Provider, flow.Nonce, flow.Verifier, flow.Redirect, flow.ExpiresAt)
	if err != nil {
		return fmt.Errorf("storing a login flow: %w", err)
	}
	return nil
}

// TakeOIDCFlow returns the flow with the given state and deletes it: a flow is used
// once. ErrNotFound for a state that is unknown, was taken already, or has expired.
func (q Queries) TakeOIDCFlow(ctx context.Context, state string) (*OIDCFlow, error) {
	var flow OIDCFlow
	var expired bool
	err := q.db.QueryRow(ctx, `
		DELETE FROM oidc_flows WHERE state = $1
		RETURNING state, provider, nonce, verifier, redirect, expires_at, expires_at <= now()`, state).
		Scan(&flow.State, &flow.Provider, &flow.Nonce, &flow.Verifier, &flow.Redirect, &flow.ExpiresAt, &expired)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && expired) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("taking a login flow: %w", err)
	}
	return &flow, nil
}

// CreateRefreshToken stores the hash of a refresh token of a user. loginAt is when the
// login happened that the token comes from; the zero time is now. Every token the token
// is rotated into keeps it, so that it says how old the session is.
func (q Queries) CreateRefreshToken(ctx context.Context, tokenHash []byte, userID string, loginAt, expiresAt time.Time) error {
	if len(tokenHash) == 0 {
		return errors.New("storing a refresh token: the token hash is empty")
	}
	if !isUUID(userID) {
		return ErrNotFound
	}
	tag, err := q.db.Exec(ctx, `
		INSERT INTO refresh_tokens (token_hash, user_id, expires_at, login_at)
		SELECT $1, u.id, $3, COALESCE($4::timestamptz, now()) FROM users u WHERE u.id = $2::uuid`,
		tokenHash, userID, expiresAt, timeOrNil(loginAt))
	if err != nil {
		return fmt.Errorf("storing a refresh token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateRefreshToken exchanges a refresh token for a new one: the token with oldHash is
// deleted, one with newHash is stored for the same user and with the same login time,
// and the user and that login time are returned: the time of the login the chain of
// tokens started with, by which a caller bounds the age of a session whatever the
// lifetime of a single token. ErrNotFound when oldHash is unknown, was used already, or
// has expired; nothing is stored then.
func (q Queries) RotateRefreshToken(ctx context.Context, oldHash, newHash []byte, expiresAt time.Time) (user *User, loginAt time.Time, err error) {
	if len(newHash) == 0 {
		return nil, time.Time{}, errors.New("rotating a refresh token: the new token hash is empty")
	}
	type rotated struct {
		user    User
		loginAt time.Time
	}
	row, err := found(one(q.db.QueryRow(ctx, `
WITH old AS (
	DELETE FROM refresh_tokens WHERE token_hash = $1 AND expires_at > now() RETURNING user_id, login_at
), new AS (
	INSERT INTO refresh_tokens (token_hash, user_id, expires_at, login_at)
	SELECT $2, user_id, $3, login_at FROM old RETURNING user_id, login_at
)
SELECT new.login_at, `+userColumns+` FROM users u JOIN new ON new.user_id = u.id`, oldHash, newHash, expiresAt),
		func(row pgx.Row) (rotated, error) {
			var r rotated
			var err error
			r.user, err = scanUser(prefixedRow{row: row, prefix: []any{&r.loginAt}})
			return r, err
		}))
	if errors.Is(err, ErrNotFound) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("rotating a refresh token: %w", err)
	}
	return &row.user, row.loginAt, nil
}

// DeleteRefreshToken deletes a refresh token (a logout). A token that does not exist is
// not an error.
func (q Queries) DeleteRefreshToken(ctx context.Context, tokenHash []byte) error {
	if _, err := q.db.Exec(ctx, `DELETE FROM refresh_tokens WHERE token_hash = $1`, tokenHash); err != nil {
		return fmt.Errorf("deleting a refresh token: %w", err)
	}
	return nil
}

// RevokeRefreshToken deletes a refresh token and returns the user it belonged to: a
// logout that names who logged out. An expired token is deleted as well. ErrNotFound
// when there is no token with that hash (it was never issued, used already or swept).
func (q Queries) RevokeRefreshToken(ctx context.Context, tokenHash []byte) (*User, error) {
	user, err := found(one(q.db.QueryRow(ctx, `
WITH gone AS (
	DELETE FROM refresh_tokens WHERE token_hash = $1 RETURNING user_id
)
SELECT `+userColumns+` FROM users u JOIN gone ON gone.user_id = u.id`, tokenHash), scanUser))
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("revoking a refresh token: %w", err)
	}
	return user, nil
}

// DeleteRefreshTokensOfUser deletes every refresh token of a user and returns how many
// there were: every session of the user ends when its session token runs out. A user
// that does not exist, or has no token, is not an error.
func (q Queries) DeleteRefreshTokensOfUser(ctx context.Context, userID string) (int, error) {
	if !isUUID(userID) {
		return 0, nil
	}
	tag, err := q.db.Exec(ctx, `DELETE FROM refresh_tokens WHERE user_id = $1::uuid`, userID)
	if err != nil {
		return 0, fmt.Errorf("deleting the refresh tokens of user %s: %w", userID, err)
	}
	return int(tag.RowsAffected()), nil
}
