package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
)

// ErrLoginFinished is matched by the error of [Storage.Login] for a login that was
// recorded before: a login is finished once.
var ErrLoginFinished = errors.New("the login was finished already")

// Why the sessions of a user were ended, as the history says it (the member "cause"
// of the data of an auth.logout event).
const (
	// CauseLogout: the user logged out.
	CauseLogout = "logout"
	// CauseTokenReuse: a refresh token of the user was presented that had been
	// exchanged before. Somebody else than the user holds, or held, a session.
	CauseTokenReuse = "refresh_token_reuse"
)

// RefreshToken is a refresh token as it is stored: the hash of its secret, the login
// it continues, and when it stops being worth anything.
type RefreshToken struct {
	// Hash is the SHA-256 hash of the secret of the token. The token itself is only
	// ever in the cookie of the browser it was issued to.
	Hash []byte
	// LoginAt is when the user logged in with the provider. Every token a token is
	// exchanged for keeps it: it says how old the session is.
	LoginAt time.Time
	// ExpiresAt is when the session of the token ends.
	ExpiresAt time.Time
}

// FinishedLogin names a login that was finished, so that it is not finished again.
type FinishedLogin struct {
	// State is the state parameter of the login.
	State string
	// Provider is the provider the login was made with.
	Provider string
	// Until is how long the login has to be remembered: after that the service does
	// not accept its callback any more, whoever presents it.
	Until time.Time
}

// Exchange says what became of a refresh token that was presented.
type Exchange int

const (
	// Exchanged: the token was valid and is replaced by its successor.
	Exchanged Exchange = iota + 1
	// Raced: the token was exchanged a moment ago, by a request that came at the same
	// time. Nothing is wrong, and nothing was done.
	Raced
	// Reused: the token was exchanged before. Whoever presents it now is not the one
	// who holds its successor.
	Reused
	// Ended: the session of the token was ended (by a logout, or because a token of
	// its user was reused), or the token was never stored.
	Ended
)

// Storage is what authentication keeps in the database: the users that logged in,
// their refresh tokens, and which logins were finished. Every method is atomic.
type Storage interface {
	// Login records a login: the user is created or updated, the refresh token (when
	// the login gets one) is stored for it, and event is appended to the history with
	// the user as its actor. finished, when set, is recorded with it; a login that
	// was recorded before is refused with [ErrLoginFinished], and nothing is stored.
	Login(ctx context.Context, login store.UserLogin, refresh *RefreshToken, finished *FinishedLogin, event store.Event) (*store.User, error)
	// Exchange replaces the refresh token with the hash old by successor, which
	// continues its session, and returns the user both belong to. The old token is
	// worth nothing afterwards, whoever presents it; that it was exchanged is
	// remembered until its session ends, and until raceUntil that it was exchanged
	// just now.
	//
	// Any outcome but [Exchanged] stores nothing and returns no user. Of the requests
	// that present a token again before raceUntil, one is told [Raced]; every other
	// one, and every later one, is told [Reused], until the sessions of the user are
	// ended.
	Exchange(ctx context.Context, old []byte, successor RefreshToken, raceUntil time.Time) (*store.User, Exchange, error)
	// Discard removes a refresh token.
	Discard(ctx context.Context, hash []byte) error
	// Logout ends every session of the user the refresh token with the given hash
	// belongs to: all refresh tokens of that user are removed, and the history says so,
	// with the user as the actor. [store.ErrNotFound] for a token that is not stored;
	// nothing is ended then.
	Logout(ctx context.Context, hash []byte) (*store.User, error)
	// EndSessions removes every refresh token of a user and says in the history why
	// (one of the causes of this package), with the user as the actor.
	EndSessions(ctx context.Context, userID, cause string) error
}

// The labels the records of a spent refresh token are stored under; see [NewStorage].
const (
	labelSpent = "ocm.software/odg/auth: a refresh token that was exchanged"
	labelRaced = "ocm.software/odg/auth: a refresh token that was exchanged a moment ago"
)

// record returns the hash a record about a refresh token is stored under. It is a hash
// of a label and the hash of the token: no token has it.
func record(label string, tokenHash []byte) []byte {
	digest := sha256.New()
	digest.Write([]byte(label))
	digest.Write([]byte{0})
	digest.Write(tokenHash)
	return digest.Sum(nil)
}

// spareLifetime is the lifetime the spare token of [database.raced] is stored with. It
// is removed in the transaction that stores it.
const spareLifetime = time.Minute

// database is the Storage on the store of the service.
type database struct {
	store *store.Store
}

// NewStorage returns the Storage on the database of the service.
//
// The store keeps refresh tokens and removes one when it is exchanged. That a token
// was exchanged is what tells a reuse from a session that ended, so the exchange
// leaves two records behind, in the transaction that makes it. Both are rows of the
// refresh tokens of the user, stored under a hash no token has ([record]):
//
//   - one that lives as long as the session, by which a token that comes again is
//     known to have been exchanged;
//   - one that lives until the moment a racing request may still arrive, by which the
//     first such request is known to be a race and not a theft.
//
// Ending the sessions of a user removes its records with its tokens: a token of a
// session that was ended is not a reused one.
//
// A finished login is a row of the login flows, keyed by its state: it is there from
// the transaction that stores the login until the callback of that login is too old
// to be accepted, and the primary key gives one login per state.
//
// The store has no question that reads one of these rows and changes nothing, so a
// row is looked at by taking it in a transaction that does not commit the taking.
func NewStorage(db *store.Store) (Storage, error) {
	if db == nil {
		return nil, errors.New("auth: the store is required")
	}
	return database{store: db}, nil
}

func (d database) Login(ctx context.Context, login store.UserLogin, refresh *RefreshToken, finished *FinishedLogin, event store.Event) (*store.User, error) {
	var user *store.User
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		if finished != nil {
			if err := finish(ctx, tx, *finished); err != nil {
				return err
			}
		}
		var err error
		if user, err = tx.UpsertUser(ctx, login); err != nil {
			return err
		}
		if refresh != nil {
			if err := tx.CreateRefreshToken(ctx, refresh.Hash, user.ID, refresh.LoginAt, refresh.ExpiresAt); err != nil {
				return err
			}
		}
		recorded := event
		recorded.Actor = user.ID
		return tx.AppendEvent(ctx, recorded)
	})
	switch {
	case err == nil:
		return user, nil
	case finished != nil && !errors.Is(err, ErrLoginFinished) && d.wasFinished(ctx, finished.State):
		// Two callbacks of one login at the same moment: both found no record, and the
		// primary key let the other one store its record. This one stored nothing.
		return nil, fmt.Errorf("%w: %w", ErrLoginFinished, err)
	default:
		return nil, err
	}
}

// errLooked ends a transaction that only looked.
var errLooked = errors.New("looked")

// finish records in a transaction that a login was finished, and refuses one that is
// recorded already.
func finish(ctx context.Context, tx *store.Tx, finished FinishedLogin) error {
	// The store takes a row that is too old as none, and removes it: the row that is
	// stored next is the one of this login.
	_, err := tx.TakeOIDCFlow(ctx, finished.State)
	switch {
	case err == nil:
		// Taking the row is undone with the transaction.
		return ErrLoginFinished
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	return tx.CreateOIDCFlow(ctx, store.OIDCFlow{State: finished.State, Provider: finished.Provider, ExpiresAt: finished.Until})
}

// wasFinished reports whether a login is recorded as finished, changing nothing.
func (d database) wasFinished(ctx context.Context, state string) bool {
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		if _, err := tx.TakeOIDCFlow(ctx, state); err != nil {
			return err
		}
		return errLooked
	})
	return errors.Is(err, errLooked)
}

func (d database) Exchange(ctx context.Context, old []byte, successor RefreshToken, raceUntil time.Time) (*store.User, Exchange, error) {
	var user *store.User
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		var loginAt time.Time
		var err error
		if user, loginAt, err = tx.RotateRefreshToken(ctx, old, successor.Hash, successor.ExpiresAt); err != nil {
			return err
		}
		if err := tx.CreateRefreshToken(ctx, record(labelSpent, old), user.ID, loginAt, successor.ExpiresAt); err != nil {
			return err
		}
		return tx.CreateRefreshToken(ctx, record(labelRaced, old), user.ID, loginAt, raceUntil)
	})
	switch {
	case err == nil:
		return user, Exchanged, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, 0, err
	}
	// The token is not there. A request that lost a race waited for the transaction
	// of the winner and finds its records.
	raced, err := d.raced(ctx, old)
	switch {
	case err != nil:
		return nil, 0, err
	case raced:
		return nil, Raced, nil
	}
	_, err = d.store.RevokeRefreshToken(ctx, record(labelSpent, old))
	switch {
	case err == nil:
		return nil, Reused, nil
	case errors.Is(err, store.ErrNotFound):
		return nil, Ended, nil
	default:
		return nil, 0, err
	}
}

// raced reports whether the token with the given hash was exchanged a moment ago, and
// forgets it: the next request with the token is told that it was reused.
//
// The store says whether a token is there and still valid only by exchanging it. The
// record is therefore exchanged for a spare one nobody holds, which is removed again,
// all in one transaction.
func (d database) raced(ctx context.Context, old []byte) (bool, error) {
	spare := make([]byte, sha256.Size)
	if _, err := rand.Read(spare); err != nil {
		return false, err
	}
	spare = record(labelRaced, spare)
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		if _, _, err := tx.RotateRefreshToken(ctx, record(labelRaced, old), spare, time.Now().Add(spareLifetime)); err != nil {
			return err
		}
		return tx.DeleteRefreshToken(ctx, spare)
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	default:
		return false, err
	}
}

func (d database) Discard(ctx context.Context, hash []byte) error {
	return d.store.DeleteRefreshToken(ctx, hash)
}

func (d database) Logout(ctx context.Context, hash []byte) (*store.User, error) {
	var user *store.User
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if user, err = tx.RevokeRefreshToken(ctx, hash); err != nil {
			return err
		}
		return endSessions(ctx, tx, user.ID, CauseLogout)
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (d database) EndSessions(ctx context.Context, userID, cause string) error {
	return d.store.InTx(ctx, func(tx *store.Tx) error {
		return endSessions(ctx, tx, userID, cause)
	})
}

// endSessions removes the refresh tokens of a user, and the records about them, and
// says so in the history.
func endSessions(ctx context.Context, tx *store.Tx, userID, cause string) error {
	if _, err := tx.DeleteRefreshTokensOfUser(ctx, userID); err != nil {
		return err
	}
	data, err := plugins.MarshalJSON(map[string]string{"cause": cause, "sessions": "all"})
	if err != nil {
		return err
	}
	return tx.AppendEvent(ctx, store.Event{Kind: store.EventAuthLogout, Actor: userID, Data: data})
}
