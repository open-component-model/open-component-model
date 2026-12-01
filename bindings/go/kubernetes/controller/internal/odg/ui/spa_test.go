package ui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testIndex  = "<!DOCTYPE html><html><body><div id=\"root\"></div></body></html>\n"
	testScript = "console.log('dashboard')\n"
)

// testBuild is a build of the dashboard as vite lays it out.
func testBuild() fstest.MapFS {
	return fstest.MapFS{
		"index.html":             {Data: []byte(testIndex)},
		"manifest.json":          {Data: []byte("{}\n")},
		"assets/index-1a2b3c.js": {Data: []byte(testScript)},
	}
}

// get asks a handler for a path the way a browser navigates (html) or a script fetches.
func get(t *testing.T, handler http.Handler, method, target string, html bool) (*http.Response, string) {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	if html {
		request.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	} else {
		request.Header.Set("Accept", "*/*")
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	t.Cleanup(func() { _ = response.Body.Close() })
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, string(body)
}

func TestHandlerServesTheBuild(t *testing.T) {
	handler := newHandler(testBuild())

	tests := []struct {
		name        string
		method      string
		target      string
		html        bool
		status      int
		body        string
		contentType string
		cache       string
	}{
		{
			name: "the root is the entry page", method: http.MethodGet, target: "/", html: true,
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "the root is the entry page for any client", method: http.MethodGet, target: "/",
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "the entry page by name is not redirected", method: http.MethodGet, target: "/index.html", html: true,
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "a hashed file never changes", method: http.MethodGet, target: "/assets/index-1a2b3c.js",
			status: http.StatusOK, body: testScript, contentType: "text/javascript; charset=utf-8", cache: cacheImmutable,
		},
		{
			name: "a file with a stable name is revalidated", method: http.MethodGet, target: "/manifest.json",
			status: http.StatusOK, body: "{}\n", contentType: "application/json", cache: cacheRevalidate,
		},
		{
			name: "head has no body", method: http.MethodHead, target: "/assets/index-1a2b3c.js",
			status: http.StatusOK, contentType: "text/javascript; charset=utf-8", cache: cacheImmutable,
		},
		{
			name: "a page of the dashboard is the entry page", method: http.MethodGet, target: "/component/details", html: true,
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "a directory of the build is a page of the dashboard", method: http.MethodGet, target: "/assets", html: true,
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "a script does not get a page for an unknown path", method: http.MethodGet, target: "/component/details",
			status: http.StatusNotFound,
		},
		{
			name: "a missing file is missing", method: http.MethodGet, target: "/assets/index-ffffff.js", html: true,
			status: http.StatusNotFound,
		},
		{
			name: "an unknown path of the API is missing", method: http.MethodGet, target: "/api/v2/x", html: true,
			status: http.StatusNotFound,
		},
		{
			name: "the API root is missing", method: http.MethodGet, target: "/api", html: true,
			status: http.StatusNotFound,
		},
		{
			name: "an unknown path of the login is missing", method: http.MethodGet, target: "/auth/oidc/unknown", html: true,
			status: http.StatusNotFound,
		},
		{
			name: "a path cannot leave the build", method: http.MethodGet, target: "/assets/../../index.html", html: true,
			status: http.StatusOK, body: testIndex, contentType: "text/html; charset=utf-8", cache: cacheRevalidate,
		},
		{
			name: "a write is refused", method: http.MethodPost, target: "/", html: true,
			status: http.StatusMethodNotAllowed,
		},
		{
			name: "a delete of a file is refused", method: http.MethodDelete, target: "/assets/index-1a2b3c.js",
			status: http.StatusMethodNotAllowed,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response, body := get(t, handler, test.method, test.target, test.html)

			require.Equal(t, test.status, response.StatusCode)
			if test.status != http.StatusOK {
				assert.NotContains(t, body, "root", "an error must not carry the entry page")
				return
			}
			assert.Equal(t, test.body, body)
			assert.Equal(t, test.contentType, response.Header.Get("Content-Type"))
			assert.Equal(t, test.cache, response.Header.Get("Cache-Control"))
			assert.Equal(t, "nosniff", response.Header.Get("X-Content-Type-Options"))
		})
	}
}

func TestHandlerWithoutEntryPage(t *testing.T) {
	handler := newHandler(fstest.MapFS{})

	response, _ := get(t, handler, http.MethodGet, "/", true)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)

	response, _ = get(t, handler, http.MethodGet, "/component", true)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
}
