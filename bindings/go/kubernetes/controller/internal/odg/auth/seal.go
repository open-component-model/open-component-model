package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
)

// The purposes values are sealed for. Each has a key of its own, so that what was
// sealed for one is nothing for the other.
const (
	// sealFlow seals a login that is under way into the cookie of the browser that
	// started it.
	sealFlow = "oidc-flow"
	// sealRefresh seals a refresh token.
	sealRefresh = "refresh-token"
)

// sealInfo starts the context the key of a purpose is derived with.
const sealInfo = "ocm.software/open-component-model/odg/auth/v1/"

// sealKeyBytes is the size of a sealing key: AES-256.
const sealKeyBytes = 32

// maxSealed bounds the text that is tried to be opened. Nothing the service seals is
// longer: a cookie holds less.
const maxSealed = 4096

// sealer encrypts and authenticates small values the service hands to a browser and
// takes back later: nobody but the service can read them, and nobody can make one up
// or change one. It is AES-256-GCM with a random nonce per value.
//
// The keys are derived from the session keys with HKDF-SHA-256, one per session key
// that has its private half and per purpose: every replica that signs session tokens
// with a key can open what another replica sealed with it, and nothing has to be
// configured or stored for it. The first session key seals; every key opens, so that a
// value outlives the rotation of the session keys as a session token does.
type sealer struct {
	purpose string
	aeads   []cipher.AEAD
	// nonce is what the AEADs are given as the nonce of a value: nothing. An AEAD of
	// this kind makes a random nonce for every value it seals, puts it in front of
	// what it returns and finds it there again ([cipher.NewGCMWithRandomNonce]); a
	// nonce nobody has to choose is one nobody can choose twice.
	nonce []byte
}

// newSealer derives the keys of a purpose from a keyring.
func newSealer(keys *keyring, purpose string) (*sealer, error) {
	s := &sealer{purpose: purpose}
	for _, key := range keys.keys {
		if key.private == nil {
			continue
		}
		aead, err := deriveAEAD(key.private, purpose)
		if err != nil {
			return nil, fmt.Errorf("session key %q: %w", key.name, err)
		}
		s.aeads = append(s.aeads, aead)
	}
	if len(s.aeads) == 0 || keys.signing().private == nil {
		return nil, errors.New("the first session key has no private key: nothing can be sealed with it")
	}
	return s, nil
}

// deriveAEAD derives the sealing key of a purpose from a private key. The input of the
// derivation is the PKCS #8 encoding of the key, which is the same wherever the key was
// read from.
func deriveAEAD(private *rsa.PrivateKey, purpose string) (cipher.AEAD, error) {
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, errors.New("the private key cannot be encoded")
	}
	key, err := hkdf.Key(sha256.New, secret, nil, sealInfo+purpose, sealKeyBytes)
	clear(secret)
	if err != nil {
		return nil, fmt.Errorf("deriving a sealing key: %w", err)
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, fmt.Errorf("deriving a sealing key: %w", err)
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// seal returns value sealed, as text for a cookie.
func (s *sealer) seal(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(s.aeads[0].Seal(nil, s.nonce, value, []byte(s.purpose)))
}

// open returns the value that was sealed into text; false for a text this service did
// not seal for this purpose with one of its present keys.
func (s *sealer) open(text string) ([]byte, bool) {
	if text == "" || len(text) > maxSealed {
		return nil, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return nil, false
	}
	for _, aead := range s.aeads {
		if len(sealed) < aead.Overhead() {
			return nil, false
		}
		if value, err := aead.Open(nil, s.nonce, sealed, []byte(s.purpose)); err == nil {
			return value, true
		}
	}
	return nil, false
}
