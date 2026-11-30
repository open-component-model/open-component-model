package httpserver_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
)

// protocolHandler answers with the protocol of the request.
var protocolHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, r.Proto)
})

// serve runs a server for handler on a free local port until the test ends, or until
// the returned stop function is called, which returns what the server returned.
func serve(t *testing.T, handler http.Handler, keyPair *httpserver.TLS, grace time.Duration) (addr string, stop func() error) {
	t.Helper()
	listener, err := httpserver.Listen(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- httpserver.ServeListener(ctx, httpserver.New(listener.Addr().String(), handler), listener, keyPair, grace)
	}()
	stopped := false
	stop = func() error {
		stopped = true
		cancel()
		return <-result
	}
	t.Cleanup(func() {
		if !stopped {
			assert.NoError(t, stop())
		}
	})
	return listener.Addr().String(), stop
}

func get(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// keyPair writes a self-signed certificate for 127.0.0.1 and its key into files.
func keyPair(t *testing.T) (*httpserver.TLS, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "httpserver test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	files := &httpserver.TLS{CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")}
	require.NoError(t, os.WriteFile(files.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(files.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return files, pool
}

func TestCleartextProtocols(t *testing.T) {
	addr, _ := serve(t, protocolHandler, nil, time.Second)

	t.Run("an HTTP/1.1 client is served HTTP/1.1", func(t *testing.T) {
		transport := &http.Transport{}
		t.Cleanup(transport.CloseIdleConnections)
		response := get(t, &http.Client{Transport: transport}, "http://"+addr)
		require.Equal(t, 1, response.ProtoMajor)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, "HTTP/1.1", string(body))
	})

	t.Run("a client that starts with HTTP/2 is served HTTP/2", func(t *testing.T) {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		transport := &http.Transport{Protocols: protocols}
		t.Cleanup(transport.CloseIdleConnections)
		response := get(t, &http.Client{Transport: transport}, "http://"+addr)
		require.Equal(t, 2, response.ProtoMajor)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, "HTTP/2.0", string(body))
	})
}

func TestTLSProtocols(t *testing.T) {
	files, roots := keyPair(t)
	addr, _ := serve(t, protocolHandler, files, time.Second)

	t.Run("a TLS client that asks for HTTP/2 is served HTTP/2", func(t *testing.T) {
		transport := &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
		}
		t.Cleanup(transport.CloseIdleConnections)
		response := get(t, &http.Client{Transport: transport}, "https://"+addr)
		require.Equal(t, 2, response.ProtoMajor)
		require.Equal(t, "h2", response.TLS.NegotiatedProtocol)
	})

	t.Run("a TLS client that does not is served HTTP/1.1", func(t *testing.T) {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
		t.Cleanup(transport.CloseIdleConnections)
		response := get(t, &http.Client{Transport: transport}, "https://"+addr)
		require.Equal(t, 1, response.ProtoMajor)
	})

	t.Run("TLS 1.2 is accepted, older versions are not", func(t *testing.T) {
		dial := func(version uint16) error {
			dialer := tls.Dialer{Config: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: version}}
			conn, err := dialer.DialContext(t.Context(), "tcp", addr)
			if err != nil {
				return err
			}
			return conn.Close()
		}
		require.NoError(t, dial(tls.VersionTLS12))
		require.Error(t, dial(tls.VersionTLS11))
	})
}

func TestAKeyPairThatCannotBeReadFailsTheServer(t *testing.T) {
	listener, err := httpserver.Listen(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	missing := &httpserver.TLS{CertFile: filepath.Join(t.TempDir(), "tls.crt"), KeyFile: filepath.Join(t.TempDir(), "tls.key")}

	err = httpserver.ServeListener(t.Context(), httpserver.New("", protocolHandler), listener, missing, time.Second)
	require.ErrorIs(t, err, os.ErrNotExist)

	// The listener is closed: its address is free again.
	again, err := httpserver.Listen(t.Context(), listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, again.Close())
}

func TestServeFailsWhenTheAddressIsTaken(t *testing.T) {
	taken, err := httpserver.Listen(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = taken.Close() })

	err = httpserver.Serve(t.Context(), httpserver.New(taken.Addr().String(), protocolHandler), nil, time.Second)
	require.ErrorContains(t, err, "listen on")
}

func TestServeServesItsAddressUntilTheContextEnds(t *testing.T) {
	// A port that was free a moment ago: Serve opens its listener itself.
	probe, err := httpserver.Listen(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	addr := probe.Addr().String()
	require.NoError(t, probe.Close())

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- httpserver.Serve(ctx, httpserver.New(addr, protocolHandler), nil, time.Second) }()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr, http.NoBody)
		if !assert.NoError(c, err) {
			return
		}
		response, err := http.DefaultClient.Do(request)
		if assert.NoError(c, err) {
			assert.NoError(c, response.Body.Close())
		}
	}, 10*time.Second, 20*time.Millisecond)

	cancel()
	require.NoError(t, <-result)
}

// slowHandler tells when a request has arrived and answers when it is released or when
// the request is cancelled.
type slowHandler struct {
	arrived, release chan struct{}
	cancelled        chan error
}

func newSlowHandler() *slowHandler {
	return &slowHandler{arrived: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan error, 1)}
}

func (h *slowHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	close(h.arrived)
	select {
	case <-h.release:
		_, _ = io.WriteString(w, "done")
	case <-r.Context().Done():
		h.cancelled <- r.Context().Err()
	}
}

func TestShutdownWaitsForRunningRequests(t *testing.T) {
	r := require.New(t)
	handler := newSlowHandler()
	addr, stop := serve(t, handler, nil, 30*time.Second)

	type answer struct {
		body string
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr, http.NoBody)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		answered <- answer{body: string(body), err: err}
	}()
	<-handler.arrived

	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()

	// The server no longer accepts connections, and it is still waiting.
	r.Eventually(func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	}, 10*time.Second, 10*time.Millisecond)
	select {
	case err := <-stopped:
		r.Failf("the server stopped while a request was running", "result: %v", err)
	default:
	}

	close(handler.release)
	got := <-answered
	r.NoError(got.err)
	r.Equal("done", got.body)
	r.NoError(<-stopped)
}

func TestRequestsRunningAfterTheGraceAreCutOff(t *testing.T) {
	r := require.New(t)
	handler := newSlowHandler()
	addr, stop := serve(t, handler, nil, 50*time.Millisecond)

	failed := make(chan error, 1)
	go func() {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr, http.NoBody)
		if err != nil {
			failed <- err
			return
		}
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			_ = response.Body.Close()
		}
		failed <- err
	}()
	<-handler.arrived

	err := stop()
	r.ErrorIs(err, context.DeadlineExceeded)
	r.ErrorContains(err, "cut off")
	// The request was cancelled on the server and failed on the client.
	r.ErrorIs(<-handler.cancelled, context.Canceled)
	r.Error(<-failed)
}
