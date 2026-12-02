package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"

	"ocm.software/open-component-model/bindings/go/credentials"
	rsasigningv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	rsaidentityv1 "ocm.software/open-component-model/bindings/go/rsa/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// MinKeyBits is the smallest RSA key a session token is signed or verified with, and
// the smallest RSA key of a provider a token is verified with.
const MinKeyBits = 2048

// sessionAlgorithm is the one algorithm session tokens are signed with.
const sessionAlgorithm = "RS256"

// ephemeralPrefix starts the name of a session key a process made up for itself.
const ephemeralPrefix = "ephemeral-"

// The PEM blocks keys are read from.
const (
	pemPKCS1PrivateKey = "RSA PRIVATE KEY"
	pemPKCS8PrivateKey = "PRIVATE KEY"
	pemPKCS1PublicKey  = "RSA PUBLIC KEY"
	pemPKIXPublicKey   = "PUBLIC KEY"
	pemCertificate     = "CERTIFICATE"
)

// sessionKey is a key session tokens are verified with, and signed with when it is the
// first of the keyring.
type sessionKey struct {
	// name is the name of the key in auth.sessionKeys, and the key id of its tokens.
	name string
	// private is nil for a key that only verifies.
	private *rsa.PrivateKey
	public  *rsa.PublicKey
}

// keyring holds the session keys of a process: the first signs, all verify.
type keyring struct {
	keys []sessionKey
	// ephemeral says that the process made the key up: its tokens are worth nothing to
	// any other process, and nothing after a restart.
	ephemeral bool
}

// SessionKeyIdentity returns the consumer identity the session key with the given name
// (an entry of auth.sessionKeys) is resolved by. The RSA identity type has no registered
// scheme, so a credentials entry has to spell the type exactly as here: RSA/v1.
func SessionKeyIdentity(name string) runtime.Identity {
	identity := runtime.Identity{
		rsaidentityv1.IdentityAttributeAlgorithm: string(rsasigningv1alpha1.AlgorithmRSASSAPKCS1V15),
		rsaidentityv1.IdentityAttributeSignature: name,
	}
	identity.SetType(rsaidentityv1.VersionedType)
	return identity
}

// loadKeyring resolves the session keys from the credential graph, once. The first key
// needs its private key; a further one may be given as a public key only, which is all
// a key needs that has been rotated out and still verifies the tokens it signed.
//
// Without a name the process makes a key up and says so: that works for a single
// replica, until it restarts.
func loadKeyring(ctx context.Context, names []string, creds credentials.Resolver) (*keyring, error) {
	if len(names) == 0 {
		return ephemeralKeyring(ctx)
	}
	if creds == nil {
		return nil, errors.New("auth.sessionKeys names keys, but the process has no credentials to resolve them from")
	}
	ring := &keyring{}
	for i, name := range names {
		key, err := resolveSessionKey(ctx, name, creds)
		if err != nil {
			return nil, fmt.Errorf("auth.sessionKeys[%d]: %w", i, err)
		}
		if i == 0 && key.private == nil {
			return nil, fmt.Errorf("auth.sessionKeys[0]: session key %q has no private key: the first key signs the session tokens", name)
		}
		ring.keys = append(ring.keys, key)
	}
	return ring, nil
}

// ephemeralKeyring makes a keyring with one key of this process.
func ephemeralKeyring(ctx context.Context) (*keyring, error) {
	private, err := rsa.GenerateKey(rand.Reader, MinKeyBits)
	if err != nil {
		return nil, fmt.Errorf("making up a session key: %w", err)
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, fmt.Errorf("making up a session key: %w", err)
	}
	name := ephemeralPrefix + hex.EncodeToString(suffix)
	slog.WarnContext(ctx, "auth.sessionKeys of odg.config.ocm.software is empty: session tokens are signed with a key this process "+
		"made up. They are not accepted by any other replica and not after a restart; configure a session key for anything but a "+
		"single replica", "key", name)
	return &keyring{keys: []sessionKey{{name: name, private: private, public: &private.PublicKey}}, ephemeral: true}, nil
}

// resolveSessionKey resolves one session key.
func resolveSessionKey(ctx context.Context, name string, creds credentials.Resolver) (sessionKey, error) {
	identity := SessionKeyIdentity(name)
	resolved, err := creds.Resolve(ctx, identity)
	if errors.Is(err, credentials.ErrNotFound) {
		return sessionKey{}, fmt.Errorf("no credentials for session key %q: credentials.config.ocm.software needs a consumer with the identity "+
			"{type: %s, algorithm: %s, signature: %s} and credentials of type %s with privateKeyPEM or privateKeyPEMFile: %w",
			name, rsaidentityv1.VersionedType, rsasigningv1alpha1.AlgorithmRSASSAPKCS1V15, name, rsacredentialsv1.VersionedType, err)
	}
	if err != nil {
		return sessionKey{}, fmt.Errorf("resolving the credentials for session key %q: %w", name, err)
	}
	converted, err := rsacredentialsv1.ConvertToRSACredentials(resolved)
	if err != nil {
		return sessionKey{}, fmt.Errorf("credentials for session key %q: %w", name, err)
	}
	key := sessionKey{name: name}
	private, err := pemData(converted.PrivateKeyPEM, converted.PrivateKeyPEMFile)
	if err != nil {
		return sessionKey{}, fmt.Errorf("session key %q: private key: %w", name, err)
	}
	if len(private) > 0 {
		if key.private, err = parsePrivateKey(private); err != nil {
			return sessionKey{}, fmt.Errorf("session key %q: %w", name, err)
		}
		key.public = &key.private.PublicKey
		return key, nil
	}
	public, err := pemData(converted.PublicKeyPEM, converted.PublicKeyPEMFile)
	if err != nil {
		return sessionKey{}, fmt.Errorf("session key %q: public key: %w", name, err)
	}
	if len(public) == 0 {
		return sessionKey{}, fmt.Errorf("session key %q: the credentials hold neither a private nor a public key", name)
	}
	if key.public, err = parsePublicKey(public); err != nil {
		return sessionKey{}, fmt.Errorf("session key %q: %w", name, err)
	}
	return key, nil
}

// pemData returns PEM data given inline or as the path of a file.
func pemData(inline, file string) ([]byte, error) {
	if inline != "" {
		return []byte(inline), nil
	}
	if file == "" {
		return nil, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		// The error names the path, which is configuration; the content is a secret.
		return nil, err
	}
	return data, nil
}

// checkKeySize refuses an RSA key that is too small to be trusted.
func checkKeySize(public *rsa.PublicKey) error {
	if public == nil || public.N == nil {
		return errors.New("the RSA key is incomplete")
	}
	if bits := public.N.BitLen(); bits < MinKeyBits {
		return fmt.Errorf("the RSA key has %d bits, at least %d are required", bits, MinKeyBits)
	}
	return nil
}

// parsePrivateKey reads the first RSA private key of PEM data (PKCS #1 or PKCS #8) and
// checks it.
func parsePrivateKey(data []byte) (*rsa.PrivateKey, error) {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return nil, errors.New("the PEM data holds no RSA private key (PKCS #1 \"RSA PRIVATE KEY\" or unencrypted PKCS #8 \"PRIVATE KEY\")")
		}
		var key *rsa.PrivateKey
		switch block.Type {
		case pemPKCS1PrivateKey:
			parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err != nil {
				return nil, errors.New("the PKCS #1 private key cannot be parsed")
			}
			key = parsed
		case pemPKCS8PrivateKey:
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, errors.New("the PKCS #8 private key cannot be parsed")
			}
			rsaKey, ok := parsed.(*rsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("the private key is a %T: session tokens are signed with an RSA key", parsed)
			}
			key = rsaKey
		default:
			continue
		}
		if err := key.Validate(); err != nil {
			return nil, errors.New("the RSA private key is not consistent")
		}
		if err := checkKeySize(&key.PublicKey); err != nil {
			return nil, err
		}
		return key, nil
	}
}

// parsePublicKey reads the first RSA public key of PEM data: a PKIX or PKCS #1 public
// key, or the key of a certificate.
func parsePublicKey(data []byte) (*rsa.PublicKey, error) {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return nil, errors.New("the PEM data holds no RSA public key (\"PUBLIC KEY\", \"RSA PUBLIC KEY\" or \"CERTIFICATE\")")
		}
		var parsed any
		var err error
		switch block.Type {
		case pemPKIXPublicKey:
			parsed, err = x509.ParsePKIXPublicKey(block.Bytes)
		case pemPKCS1PublicKey:
			parsed, err = x509.ParsePKCS1PublicKey(block.Bytes)
		case pemCertificate:
			var certificate *x509.Certificate
			if certificate, err = x509.ParseCertificate(block.Bytes); err == nil {
				parsed = certificate.PublicKey
			}
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the %s block cannot be parsed: %w", block.Type, err)
		}
		key, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("the public key is a %T: session tokens are verified with an RSA key", parsed)
		}
		if err := checkKeySize(key); err != nil {
			return nil, err
		}
		return key, nil
	}
}

// signing returns the key new session tokens are signed with.
func (k *keyring) signing() sessionKey {
	return k.keys[0]
}

// verifying returns the public key with the given name.
func (k *keyring) verifying(name string) (*rsa.PublicKey, bool) {
	for _, key := range k.keys {
		if key.name == name {
			return key.public, true
		}
	}
	return nil, false
}

// JSONWebKey is the public half of a session key as a JSON Web Key (RFC 7517), as
// /openid/v1/jwks publishes it.
type JSONWebKey struct {
	KeyType   string `json:"kty"`
	Use       string `json:"use"`
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	// N and E are the modulus and the exponent, big-endian and base64url without padding.
	N string `json:"n"`
	E string `json:"e"`
}

// JSONWebKeySet is the document /openid/v1/jwks serves.
type JSONWebKeySet struct {
	Keys []JSONWebKey `json:"keys"`
}

// jwks returns the public keys of the keyring.
func (k *keyring) jwks() JSONWebKeySet {
	set := JSONWebKeySet{Keys: []JSONWebKey{}}
	if k == nil {
		return set
	}
	for _, key := range k.keys {
		set.Keys = append(set.Keys, JSONWebKey{
			KeyType:   "RSA",
			Use:       "sig",
			Algorithm: sessionAlgorithm,
			KeyID:     key.name,
			N:         base64.RawURLEncoding.EncodeToString(key.public.N.Bytes()),
			E:         base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.public.E)).Bytes()),
		})
	}
	return set
}
