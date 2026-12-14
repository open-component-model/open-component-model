package retry

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	resumeSize    = 4 << 20
	resumeAbortAt = 1 << 20
)

// abortingWriter aborts the response (RST_STREAM INTERNAL_ERROR over HTTP/2)
// once limit bytes of the body were written.
type abortingWriter struct {
	http.ResponseWriter
	limit int
}

func (w *abortingWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		n, _ := w.ResponseWriter.Write(p[:w.limit])
		_ = http.NewResponseController(w.ResponseWriter).Flush()
		w.limit -= n
		panic(http.ErrAbortHandler)
	}
	w.limit -= len(p)
	return w.ResponseWriter.Write(p)
}

type resumeServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
}

func (s *resumeServer) seen() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.requests...)
}

// newResumeServer serves content over TLS HTTP/2 with http.ServeContent, which
// honours Range and If-Match. abort and status decide per request (1-based)
// whether the body is cut and whether a bare status is answered instead.
func newResumeServer(t *testing.T, content []byte, etag func(n int) string, abort func(n int) bool, ignoreRange bool, status ...func(n int) int) *resumeServer {
	t.Helper()
	s := &resumeServer{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.Clone(r.Context()))
		n := len(s.requests)
		s.mu.Unlock()
		if len(status) > 0 {
			if code := status[0](n); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		if ignoreRange {
			r.Header.Del("Range")
		}
		w.Header().Set("ETag", etag(n))
		if abort(n) {
			w = &abortingWriter{ResponseWriter: w, limit: resumeAbortAt}
		}
		http.ServeContent(w, r, "artifact.tgz", time.Time{}, bytes.NewReader(content))
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func resumeClient(srv *resumeServer, maxRetries int) *http.Client {
	return &http.Client{Transport: &Transport{
		Base:   srv.Client().Transport,
		Policy: func() Policy { return NewGenericPolicy(maxRetries, time.Millisecond, time.Millisecond) },
	}}
}

func TestResumingBody(t *testing.T) {
	t.Parallel()
	content := make([]byte, resumeSize)
	_, _ = rand.Read(content)
	want := sha256.Sum256(content)
	sameETag := func(int) string { return `"v1"` }

	get := func(t *testing.T, c *http.Client, url string) ([32]byte, int64, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		resp, err := c.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		h := sha256.New()
		n, err := io.Copy(h, resp.Body)
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		return sum, n, err
	}

	t.Run("a stream reset mid-body is resumed with a range request", func(t *testing.T) {
		t.Parallel()
		srv := newResumeServer(t, content, sameETag, func(n int) bool { return n == 1 }, false)

		sum, n, err := get(t, resumeClient(srv, 5), srv.URL+"/artifact.tgz")
		require.NoError(t, err)
		assert.Equal(t, int64(resumeSize), n)
		assert.Equal(t, want, sum, "resumed content must hash like the original")

		reqs := srv.seen()
		require.Len(t, reqs, 2)
		assert.Equal(t, 2, reqs[0].ProtoMajor)
		assert.Empty(t, reqs[0].Header.Get("Range"))
		assert.Equal(t, "bytes=1048576-", reqs[1].Header.Get("Range"), "only the rest is fetched")
		assert.Equal(t, `"v1"`, reqs[1].Header.Get("If-Match"))
	})

	t.Run("repeated resets are resumed until the policy gives up", func(t *testing.T) {
		t.Parallel()
		srv := newResumeServer(t, content, sameETag, func(int) bool { return true }, false)

		_, _, err := get(t, resumeClient(srv, 2), srv.URL+"/artifact.tgz")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "INTERNAL_ERROR", "the original read error is returned")
		assert.Len(t, srv.seen(), 3, "first request plus maxRetries resumes")
	})

	t.Run("maxRetries -1 disables resuming", func(t *testing.T) {
		t.Parallel()
		srv := newResumeServer(t, content, sameETag, func(n int) bool { return n == 1 }, false)

		_, n, err := get(t, resumeClient(srv, -1), srv.URL+"/artifact.tgz")
		require.Error(t, err)
		assert.Equal(t, int64(resumeAbortAt), n)
		assert.Len(t, srv.seen(), 1)
	})

	t.Run("a changed resource is not stitched together", func(t *testing.T) {
		t.Parallel()
		etag := func(n int) string { return `"v` + strings.Repeat("1", n) + `"` }
		srv := newResumeServer(t, content, etag, func(n int) bool { return n == 1 }, false)

		_, n, err := get(t, resumeClient(srv, 5), srv.URL+"/artifact.tgz")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "INTERNAL_ERROR")
		assert.Equal(t, int64(resumeAbortAt), n, "nothing of the changed content may be delivered")
		assert.Len(t, srv.seen(), 2, "a 412 is not retried")
	})

	t.Run("a 503 to the range request is retried by the policy", func(t *testing.T) {
		t.Parallel()
		unavailable := func(n int) int {
			if n == 2 {
				return http.StatusServiceUnavailable
			}
			return 0
		}
		srv := newResumeServer(t, content, sameETag, func(n int) bool { return n == 1 }, false, unavailable)

		sum, _, err := get(t, resumeClient(srv, 5), srv.URL+"/artifact.tgz")
		require.NoError(t, err)
		assert.Equal(t, want, sum)
		reqs := srv.seen()
		require.Len(t, reqs, 3)
		assert.Equal(t, "bytes=1048576-", reqs[2].Header.Get("Range"))
	})

	t.Run("a server without range support fails with the original error", func(t *testing.T) {
		t.Parallel()
		srv := newResumeServer(t, content, sameETag, func(n int) bool { return n == 1 }, true)

		_, n, err := get(t, resumeClient(srv, 5), srv.URL+"/artifact.tgz")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "INTERNAL_ERROR")
		assert.Equal(t, int64(resumeAbortAt), n)
		assert.Len(t, srv.seen(), 2, "a full 200 to a range request is not retried")
	})
}
