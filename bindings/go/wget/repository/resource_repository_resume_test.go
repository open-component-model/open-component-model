package repository_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/repository"
)

// cutAfterWriter aborts the response once limit bytes of the body were
// written. Over HTTP/2 the client then sees "stream error: stream ID N;
// INTERNAL_ERROR; received from peer", as from a CDN that resets the stream.
type cutAfterWriter struct {
	http.ResponseWriter
	limit int
}

func (w *cutAfterWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		_, _ = w.ResponseWriter.Write(p[:w.limit])
		_ = http.NewResponseController(w.ResponseWriter).Flush()
		panic(http.ErrAbortHandler)
	}
	w.limit -= len(p)
	return w.ResponseWriter.Write(p)
}

// TestProcessResourceDigest_ResumesStreamReset covers a download without a
// source-advertised checksum (so the digest processor downloads and hashes the
// body) whose HTTP/2 stream is reset mid-body. The digest processor reads the
// body once; the OCM HTTP client resumes it with a range request, so only the
// missing part is fetched again.
func TestProcessResourceDigest_ResumesStreamReset(t *testing.T) {
	t.Parallel()
	const size, cutAt = 4 << 20, 1 << 20
	content := make([]byte, size)
	_, _ = rand.Read(content)
	sum := sha256.Sum256(content)

	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		if r.Method == http.MethodGet {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			first := len(ranges) == 1
			mu.Unlock()
			if first {
				w = &cutAfterWriter{ResponseWriter: w, limit: cutAt}
			}
		}
		http.ServeContent(w, r, "large-artifact.tgz", time.Time{}, bytes.NewReader(content))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	client := ocmhttp.New(ocmhttp.WithConfig(&httpv1alpha1.Config{TLSConfig: httpv1alpha1.TLSConfig{RootCAsPEM: caPEM}}))
	repo := repository.NewResourceRepository(repository.WithHTTPClient(client))

	resource := &descruntime.Resource{
		ElementMeta: descruntime.ElementMeta{ObjectMeta: descruntime.ObjectMeta{Name: "large-artifact", Version: "1.0.0"}},
		Type:        "blob",
		Access: &runtime.Raw{
			Type: runtime.NewVersionedType("wget", "v1"),
			Data: []byte(`{"type":"wget/v1","url":"` + srv.URL + `/large-artifact.tgz"}`),
		},
	}
	processed, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
	require.NoError(t, err)
	require.NotNil(t, processed.Digest)
	assert.Equal(t, hex.EncodeToString(sum[:]), processed.Digest.Value)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"", "bytes=1048576-"}, ranges, "one full GET, then only the missing part")
}
