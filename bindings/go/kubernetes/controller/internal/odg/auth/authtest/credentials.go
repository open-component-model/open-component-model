package authtest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"sync"
	"testing"

	"ocm.software/open-component-model/bindings/go/credentials"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Credentials is a credential resolver of a test: it resolves exactly the identities
// it was given, and counts how often it is asked.
type Credentials struct {
	mu       sync.Mutex
	entries  []credential
	resolved int
}

type credential struct {
	identity runtime.Identity
	value    runtime.Typed
}

var _ credentials.Resolver = (*Credentials)(nil)

// Add makes the resolver resolve an identity to credentials.
func (c *Credentials) Add(identity runtime.Identity, value runtime.Typed) *Credentials {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, credential{identity: identity.Clone(), value: value})
	return c
}

// Resolve returns the credentials of an identity that was added, attribute for
// attribute, and an error matching credentials.ErrNotFound for any other.
func (c *Credentials) Resolve(_ context.Context, identity runtime.Identity) (runtime.Typed, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resolved++
	for _, entry := range c.entries {
		if entry.identity.Equal(identity) {
			return entry.value, nil
		}
	}
	return nil, fmt.Errorf("%w: %v", credentials.ErrNotFound, identity)
}

// Resolved returns how often the resolver was asked.
func (c *Credentials) Resolved() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resolved
}

// Secret returns a secret of a test: random, so that no test holds one in its source.
func Secret(tb testing.TB) string {
	tb.Helper()
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		tb.Fatalf("making up a secret: %v", err)
	}
	return hex.EncodeToString(secret)
}

// PrivateKeyPEM returns a private key as an unencrypted PKCS #8 PEM block.
func PrivateKeyPEM(tb testing.TB, key *rsa.PrivateKey) string {
	tb.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		tb.Fatalf("marshalling a private key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// PublicKeyPEM returns a public key as a PKIX PEM block.
func PublicKeyPEM(tb testing.TB, key *rsa.PublicKey) string {
	tb.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		tb.Fatalf("marshalling a public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// SigningCredentials returns the credentials of a session key that signs.
func SigningCredentials(tb testing.TB, key *rsa.PrivateKey) *rsacredentialsv1.RSACredentials {
	tb.Helper()
	return &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PrivateKeyPEM: PrivateKeyPEM(tb, key)}
}

// VerifyingCredentials returns the credentials of a session key that only verifies.
func VerifyingCredentials(tb testing.TB, key *rsa.PublicKey) *rsacredentialsv1.RSACredentials {
	tb.Helper()
	return &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEM: PublicKeyPEM(tb, key)}
}
