package httpverify

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/wget/checksum"
)

func TestPeek_ChecksumFileGuards(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		path       string
		headStatus int
		body       []byte
		prefer     []checksum.Algorithm
		wantGETs   int32
	}{
		{name: "HEAD OK", headStatus: http.StatusOK, wantGETs: 1},
		{name: "HEAD transport failure"},
		{name: "trailing slash", path: "/resource/", headStatus: http.StatusOK},
		{name: "HEAD unauthorized", headStatus: http.StatusUnauthorized},
		{name: "HEAD forbidden", headStatus: http.StatusForbidden},
		{name: "HEAD not found", headStatus: http.StatusNotFound},
		{name: "HEAD gone", headStatus: http.StatusGone},
		{name: "HEAD not supported", headStatus: http.StatusMethodNotAllowed, wantGETs: 1},
		{name: "HEAD not implemented", headStatus: http.StatusNotImplemented, wantGETs: 1},
		{name: "request body", headStatus: http.StatusOK, body: []byte("selector")},
		{name: "SHA-256 excluded", headStatus: http.StatusOK, prefer: []checksum.Algorithm{checksum.SHA512}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var fileGETs atomic.Int32
			artifactPath := tt.path
			if artifactPath == "" {
				artifactPath = "/resource"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == artifactPath {
					assert.Equal(t, http.MethodHead, r.Method)
					if tt.headStatus == 0 {
						// Abort the response so HEAD fails at the transport layer.
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(tt.headStatus)
					return
				}
				assert.Equal(t, "/resource.sha256", r.URL.Path)
				assert.Equal(t, http.MethodGet, r.Method)
				fileGETs.Add(1)
				_, _ = io.WriteString(w, strings.Repeat("ab", 32))
			}))
			t.Cleanup(srv.Close)
			_, ok, err := Peek(t.Context(), srv.Client(), nil,
				PeekRequest{URL: srv.URL + artifactPath, Body: tt.body},
				checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail}, tt.prefer)
			require.NoError(t, err)
			assert.Equal(t, tt.wantGETs == 1, ok)
			assert.Equal(t, tt.wantGETs, fileGETs.Load())
		})
	}
}
