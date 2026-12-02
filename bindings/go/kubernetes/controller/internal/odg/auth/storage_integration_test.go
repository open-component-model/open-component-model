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
// against a PostgreSQL: a login is finished once, also when two callbacks come at the
// same moment; a refresh token is exchanged once, a request that raced is told so, and
// one that presents a token again later is told that; a logout ends every session of a
// user and of nobody else; and the history says who logged in and out, and why.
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
	loginAt := now.Add(-time.Hour).Truncate(time.Second)
	sessionEnd := loginAt.Add(24 * time.Hour)
	token := func(name string) auth.RefreshToken {
		return auth.RefreshToken{Hash: hashOf(name), LoginAt: loginAt, ExpiresAt: sessionEnd}
	}
	login := func(subject string) store.UserLogin {
		return store.UserLogin{
			Issuer: "https://idp.example.org", Subject: subject, Email: subject + "@example.org", DisplayName: subject,
			Roles: []store.RoleGrant{{Role: "reader", Tenants: []string{"a/.*"}}},
		}
	}
	entered := store.Event{Kind: store.EventAuthLogin, Data: []byte(`{"provider":"corp"}`)}
	exchange := func(t *testing.T, old, successor string, raceUntil time.Time) (*store.User, auth.Exchange) {
		t.Helper()
		user, outcome, err := storage.Exchange(ctx, hashOf(old), token(successor), raceUntil)
		require.NoError(t, err)
		return user, outcome
	}
	soon := now.Add(10 * time.Minute)
	var alice *store.User

	t.Run("a login stores the user, the refresh token and the event together", func(t *testing.T) {
		first := token("first")
		alice, err = storage.Login(ctx, login("alice"), &first, nil, entered)
		require.NoError(t, err)
		assert.Len(t, alice.ID, 36)
		assert.Equal(t, login("alice").Roles, alice.Roles)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid AND login_at = $2`, alice.ID, loginAt),
			"the token says when its session began")
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1 AND data->>'provider' = 'corp'`, alice.ID))
		assert.Zero(t, count(`SELECT count(*) FROM oidc_flows`), "a login of a machine client finishes no login of a browser")

		// The roles are those of the last login.
		again := login("alice")
		again.Roles = []store.RoleGrant{{Role: "writer", Tenants: []string{".*"}}}
		same, err := storage.Login(ctx, again, nil, nil, store.Event{Kind: store.EventAuthLogin})
		require.NoError(t, err)
		assert.Equal(t, alice.ID, same.ID, "a user is who the provider says, under one id")
		assert.Equal(t, again.Roles, same.Roles)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens`), "a login without a refresh token stores none")
		assert.Equal(t, int64(2), count(`SELECT count(*) FROM events WHERE kind = 'auth.login' AND actor = $1`, alice.ID))

		// Nothing is stored of a login whose refresh token cannot be: the one of
		// another user is taken already.
		_, err = storage.Login(ctx, login("bob"), &first, nil, store.Event{Kind: store.EventAuthLogin})
		require.Error(t, err)
		assert.Zero(t, count(`SELECT count(*) FROM users WHERE subject = 'bob'`), "the login is one transaction")
		assert.Equal(t, int64(2), count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
	})

	t.Run("a login of a browser is finished once", func(t *testing.T) {
		before := count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`)
		finished := &auth.FinishedLogin{State: "state-1", Provider: "corp", Until: now.Add(20 * time.Minute)}
		session := token("of-state-1")
		_, err := storage.Login(ctx, login("alice"), &session, finished, entered)
		require.NoError(t, err)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM oidc_flows WHERE state = 'state-1' AND provider = 'corp' AND nonce = '' AND verifier = '' AND redirect = ''`),
			"what is recorded is that the login was finished, and nothing of the login")

		// The same callback again: nothing is stored a second time, for whoever it says.
		for _, subject := range []string{"alice", "mallory"} {
			second := token("of-state-1-again-" + subject)
			_, err = storage.Login(ctx, login(subject), &second, finished, entered)
			require.ErrorIs(t, err, auth.ErrLoginFinished)
		}
		assert.Equal(t, before+1, count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
		assert.Zero(t, count(`SELECT count(*) FROM users WHERE subject = 'mallory'`))
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf("of-state-1-again-alice")))
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM oidc_flows WHERE state = 'state-1'`), "the record is still there after it refused a login")

		// Callbacks with one state at the same moment: one of them is a login.
		contested := &auth.FinishedLogin{State: "state-2", Provider: "corp", Until: now.Add(20 * time.Minute)}
		var wg sync.WaitGroup
		var mu sync.Mutex
		stored, refused := 0, 0
		for i := range 8 {
			wg.Go(func() {
				mine := token("of-state-2-" + string(rune('a'+i)))
				_, err := storage.Login(ctx, login("alice"), &mine, contested, entered)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					stored++
				} else if assert.ErrorIs(t, err, auth.ErrLoginFinished) {
					refused++
				}
			})
		}
		wg.Wait()
		assert.Equal(t, []int{1, 7}, []int{stored, refused})
		assert.Equal(t, before+2, count(`SELECT count(*) FROM events WHERE kind = 'auth.login'`))
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = ANY($1)`, [][]byte{
			hashOf("of-state-2-a"), hashOf("of-state-2-b"), hashOf("of-state-2-c"), hashOf("of-state-2-d"),
			hashOf("of-state-2-e"), hashOf("of-state-2-f"), hashOf("of-state-2-g"), hashOf("of-state-2-h"),
		}))

		// A record that is too old refuses nothing: the service does not accept the
		// callback of that login any more by itself.
		old := &auth.FinishedLogin{State: "state-3", Provider: "corp", Until: now.Add(-5 * time.Minute)}
		for _, name := range []string{"of-state-3", "of-state-3-again"} {
			mine := token(name)
			_, err = storage.Login(ctx, login("alice"), &mine, old, entered)
			require.NoError(t, err)
		}
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM oidc_flows WHERE state = 'state-3'`))
		require.NoError(t, storage.EndSessions(ctx, alice.ID, auth.CauseLogout))
	})

	t.Run("a refresh token is exchanged once", func(t *testing.T) {
		first := token("chain-1")
		_, err := storage.Login(ctx, login("alice"), &first, nil, entered)
		require.NoError(t, err)

		user, outcome := exchange(t, "chain-1", "chain-2", soon)
		require.Equal(t, auth.Exchanged, outcome)
		assert.Equal(t, alice.ID, user.ID)
		assert.Equal(t, "alice", user.Subject)
		assert.Equal(t, "https://idp.example.org", user.Issuer)
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf("chain-1")), "the old token is gone")
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1 AND login_at = $2`, hashOf("chain-2"), loginAt),
			"the successor continues the session of the login")
		assert.Equal(t, int64(3), count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid AND login_at = $2`, alice.ID, loginAt),
			"the successor, and the two records of the exchange")

		// A token nobody ever had, and one of a session that is over, are neither a
		// race nor a reuse.
		none, outcome := exchange(t, "never issued", "x", soon)
		assert.Equal(t, auth.Ended, outcome)
		assert.Nil(t, none)
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf("x")), "an exchange that is refused stores no successor")

		// The request that came at the same time is told so, once.
		logouts := count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`)
		_, outcome = exchange(t, "chain-1", "y", soon)
		assert.Equal(t, auth.Raced, outcome)
		_, outcome = exchange(t, "chain-1", "y", soon)
		assert.Equal(t, auth.Reused, outcome, "a second one is no race")
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf("y")))
		assert.Equal(t, logouts, count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`), "the storage says what a token is; ending sessions is for its caller")

		// Without a moment in which a second request is a race, the first one is a reuse.
		_, outcome = exchange(t, "chain-2", "chain-3", now.Add(-5*time.Minute))
		require.Equal(t, auth.Exchanged, outcome)
		_, outcome = exchange(t, "chain-2", "y", soon)
		assert.Equal(t, auth.Reused, outcome)

		// Requests with one token at the same moment: one gets the successor, one is
		// told it raced, and for the others the token was reused or, once that was
		// said, is of no session any more.
		var wg sync.WaitGroup
		var mu sync.Mutex
		outcomes := map[auth.Exchange]int{}
		var winner string
		for _, successor := range []string{"chain-4a", "chain-4b", "chain-4c", "chain-4d", "chain-4e", "chain-4f"} {
			wg.Go(func() {
				_, outcome, err := storage.Exchange(ctx, hashOf("chain-3"), token(successor), soon)
				mu.Lock()
				defer mu.Unlock()
				if assert.NoError(t, err) {
					outcomes[outcome]++
					if outcome == auth.Exchanged {
						winner = successor
					}
				}
			})
		}
		wg.Wait()
		assert.Equal(t, 1, outcomes[auth.Exchanged], "%v", outcomes)
		assert.Equal(t, 1, outcomes[auth.Raced], "%v", outcomes)
		assert.Equal(t, 1, outcomes[auth.Reused], "%v", outcomes)
		assert.Equal(t, 3, outcomes[auth.Ended], "%v", outcomes)
		require.NotEmpty(t, winner)
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = ANY($1)`, [][]byte{
			hashOf("chain-4a"), hashOf("chain-4b"), hashOf("chain-4c"), hashOf("chain-4d"), hashOf("chain-4e"), hashOf("chain-4f"),
		}))

		// A token whose session has ended by its time is none, and its successor was
		// not stored.
		expired := auth.RefreshToken{Hash: hashOf("expired"), LoginAt: loginAt, ExpiresAt: now.Add(-5 * time.Minute)}
		_, outcome, err = storage.Exchange(ctx, hashOf(winner), expired, soon)
		require.NoError(t, err)
		require.Equal(t, auth.Exchanged, outcome)
		_, outcome = exchange(t, "expired", "after", soon)
		assert.Equal(t, auth.Ended, outcome)

		require.NoError(t, storage.Discard(ctx, hashOf("expired")))
		require.NoError(t, storage.Discard(ctx, hashOf("expired")), "a token that is not there is not there")
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, hashOf("expired")))
	})

	t.Run("ending the sessions of a user ends all of them, and nobody else's", func(t *testing.T) {
		require.NoError(t, storage.EndSessions(ctx, alice.ID, auth.CauseLogout))
		logouts := count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`)
		for _, name := range []string{"laptop-1", "phone-1"} {
			mine := token(name)
			_, err := storage.Login(ctx, login("alice"), &mine, nil, entered)
			require.NoError(t, err)
		}
		other := token("bob-1")
		bob, err := storage.Login(ctx, login("bob"), &other, nil, entered)
		require.NoError(t, err)
		_, outcome := exchange(t, "laptop-1", "laptop-2", soon)
		require.Equal(t, auth.Exchanged, outcome)
		_, outcome = exchange(t, "bob-1", "bob-2", soon)
		require.Equal(t, auth.Exchanged, outcome)

		// A token that is not stored logs nobody out.
		_, err = storage.Logout(ctx, hashOf("laptop-1"))
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = storage.Logout(ctx, hashOf("never issued"))
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, logouts, count(`SELECT count(*) FROM events WHERE kind = 'auth.logout'`), "a logout of nobody is not recorded")

		ended := count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1 AND data->>'cause' = 'logout'`, alice.ID)
		user, err := storage.Logout(ctx, hashOf("phone-1"))
		require.NoError(t, err)
		assert.Equal(t, alice.ID, user.ID)
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid`, alice.ID), "no token and no record of alice is left")
		assert.Equal(t, int64(3), count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid`, bob.ID), "bob keeps his session and its records")
		assert.Equal(t, ended+1, count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1 AND data->>'cause' = 'logout'`, alice.ID),
			"the history says who logged out")

		// What is left of the sessions of alice is neither exchanged nor taken for a
		// token in the wrong hands.
		for _, name := range []string{"laptop-1", "laptop-2", "phone-1"} {
			_, outcome = exchange(t, name, "z", soon)
			assert.Equal(t, auth.Ended, outcome, name)
		}
		_, outcome = exchange(t, "bob-2", "bob-3", soon)
		assert.Equal(t, auth.Exchanged, outcome)

		// A token of bob in the wrong hands ends his sessions, and the history says why.
		_, outcome = exchange(t, "bob-1", "z", soon)
		require.Equal(t, auth.Raced, outcome, "the first request with it could have been his own")
		_, outcome = exchange(t, "bob-1", "z", soon)
		require.Equal(t, auth.Reused, outcome)
		require.NoError(t, storage.EndSessions(ctx, bob.ID, auth.CauseTokenReuse))
		assert.Zero(t, count(`SELECT count(*) FROM refresh_tokens WHERE user_id = $1::uuid`, bob.ID))
		assert.Equal(t, int64(1), count(`SELECT count(*) FROM events WHERE kind = 'auth.logout' AND actor = $1 AND data->>'cause' = 'refresh_token_reuse'`, bob.ID))
		_, outcome = exchange(t, "bob-3", "z", soon)
		assert.Equal(t, auth.Ended, outcome)
	})
}
