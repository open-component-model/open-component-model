package httpverify

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		sources    []checksum.Source
		prefer     []checksum.Algorithm
		wantGETs   int32
	}{
		{name: "HEAD OK", headStatus: http.StatusOK, wantGETs: 1},
		{name: "stream source stops before checksum file", headStatus: http.StatusOK, sources: []checksum.Source{
			{Type: checksum.SourceHTTPHeader},
			{Type: checksum.SourceStream},
		}},
		{name: "HEAD transport failure"},
		{name: "trailing slash", path: "/resource/", headStatus: http.StatusOK},
		{name: "HEAD redirect refused", headStatus: http.StatusFound},
		{name: "HEAD bad request", headStatus: http.StatusBadRequest},
		{name: "HEAD unauthorized", headStatus: http.StatusUnauthorized},
		{name: "HEAD forbidden", headStatus: http.StatusForbidden},
		{name: "HEAD not found", headStatus: http.StatusNotFound},
		{name: "HEAD gone", headStatus: http.StatusGone},
		{name: "HEAD internal server error", headStatus: http.StatusInternalServerError},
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
			sources := tt.sources
			if sources == nil {
				sources = checksum.BuiltinSources()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == artifactPath {
					assert.Equal(t, http.MethodHead, r.Method)
					if tt.headStatus == 0 {
						// Abort the response so HEAD fails at the transport layer.
						panic(http.ErrAbortHandler)
					}
					if tt.headStatus == http.StatusFound {
						http.Redirect(w, r, "/elsewhere", http.StatusFound)
						return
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
				PeekRequest{
					URL:        srv.URL + artifactPath,
					Body:       tt.body,
					NoRedirect: tt.headStatus == http.StatusFound,
				},
				checksum.Policy{Sources: sources, OnMissing: checksum.Fail}, tt.prefer)
			require.NoError(t, err)
			assert.Equal(t, tt.wantGETs == 1, ok)
			assert.Equal(t, tt.wantGETs, fileGETs.Load())
		})
	}
}

func TestParseChecksumFile(t *testing.T) {
	t.Parallel()
	shaA := strings.Repeat("aa", 32)
	shaB := strings.Repeat("bb", 32)
	const limit = 4 << 10

	for _, tt := range []struct {
		name     string
		body     string
		artifact string
		want     string
		wantOK   bool
	}{
		{name: "bare hash", body: shaA + "\n", artifact: "app.tgz", want: shaA, wantOK: true},
		{name: "single sha256sum line", body: strings.ToUpper(shaA) + "  app.tgz\n", artifact: "app.tgz", want: shaA, wantOK: true},
		{name: "multi-line matches second entry", body: shaA + "  other.tgz\n" + shaB + "  app.tgz\n", artifact: "app.tgz", want: shaB, wantOK: true},
		{name: "multi-line binary mode and path prefix", body: shaA + " *other.tgz\n" + shaB + " *./dist/app.tgz\n", artifact: "app.tgz", want: shaB, wantOK: true},
		{name: "multi-line no matching entry", body: shaA + "  other.tgz\n" + shaB + "  third.tgz\n", artifact: "app.tgz"},
		{name: "multi-line conflicting hashes for same artifact", body: shaA + "  app.tgz\n" + shaB + "  ./app.tgz\n", artifact: "app.tgz"},
		{name: "multi-line truncated last line ignored", body: shaA + "  other.tgz\n" + strings.Repeat(" ", limit) + shaB + "  app.tgz", artifact: "app.tgz"},
		{name: "oversized prefix with unrelated first line rejected", body: shaA + "  other.tgz\n" + strings.Repeat(" ", limit), artifact: "app.tgz"},
		{name: "oversized prefix with matching first line accepted", body: shaA + "  app.tgz\n" + strings.Repeat(" ", limit), artifact: "app.tgz", want: shaA, wantOK: true},
		{name: "BSD format rejected", body: "SHA256 (app.tgz) = " + shaA + "\n", artifact: "app.tgz"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseChecksumFile([]byte(tt.body), limit, tt.artifact)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSanitizeURL(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "https://example.com/app.tgz", sanitizeURL("https://user:pass@example.com/app.tgz?token=secret#frag"))
	assert.Equal(t, "<invalid-url>", sanitizeURL("://user:pass@bad"))

	err := sanitizeError(&url.Error{Op: "Get", URL: "https://user:pass@example.com/app.tgz.sha256?token=secret", Err: io.EOF}, "https://example.com/app.tgz.sha256")
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, err.Error(), "user:pass")
	assert.Contains(t, err.Error(), "https://example.com/app.tgz.sha256")
}

func TestPeek_HeaderAuthRedirectGuard(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("ab", 32)
	policy := checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail}

	for _, tt := range []struct {
		name   string
		header map[string][]string
	}{
		{name: "Authorization", header: map[string][]string{"Authorization": {"Bearer secret"}}},
		{name: "lowercase authorization", header: map[string][]string{"authorization": {"Bearer secret"}}},
		{name: "Proxy-Authorization", header: map[string][]string{"Proxy-Authorization": {"Basic c2VjcmV0"}}},
		{name: "Cookie", header: map[string][]string{"Cookie": {"session=secret"}}},
	} {
		t.Run("refuses downgrade redirect/"+tt.name, func(t *testing.T) {
			t.Parallel()
			var plainHits atomic.Int32
			plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plainHits.Add(1)
				_, _ = io.WriteString(w, sha)
			}))
			t.Cleanup(plain.Close)

			tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/resource":
					w.WriteHeader(http.StatusOK)
				case "/resource.sha256":
					http.Redirect(w, r, plain.URL+"/downgraded.sha256", http.StatusFound)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(tlsSrv.Close)

			_, ok, err := Peek(t.Context(), tlsSrv.Client(), nil, PeekRequest{
				URL:    tlsSrv.URL + "/resource",
				Header: tt.header,
			}, policy, nil)
			require.NoError(t, err)
			assert.False(t, ok, "checksum file redirect must be refused when auth headers are present")
			assert.Zero(t, plainHits.Load(), "redirect target must not be contacted")
		})
	}

	t.Run("direct authenticated checksum file succeeds", func(t *testing.T) {
		t.Parallel()
		var gotAuth atomic.Value
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/resource":
				w.WriteHeader(http.StatusOK)
			case "/resource.sha256":
				gotAuth.Store(r.Header.Get("Authorization"))
				_, _ = io.WriteString(w, sha)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(tlsSrv.Close)

		got, ok, err := Peek(t.Context(), tlsSrv.Client(), nil, PeekRequest{
			URL:    tlsSrv.URL + "/resource",
			Header: map[string][]string{"Authorization": {"Bearer secret"}},
		}, policy, nil)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, sha, got.Value)
		assert.Equal(t, "Bearer secret", gotAuth.Load())
	})
}

// A HEAD that fails on a presigned redirect target must not log its signature.
// Not parallel: it swaps the default slog logger.
func TestPeekRedactsFailedRedirectTargetInLogs(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, deadURL+"/blob?X-Amz-Signature="+secret, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	_, _, err := Peek(t.Context(), srv.Client(), nil,
		PeekRequest{URL: srv.URL + "/asset"},
		checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Compute}, nil)
	r.NoError(err)
	r.Contains(logs.String(), "HEAD failed")
	r.NotContains(logs.String(), secret)
}

func TestPeekUnparsableURLDoesNotLeak(t *testing.T) {
	const secret = "S3CR3T-canary"
	_, _, err := Peek(t.Context(), http.DefaultClient, nil,
		PeekRequest{URL: "https://user:" + secret + "@host/%zz?token=" + secret},
		checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail}, nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
}
