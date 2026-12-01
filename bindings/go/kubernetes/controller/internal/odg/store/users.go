package store

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// RoleGrant is a role a user holds for the tenants whose name fully matches one of the
// regular expressions.
type RoleGrant struct {
	Role    string   `json:"role"`
	Tenants []string `json:"tenants"`
}

// User is someone who logged in through an OpenID Connect provider.
type User struct {
	// ID is a UUID the store assigns.
	ID          string
	Issuer      string
	Subject     string
	Email       string
	DisplayName string
	// Roles are the grants computed at the last login.
	Roles       []RoleGrant
	CreatedAt   time.Time
	LastLoginAt *time.Time
}

// UserLogin is what a login says about a user.
type UserLogin struct {
	Issuer      string
	Subject     string
	Email       string
	DisplayName string
	Roles       []RoleGrant
}

const userColumns = `u.id::text, u.issuer, u.subject, COALESCE(u.email, ''), COALESCE(u.display_name, ''), u.roles,
	u.created_at, u.last_login_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	var roles []byte
	if err := row.Scan(&u.ID, &u.Issuer, &u.Subject, &u.Email, &u.DisplayName, &roles, &u.CreatedAt, &u.LastLoginAt); err != nil {
		return User{}, err
	}
	if err := json.Unmarshal(roles, &u.Roles); err != nil {
		return User{}, fmt.Errorf("user %s: roles: %w", u.ID, err)
	}
	return u, nil
}

// isUUID reports whether s has the form of a UUID. Checking it here keeps a malformed id
// from failing a statement, which would end a transaction.
func isUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	_, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	return err == nil
}

// UpsertUser records a login: the user of (issuer, subject) is created or updated with
// the given attributes and roles, and its last login is now.
func (q Queries) UpsertUser(ctx context.Context, login UserLogin) (*User, error) {
	if login.Issuer == "" || login.Subject == "" {
		return nil, fmt.Errorf("recording a login: issuer and subject are required")
	}
	grants := login.Roles
	if grants == nil {
		grants = []RoleGrant{}
	}
	roles, err := json.Marshal(grants, ocmruntime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("recording the login of %q: roles: %w", login.Subject, err)
	}
	user, err := found(one(q.db.QueryRow(ctx, `
INSERT INTO users AS u (issuer, subject, email, display_name, roles, last_login_at) VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (issuer, subject) DO UPDATE SET
	email = EXCLUDED.email, display_name = EXCLUDED.display_name, roles = EXCLUDED.roles, last_login_at = now()
RETURNING `+userColumns,
		login.Issuer, login.Subject, nullIfEmpty(login.Email), nullIfEmpty(login.DisplayName), roles), scanUser))
	if err != nil {
		return nil, fmt.Errorf("recording the login of %q: %w", login.Subject, err)
	}
	return user, nil
}

// GetUser returns a user by id.
func (q Queries) GetUser(ctx context.Context, id string) (*User, error) {
	if !isUUID(id) {
		return nil, ErrNotFound
	}
	return found(one(q.db.QueryRow(ctx, `SELECT `+userColumns+` FROM users u WHERE u.id = $1::uuid`, id), scanUser))
}
