package download

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHTTPGetter_SendsCredentialsToTheRepositoryHostOnly(t *testing.T) {
	var gotAuth bool
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _, gotAuth = r.BasicAuth()
	})
	repo := httptest.NewServer(handler)
	t.Cleanup(repo.Close)
	other := httptest.NewServer(handler)
	t.Cleanup(other.Close)

	g := &httpGetter{client: http.DefaultClient, username: "user", password: "pass", baseURL: repo.URL + "/charts"}

	require.NoError(t, g.get(t.Context(), repo.URL+"/index.yaml", io.Discard))
	require.True(t, gotAuth, "expected credentials on the repository host")

	require.NoError(t, g.get(t.Context(), other.URL+"/mychart-0.1.0.tgz", io.Discard))
	require.False(t, gotAuth, "expected no credentials on another host")
}

func TestHTTPGetter_RespectsClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	g := &httpGetter{client: &http.Client{Timeout: 10 * time.Millisecond}}
	require.Error(t, g.get(t.Context(), srv.URL, io.Discard), "expected timeout error from the client")
}

func TestHTTPGetter_Download(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/charts/signed-1.0.0.tgz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("chart")) })
	mux.HandleFunc("/charts/signed-1.0.0.tgz.prov", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("prov")) })
	mux.HandleFunc("/charts/unsigned-1.0.0.tgz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("chart")) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	g := &httpGetter{client: http.DefaultClient}

	t.Run("chart and provenance file are stored under the name of the URL", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		saved, err := g.download(t.Context(), srv.URL+"/charts/signed-1.0.0.tgz", dir, true)
		r.NoError(err)
		r.Equal(filepath.Join(dir, "signed-1.0.0.tgz"), saved)
		prov, err := os.ReadFile(saved + ".prov")
		r.NoError(err)
		r.True(bytes.Equal([]byte("prov"), prov))
	})

	t.Run("provenance file is not fetched unless requested", func(t *testing.T) {
		r := require.New(t)
		saved, err := g.download(t.Context(), srv.URL+"/charts/signed-1.0.0.tgz", t.TempDir(), false)
		r.NoError(err)
		r.NoFileExists(saved + ".prov")
	})

	t.Run("a chart without provenance file leaves no provenance file behind", func(t *testing.T) {
		r := require.New(t)
		saved, err := g.download(t.Context(), srv.URL+"/charts/unsigned-1.0.0.tgz", t.TempDir(), true)
		r.NoError(err)
		r.NoFileExists(saved + ".prov")
	})

	t.Run("a missing chart leaves no file behind", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		_, err := g.download(t.Context(), srv.URL+"/charts/missing-1.0.0.tgz", dir, true)
		r.ErrorContains(err, "404")
		entries, err := os.ReadDir(dir)
		r.NoError(err)
		r.Empty(entries)
	})

	t.Run("a URL that names no file is refused", func(t *testing.T) {
		_, err := g.download(t.Context(), srv.URL+"/charts/..", t.TempDir(), false)
		require.ErrorContains(t, err, "does not name a chart file")
	})

	t.Run("a provenance file that cannot be stored fails the download", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		// A directory in place of the provenance file makes storing it fail locally, while
		// the repository serves one.
		r.NoError(os.Mkdir(filepath.Join(dir, "signed-1.0.0.tgz.prov"), 0o700))
		_, err := g.download(t.Context(), srv.URL+"/charts/signed-1.0.0.tgz", dir, true)
		r.ErrorContains(err, "error storing provenance file")
	})

	t.Run("a failure of the local file is not a missing provenance file", func(t *testing.T) {
		r := require.New(t)
		err := g.get(t.Context(), srv.URL+"/charts/signed-1.0.0.tgz.prov", localFile{failingWriter{}})
		r.ErrorIs(err, errLocalWrite)
		r.NotErrorIs(err, errNoRemoteProvenance)
	})
}

// failingWriter stands for the local file whose writes fail, e.g. on a full disk.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// A chart repository may redirect to a presigned URL; a failure to fetch it must
// not put its signature into the error.
func TestHTTPGetter_RedirectTargetIsRedactedInErrors(t *testing.T) {
	const secret = "S3CR3T-canary"

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	repo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, deadURL+"/chart.tgz?X-Amz-Signature="+secret, http.StatusFound)
	}))
	t.Cleanup(repo.Close)

	g := &httpGetter{client: http.DefaultClient}
	err := g.get(t.Context(), repo.URL+"/chart.tgz", io.Discard)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.Contains(t, err.Error(), deadURL+"/chart.tgz?X-Amz-Signature=REDACTED")
}

// net/http puts an unparsable redirect Location verbatim into the cause text.
func TestHTTPGetter_MalformedRedirectLocationIsRedactedInErrors(t *testing.T) {
	const secret = "S3CR3T-canary"

	repo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://bucket.s3/chart.tgz?X-Amz-Signature="+secret+"#%zz")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(repo.Close)

	g := &httpGetter{client: http.DefaultClient}
	err := g.get(t.Context(), repo.URL+"/chart.tgz", io.Discard)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
}
