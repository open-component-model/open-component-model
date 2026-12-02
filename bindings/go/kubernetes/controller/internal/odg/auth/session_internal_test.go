package auth

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
)

// testIssuer is the base URL of the service of the tests of this file.
const testIssuer = "https://odg.example.org"

// clock is a clock a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// ring returns a keyring with the given keys of the test process, named "key-<n>".
func ring(t *testing.T, numbers ...int) *keyring {
	t.Helper()
	k := &keyring{}
	for _, n := range numbers {
		key := authtest.Key(t, n)
		k.keys = append(k.keys, sessionKey{name: "key-" + string(rune('0'+n)), private: key, public: &key.PublicKey})
	}
	return k
}

// somebody is the user of the tests of this file.
var somebody = identity{
	userID: "7f6f2a4e-0d0b-4b6e-9f0a-2f1f0c1d2e3f", issuer: "https://idp.example.org", subject: "alice",
	email: "alice@example.org", name: "Alice",
}

// part returns a part of a compact token, decoded.
func part(t *testing.T, token string, n int) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[n])
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return decoded
}

func TestAuthSessionToken(t *testing.T) {
	now := newClock()
	issuer, err := newSessions(ring(t, 0), testIssuer, now.Now)
	require.NoError(t, err)

	token, expires, err := issuer.issue(somebody, []string{"reader", "writer"}, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, now.Now().Add(SessionLifetime), expires)
	assert.Equal(t, 5*time.Minute, SessionLifetime)

	// The token is the one of the Python service, with who the user is at the provider
	// added: clients and extensions that read it keep working.
	assert.Equal(t, map[string]any{"alg": "RS256", "typ": "jwt", "kid": "key-0"}, part(t, token, 0))
	assert.Equal(t, map[string]any{
		"version": "v2",
		"iss":     testIssuer,
		"iat":     float64(now.Now().Unix()),
		"exp":     float64(now.Now().Add(5 * time.Minute).Unix()),
		"key_id":  "key-0",
		"sub":     somebody.userID,
		"roles":   []any{"reader", "writer"},
		"idp_iss": "https://idp.example.org",
		"idp_sub": "alice",
		"email":   "alice@example.org",
		"name":    "Alice",
	}, part(t, token, 1))

	claims, err := issuer.verify(token)
	require.NoError(t, err)
	assert.Equal(t, somebody.userID, claims.Subject)
	assert.Equal(t, "alice", claims.ProviderSubject)
	assert.Equal(t, []string{"reader", "writer"}, claims.Roles)

	found, err := unverifiedIssuer(token)
	require.NoError(t, err)
	assert.Equal(t, testIssuer, found)
}

// TestAuthSessionExpiry: a session token is valid for five minutes, to the second.
func TestAuthSessionExpiry(t *testing.T) {
	now := newClock()
	issuer, err := newSessions(ring(t, 0), testIssuer, now.Now)
	require.NoError(t, err)
	token, _, err := issuer.issue(somebody, []string{"reader"}, time.Time{})
	require.NoError(t, err)

	now.Advance(SessionLifetime - time.Second)
	_, err = issuer.verify(token)
	require.NoError(t, err, "one second before it expires")

	now.Advance(time.Second)
	_, err = issuer.verify(token)
	require.ErrorIs(t, err, errExpiredToken, "the moment it expires")

	now.Advance(24 * time.Hour)
	_, err = issuer.verify(token)
	require.ErrorIs(t, err, errExpiredToken)

	// A token from the future is not one a replica with a slightly different clock
	// issued.
	now.Advance(-25 * time.Hour)
	_, err = issuer.verify(token)
	require.ErrorIs(t, err, errInvalidToken)
	require.ErrorContains(t, err, "issued in the future")
	now.Advance(time.Hour - 30*time.Second - SessionLifetime)
	_, err = issuer.verify(token)
	require.NoError(t, err, "thirty seconds ahead is the clock of another replica")
}

// TestAuthSessionTokenOfAnEndingSession: a session token does not outlive the session
// it is for.
func TestAuthSessionTokenOfAnEndingSession(t *testing.T) {
	now := newClock()
	issuer, err := newSessions(ring(t, 0), testIssuer, now.Now)
	require.NoError(t, err)
	for name, tt := range map[string]struct {
		left time.Duration
		want time.Duration
	}{
		"a session with hours left":          {3 * time.Hour, SessionLifetime},
		"a session that ends with the token": {SessionLifetime, SessionLifetime},
		"a session with two minutes left":    {2 * time.Minute, 2 * time.Minute},
		"a session with a second left":       {time.Second, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			end := now.Now().Add(tt.left)
			token, expires, err := issuer.issue(somebody, []string{"reader"}, end)
			require.NoError(t, err)
			assert.Equal(t, now.Now().Add(tt.want), expires)
			assert.InDelta(t, float64(now.Now().Add(tt.want).Unix()), part(t, token, 1)["exp"], 0)
		})
	}
}

// TestAuthSessionKeyRotation: the first key signs, all verify. A key is rotated by
// putting a new one in front; the tokens of the old one stay valid until they expire.
func TestAuthSessionKeyRotation(t *testing.T) {
	now := newClock()
	before, err := newSessions(ring(t, 0), testIssuer, now.Now)
	require.NoError(t, err)
	old, _, err := before.issue(somebody, []string{"reader"}, time.Time{})
	require.NoError(t, err)

	after, err := newSessions(ring(t, 1, 0), testIssuer, now.Now)
	require.NoError(t, err)
	fresh, _, err := after.issue(somebody, []string{"reader"}, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, "key-1", part(t, fresh, 0)["kid"])

	_, err = after.verify(old)
	require.NoError(t, err, "the old key still verifies")
	_, err = after.verify(fresh)
	require.NoError(t, err)

	_, err = before.verify(fresh)
	require.ErrorIs(t, err, errInvalidToken, "a replica that does not know the new key yet refuses its tokens")
	require.ErrorContains(t, err, "no session key of this service")

	dropped, err := newSessions(ring(t, 1), testIssuer, now.Now)
	require.NoError(t, err)
	_, err = dropped.verify(old)
	require.ErrorIs(t, err, errInvalidToken, "once the old key is gone its tokens are worth nothing")
}

// TestAuthSessionTokenForgery: what is not a token this service signed is refused.
func TestAuthSessionTokenForgery(t *testing.T) {
	now := newClock()
	keys := ring(t, 0)
	issuer, err := newSessions(keys, testIssuer, now.Now)
	require.NoError(t, err)
	valid, _, err := issuer.issue(somebody, []string{"reader"}, time.Time{})
	require.NoError(t, err)

	claims := func(change func(map[string]any)) map[string]any {
		c := part(t, valid, 1)
		if change != nil {
			change(c)
		}
		return c
	}
	key := authtest.Key(t, 0)
	sign := func(c map[string]any) string { return authtest.Sign(t, jose.RS256, key, "key-0", c) }
	parts := strings.Split(valid, ".")

	for name, tt := range map[string]struct {
		token   string
		wantErr string
	}{
		"not a token":            {"not-a-token", "compact JWS format must have three parts"},
		"empty":                  {"", ""},
		"unsigned":               {authtest.UnsignedToken(t, claims(nil)), ""},
		"signature stripped":     {parts[0] + "." + parts[1] + ".", ""},
		"payload changed":        {parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"somebody else"}`)) + "." + parts[2], ""},
		"shared secret":          {authtest.Sign(t, jose.HS256, key.N.Bytes(), "key-0", claims(nil)), ""},
		"another algorithm":      {authtest.Sign(t, jose.PS256, key, "key-0", claims(nil)), ""},
		"another key, same name": {authtest.Sign(t, jose.RS256, authtest.Key(t, 1), "key-0", claims(nil)), ""},
		"unknown key":            {authtest.Sign(t, jose.RS256, key, "key-9", claims(nil)), "no session key of this service"},
		"no key id":              {authtest.Sign(t, jose.RS256, key, "", claims(nil)), "no session key of this service"},
		"another issuer":         {sign(claims(func(c map[string]any) { c["iss"] = "https://idp.example.org" })), "not issued by this service"},
		"another version":        {sign(claims(func(c map[string]any) { c["version"] = "v1" })), "version is not v2"},
		"no user":                {sign(claims(func(c map[string]any) { delete(c, "sub") })), "names no user"},
		"no provider subject":    {sign(claims(func(c map[string]any) { delete(c, "idp_sub") })), "names no user"},
		"no expiry":              {sign(claims(func(c map[string]any) { delete(c, "exp") })), "does not say when"},
		"no issue time":          {sign(claims(func(c map[string]any) { delete(c, "iat") })), "does not say when"},
		"issued in the future": {
			sign(claims(func(c map[string]any) {
				c["iat"] = now.Now().Add(issuedAhead + time.Second).Unix()
				c["exp"] = now.Now().Add(time.Hour).Unix()
			})),
			"issued in the future",
		},
		"expiry that is no number": {sign(claims(func(c map[string]any) { c["exp"] = "never" })), ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := issuer.verify(tt.token)
			require.ErrorIs(t, err, errInvalidToken)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}

	// The valid token itself, signed again with the same key, is accepted: the cases
	// above fail for what they change, not for how they are built.
	_, err = issuer.verify(sign(claims(nil)))
	require.NoError(t, err)

	for name, token := range map[string]string{
		"unsigned":      authtest.UnsignedToken(t, claims(nil)),
		"shared secret": authtest.Sign(t, jose.HS256, key.N.Bytes(), "key-0", claims(nil)),
		"no issuer":     sign(claims(func(c map[string]any) { delete(c, "iss") })),
		"not a token":   "a.b.c",
	} {
		t.Run("issuer of "+name, func(t *testing.T) {
			_, err := unverifiedIssuer(token)
			require.ErrorIs(t, err, errInvalidToken)
		})
	}
}

func TestAuthSessionsNeedASigningKey(t *testing.T) {
	_, err := newSessions(&keyring{keys: []sessionKey{{name: "public-only", public: &rsa.PublicKey{}}}}, testIssuer, time.Now)
	require.Error(t, err)
}
