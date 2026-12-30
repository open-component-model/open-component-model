package otlphttp

import (
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

var testSpans = []*tracepb.ResourceSpans{{
	ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "test-span"}}}},
}}

func parseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func writePEM(t *testing.T, name, blockType string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600))
	return path
}

// newClientCert returns a self-signed client certificate and its PEM files.
func newClientCert(t *testing.T) (cert *x509.Certificate, certFile, keyFile string) {
	t.Helper()
	r := require.New(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	r.NoError(err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "otlp-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	r.NoError(err)
	cert, err = x509.ParseCertificate(der)
	r.NoError(err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	r.NoError(err)
	return cert, writePEM(t, "cert.pem", "CERTIFICATE", der), writePEM(t, "key.pem", "PRIVATE KEY", keyDER)
}

func TestClient_UploadTraces(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "gzip"}[compressed], func(t *testing.T) {
			r := require.New(t)
			var got tracepb.TracesData
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, "/v1/traces", req.URL.Path)
				assert.Equal(t, "application/x-protobuf", req.Header.Get("Content-Type"))
				assert.Equal(t, "Bearer token", req.Header.Get("Authorization"))
				body := io.Reader(req.Body)
				if compressed {
					assert.Equal(t, "gzip", req.Header.Get("Content-Encoding"))
					zr, err := gzip.NewReader(req.Body)
					if !assert.NoError(t, err) {
						return
					}
					body = zr
				}
				data, err := io.ReadAll(body)
				assert.NoError(t, err)
				assert.NoError(t, proto.Unmarshal(data, &got))
			}))
			t.Cleanup(srv.Close)

			c, err := New(Config{
				Endpoint: parseURL(t, srv.URL+"/v1/traces"),
				Headers:  http.Header{"Authorization": {"Bearer token"}},
				Gzip:     compressed,
			})
			r.NoError(err)
			r.NoError(c.UploadTraces(t.Context(), testSpans))
			r.True(proto.Equal(&tracepb.TracesData{ResourceSpans: testSpans}, &got))
		})
	}
}

func TestClient_RetriesWithTheFullBody(t *testing.T) {
	r := require.New(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		assert.NotEmpty(t, data)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{Endpoint: parseURL(t, srv.URL)})
	r.NoError(err)
	r.NoError(c.UploadTraces(t.Context(), testSpans))
	r.Equal(int32(2), calls.Load())
}

func TestClient_TimeoutCoversRetries(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{Endpoint: parseURL(t, srv.URL), Timeout: 50 * time.Millisecond})
	r.NoError(err)
	r.ErrorContains(c.UploadTraces(t.Context(), testSpans), "cannot send spans")
}

func TestClient_ErrorsHoldNoCredential(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "bad key "+req.Header.Get("Api-Key"), http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{Endpoint: parseURL(t, srv.URL), Headers: http.Header{"Api-Key": {"s3cret"}}})
	r.NoError(err)
	err = c.UploadTraces(t.Context(), testSpans)
	r.ErrorContains(err, "401")
	r.NotContains(err.Error(), "s3cret")

	srv.Close()
	err = c.UploadTraces(t.Context(), testSpans)
	r.Error(err)
	r.NotContains(err.Error(), "s3cret")
}

func TestClient_DoesNotFollowRedirects(t *testing.T) {
	r := require.New(t)
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(srv.Close)

	c, err := New(Config{Endpoint: parseURL(t, srv.URL), Headers: http.Header{"Api-Key": {"s3cret"}}})
	r.NoError(err)
	r.ErrorContains(c.UploadTraces(t.Context(), testSpans), "307")
	r.False(reached.Load(), "the API key must not reach another host")
}

func TestClient_TLS(t *testing.T) {
	clientCert, certFile, keyFile := newClientCert(t)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCert)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes are expected
	srv.StartTLS()
	t.Cleanup(srv.Close)
	caFile := writePEM(t, "ca.pem", "CERTIFICATE", srv.Certificate().Raw)

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "private CA and client certificate", cfg: Config{CAFile: caFile, ClientCertFile: certFile, ClientKeyFile: keyFile}},
		{name: "no client certificate", cfg: Config{CAFile: caFile}, wantErr: true},
		{name: "unknown CA", cfg: Config{ClientCertFile: certFile, ClientKeyFile: keyFile}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tt.cfg.Endpoint = parseURL(t, srv.URL)
			c, err := New(tt.cfg)
			r.NoError(err)
			err = c.UploadTraces(t.Context(), testSpans)
			if tt.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
		})
	}
}

func TestNew_Invalid(t *testing.T) {
	_, certFile, keyFile := newClientCert(t)
	notPEM := filepath.Join(t.TempDir(), "not.pem")
	require.NoError(t, os.WriteFile(notPEM, []byte("x"), 0o600))
	https := parseURL(t, "https://c")

	tests := []struct {
		name        string
		cfg         Config
		errContains string
	}{
		{name: "no endpoint", errContains: "no OTLP endpoint"},
		{name: "certificates over http", cfg: Config{Endpoint: parseURL(t, "http://c"), CAFile: certFile}, errContains: "does not use https"},
		{name: "missing CA file", cfg: Config{Endpoint: https, CAFile: "missing.pem"}, errContains: "CA certificate"},
		{name: "CA file is not PEM", cfg: Config{Endpoint: https, CAFile: notPEM}, errContains: "CA certificate"},
		{name: "certificate without key", cfg: Config{Endpoint: https, ClientCertFile: certFile}, errContains: "both"},
		{name: "key without certificate", cfg: Config{Endpoint: https, ClientKeyFile: keyFile}, errContains: "both"},
		{name: "key is not PEM", cfg: Config{Endpoint: https, ClientCertFile: certFile, ClientKeyFile: notPEM}, errContains: "client certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg)
			require.ErrorContains(t, err, tt.errContains)
		})
	}
}
