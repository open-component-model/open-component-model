package download

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/http/redact"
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

	g := &httpGetter{client: http.DefaultClient, username: "user", password: "pass", baseURL: redact.SecretURL(repo.URL + "/charts")}

	require.NoError(t, g.get(t.Context(), redact.SecretURL(repo.URL+"/index.yaml"), io.Discard))
	require.True(t, gotAuth, "expected credentials on the repository host")

	require.NoError(t, g.get(t.Context(), redact.SecretURL(other.URL+"/mychart-0.1.0.tgz"), io.Discard))
	require.False(t, gotAuth, "expected no credentials on another host")
}

func TestHTTPGetter_RespectsClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	g := &httpGetter{client: &http.Client{Timeout: 10 * time.Millisecond}}
	require.Error(t, g.get(t.Context(), redact.SecretURL(srv.URL), io.Discard), "expected timeout error from the client")
}

func TestHTTPGetter_ErrorsDoNotPrintURLSecrets(t *testing.T) {
	withSecrets := func(serverURL string) string {
		return strings.Replace(serverURL, "http://", "http://user:s3cr3t@", 1) + "/charts/x-1.0.0.tgz?token=s3cr3t"
	}
	g := &httpGetter{client: http.DefaultClient}

	t.Run("failed request", func(t *testing.T) {
		r := require.New(t)
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()

		err := g.get(t.Context(), redact.SecretURL(withSecrets(srv.URL)), io.Discard)
		r.Error(err)
		r.NotContains(err.Error(), "s3cr3t")
		r.Contains(err.Error(), srv.URL+"/charts/x-1.0.0.tgz")
	})

	t.Run("error status", func(t *testing.T) {
		r := require.New(t)
		srv := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(srv.Close)

		_, err := g.download(t.Context(), redact.SecretURL(withSecrets(srv.URL)), t.TempDir(), true)
		r.Error(err)
		r.NotContains(err.Error(), "s3cr3t")
		r.Contains(err.Error(), srv.URL+"/charts/x-1.0.0.tgz")
	})

	t.Run("invalid url", func(t *testing.T) {
		r := require.New(t)

		_, err := g.download(t.Context(), "http://user:s3cr3t@exa mple.com/x-1.0.0.tgz?token=s3cr3t", t.TempDir(), false)
		r.Error(err)
		r.NotContains(err.Error(), "s3cr3t")
	})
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
		saved, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/signed-1.0.0.tgz"), dir, true)
		r.NoError(err)
		r.Equal(filepath.Join(dir, "signed-1.0.0.tgz"), saved)
		prov, err := os.ReadFile(saved + ".prov")
		r.NoError(err)
		r.True(bytes.Equal([]byte("prov"), prov))
	})

	t.Run("provenance file is not fetched unless requested", func(t *testing.T) {
		r := require.New(t)
		saved, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/signed-1.0.0.tgz"), t.TempDir(), false)
		r.NoError(err)
		r.NoFileExists(saved + ".prov")
	})

	t.Run("a chart without provenance file leaves no provenance file behind", func(t *testing.T) {
		r := require.New(t)
		saved, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/unsigned-1.0.0.tgz"), t.TempDir(), true)
		r.NoError(err)
		r.NoFileExists(saved + ".prov")
	})

	t.Run("a missing chart leaves no file behind", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		_, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/missing-1.0.0.tgz"), dir, true)
		r.ErrorContains(err, "404")
		entries, err := os.ReadDir(dir)
		r.NoError(err)
		r.Empty(entries)
	})

	t.Run("a URL that names no file is refused", func(t *testing.T) {
		_, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/.."), t.TempDir(), false)
		require.ErrorContains(t, err, "does not name a chart file")
	})

	t.Run("a provenance file that cannot be stored fails the download", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		// A directory in place of the provenance file makes storing it fail locally, while
		// the repository serves one.
		r.NoError(os.Mkdir(filepath.Join(dir, "signed-1.0.0.tgz.prov"), 0o700))
		_, err := g.download(t.Context(), redact.SecretURL(srv.URL+"/charts/signed-1.0.0.tgz"), dir, true)
		r.ErrorContains(err, "error storing provenance file")
	})

	t.Run("a failure of the local file is not a missing provenance file", func(t *testing.T) {
		r := require.New(t)
		err := g.get(t.Context(), redact.SecretURL(srv.URL+"/charts/signed-1.0.0.tgz.prov"), localFile{failingWriter{}})
		r.ErrorIs(err, errLocalWrite)
		r.NotErrorIs(err, errNoRemoteProvenance)
	})
}

// failingWriter stands for the local file whose writes fail, e.g. on a full disk.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }
