package auth_test

import (
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// hashOf returns the hash a refresh token of a test is stored by.
func hashOf(name string) []byte {
	hash := sha256.Sum256([]byte(name))
	return hash[:]
}

// Test_Integration_AuthStorage runs what the authentication keeps in the database
// against a PostgreSQL: a login comes back once and in time, a refresh token is
// exchanged once, also when two requests present it at the same moment, and logins and
// logouts are in the history with who they are about.
func Test_Integration_AuthStorage(t *testing.T) {
	db := storetest.New(t)
	storage, err := auth.NewStorage(db.Store)
	require.NoError(t, err)
	ctx := t.Context()
	count := func(query string, args ...any) int64 {
		t.Helper()
		return storetest.Value[int64](t, db, query, args...)
	}
	// Times are those of the database, with margins of minutes: the clock of the test
	// and the clock of the database differ.
	now := db.Now(t)

	t.Run("a login comes back once, within its time", func(t *testing.T) {
		flow := store.OIDCFlow{
			State: "state-1", Provider: "corp", Nonce: "nonce-1", Verifier: "verifier-1",
			Redirect: "https://odg.example.org/#/x", ExpiresAt: now.Add(10 * time.Minute),
		}
		require.NoError(t, storage.CreateFlow(ctx, flow))
		taken, err := storage.TakeFlow(ctx, "state-1")
		require.NoError(t, err)
		assert.Equal(t, "corp", taken.Provider)
		assert.Equal(t, "nonce-1", taken.Nonce)
		assert.Equal(t, "verifier-1", taken.Verifier)
		assert.Equal(t, "https://odg.example.org/#/x", taken.Redirect)
		_, err = storage.TakeFlow(ctx, "state-1")
		require.ErrorIs(t, err, store.ErrNotFound, "a second time there is nothing to take")
		_, err = storage.TakeFlow(ctx, "state-of-nobody")
		require.ErrorIs(t, err, store.ErrNotFound)

		late := flow
		late.State, late.ExpiresAt = "state-2", now.Add(-5*time.Minute)
		require.NoError(t, storage.CreateFlow(ctx, late))
		_, err = storage.TakeFlow(ctx, "state-2")
		require.ErrorIs(t, err, store.ErrNotFound, "a login that took too long is over")
		assert.Zero(t, count(`SELECT count(*) FROM oidc_flows`), "and is not kept either")

		// Many callbacks with one state: one of them finishes the login.
		contested := flow
		contested.State = "state-3"
		require.NoError(t, storage.CreateFlow(ctx, contested))
		var wg sync.WaitGroup
		var mu sync.Mutex
		taken3, refused := 0, 0
		for range 8 {
			wg.Go(func() {
				_, err := storage.TakeFlow(ctx, "state-3")
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					taken3++
				} else if assert.ErrorIs(t, err, store.ErrNotFound) {
					refused++
				}
			})
		}
		wg.Wait()
		assert.Equal(t, []int{1, 7}, []int{taken3, refused})
	})

	login := store.UserLogin{
		Issuer: "https://idp.example.org", Subject: "alice", Email: "alice@example.org", DisplayName: "Alice",
		Roles: []store.RoleGrant{{Role: "reader", Tenants: []string{"a/.*"}}},
	}
	var alice *store.User

	t.Run("a login stores the user, the refresh token and the event together", func(t *testing.T) {
		refresh := &auth.RefreshToken{Hash: hashOf("first"), ExpiresAt: now.Add(time.Hour)}
		alice, err = storage.Login(ctx, login, refresh, store.Event{Kind: store.EventAuthLogin, Data: []byte(`{"provider":"corp"}`)})
		require.NoError(t, err)
		assert.Len(t, alice.ID, 36)
		assert.Equal(t, login.Roles, alice.Roles)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid`, alice.ID))
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1 AND data->>'provider' = 'corp'`, alice.ID))

		// The roles are those of the last login.
		again := login
		again.Roles = []store.RoleGrant{{Role: "writer", Tenants: []string{".*"}}}
		same, err := storage.Login(ctx, again, nil, store.Event{Kind: store.EventAuthLogin})
		require.NoError(t, err)
		assert.Equal(t, alice.ID, same.ID, "a user is who the provider says, under one id")
		assert.Equal(t, again.Roles, same.Roles)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens`), "a login without a refresh token stores none")
		assert.Equal(t, int64(2), count(`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1`, alice.ID))

		// Nothing is stored of a login whose refresh token cannot be: the one of
		// another user is taken already.
		other := login
		other.Subject = "bob"
		_, err = storage.Login(ctx, other, refresh, store.Event{Kind: store.EventAuthLogin})
		require.Error(t, err)
		assert.Zero(t, count(`SELECT count(*) FROM users WHERE subject = 'bob'`), "the login is one transaction")
		assert.Equal(t, int64(2), count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
	})

	t.Run("a refresh token is exchanged once", func(t *testing.T) {
		user, err := storage.Rotate(ctx, hashOf("first"), auth.RefreshToken{Hash: hashOf("second"), ExpiresAt: now.Add(time.Hour)})
		require.NoError(t, err)
		assert.Equal(t, alice.ID, user.ID)
		assert.Equal(t, "alice", user.Subject)
		assert.Equal(t, "https://idp.example.org", user.Issuer)

		_, err = storage.Rotate(ctx, hashOf("first"), auth.RefreshToken{Hash: hashOf("replayed"), ExpiresAt: now.Add(time.Hour)})
		require.ErrorIs(t, err, store.ErrNotFound, "the token that was used is worth nothing")
		_, err = storage.Rotate(ctx, hashOf("never issued"), auth.RefreshToken{Hash: hashOf("x"), ExpiresAt: now.Add(time.Hour)})
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens`), "a refused exchange stores no successor")

		// Two requests present the same token at the same moment: one gets a successor.
		var wg sync.WaitGroup
		var mu sync.Mutex
		var winners []string
		for _, successor := range []string{"third-a", "third-b", "third-c", "third-d"} {
			wg.Go(func() {
				_, err := storage.Rotate(ctx, hashOf("second"), auth.RefreshToken{Hash: hashOf(successor), ExpiresAt: now.Add(time.Hour)})
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					winners = append(winners, successor)
				} else {
					assert.ErrorIs(t, err, store.ErrNotFound)
				}
			})
		}
		wg.Wait()
		require.Len(t, winners, 1)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens`))
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf(winners[0])))

		// A token that has expired is none.
		expired, err := storage.Rotate(ctx, hashOf(winners[0]), auth.RefreshToken{Hash: hashOf("expired"), ExpiresAt: now.Add(-5 * time.Minute)})
		require.NoError(t, err)
		assert.Equal(t, alice.ID, expired.ID)
		_, err = storage.Rotate(ctx, hashOf("expired"), auth.RefreshToken{Hash: hashOf("after"), ExpiresAt: now.Add(time.Hour)})
		require.ErrorIs(t, err, store.ErrNotFound)

		require.NoError(t, storage.Discard(ctx, hashOf("expired")))
		require.NoError(t, storage.Discard(ctx, hashOf("expired")), "a token that is not there is not there")
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens`))
	})

	t.Run("a logout removes the token and says who logged out", func(t *testing.T) {
		_, err := storage.Login(ctx, login, &auth.RefreshToken{Hash: hashOf("session"), ExpiresAt: now.Add(time.Hour)}, store.Event{Kind: store.EventAuthLogin})
		require.NoError(t, err)

		user, err := storage.Logout(ctx, hashOf("session"), hashOf("spare"), store.Event{Kind: store.EventAuthLogout})
		require.NoError(t, err)
		assert.Equal(t, alice.ID, user.ID)
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens`), "neither the token nor the spare is left")
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1`, alice.ID))

		_, err = storage.Logout(ctx, hashOf("session"), hashOf("spare-2"), store.Event{Kind: store.EventAuthLogout})
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = storage.Rotate(ctx, hashOf("spare"), auth.RefreshToken{Hash: hashOf("y"), ExpiresAt: now.Add(time.Hour)})
		require.ErrorIs(t, err, store.ErrNotFound, "the spare was never worth anything")
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`), "a logout of nobody is not recorded")
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens`))
	})
}
