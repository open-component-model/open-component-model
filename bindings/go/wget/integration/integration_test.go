package integration_test

import (
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/repository"
	accessspec "ocm.software/open-component-model/bindings/go/wget/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
	credv1 "ocm.software/open-component-model/bindings/go/wget/spec/credentials/v1"
)

// newFileServer starts an httptest server that serves files from the given directory,
// mirroring the pattern used by helm transformation tests.
func newFileServer(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	return srv
}

// newAuthServer starts an httptest server that requires Basic Auth and serves files from dir.
func newAuthServer(t *testing.T, dir string, username, password string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != username || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		http.FileServer(http.Dir(dir)).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wgetResource(t *testing.T, spec map[string]any) *descruntime.Resource {
	t.Helper()
	raw, err := json.Marshal(spec, runtime.JSONOptions)
	require.NoError(t, err)

	r := &descruntime.Resource{}
	r.Name = "test-resource"
	r.Version = "1.0.0"
	r.Type = "blob"
	r.Access = &runtime.Raw{
		Type: runtime.NewVersionedType("wget", v1.Version),
		Data: raw,
	}
	return r
}

func readBlob(t *testing.T, b blob.ReadOnlyBlob) []byte {
	t.Helper()
	rc, err := b.ReadCloser()
	require.NoError(t, err)
	defer func(rc io.ReadCloser) {
		_ = rc.Close()
	}(rc)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return data
}

// readError fully reads b and returns the error of the read and of closing the
// reader: the download sends its request only when it is read.
func readError(t *testing.T, b blob.ReadOnlyBlob) error {
	t.Helper()
	rc, err := b.ReadCloser()
	require.NoError(t, err)
	_, readErr := io.ReadAll(rc)
	return errors.Join(readErr, rc.Close())
}

func sha256sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// setupTestData creates a temporary directory with test files for serving.
func setupTestData(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	// Plain text file
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("Hello, World!\n"), 0o644))

	// Binary file
	binaryData := make([]byte, 1024)
	for i := range binaryData {
		binaryData[i] = byte(i % 256)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data.bin"), binaryData, 0o644))

	// Gzipped file
	gzPath := filepath.Join(dir, "archive.tar.gz")
	f, err := os.Create(gzPath)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	_, err = gz.Write([]byte("compressed content for testing"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())

	// Nested path
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "dir", "nested.json"), []byte(`{"key":"value"}`), 0o644))

	return dir
}

func Test_Integration_WgetResourceRepository(t *testing.T) {
	t.Parallel()

	testDataDir := setupTestData(t)
	srv := newFileServer(t, testDataDir)
	t.Logf("File server at %s", srv.URL)

	repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()))

	t.Run("download plain text file and verify content", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)
		r.NotNil(b)

		data := readBlob(t, b)
		assert.Equal(t, "Hello, World!\n", string(data))

		// Verify media type was detected from Content-Type
		if ma, ok := b.(blob.MediaTypeAware); ok {
			mt, known := ma.MediaType()
			assert.True(t, known)
			assert.Contains(t, mt, "text/plain")
		}
	})

	t.Run("download binary file and verify integrity via digest", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/data.bin",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		data := readBlob(t, b)
		assert.Len(t, data, 1024)

		// Verify content integrity
		originalData, err := os.ReadFile(filepath.Join(testDataDir, "data.bin"))
		r.NoError(err)
		assert.Equal(t, sha256sum(originalData), sha256sum(data))

		// Verify blob reports correct size
		if sa, ok := b.(blob.SizeAware); ok {
			assert.Equal(t, int64(1024), sa.Size())
		}
	})

	t.Run("download gzipped file with explicit media type", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url":       srv.URL + "/archive.tar.gz",
			"mediaType": "application/x-tar+gzip",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		data := readBlob(t, b)
		r.NotEmpty(data)

		// Verify the explicit media type takes precedence
		if ma, ok := b.(blob.MediaTypeAware); ok {
			mt, known := ma.MediaType()
			assert.True(t, known)
			assert.Equal(t, "application/x-tar+gzip", mt)
		}

		// Verify it's actually gzipped by decompressing
		rc, err := b.ReadCloser()
		r.NoError(err)
		defer func(rc io.ReadCloser) {
			_ = rc.Close()
		}(rc)
		gz, err := gzip.NewReader(rc)
		r.NoError(err)
		decompressed, err := io.ReadAll(gz)
		r.NoError(err)
		assert.Equal(t, "compressed content for testing", string(decompressed))
	})

	t.Run("download file from nested path", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url":       srv.URL + "/sub/dir/nested.json",
			"mediaType": "application/json",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		data := readBlob(t, b)
		assert.JSONEq(t, `{"key":"value"}`, string(data))
	})

	t.Run("download with custom headers", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// Server that echoes back the custom header in the response body
		echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "X-Request-ID: %s", req.Header.Get("X-Request-ID"))
		}))
		t.Cleanup(echoSrv.Close)

		echoRepo := repository.NewResourceRepository(repository.WithHTTPClient(echoSrv.Client()))
		resource := wgetResource(t, map[string]any{
			"url": echoSrv.URL + "/echo",
			"header": map[string][]string{
				"X-Request-ID": {"test-12345"},
			},
		})

		b, err := echoRepo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		data := readBlob(t, b)
		assert.Equal(t, "X-Request-ID: test-12345", string(data))
	})

	t.Run("download with POST verb and body", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// Server that echoes the request method and body
		echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, _ := io.ReadAll(req.Body)
			w.Header().Set("Content-Type", "application/json")
			resp, err := json.Marshal(map[string]string{
				"method": req.Method,
				"body":   string(body),
			}, runtime.JSONOptions)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = w.Write(resp)
		}))
		t.Cleanup(echoSrv.Close)

		echoRepo := repository.NewResourceRepository(repository.WithHTTPClient(echoSrv.Client()))
		resource := wgetResource(t, map[string]any{
			"url":  echoSrv.URL + "/api",
			"verb": "POST",
			"body": []byte(`{"query":"test"}`),
		})

		b, err := echoRepo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		var resp map[string]string
		r.NoError(json.Unmarshal(readBlob(t, b), &resp))
		assert.Equal(t, "POST", resp["method"])
		assert.JSONEq(t, `{"query":"test"}`, resp["body"])
	})

	t.Run("credential consumer identity resolution", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		identity, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), resource)
		r.NoError(err)
		r.NotNil(identity)

		assert.Equal(t, "Wget", identity["type"])
		assert.Equal(t, "http", identity["scheme"])
		assert.NotEmpty(t, identity["hostname"])
		assert.NotEmpty(t, identity["port"])
	})

	t.Run("blob is re-readable", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)

		// Read the blob twice to verify it can be re-read
		data1 := readBlob(t, b)
		data2 := readBlob(t, b)
		assert.Equal(t, data1, data2)
		assert.Equal(t, "Hello, World!\n", string(data1))
	})

	t.Run("returns error for non-existent path", func(t *testing.T) {
		t.Parallel()

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/does-not-exist",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.ErrorContains(t, readError(t, b), "status 404")
	})

	t.Run("upload is not supported", func(t *testing.T) {
		t.Parallel()

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		_, err := repo.UploadResource(t.Context(), resource, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")
	})
}

func Test_Integration_WgetWithAuthentication(t *testing.T) {
	t.Parallel()

	testDataDir := setupTestData(t)
	const testUser = "ocm-user"
	const testPass = "s3cret-p@ssw0rd!"

	srv := newAuthServer(t, testDataDir, testUser, testPass)
	t.Logf("Authenticated file server at %s", srv.URL)

	repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()))

	t.Run("download succeeds with valid credentials", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		creds := &credv1.WgetCredentials{
			Type:     runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			Username: testUser,
			Password: testPass,
		}

		b, err := repo.DownloadResource(t.Context(), resource, creds)
		r.NoError(err)
		assert.Equal(t, "Hello, World!\n", string(readBlob(t, b)))
	})

	t.Run("download fails without credentials", func(t *testing.T) {
		t.Parallel()

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.ErrorContains(t, readError(t, b), "status 401")
	})

	t.Run("download fails with wrong credentials", func(t *testing.T) {
		t.Parallel()

		resource := wgetResource(t, map[string]any{
			"url": srv.URL + "/hello.txt",
		})

		creds := &credv1.WgetCredentials{
			Type:     runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			Username: "wrong",
			Password: "wrong",
		}

		b, err := repo.DownloadResource(t.Context(), resource, creds)
		require.NoError(t, err)
		assert.ErrorContains(t, readError(t, b), "status 401")
	})
}

func Test_Integration_WgetWithRedirects(t *testing.T) {
	t.Parallel()

	testDataDir := setupTestData(t)
	fileSrv := newFileServer(t, testDataDir)

	// Redirect server that redirects to the file server
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := fileSrv.URL + r.URL.Path
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirectSrv.Close)

	// Use a shared client that trusts both servers
	repo := repository.NewResourceRepository()

	t.Run("follows redirects by default", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		resource := wgetResource(t, map[string]any{
			"url": redirectSrv.URL + "/hello.txt",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)
		assert.Equal(t, "Hello, World!\n", string(readBlob(t, b)))
	})

	t.Run("stops at redirect when noRedirect is set", func(t *testing.T) {
		t.Parallel()

		resource := wgetResource(t, map[string]any{
			"url":        redirectSrv.URL + "/hello.txt",
			"noRedirect": true,
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.ErrorContains(t, readError(t, b), "status 307")
	})
}

func Test_Integration_WgetSchemeRegistration(t *testing.T) {
	t.Parallel()

	t.Run("scheme resolves versioned type", func(t *testing.T) {
		r := require.New(t)

		typ := runtime.NewVersionedType("wget", v1.Version)
		r.True(accessspec.Scheme.IsRegistered(typ))

		obj, err := accessspec.Scheme.NewObject(typ)
		r.NoError(err)

		wget, ok := obj.(*v1.Wget)
		r.True(ok)
		r.NotNil(wget)
	})

	t.Run("scheme resolves unversioned type", func(t *testing.T) {
		r := require.New(t)

		typ := runtime.NewUnversionedType("wget")
		r.True(accessspec.Scheme.IsRegistered(typ))
	})

	t.Run("round-trip through scheme convert", func(t *testing.T) {
		r := require.New(t)

		original := &v1.Wget{
			Type:       runtime.NewVersionedType("wget", v1.Version),
			URL:        "https://example.com/resource.tar.gz",
			MediaType:  "application/x-tar+gzip",
			Header:     map[string][]string{"Authorization": {"Bearer token"}},
			Verb:       "POST",
			Body:       []byte("request body"),
			NoRedirect: true,
		}

		data, err := json.Marshal(original, runtime.JSONOptions)
		r.NoError(err)

		raw := &runtime.Raw{
			Type: original.GetType(),
			Data: data,
		}

		converted := &v1.Wget{}
		r.NoError(accessspec.Scheme.Convert(raw, converted))

		assert.Equal(t, original.URL, converted.URL)
		assert.Equal(t, original.MediaType, converted.MediaType)
		assert.Equal(t, original.Header, converted.Header)
		assert.Equal(t, original.Verb, converted.Verb)
		assert.Equal(t, original.Body, converted.Body)
		assert.Equal(t, original.NoRedirect, converted.NoRedirect)
	})

	t.Run("JSON schema is available", func(t *testing.T) {
		r := require.New(t)

		schema := v1.Wget{}.JSONSchema()
		r.NotEmpty(schema)

		var parsed map[string]any
		r.NoError(json.Unmarshal(schema, &parsed))
		assert.Equal(t, "Wget", parsed["title"])

		props, ok := parsed["properties"].(map[string]any)
		r.True(ok)
		assert.Contains(t, props, "url")
		assert.Contains(t, props, "mediaType")
		assert.Contains(t, props, "header")
		assert.Contains(t, props, "verb")
		assert.Contains(t, props, "body")
		assert.Contains(t, props, "noRedirect")

		required, ok := parsed["required"].([]any)
		r.True(ok)
		assert.Contains(t, required, "type")
		assert.Contains(t, required, "url")
	})
}

func Test_Integration_WgetPluginRegistration(t *testing.T) {
	t.Parallel()

	// Verify the ResourceRepository satisfies BuiltinResourceRepository
	// by checking scheme is returned and types are registered.
	repo := repository.NewResourceRepository()
	scheme := repo.GetResourceRepositoryScheme()

	require.NotNil(t, scheme)

	for _, typ := range []runtime.Type{
		runtime.NewVersionedType("wget", v1.Version),
		runtime.NewUnversionedType("wget"),
	} {
		t.Run(fmt.Sprintf("scheme has type %s", typ), func(t *testing.T) {
			assert.True(t, scheme.IsRegistered(typ))

			obj, err := scheme.NewObject(typ)
			require.NoError(t, err)

			_, ok := obj.(*v1.Wget)
			assert.True(t, ok)
		})
	}

	// Verify GetTypes returns the expected types for plugin registry enumeration
	types := scheme.GetTypes()
	found := false
	for typ := range types {
		if strings.Contains(typ.Name, "Wget") {
			found = true
			break
		}
	}
	assert.True(t, found, "scheme should contain wget type")
}

// Test_Integration_WgetAuthExclusiveness verifies that the bearer token and
// basic auth are mutually exclusive.
func Test_Integration_WgetAuthExclusiveness(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get("Authorization")))
	}))
	t.Cleanup(srv.Close)

	repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()))

	tests := []struct {
		name     string
		creds    *credv1.WgetCredentials
		wantAuth string
	}{
		{
			name: "bearer token only",
			creds: &credv1.WgetCredentials{
				Type:          runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
				IdentityToken: "my-token",
			},
			wantAuth: "Bearer my-token",
		},
		{
			name: "basic auth only",
			creds: &credv1.WgetCredentials{
				Type:     runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
				Username: "user",
				Password: "pass",
			},
			wantAuth: "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass")),
		},
		{
			name: "both set: bearer token wins",
			creds: &credv1.WgetCredentials{
				Type:          runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
				Username:      "user",
				Password:      "pass",
				IdentityToken: "my-token",
			},
			wantAuth: "Bearer my-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resource := wgetResource(t, map[string]any{"url": srv.URL + "/resource"})
			b, err := repo.DownloadResource(t.Context(), resource, tt.creds)
			require.NoError(t, err)
			assert.Equal(t, tt.wantAuth, string(readBlob(t, b)))
		})
	}
}

// newCA generates a self-signed CA certificate and its private key.
func newCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "wget-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

// issueClientCert issues a client-auth leaf certificate signed by the given CA.
func issueClientCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "wget-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func Test_Integration_WgetMTLS(t *testing.T) {
	t.Parallel()

	ca, caKey := newCA(t)
	clientCertPEM, clientKeyPEM := issueClientCert(t, ca, caKey)

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "no client certificate", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("mtls-ok:" + r.Header.Get("Authorization")))
	}))
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCAPool,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// The client must trust the server's (self-signed) certificate.
	serverCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	t.Run("client certificate authenticates the request", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository()
		resource := wgetResource(t, map[string]any{"url": srv.URL + "/resource"})
		creds := &credv1.WgetCredentials{
			Type:                 runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			Certificate:          string(clientCertPEM),
			PrivateKey:           string(clientKeyPEM),
			CertificateAuthority: string(serverCertPEM),
		}

		b, err := repo.DownloadResource(t.Context(), resource, creds)
		require.NoError(t, err)
		assert.Equal(t, "mtls-ok:", string(readBlob(t, b)))
	})

	t.Run("client certificate composes with a bearer token", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository()
		resource := wgetResource(t, map[string]any{"url": srv.URL + "/resource"})
		creds := &credv1.WgetCredentials{
			Type:                 runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			IdentityToken:        "my-token",
			Certificate:          string(clientCertPEM),
			PrivateKey:           string(clientKeyPEM),
			CertificateAuthority: string(serverCertPEM),
		}

		b, err := repo.DownloadResource(t.Context(), resource, creds)
		require.NoError(t, err)
		assert.Equal(t, "mtls-ok:Bearer my-token", string(readBlob(t, b)))
	})

	t.Run("request without a client certificate is rejected", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()))
		resource := wgetResource(t, map[string]any{"url": srv.URL + "/resource"})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		require.Error(t, readError(t, b))
	})

	t.Run("credentials without a client certificate are rejected", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()))
		resource := wgetResource(t, map[string]any{"url": srv.URL + "/resource"})
		creds := &credv1.WgetCredentials{
			Type:          runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			IdentityToken: "my-token",
		}

		b, err := repo.DownloadResource(t.Context(), resource, creds)
		require.NoError(t, err)
		require.Error(t, readError(t, b))
	})
}
