package repository_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	slogcontext "github.com/veqryn/slog-context"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/wget/repository"
)

const (
	// transientPayloadSize is large enough that the abort lands mid-body after
	// the response headers (and some data frames) reached the client.
	transientPayloadSize = 4 << 20
	// transientAbortAfter is how many body bytes an aborted GET sends before
	// the stream is reset.
	transientAbortAfter = 1 << 20
)

// transientPayload returns deterministic, non-repeating-looking content.
func transientPayload() []byte {
	p := make([]byte, transientPayloadSize)
	for i := range p {
		p[i] = byte(i*31 + i>>8 + i>>16)
	}
	return p
}

// streamResetServer counts the requests of a server built by
// newStreamResetServer.
type streamResetServer struct {
	*httptest.Server
	// heads counts HEAD requests; sends counts all other requests.
	heads, sends atomic.Int32
}

// newStreamResetServer starts a TLS server speaking HTTP/2 that serves payload
// with a Content-Length and no checksum header, like Nexus behind CloudFront.
// Non-HEAD requests for which abort returns true write transientAbortAfter
// bytes and then panic with http.ErrAbortHandler, which makes the HTTP/2 server
// reset the stream with INTERNAL_ERROR: the client sees "stream error: stream
// ID N; INTERNAL_ERROR; received from peer" in the middle of the body.
func newStreamResetServer(t *testing.T, payload []byte, abort func(send int32) bool) *streamResetServer {
	t.Helper()
	s := &streamResetServer{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor, "the client must talk HTTP/2 to reproduce RST_STREAM")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if r.Method == http.MethodHead {
			s.heads.Add(1)
			return
		}
		if abort(s.sends.Add(1)) {
			_, _ = w.Write(payload[:transientAbortAfter])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(payload)
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// captureWarnings returns a context whose slog-context logger records
// warnings into the returned buffer.
func captureWarnings(t *testing.T) (context.Context, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return slogcontext.NewCtx(t.Context(), logger), buf
}

// syncBuffer is a bytes.Buffer safe for concurrent writes by a slog handler.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// productionLikeClient builds the client the CLI wires into the wget resource
// repository (ocmhttp.New with its retry transport), trusting srv's certificate.
func productionLikeClient(srv *httptest.Server) *http.Client {
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return ocmhttp.New(ocmhttp.WithConfig(&httpv1alpha1.Config{
		TLSConfig: httpv1alpha1.TLSConfig{RootCAsPEM: string(caPEM)},
	}))
}

// TestProcessResourceDigest_TransientBodyFailure reproduces the customer
// failure "error reading resource for digest processing: stream error: stream
// ID 43; INTERNAL_ERROR; received from peer": an HTTP/2 stream reset after the
// response headers is not covered by the transport retry, so the digest
// processor itself has to download the resource again.
func TestProcessResourceDigest_TransientBodyFailure(t *testing.T) {
	t.Parallel()
	payload := transientPayload()
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])

	newRepo := func(srv *httptest.Server, wait time.Duration) *repository.ResourceRepository {
		return repository.NewResourceRepository(repository.WithHTTPClient(productionLikeClient(srv)),
			repository.WithHTTPConfig(&httpv1alpha1.Config{Retry: fixedWait(wait)}))
	}

	t.Run("a stream reset mid-body is retried and the digest is computed", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(send int32) bool { return send == 1 })
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz?token=secret"})
		ctx, logs := captureWarnings(t)

		processed, err := newRepo(srv.Server, time.Millisecond).ProcessResourceDigest(ctx, resource, nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
		assert.Equal(t, "genericBlobDigest/v1", processed.Digest.NormalisationAlgorithm)
		assert.Equal(t, want, processed.Digest.Value)
		assert.Equal(t, int32(2), srv.sends.Load(), "the aborted GET is followed by exactly one successful GET")
		assert.Equal(t, int32(1), srv.heads.Load(), "one HEAD peeks for an advertised checksum")

		warnings := logs.String()
		assert.Equal(t, 1, strings.Count(warnings, "retrying download for digest processing"), warnings)
		assert.Contains(t, warnings, "attempt=1")
		assert.Contains(t, warnings, "INTERNAL_ERROR", "the retry must be caused by the stream reset")
		assert.NotContains(t, warnings, "secret", "the logged URL must not carry the query")
	})

	t.Run("a stream reset on every attempt fails after a bounded number of GETs and reports the error once", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(int32) bool { return true })
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})

		_, err := newRepo(srv.Server, time.Millisecond).ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, "INTERNAL_ERROR")
		assert.Contains(t, msg, "after 3 attempts")
		assert.Equal(t, 1, strings.Count(msg, "stream error: stream ID"),
			"the stream error must be reported once, not duplicated by Close: %s", msg)
		assert.Equal(t, int32(repository.DefaultRestartAttempts), srv.sends.Load(), "GETs must be bounded by the retry attempts")
		assert.Equal(t, int32(1), srv.heads.Load())
	})

	t.Run("retry.maxRetries of the HTTP configuration for the host bounds the downloads", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(int32) bool { return true })
		host := strings.TrimPrefix(srv.URL, "https://")
		cfg := &httpv1alpha1.Config{
			Retry: withMaxRetries(fixedWait(time.Millisecond), 5),
			Hosts: map[string]*httpv1alpha1.HostConfig{host: {Retry: &httpv1alpha1.RetryConfig{MaxRetries: new(1)}}},
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(productionLikeClient(srv.Server)),
			repository.WithHTTPConfig(cfg))
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})

		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "after 2 attempts")
		assert.Equal(t, int32(2), srv.sends.Load(), "the host's maxRetries: 1 allows one download after the first")
	})

	t.Run("retry.maxRetries -1 disables the retry", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(send int32) bool { return send == 1 })
		cfg := &httpv1alpha1.Config{Retry: withMaxRetries(fixedWait(time.Millisecond), -1)}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(productionLikeClient(srv.Server)),
			repository.WithHTTPConfig(cfg))
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})
		ctx, logs := captureWarnings(t)

		_, err := repo.ProcessResourceDigest(ctx, resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "INTERNAL_ERROR")
		assert.NotContains(t, err.Error(), "attempts")
		assert.Equal(t, int32(1), srv.sends.Load())
		assert.Empty(t, logs.String(), "no retry may be announced when the retry is disabled")
	})

	t.Run("a POST is never sent again and reports the stream error", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(int32) bool { return true })
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/export", "verb": http.MethodPost})
		ctx, logs := captureWarnings(t)

		_, err := newRepo(srv.Server, time.Hour).ProcessResourceDigest(ctx, resource, nil)
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, "stream error: stream ID")
		assert.Contains(t, msg, "INTERNAL_ERROR")
		assert.NotContains(t, msg, "cannot be read again")
		assert.NotContains(t, msg, "attempts")
		assert.Equal(t, int32(1), srv.sends.Load(), "a POST must be sent once")
		assert.Empty(t, logs.String(), "no retry may be announced for a POST")
	})

	t.Run("cancellation during the backoff reports the cancellation", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(int32) bool { return true })
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})
		ctx, cancel := context.WithCancel(t.Context())
		logCtx, logs := captureWarnings(t)
		ctx = slogcontext.NewCtx(ctx, slogcontext.FromCtx(logCtx))
		go func() {
			assert.Eventually(t, func() bool { return strings.Contains(logs.String(), "retrying") }, 10*time.Second, time.Millisecond)
			cancel()
		}()

		start := time.Now()
		_, err := newRepo(srv.Server, time.Hour).ProcessResourceDigest(ctx, resource, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "INTERNAL_ERROR", "the failure that led to the retry is kept")
		assert.Less(t, time.Since(start), time.Minute, "the backoff must stop on cancellation")
		assert.Equal(t, int32(1), srv.sends.Load())
	})

	for _, tc := range []struct {
		name   string
		client func(srv *httptest.Server) *http.Client
	}{
		{name: "ocmhttp client", client: func(*httptest.Server) *http.Client { return ocmhttp.New() }},
		// A plain client has no retry transport, so the cut body surfaces as a
		// bare io.ErrUnexpectedEOF without any ocmhttp marker.
		{name: "plain client", client: func(srv *httptest.Server) *http.Client { return srv.Client() }},
	} {
		t.Run("a connection cut mid-body over HTTP/1.1 is retried with the "+tc.name, func(t *testing.T) {
			t.Parallel()
			var heads, gets atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				if r.Method == http.MethodHead {
					heads.Add(1)
					return
				}
				if gets.Add(1) == 1 {
					_, _ = w.Write(payload[:transientAbortAfter])
					_ = http.NewResponseController(w).Flush()
					conn, _, err := http.NewResponseController(w).Hijack()
					if !assert.NoError(t, err) {
						return
					}
					_ = conn.Close()
					return
				}
				_, _ = w.Write(payload)
			}))
			t.Cleanup(srv.Close)
			repo := repository.NewResourceRepository(repository.WithHTTPClient(tc.client(srv)),
				repository.WithHTTPConfig(&httpv1alpha1.Config{Retry: fixedWait(time.Millisecond)}))
			resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})

			processed, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
			require.NoError(t, err)
			require.NotNil(t, processed.Digest)
			assert.Equal(t, want, processed.Digest.Value)
			assert.Equal(t, int32(2), gets.Load())
			assert.Equal(t, int32(1), heads.Load())
		})
	}

	t.Run("a pinned digest mismatch is not retried", func(t *testing.T) {
		t.Parallel()
		srv := newStreamResetServer(t, payload, func(int32) bool { return false })
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/large-artifact.tgz"})
		other := sha256.Sum256([]byte("other content"))
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  hex.EncodeToString(other[:]),
		}

		_, err := newRepo(srv.Server, time.Millisecond).ProcessResourceDigest(t.Context(), resource, nil)
		require.ErrorContains(t, err, "digest mismatch")
		assert.Equal(t, int32(1), srv.sends.Load(), "a digest mismatch is final and must not trigger another download")
	})

	t.Run("a 404 is not retried", func(t *testing.T) {
		t.Parallel()
		var gets atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				gets.Add(1)
			}
			http.NotFound(w, r)
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/missing.tgz"})

		_, err := newRepo(srv, time.Millisecond).ProcessResourceDigest(t.Context(), resource, nil)
		require.ErrorContains(t, err, "404")
		assert.Equal(t, int32(1), gets.Load(), "a 404 is final and must not trigger another download")
	})
}

// fixedWait returns a retry configuration whose waits between restarts are all d.
func fixedWait(d time.Duration) *httpv1alpha1.RetryConfig {
	w := typesv1.Duration(d)
	return &httpv1alpha1.RetryConfig{MinWait: &w, MaxWait: &w}
}

func withMaxRetries(rc *httpv1alpha1.RetryConfig, n int) *httpv1alpha1.RetryConfig {
	rc.MaxRetries = &n
	return rc
}

func TestRestartAttempts(t *testing.T) {
	t.Parallel()
	global := func(n int) *httpv1alpha1.Config {
		return &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{MaxRetries: new(n)}}
	}
	withHost := func(key string, n int) *httpv1alpha1.Config {
		cfg := global(5)
		cfg.Hosts = map[string]*httpv1alpha1.HostConfig{key: {Retry: &httpv1alpha1.RetryConfig{MaxRetries: new(n)}}}
		return cfg
	}

	tests := []struct {
		name string
		cfg  *httpv1alpha1.Config
		url  string
		want int
	}{
		{"no HTTP configuration", nil, "https://repo.example.com/a.tgz", repository.DefaultRestartAttempts},
		{"configuration without retry", &httpv1alpha1.Config{}, "https://repo.example.com/a.tgz", repository.DefaultRestartAttempts},
		{"retry without maxRetries", &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{}}, "https://repo.example.com/a.tgz", repository.DefaultRestartAttempts},
		{"maxRetries -1 disables the retry", global(-1), "https://repo.example.com/a.tgz", 1},
		{"maxRetries 0 retries until the context ends", global(0), "https://repo.example.com/a.tgz", math.MaxInt},
		{"maxRetries n allows n downloads after the first", global(4), "https://repo.example.com/a.tgz", 5},
		{"maxRetries math.MaxInt saturates instead of overflowing", global(math.MaxInt), "https://repo.example.com/a.tgz", math.MaxInt},
		{"host entry wins for its host", withHost("repo.example.com", 1), "https://repo.example.com/a.tgz", 2},
		{"host entry with port wins for that port", withHost("repo.example.com:8443", 1), "https://repo.example.com:8443/a.tgz", 2},
		{"host entry does not apply to other hosts", withHost("repo.example.com", 1), "https://other.example.com/a.tgz", 6},
		{"unparsable URL uses the global value", global(2), "://bad", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := repository.NewResourceRepository(repository.WithHTTPConfig(tc.cfg))
			assert.Equal(t, tc.want, repository.RestartAttempts(repo, tc.url))
		})
	}
}
