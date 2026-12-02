package auth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth/authtest"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// plainCredentials is the type of credentials given as properties.
var plainCredentials = ocmruntime.NewVersionedType(credentialsv1.CredentialsType, credentialsv1.Version)

// logBuffer is what the log of a test is written to. What reads a provider again does
// so beside the request that asked for it, and logs from there.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs makes the default logger write to a buffer until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func TestAuthSessionKeyIdentity(t *testing.T) {
	identity := SessionKeyIdentity("odg-session")
	// The RSA identity type has no registered scheme: the credential graph matches the
	// type as it is spelled, and this is how a configuration has to spell it.
	assert.Equal(t, map[string]string{"type": "RSA/v1", "algorithm": "RSASSA-PKCS1-V1_5", "signature": "odg-session"}, map[string]string(identity))
}

func TestAuthParseKeys(t *testing.T) {
	key := authtest.Key(t, 0)
	pkcs1 := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	pkcs8 := authtest.PrivateKeyPEM(t, key)

	for name, data := range map[string]string{
		"PKCS #1":                 pkcs1,
		"PKCS #8":                 pkcs8,
		"after a certificate":     certificatePEM(t, key) + pkcs8,
		"with text around it":     "the session key\n" + pkcs1 + "\n",
		"first of two keys given": pkcs8 + authtest.PrivateKeyPEM(t, authtest.Key(t, 1)),
	} {
		t.Run("private "+name, func(t *testing.T) {
			parsed, err := parsePrivateKey([]byte(data))
			require.NoError(t, err)
			assert.True(t, key.Equal(parsed))
		})
	}

	for name, data := range map[string]string{
		"PKIX":        authtest.PublicKeyPEM(t, &key.PublicKey),
		"PKCS #1":     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&key.PublicKey)})),
		"certificate": certificatePEM(t, key),
	} {
		t.Run("public "+name, func(t *testing.T) {
			parsed, err := parsePublicKey([]byte(data))
			require.NoError(t, err)
			assert.True(t, key.PublicKey.Equal(parsed))
		})
	}

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecPrivate, err := x509.MarshalPKCS8PrivateKey(ec)
	require.NoError(t, err)
	ecPublic, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	require.NoError(t, err)
	small := &rsa.PublicKey{N: new(big.Int).SetBit(big.NewInt(1), 1023, 1), E: 65537}

	for name, tt := range map[string]struct {
		parse   func([]byte) error
		data    string
		wantErr string
	}{
		"private: nothing":       {privateErr, "", "holds no RSA private key"},
		"private: no PEM":        {privateErr, "not a key", "holds no RSA private key"},
		"private: only public":   {privateErr, authtest.PublicKeyPEM(t, &key.PublicKey), "holds no RSA private key"},
		"private: broken PKCS 1": {privateErr, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("broken")})), "cannot be parsed"},
		"private: broken PKCS 8": {privateErr, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("broken")})), "cannot be parsed"},
		"private: not RSA":       {privateErr, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecPrivate})), "session tokens are signed with an RSA key"},
		"public: nothing":        {publicErr, "", "holds no RSA public key"},
		"public: only private":   {publicErr, authtest.PrivateKeyPEM(t, key), "holds no RSA public key"},
		"public: broken":         {publicErr, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("broken")})), "cannot be parsed"},
		"public: not RSA":        {publicErr, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecPublic})), "session tokens are verified with an RSA key"},
		"public: too small":      {publicErr, authtest.PublicKeyPEM(t, small), "has 1024 bits, at least 2048 are required"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tt.parse([]byte(tt.data))
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "MII", "an error never quotes a key")
		})
	}

	require.ErrorContains(t, checkKeySize(small), "1024 bits")
	require.ErrorContains(t, checkKeySize(nil), "incomplete")
	require.NoError(t, checkKeySize(&key.PublicKey))
}

func privateErr(data []byte) error {
	_, err := parsePrivateKey(data)
	return err
}

func publicErr(data []byte) error {
	_, err := parsePublicKey(data)
	return err
}

// certificatePEM returns a self-signed certificate of a key.
func certificatePEM(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "session key of a test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestAuthLoadKeyring(t *testing.T) {
	current, old := authtest.Key(t, 0), authtest.Key(t, 1)
	file := filepath.Join(t.TempDir(), "session.pem")
	require.NoError(t, os.WriteFile(file, []byte(authtest.PrivateKeyPEM(t, current)), 0o600))

	t.Run("the first key signs, all verify", func(t *testing.T) {
		creds := (&authtest.Credentials{}).
			Add(SessionKeyIdentity("current"), authtest.SigningCredentials(t, current)).
			Add(SessionKeyIdentity("old"), authtest.VerifyingCredentials(t, &old.PublicKey))
		ring, err := loadKeyring(t.Context(), []string{"current", "old"}, creds)
		require.NoError(t, err)
		assert.False(t, ring.ephemeral)
		assert.Equal(t, "current", ring.signing().name)
		assert.True(t, current.Equal(ring.signing().private))
		public, known := ring.verifying("old")
		require.True(t, known)
		assert.True(t, old.PublicKey.Equal(public))
		_, known = ring.verifying("other")
		assert.False(t, known)
		assert.Equal(t, 2, creds.Resolved(), "every key is resolved once, when the service is built")

		set := ring.jwks()
		require.Len(t, set.Keys, 2)
		assert.Equal(t, JSONWebKey{
			KeyType: "RSA", Use: "sig", Algorithm: "RS256", KeyID: "current",
			N: base64.RawURLEncoding.EncodeToString(current.N.Bytes()),
			E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(current.E)).Bytes()),
		}, set.Keys[0])
		assert.Equal(t, "old", set.Keys[1].KeyID)
	})

	t.Run("a key from a file, as plain credentials", func(t *testing.T) {
		creds := (&authtest.Credentials{}).Add(SessionKeyIdentity("file"),
			&credentialsv1.DirectCredentials{Type: plainCredentials, Properties: map[string]string{"privateKeyPEMFile": file}})
		ring, err := loadKeyring(t.Context(), []string{"file"}, creds)
		require.NoError(t, err)
		assert.True(t, current.Equal(ring.signing().private))
	})

	for name, tt := range map[string]struct {
		names   []string
		creds   *authtest.Credentials
		wantErr []string
	}{
		"no credentials for a key": {
			names:   []string{"missing"},
			creds:   &authtest.Credentials{},
			wantErr: []string{`auth.sessionKeys[0]: no credentials for session key "missing"`, "{type: RSA/v1, algorithm: RSASSA-PKCS1-V1_5, signature: missing}", "RSACredentials/v1"},
		},
		"the first key cannot sign": {
			names:   []string{"old"},
			creds:   (&authtest.Credentials{}).Add(SessionKeyIdentity("old"), authtest.VerifyingCredentials(t, &old.PublicKey)),
			wantErr: []string{`session key "old" has no private key: the first key signs`},
		},
		"credentials without a key": {
			names:   []string{"empty"},
			creds:   (&authtest.Credentials{}).Add(SessionKeyIdentity("empty"), &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType}),
			wantErr: []string{`session key "empty": the credentials hold neither a private nor a public key`},
		},
		"a file that is not there": {
			names: []string{"file"},
			creds: (&authtest.Credentials{}).Add(SessionKeyIdentity("file"),
				&rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PrivateKeyPEMFile: filepath.Join(t.TempDir(), "missing.pem")}),
			wantErr: []string{`session key "file": private key`, "missing.pem"},
		},
		"a key that is none": {
			names:   []string{"broken"},
			creds:   (&authtest.Credentials{}).Add(SessionKeyIdentity("broken"), &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PrivateKeyPEM: "broken"}),
			wantErr: []string{`session key "broken": the PEM data holds no RSA private key`},
		},
		"the second key is missing": {
			names:   []string{"current", "missing"},
			creds:   (&authtest.Credentials{}).Add(SessionKeyIdentity("current"), authtest.SigningCredentials(t, current)),
			wantErr: []string{`auth.sessionKeys[1]: no credentials for session key "missing"`},
		},
		"no resolver": {
			names:   []string{"current"},
			wantErr: []string{"no credentials to resolve them from"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if tt.creds == nil {
				_, err = loadKeyring(t.Context(), tt.names, nil)
			} else {
				_, err = loadKeyring(t.Context(), tt.names, tt.creds)
			}
			for _, want := range tt.wantErr {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

// TestAuthEphemeralKey: a process without a configured session key makes one up, and
// says that this only works for a single replica.
func TestAuthEphemeralKey(t *testing.T) {
	logs := captureLogs(t)
	first, err := loadKeyring(t.Context(), nil, nil)
	require.NoError(t, err)
	assert.True(t, first.ephemeral)
	assert.Regexp(t, `^ephemeral-[0-9a-f]{8}$`, first.signing().name)
	assert.GreaterOrEqual(t, first.signing().private.N.BitLen(), MinKeyBits)
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "auth.sessionKeys of odg.config.ocm.software is empty")
	assert.Contains(t, logs.String(), "not accepted by any other replica and not after a restart")
	assert.Contains(t, logs.String(), first.signing().name)

	second, err := loadKeyring(t.Context(), nil, nil)
	require.NoError(t, err)
	assert.NotEqual(t, first.signing().name, second.signing().name)
	assert.False(t, first.signing().private.Equal(second.signing().private), "another process has another key")

	var none *keyring
	assert.Empty(t, none.jwks().Keys)
	assert.NotNil(t, none.jwks().Keys, "a service without keys publishes an empty list, not null")
}
