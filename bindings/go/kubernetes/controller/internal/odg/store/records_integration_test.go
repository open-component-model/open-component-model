package store_test

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

func Test_Integration_Settings(t *testing.T) {
	t.Parallel()

	t.Run("values", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		_, ok, err := db.Store.GetSetting(ctx, store.SettingActiveTriagePolicy)
		require.NoError(t, err)
		assert.False(t, ok)

		require.NoError(t, db.Store.PutSetting(ctx, store.SettingActiveTriagePolicy, jsontext.Value(`{"hash":"abc"}`)))
		require.NoError(t, db.Store.PutSetting(ctx, store.SettingActiveTriagePolicy, jsontext.Value(`{"hash":"def"}`)))
		value, ok, err := db.Store.GetSetting(ctx, store.SettingActiveTriagePolicy)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.JSONEq(t, `{"hash":"def"}`, string(value))
	})

	t.Run("the database time of a scanner only moves forward, for one caller", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		state, err := db.Store.GetScannerState(ctx, trivy)
		require.NoError(t, err)
		assert.Equal(t, store.ScannerState{}, state)

		t0 := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
		news, err := db.Store.AdvanceScannerDB(ctx, trivy, t0)
		require.NoError(t, err)
		assert.True(t, news, "the first time seen is news")
		for _, same := range []time.Time{t0, t0.Add(-time.Hour), t0.In(time.FixedZone("CET", 3600))} {
			news, err = db.Store.AdvanceScannerDB(ctx, trivy, same)
			require.NoError(t, err)
			assert.False(t, news, "%s is not newer", same)
		}
		news, err = db.Store.AdvanceScannerDB(ctx, grype, t0)
		require.NoError(t, err)
		assert.True(t, news, "every scanner has a record of its own")

		// Several processes notice the refresh at once: one of them starts the wave.
		t1 := t0.Add(6 * time.Hour)
		var winners atomic.Int64
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				news, err := db.Store.AdvanceScannerDB(ctx, trivy, t1)
				if err != nil {
					t.Errorf("advance: %v", err)
				}
				if news {
					winners.Add(1)
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, 1, winners.Load())
		state, err = db.Store.GetScannerState(ctx, trivy)
		require.NoError(t, err)
		require.NotNil(t, state.DBUpdatedAt)
		assert.True(t, t1.Equal(*state.DBUpdatedAt))
		assert.Equal(t, time.UTC, state.DBUpdatedAt.Location())
	})

	t.Run("the change-feed cursor moves by compare-and-set", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		const blackduck = "blackduck"

		moved, err := db.Store.SetScannerCursor(ctx, blackduck, "c0", "c1")
		require.NoError(t, err)
		assert.False(t, moved, "there is no cursor c0 to move from")
		moved, err = db.Store.SetScannerCursor(ctx, blackduck, "", "c1")
		require.NoError(t, err)
		assert.True(t, moved)
		moved, err = db.Store.SetScannerCursor(ctx, blackduck, "", "c2")
		require.NoError(t, err)
		assert.False(t, moved, "someone set it first")

		// Two schedulers polled from c1; one of them moves the cursor.
		var winners atomic.Int64
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() {
				moved, err := db.Store.SetScannerCursor(ctx, blackduck, "c1", fmt.Sprintf("c2-%d", i))
				if err != nil {
					t.Errorf("cursor: %v", err)
				}
				if moved {
					winners.Add(1)
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, 1, winners.Load())
		state, err := db.Store.GetScannerState(ctx, blackduck)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(state.Cursor, "c2-"))

		// The cursor and the database time live in one record without disturbing each other.
		news, err := db.Store.AdvanceScannerDB(ctx, blackduck, time.Now())
		require.NoError(t, err)
		assert.True(t, news)
		after, err := db.Store.GetScannerState(ctx, blackduck)
		require.NoError(t, err)
		assert.Equal(t, state.Cursor, after.Cursor)
		assert.NotNil(t, after.DBUpdatedAt)

		// A scanner whose record has a database time but no cursor yet.
		_, err = db.Store.AdvanceScannerDB(ctx, trivy, time.Now())
		require.NoError(t, err)
		moved, err = db.Store.SetScannerCursor(ctx, trivy, "", "first")
		require.NoError(t, err)
		assert.True(t, moved)
	})

	t.Run("every call for the cursor records when the feed was read", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		const feed = "blackduck"

		state := func() store.ScannerState {
			s, err := db.Store.GetScannerState(ctx, feed)
			require.NoError(t, err)
			return s
		}
		// readAt says that the feed was last read at the time of the database plus offset.
		readAt := func(offset string) time.Time {
			db.Exec(t, `UPDATE settings SET value = value || jsonb_build_object('cursor_checked_at', now() + $2::interval) WHERE key = $1`,
				"scanner/"+feed, offset)
			at := state().CursorCheckedAt
			require.NotNil(t, at)
			return *at
		}
		const margin = 30 * time.Minute

		assert.Nil(t, state().CursorCheckedAt, "never read")
		_, err := db.Store.AdvanceScannerDB(ctx, feed, time.Now())
		require.NoError(t, err)
		assert.Nil(t, state().CursorCheckedAt, "a database time is no read of the feed")

		moved, err := db.Store.SetScannerCursor(ctx, feed, "", "c1")
		require.NoError(t, err)
		assert.True(t, moved)
		first := state()
		require.NotNil(t, first.CursorCheckedAt)
		assert.Equal(t, time.UTC, first.CursorCheckedAt.Location())
		assert.NotNil(t, first.DBUpdatedAt, "the database time stays")

		// The feed had nothing new: the cursor stays where it is, the read is recorded.
		before := readAt("-1 hour")
		moved, err = db.Store.SetScannerCursor(ctx, feed, "c1", "c1")
		require.NoError(t, err)
		assert.True(t, moved)
		assert.Equal(t, "c1", state().Cursor)
		assert.Greater(t, state().CursorCheckedAt.Sub(before), margin)

		// Another process moved the cursor first: this one read the feed all the same.
		before = readAt("-1 hour")
		moved, err = db.Store.SetScannerCursor(ctx, feed, "c0", "c2")
		require.NoError(t, err)
		assert.False(t, moved)
		assert.Equal(t, "c1", state().Cursor)
		assert.Greater(t, state().CursorCheckedAt.Sub(before), margin)

		// The time never goes back, whatever the clocks do.
		ahead := readAt("1 hour")
		moved, err = db.Store.SetScannerCursor(ctx, feed, "c1", "c2")
		require.NoError(t, err)
		assert.True(t, moved)
		assert.Equal(t, store.ScannerState{DBUpdatedAt: first.DBUpdatedAt, Cursor: "c2", CursorCheckedAt: &ahead}, state())

		// A scanner without a record: a call that names a cursor that is not there moves
		// nothing and records the read.
		moved, err = db.Store.SetScannerCursor(ctx, "other", "c0", "c1")
		require.NoError(t, err)
		assert.False(t, moved)
		other, err := db.Store.GetScannerState(ctx, "other")
		require.NoError(t, err)
		assert.Empty(t, other.Cursor)
		assert.NotNil(t, other.CursorCheckedAt)
		assert.Nil(t, other.DBUpdatedAt)
	})
}

func Test_Integration_TakeToken(t *testing.T) {
	t.Parallel()

	// drain takes tokens until one is denied and returns how many it got.
	drain := func(t *testing.T, db *storetest.DB, key string, perSecond, burst float64) int {
		t.Helper()
		taken := 0
		for range 1000 {
			ok, err := db.Store.TakeToken(t.Context(), key, perSecond, burst)
			require.NoError(t, err)
			if !ok {
				return taken
			}
			taken++
		}
		t.Fatal("the bucket never ran empty")
		return 0
	}
	// tokens is what the bucket holds at the time of its last update.
	tokens := func(t *testing.T, db *storetest.DB, key string) float64 {
		t.Helper()
		return storetest.Value[float64](t, db, `SELECT tokens FROM rate_limits WHERE key = $1`, key)
	}

	t.Run("a bucket starts full and holds the burst", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		// At 0.001 tokens per second nothing is refilled while the test runs. The half
		// token on top is the margin for a clock that steps back, which costs the bucket
		// what it would have gained in that time.
		assert.Equal(t, 20, drain(t, db, "registry/ghcr.io", 0.001, 20.5))
		assert.Equal(t, 5, drain(t, db, "registry/docker.io", 0.001, 5.5), "every key is a bucket of its own")
	})

	t.Run("a fractional burst is not rounded", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		ok, err := db.Store.TakeToken(ctx, "k", 0.001, 2.5)
		require.NoError(t, err)
		require.True(t, ok)
		assert.InDelta(t, 1.5, tokens(t, db, "k"), 0.01, "2.5 minus the one taken")
		ok, err = db.Store.TakeToken(ctx, "k", 0.001, 2.5)
		require.NoError(t, err)
		require.True(t, ok)
		assert.InDelta(t, 0.5, tokens(t, db, "k"), 0.01)
		ok, err = db.Store.TakeToken(ctx, "k", 0.001, 2.5)
		require.NoError(t, err)
		assert.False(t, ok, "half a token is not a token")
		assert.InDelta(t, 0.5, tokens(t, db, "k"), 0.01, "a denied take leaves the bucket alone")
	})

	t.Run("tokens come back at the rate, up to the burst", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		require.Equal(t, 4, drain(t, db, "k", 0.001, 4.5))

		// Ten seconds pass at two tokens per second: 20 would be gained, the burst caps at 4.
		db.Exec(t, `UPDATE rate_limits SET updated_at = now() - interval '10 seconds' WHERE key = 'k'`)
		ok, err := db.Store.TakeToken(ctx, "k", 2, 4)
		require.NoError(t, err)
		require.True(t, ok)
		assert.InDelta(t, 3, tokens(t, db, "k"), 0.05)

		// From empty, 150 seconds at a token per hundred seconds give one and a half.
		db.Exec(t, `UPDATE rate_limits SET tokens = 0, updated_at = now() - interval '150 seconds' WHERE key = 'k'`)
		ok, err = db.Store.TakeToken(ctx, "k", 0.01, 4)
		require.NoError(t, err)
		require.True(t, ok)
		assert.InDelta(t, 0.5, tokens(t, db, "k"), 0.1)
		ok, err = db.Store.TakeToken(ctx, "k", 0.01, 4)
		require.NoError(t, err)
		assert.False(t, ok)

		// Another fractional rate: 0.005 per second for 300 seconds from empty is 1.5.
		db.Exec(t, `UPDATE rate_limits SET tokens = 0, updated_at = now() - interval '300 seconds' WHERE key = 'k'`)
		ok, err = db.Store.TakeToken(ctx, "k", 0.005, 4)
		require.NoError(t, err)
		require.True(t, ok)
		assert.InDelta(t, 0.5, tokens(t, db, "k"), 0.1)
	})

	t.Run("processes share a bucket without overdrawing it", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		var granted atomic.Int64
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				for range 10 {
					ok, err := db.Store.TakeToken(t.Context(), "shared", 0.001, 30.5)
					if err != nil {
						t.Errorf("take: %v", err)
						return
					}
					if ok {
						granted.Add(1)
					}
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, 30, granted.Load())
	})

	t.Run("a rate or burst that grants nothing is refused", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		_, err := db.Store.TakeToken(t.Context(), "k", 0, 5)
		require.Error(t, err)
		_, err = db.Store.TakeToken(t.Context(), "k", 5, 0.5)
		require.Error(t, err)
	})
}

func Test_Integration_Events(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	require.NoError(t, db.Store.EnsurePartitions(ctx))

	one, two, seven := int64(1), int64(2), int64(7)
	const rescoring = "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11"
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	events := []store.Event{
		{Kind: store.EventFindingOpened, Actor: "scanner/trivy", ArtifactID: &one, FindingID: &seven, ScanID: &two, At: base},
		{
			Kind: store.EventAssessmentChanged, Actor: store.ActorSystem, Tenant: "team-a", ResourceID: &one, FindingID: &seven,
			Data: jsontext.Value(`{"effective_severity":"CRITICAL","cause":"scan"}`), At: base.Add(time.Minute),
		},
		{Kind: store.EventRescoringCreated, Actor: "user-1", Tenant: "team-a", RescoringID: rescoring, At: base.Add(2 * time.Minute)},
		{
			Kind: store.EventAssessmentChanged, Actor: "user-1", Tenant: "team-a", ResourceID: &one, FindingID: &seven, RescoringID: rescoring,
			Data: jsontext.Value(`{"effective_severity":"NONE","cause":"rescoring"}`), At: base.Add(3 * time.Minute),
		},
		{Kind: store.EventScanPolicyPut, Actor: "user-2", Tenant: "team-b", PolicyID: "team-b.app", At: base.Add(4 * time.Minute)},
		{Kind: store.EventAssessmentChanged, Actor: store.ActorSystem, Tenant: "team-b", ResourceID: &two, FindingID: &seven, At: base.Add(5 * time.Minute)},
	}
	require.NoError(t, db.Store.AppendEvents(ctx, events))
	require.NoError(t, db.Store.AppendEvents(ctx, nil))
	require.Error(t, db.Store.AppendEvent(ctx, store.Event{Actor: "nobody"}), "an event needs a kind")

	kinds := func(got []store.Event) []string {
		out := make([]string, len(got))
		for i, e := range got {
			out[i] = e.Kind + "/" + e.Tenant
		}
		return out
	}
	list := func(t *testing.T, f store.EventFilter) []store.Event {
		t.Helper()
		got, next, err := db.Store.ListEvents(ctx, f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return got
	}
	all := store.AllTenants()

	t.Run("newest first, with everything that was appended", func(t *testing.T) {
		got := list(t, store.EventFilter{Visible: all})
		require.Len(t, got, 6)
		for i := 1; i < len(got); i++ {
			assert.False(t, got[i].At.After(got[i-1].At))
		}
		rescored := got[2]
		assert.Equal(t, store.EventAssessmentChanged, rescored.Kind)
		assert.Equal(t, "user-1", rescored.Actor)
		assert.Equal(t, "team-a", rescored.Tenant)
		assert.Equal(t, &one, rescored.ResourceID)
		assert.Equal(t, &seven, rescored.FindingID)
		assert.Nil(t, rescored.ArtifactID)
		assert.Equal(t, rescoring, rescored.RescoringID)
		assert.Empty(t, rescored.PolicyID)
		assert.JSONEq(t, `{"effective_severity":"NONE","cause":"rescoring"}`, string(rescored.Data))
		assert.True(t, base.Add(3*time.Minute).Equal(rescored.At))
		assert.Positive(t, rescored.ID)

		opened := got[5]
		assert.Equal(t, &one, opened.ArtifactID)
		assert.Equal(t, &two, opened.ScanID)
		assert.JSONEq(t, `{}`, string(opened.Data), "no data is an empty object")
	})

	t.Run("an event without a time happened now", func(t *testing.T) {
		require.NoError(t, db.Store.AppendEvent(ctx, store.Event{Kind: store.EventAuthLogin, Actor: "user-9", Tenant: "nowhere"}))
		got := list(t, store.EventFilter{Visible: store.OnlyTenants("nowhere")})
		require.Len(t, got, 1)
		assert.WithinDuration(t, db.Now(t), got[0].At, time.Minute)
	})

	t.Run("filters", func(t *testing.T) {
		assert.Len(t, list(t, store.EventFilter{Visible: all, Kinds: []string{store.EventAssessmentChanged}}), 3)
		assert.Len(t, list(t, store.EventFilter{Visible: all, Kinds: []string{store.EventFindingOpened, store.EventScanPolicyPut}}), 2)
		assert.Len(t, list(t, store.EventFilter{Visible: all, ResourceIDs: []int64{1}}), 2, "the history of the assessments of a resource")
		assert.Len(t, list(t, store.EventFilter{Visible: all, ResourceIDs: []int64{1, 2}, FindingID: 7}), 3)
		assert.Equal(t, []string{"scan_policy.put/team-b"}, kinds(list(t, store.EventFilter{Visible: all, PolicyID: "team-b.app"})))
		// From is inclusive, To exclusive.
		window := list(t, store.EventFilter{Visible: all, From: base.Add(time.Minute), To: base.Add(3 * time.Minute)})
		assert.Equal(t, []string{"rescoring.created/team-a", "assessment.changed/team-a"}, kinds(window))
	})

	t.Run("an event that names no artifact alone is seen with the tenant it carries", func(t *testing.T) {
		// The resources and the artifact the events name do not exist here, so the events
		// about resources keep the tenant they were given, which is what they are seen
		// with; the one about an artifact has no usage and nobody but a reader of
		// everything sees it (Test_Integration_EventVisibility has the rules).
		assert.Equal(t, []string{"assessment.changed/team-a", "rescoring.created/team-a", "assessment.changed/team-a"},
			kinds(list(t, store.EventFilter{Visible: store.OnlyTenants("team-a")})))
		assert.Equal(t, []string{"assessment.changed/team-b", "scan_policy.put/team-b"}, kinds(list(t, store.EventFilter{Visible: store.OnlyTenants("team-b")})))
		assert.Empty(t, list(t, store.EventFilter{Visible: store.OnlyTenants("")}))
		assert.Empty(t, list(t, store.EventFilter{}))
	})

	t.Run("pages", func(t *testing.T) {
		var got []store.Event
		page := store.Page{Size: 2}
		for {
			events, next, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: all, To: base.Add(time.Hour / 2)}, page)
			require.NoError(t, err)
			got = append(got, events...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Equal(t, kinds(list(t, store.EventFilter{Visible: all, To: base.Add(time.Hour / 2)})), kinds(got))
		assert.Len(t, got, 6)
	})

	t.Run("events of one instant are paged without loss", func(t *testing.T) {
		at := base.Add(-time.Hour)
		same := make([]store.Event, 5)
		for i := range same {
			same[i] = store.Event{Kind: store.EventMetadataPut, Tenant: "burst", At: at}
		}
		require.NoError(t, db.Store.AppendEvents(ctx, same))
		seen := make(map[int64]bool)
		page := store.Page{Size: 2}
		for {
			events, next, err := db.Store.ListEvents(ctx, store.EventFilter{Visible: store.OnlyTenants("burst")}, page)
			require.NoError(t, err)
			for _, e := range events {
				assert.False(t, seen[e.ID], "event %d twice", e.ID)
				seen[e.ID] = true
			}
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Len(t, seen, 5)
	})

	t.Run("events are part of the transaction of what they record", func(t *testing.T) {
		errAbort := fmt.Errorf("abort")
		err := db.Store.InTx(ctx, func(tx *store.Tx) error {
			require.NoError(t, tx.AppendEvent(ctx, store.Event{Kind: store.EventScanTaskDeleted, Tenant: "rolled-back"}))
			return errAbort
		})
		require.ErrorIs(t, err, errAbort)
		assert.Empty(t, list(t, store.EventFilter{Visible: store.OnlyTenants("rolled-back")}))
	})
}

func Test_Integration_UsersAndLogin(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	login := store.UserLogin{
		Issuer: "https://idp.example.org", Subject: "alice", Email: "alice@example.org", DisplayName: "Alice",
		Roles: []store.RoleGrant{{Role: "reader", Tenants: []string{".*"}}, {Role: "writer", Tenants: []string{"prod/team-a"}}},
	}
	created, err := db.Store.UpsertUser(ctx, login)
	require.NoError(t, err)
	assert.Len(t, created.ID, 36)
	assert.Equal(t, login.Roles, created.Roles)
	assert.Equal(t, "alice@example.org", created.Email)
	require.NotNil(t, created.LastLoginAt)

	t.Run("a later login updates the user and recomputes the roles", func(t *testing.T) {
		db.Exec(t, `UPDATE users SET last_login_at = now() - interval '1 day' WHERE id = $1::uuid`, created.ID)
		again := login
		again.Email, again.DisplayName, again.Roles = "", "Alice A.", nil
		updated, err := db.Store.UpsertUser(ctx, again)
		require.NoError(t, err)
		assert.Equal(t, created.ID, updated.ID)
		assert.Equal(t, created.CreatedAt, updated.CreatedAt)
		assert.Empty(t, updated.Email)
		assert.Equal(t, "Alice A.", updated.DisplayName)
		assert.Empty(t, updated.Roles, "roles are those of the last login")
		assert.WithinDuration(t, db.Now(t), *updated.LastLoginAt, time.Minute)

		read, err := db.Store.GetUser(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, updated, read)

		other, err := db.Store.UpsertUser(ctx, store.UserLogin{Issuer: "https://other.example.org", Subject: "alice"})
		require.NoError(t, err)
		assert.NotEqual(t, created.ID, other.ID, "the same subject of another issuer is another user")
	})

	t.Run("unknown and malformed ids", func(t *testing.T) {
		_, err := db.Store.GetUser(ctx, "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11")
		require.ErrorIs(t, err, store.ErrNotFound)
		// A malformed id must not fail a statement: inside a transaction that would end it.
		err = db.Store.InTx(ctx, func(tx *store.Tx) error {
			for _, bad := range []string{"", "alice", "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0cZZ", "0b0e7f3c1c4a4a539d539b6d4a2f0c11"} {
				_, err := tx.GetUser(ctx, bad)
				require.ErrorIs(t, err, store.ErrNotFound, bad)
				require.ErrorIs(t, tx.CreateRefreshToken(ctx, []byte("h"), bad, time.Time{}, time.Now().Add(time.Hour)), store.ErrNotFound, bad)
			}
			_, err := tx.GetUser(ctx, created.ID)
			return err
		})
		require.NoError(t, err)
		_, err = db.Store.UpsertUser(ctx, store.UserLogin{Subject: "no-issuer"})
		require.Error(t, err)
	})

	t.Run("a login flow is taken once, and not after it expired", func(t *testing.T) {
		flow := store.OIDCFlow{
			State: "state-1", Provider: "corp", Nonce: "n-1", Verifier: "v-1", Redirect: "https://odg.example.org/#/",
			ExpiresAt: db.Now(t).Add(10 * time.Minute).Truncate(time.Microsecond),
		}
		require.NoError(t, db.Store.CreateOIDCFlow(ctx, flow))
		taken, err := db.Store.TakeOIDCFlow(ctx, "state-1")
		require.NoError(t, err)
		assert.Equal(t, flow, *taken)
		_, err = db.Store.TakeOIDCFlow(ctx, "state-1")
		require.ErrorIs(t, err, store.ErrNotFound, "a flow cannot be replayed")
		_, err = db.Store.TakeOIDCFlow(ctx, "never-issued")
		require.ErrorIs(t, err, store.ErrNotFound)

		expired := flow
		expired.State, expired.ExpiresAt = "state-2", db.Now(t).Add(-10*time.Minute)
		require.NoError(t, db.Store.CreateOIDCFlow(ctx, expired))
		_, err = db.Store.TakeOIDCFlow(ctx, "state-2")
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM oidc_flows`), "an expired flow is used up as well")
	})

	t.Run("a refresh token is rotated on use", func(t *testing.T) {
		in90Days := db.Now(t).Add(90 * 24 * time.Hour)
		// The login was nine days ago: every token of the chain says so.
		loggedIn := db.Now(t).Add(-9 * 24 * time.Hour).Truncate(time.Microsecond)
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("hash-1"), created.ID, loggedIn, in90Days))

		user, loginAt, err := db.Store.RotateRefreshToken(ctx, []byte("hash-1"), []byte("hash-2"), in90Days)
		require.NoError(t, err)
		assert.Equal(t, created.ID, user.ID)
		assert.Equal(t, "alice", user.Subject)
		assert.True(t, loggedIn.Equal(loginAt), "the login the chain started with: %s, not %s", loggedIn, loginAt)

		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("hash-1"), []byte("hash-3"), in90Days)
		require.ErrorIs(t, err, store.ErrNotFound, "a used token is gone")
		assert.Zero(t, storetest.Value[int64](t, db, `SELECT count(*) FROM refresh_tokens WHERE token_hash = $1`, []byte("hash-3")),
			"and nothing was issued for it")

		// An expired token is refused and stays for the sweep.
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("old"), created.ID, time.Time{}, db.Now(t).Add(-10*time.Minute)))
		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("old"), []byte("new"), in90Days)
		require.ErrorIs(t, err, store.ErrNotFound)

		// Two requests with the same token: one wins, and its successor keeps the login time.
		var winners atomic.Int64
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				_, _, err := db.Store.RotateRefreshToken(ctx, []byte("hash-2"), fmt.Appendf(nil, "next-%d", i), in90Days)
				if err == nil {
					winners.Add(1)
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, 1, winners.Load())
		assert.True(t, loggedIn.Equal(storetest.Value[time.Time](t, db,
			`SELECT login_at FROM refresh_tokens WHERE convert_from(token_hash, 'UTF8') LIKE 'next-%'`)), "a rotation copies the login time")

		// Logout.
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("session"), created.ID, time.Time{}, in90Days))
		require.NoError(t, db.Store.DeleteRefreshToken(ctx, []byte("session")))
		require.NoError(t, db.Store.DeleteRefreshToken(ctx, []byte("session")), "logging out twice is fine")
		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("session"), []byte("x"), in90Days)
		require.ErrorIs(t, err, store.ErrNotFound)

		require.ErrorIs(t, db.Store.CreateRefreshToken(ctx, []byte("orphan"), "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11", time.Time{}, in90Days), store.ErrNotFound)
	})

	t.Run("a token without a login time is of a login that happens now", func(t *testing.T) {
		before := db.Now(t).Add(-time.Minute)
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("fresh"), created.ID, time.Time{}, db.Now(t).Add(time.Hour)))
		_, loginAt, err := db.Store.RotateRefreshToken(ctx, []byte("fresh"), []byte("fresh-2"), db.Now(t).Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, loginAt.After(before) && loginAt.Before(db.Now(t).Add(time.Minute)), "login at %s", loginAt)
		assert.Equal(t, time.UTC, loginAt.Location())
	})

	t.Run("a refresh token is revoked, and says whose it was", func(t *testing.T) {
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("to-revoke"), created.ID, time.Time{}, db.Now(t).Add(time.Hour)))
		user, err := db.Store.RevokeRefreshToken(ctx, []byte("to-revoke"))
		require.NoError(t, err)
		assert.Equal(t, created.ID, user.ID)
		assert.Equal(t, "alice", user.Subject)
		_, err = db.Store.RevokeRefreshToken(ctx, []byte("to-revoke"))
		require.ErrorIs(t, err, store.ErrNotFound, "it is gone")
		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("to-revoke"), []byte("after"), db.Now(t).Add(time.Hour))
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = db.Store.RevokeRefreshToken(ctx, []byte("never issued"))
		require.ErrorIs(t, err, store.ErrNotFound)

		// A token that has expired still names its user, and goes.
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("stale"), created.ID, time.Time{}, db.Now(t).Add(-10*time.Minute)))
		user, err = db.Store.RevokeRefreshToken(ctx, []byte("stale"))
		require.NoError(t, err)
		assert.Equal(t, created.ID, user.ID)

		// In a transaction a token that does not exist leaves the transaction usable.
		require.NoError(t, db.Store.InTx(ctx, func(tx *store.Tx) error {
			if _, err := tx.RevokeRefreshToken(ctx, []byte("never issued")); !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("got %w", err)
			}
			return tx.AppendEvent(ctx, store.Event{Kind: store.EventAuthLogout, Actor: created.ID})
		}))
	})

	t.Run("every session of a user is ended at once", func(t *testing.T) {
		other, err := db.Store.UpsertUser(ctx, store.UserLogin{Issuer: "https://idp.example.org", Subject: "bob"})
		require.NoError(t, err)
		db.Exec(t, `DELETE FROM refresh_tokens`)
		in1Hour := db.Now(t).Add(time.Hour)
		for _, name := range []string{"laptop", "phone", "expired"} {
			expires := in1Hour
			if name == "expired" {
				expires = db.Now(t).Add(-time.Hour)
			}
			require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte(name), created.ID, time.Time{}, expires))
		}
		require.NoError(t, db.Store.CreateRefreshToken(ctx, []byte("bob"), other.ID, time.Time{}, in1Hour))

		ended, err := db.Store.DeleteRefreshTokensOfUser(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, 3, ended, "expired ones included")
		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("laptop"), []byte("laptop-2"), in1Hour)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, _, err = db.Store.RotateRefreshToken(ctx, []byte("bob"), []byte("bob-2"), in1Hour)
		require.NoError(t, err, "the sessions of others stay")

		ended, err = db.Store.DeleteRefreshTokensOfUser(ctx, created.ID)
		require.NoError(t, err)
		assert.Zero(t, ended)
		for _, nobody := range []string{"", "not-a-uuid", "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11"} {
			ended, err = db.Store.DeleteRefreshTokensOfUser(ctx, nobody)
			require.NoError(t, err, nobody)
			assert.Zero(t, ended, nobody)
		}
	})
}

func Test_Integration_LegacyMetadata(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	id := func(n int) string { return fmt.Sprintf("%064x", n) }
	entry := func(n int, typ, component, artefact, version string) store.LegacyMetadata {
		return store.LegacyMetadata{
			ID: id(n), Type: typ, Datasource: "delivery-dashboard",
			ComponentName: component, ArtefactKind: "resource", ArtefactName: artefact, ArtefactVersion: version, ArtefactType: "ociImage",
			Artefact: jsontext.Value(`{"component_name":"` + component + `"}`),
			Meta:     jsontext.Value(`{"type":"` + typ + `"}`),
			Data:     jsontext.Value(`{"n":` + fmt.Sprint(n) + `}`),
		}
	}
	entries := []store.LegacyMetadata{
		entry(1, "meta/responsibles", "example.org/app", "image", "1.0.0"),
		entry(2, "meta/responsibles", "example.org/app", "image", "1.1.0"),
		entry(3, "meta/responsibles", "example.org/app", "base", "1.0.0"),
		entry(4, "structure_info", "example.org/lib", "lib", "2.0.0"),
		{ID: id(5), Type: "meta/responsibles", Datasource: "other", ReferencedType: "finding/vulnerability", ExtraIdentityKey: "architecture:arm64"},
	}
	require.NoError(t, db.Store.PutLegacyMetadata(ctx, entries))
	require.NoError(t, db.Store.PutLegacyMetadata(ctx, nil))

	ids := func(got []store.LegacyMetadata) []string {
		out := make([]string, len(got))
		for i, m := range got {
			out[i] = strings.TrimLeft(m.ID, "0")
		}
		return out
	}
	list := func(t *testing.T, f store.LegacyMetadataFilter) []store.LegacyMetadata {
		t.Helper()
		got, next, err := db.Store.ListLegacyMetadata(ctx, f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return got
	}

	t.Run("stored as sent", func(t *testing.T) {
		got, err := db.Store.GetLegacyMetadata(ctx, id(1))
		require.NoError(t, err)
		assert.Equal(t, id(1), got.ID)
		assert.Equal(t, "meta/responsibles", got.Type)
		assert.Equal(t, "example.org/app", got.ComponentName)
		assert.Empty(t, got.ComponentVersion)
		assert.Equal(t, "1.0.0", got.ArtefactVersion)
		assert.JSONEq(t, `{"n":1}`, string(got.Data))
		assert.JSONEq(t, `{"type":"meta/responsibles"}`, string(got.Meta))
		assert.Nil(t, got.DeletedAt)

		bare, err := db.Store.GetLegacyMetadata(ctx, id(5))
		require.NoError(t, err)
		assert.Empty(t, bare.ComponentName)
		assert.JSONEq(t, `{}`, string(bare.Artefact))
		assert.Equal(t, "finding/vulnerability", bare.ReferencedType)

		_, err = db.Store.GetLegacyMetadata(ctx, id(99))
		require.ErrorIs(t, err, store.ErrNotFound)
		require.Error(t, db.Store.PutLegacyMetadata(ctx, []store.LegacyMetadata{{ID: "short", Type: "x", Datasource: "y"}}))
	})

	t.Run("filters", func(t *testing.T) {
		assert.Equal(t, []string{"1", "2", "3", "4", "5"}, ids(list(t, store.LegacyMetadataFilter{})))
		assert.Equal(t, []string{"4"}, ids(list(t, store.LegacyMetadataFilter{Types: []string{"structure_info"}})))
		assert.Equal(t, []string{"5"}, ids(list(t, store.LegacyMetadataFilter{Datasources: []string{"other"}})))
		assert.Equal(t, []string{"5"}, ids(list(t, store.LegacyMetadataFilter{ReferencedTypes: []string{"finding/vulnerability"}})))

		// Artefacts: the fields that are given must match; several artefacts are alternatives.
		byArtefact := func(artefacts ...store.LegacyArtefact) []string {
			return ids(list(t, store.LegacyMetadataFilter{Artefacts: artefacts}))
		}
		assert.Equal(t, []string{"1", "2", "3"}, byArtefact(store.LegacyArtefact{ComponentName: "example.org/app"}))
		assert.Equal(t, []string{"1", "2"}, byArtefact(store.LegacyArtefact{ComponentName: "example.org/app", ArtefactName: "image"}))
		assert.Equal(t, []string{"2"}, byArtefact(store.LegacyArtefact{ComponentName: "example.org/app", ArtefactName: "image", ArtefactVersion: "1.1.0"}))
		assert.Equal(t, []string{"2", "4"}, byArtefact(
			store.LegacyArtefact{ArtefactName: "image", ArtefactVersion: "1.1.0"}, store.LegacyArtefact{ComponentName: "example.org/lib"}))
		arm, none := "architecture:arm64", ""
		assert.Equal(t, []string{"5"}, byArtefact(store.LegacyArtefact{ExtraIdentityKey: &arm}))
		assert.Equal(t, []string{"1", "2", "3", "4"}, byArtefact(store.LegacyArtefact{ExtraIdentityKey: &none}))
		assert.Empty(t, byArtefact(store.LegacyArtefact{ComponentName: "example.org/app", ArtefactType: "helmChart"}))
		assert.Equal(t, []string{"1"}, ids(list(t, store.LegacyMetadataFilter{
			Types: []string{"meta/responsibles"}, Artefacts: []store.LegacyArtefact{{ArtefactVersion: "1.0.0", ArtefactName: "image"}},
		})))
	})

	t.Run("pages", func(t *testing.T) {
		var got []store.LegacyMetadata
		page := store.Page{Size: 2}
		for {
			entries, next, err := db.Store.ListLegacyMetadata(ctx, store.LegacyMetadataFilter{}, page)
			require.NoError(t, err)
			got = append(got, entries...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Equal(t, []string{"1", "2", "3", "4", "5"}, ids(got))
	})

	t.Run("replace, delete, bring back", func(t *testing.T) {
		before, err := db.Store.GetLegacyMetadata(ctx, id(4))
		require.NoError(t, err)
		changed := entries[3]
		changed.Data = jsontext.Value(`{"n":44}`)
		require.NoError(t, db.Store.PutLegacyMetadata(ctx, []store.LegacyMetadata{changed}))
		replaced, err := db.Store.GetLegacyMetadata(ctx, id(4))
		require.NoError(t, err)
		assert.JSONEq(t, `{"n":44}`, string(replaced.Data))
		assert.Equal(t, before.CreatedAt, replaced.CreatedAt)
		assert.EqualValues(t, 5, storetest.Value[int64](t, db, `SELECT count(*) FROM legacy_metadata`))

		deleted, err := db.Store.DeleteLegacyMetadata(ctx, []string{id(4), id(5), id(99)})
		require.NoError(t, err)
		assert.EqualValues(t, 2, deleted)
		again, err := db.Store.DeleteLegacyMetadata(ctx, []string{id(4)})
		require.NoError(t, err)
		assert.Zero(t, again)
		assert.EqualValues(t, 5, storetest.Value[int64](t, db, `SELECT count(*) FROM legacy_metadata`), "deleted entries stay as rows")
		assert.Equal(t, []string{"1", "2", "3"}, ids(list(t, store.LegacyMetadataFilter{})))
		assert.Len(t, list(t, store.LegacyMetadataFilter{IncludeDeleted: true}), 5)
		gone, err := db.Store.GetLegacyMetadata(ctx, id(4))
		require.NoError(t, err)
		assert.NotNil(t, gone.DeletedAt)

		require.NoError(t, db.Store.PutLegacyMetadata(ctx, []store.LegacyMetadata{changed}))
		assert.Equal(t, []string{"1", "2", "3", "4"}, ids(list(t, store.LegacyMetadataFilter{})), "sending an entry again brings it back")
	})
}
