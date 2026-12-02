package auth

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
)

// TestAuthSealer: what the service seals, only a service with the same session key
// opens, for the purpose it was sealed for, and only as it was sealed.
func TestAuthSealer(t *testing.T) {
	flows, err := newSealer(ring(t, 0), sealFlow)
	require.NoError(t, err)
	value := []byte(`{"s":"state","p":"corp"}`)
	sealed := flows.seal(value)

	opened, ok := flows.open(sealed)
	require.True(t, ok)
	assert.Equal(t, value, opened)
	assert.NotContains(t, sealed, "state", "what is sealed is not readable")
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	require.NoError(t, err, "the sealed value is text for a cookie")
	assert.NotContains(t, string(raw), "corp")
	assert.Len(t, raw, len(value)+12+16, "a nonce and a tag come with the value")
	assert.NotEqual(t, sealed, flows.seal(value), "the same value is sealed differently every time")

	// Another replica with the same key derives the same sealing key.
	replica, err := newSealer(ring(t, 0), sealFlow)
	require.NoError(t, err)
	opened, ok = replica.open(sealed)
	require.True(t, ok)
	assert.Equal(t, value, opened)

	// What was sealed for one purpose is nothing for another: a refresh token is no
	// login, and a login no refresh token.
	refreshes, err := newSealer(ring(t, 0), sealRefresh)
	require.NoError(t, err)
	_, ok = refreshes.open(sealed)
	assert.False(t, ok)
	_, ok = flows.open(refreshes.seal(value))
	assert.False(t, ok)

	// A service with another key opens nothing; one whose key was rotated opens what
	// the key before sealed, as long as it still has that key whole.
	stranger, err := newSealer(ring(t, 1), sealFlow)
	require.NoError(t, err)
	_, ok = stranger.open(sealed)
	assert.False(t, ok)
	rotated, err := newSealer(ring(t, 1, 0), sealFlow)
	require.NoError(t, err)
	opened, ok = rotated.open(sealed)
	require.True(t, ok)
	assert.Equal(t, value, opened)
	_, ok = flows.open(rotated.seal(value))
	assert.False(t, ok, "the first key seals")

	// A key that is kept to verify old session tokens, as a public key, seals and
	// opens nothing; the first key has to be whole.
	old := authtest.Key(t, 0)
	mixed := ring(t, 1)
	mixed.keys = append(mixed.keys, sessionKey{name: "key-0", public: &old.PublicKey})
	verifyOnly, err := newSealer(mixed, sealFlow)
	require.NoError(t, err)
	_, ok = verifyOnly.open(sealed)
	assert.False(t, ok)
	_, err = newSealer(&keyring{keys: []sessionKey{{name: "key-0", public: &old.PublicKey}}}, sealFlow)
	require.ErrorContains(t, err, "has no private key")

	// Anything but what was sealed is refused: every byte counts.
	for i := range raw {
		changed := append([]byte(nil), raw...)
		changed[i] ^= 0x01
		_, ok := flows.open(base64.RawURLEncoding.EncodeToString(changed))
		require.Falsef(t, ok, "byte %d changed", i)
	}
	for name, text := range map[string]string{
		"nothing":          "",
		"cut short":        sealed[:len(sealed)-1],
		"only a nonce":     base64.RawURLEncoding.EncodeToString(raw[:12]),
		"less than a tag":  base64.RawURLEncoding.EncodeToString(raw[:27]),
		"something added":  sealed + "AAAA",
		"padded":           sealed + "=",
		"standard base64":  base64.StdEncoding.EncodeToString(raw),
		"no base64":        strings.Repeat("!", len(sealed)),
		"made up":          strings.Repeat("A", len(sealed)),
		"longer than any":  strings.Repeat("A", maxSealed+1),
		"the value itself": base64.RawURLEncoding.EncodeToString(value),
	} {
		_, ok := flows.open(text)
		assert.Falsef(t, ok, "%s", name)
	}

	// Something as long as a cookie may be is sealed and opened whole.
	long := []byte(strings.Repeat("x", 2500))
	opened, ok = flows.open(flows.seal(long))
	require.True(t, ok)
	assert.Equal(t, long, opened)
	assert.Less(t, len(flows.seal(long)), maxSealed)
}
