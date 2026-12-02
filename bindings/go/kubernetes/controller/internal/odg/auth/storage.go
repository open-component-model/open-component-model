package auth

import (
	"context"
	"errors"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// RefreshToken is a refresh token as it is stored: the hash of its value, and when it
// stops being worth anything.
type RefreshToken struct {
	// Hash is the SHA-256 hash of the token. The token itself is only ever in the
	// cookie of the browser it was issued to.
	Hash      []byte
	ExpiresAt time.Time
}

// Storage is what authentication keeps in the database: logins that are under way, the
// users that logged in, and their refresh tokens. Every method is atomic.
//
// [store.ErrNotFound] is matched by the error of a method that found nothing to work
// on: a login flow or a refresh token that is unknown, was used already or has expired.
type Storage interface {
	// CreateFlow stores a login that was sent to a provider.
	CreateFlow(ctx context.Context, flow store.OIDCFlow) error
	// TakeFlow returns the login with the given state and removes it: a login comes
	// back once.
	TakeFlow(ctx context.Context, state string) (*store.OIDCFlow, error)
	// Login records a login: the user is created or updated, the refresh token (when
	// the login gets one) is stored for it, and event is appended to the history with
	// the user as its actor.
	Login(ctx context.Context, login store.UserLogin, refresh *RefreshToken, event store.Event) (*store.User, error)
	// Rotate exchanges a refresh token for its successor and returns the user both
	// belong to. The old token is worth nothing afterwards, whoever presents it.
	Rotate(ctx context.Context, oldHash []byte, successor RefreshToken) (*store.User, error)
	// Discard removes a refresh token.
	Discard(ctx context.Context, hash []byte) error
	// Logout removes a refresh token, appends event to the history with the user of the
	// token as its actor, and returns that user. spare is the hash of a token nobody
	// holds; see [NewStorage] for what it is needed for.
	Logout(ctx context.Context, hash, spare []byte, event store.Event) (*store.User, error)
}

// database is the Storage on the store of the service.
type database struct {
	store *store.Store
}

// NewStorage returns the Storage on the database of the service.
//
// The store removes a refresh token without saying whose it was, and the history
// should say who logged out. Logout therefore exchanges the token for a spare one, which
// tells it the user, and removes the spare again, all in one transaction.
func NewStorage(db *store.Store) (Storage, error) {
	if db == nil {
		return nil, errors.New("auth: the store is required")
	}
	return database{store: db}, nil
}

func (d database) CreateFlow(ctx context.Context, flow store.OIDCFlow) error {
	return d.store.CreateOIDCFlow(ctx, flow)
}

func (d database) TakeFlow(ctx context.Context, state string) (*store.OIDCFlow, error) {
	return d.store.TakeOIDCFlow(ctx, state)
}

func (d database) Login(ctx context.Context, login store.UserLogin, refresh *RefreshToken, event store.Event) (*store.User, error) {
	var user *store.User
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if user, err = tx.UpsertUser(ctx, login); err != nil {
			return err
		}
		if refresh != nil {
			// The zero login time is the present of the database: the login happens now.
			if err := tx.CreateRefreshToken(ctx, refresh.Hash, user.ID, time.Time{}, refresh.ExpiresAt); err != nil {
				return err
			}
		}
		recorded := event
		recorded.Actor = user.ID
		return tx.AppendEvent(ctx, recorded)
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (d database) Rotate(ctx context.Context, oldHash []byte, successor RefreshToken) (*store.User, error) {
	user, _, err := d.store.RotateRefreshToken(ctx, oldHash, successor.Hash, successor.ExpiresAt)
	return user, err
}

func (d database) Discard(ctx context.Context, hash []byte) error {
	return d.store.DeleteRefreshToken(ctx, hash)
}

// spareLifetime is the lifetime the spare token of a logout is stored with. It is
// removed in the transaction that stores it.
const spareLifetime = time.Minute

func (d database) Logout(ctx context.Context, hash, spare []byte, event store.Event) (*store.User, error) {
	var user *store.User
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if user, _, err = tx.RotateRefreshToken(ctx, hash, spare, time.Now().Add(spareLifetime)); err != nil {
			return err
		}
		if err := tx.DeleteRefreshToken(ctx, spare); err != nil {
			return err
		}
		recorded := event
		recorded.Actor = user.ID
		return tx.AppendEvent(ctx, recorded)
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}
