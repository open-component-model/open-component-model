//go:build odg_ui

package ui

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedDashboard(t *testing.T) {
	require.True(t, Built)
	router := mount(t, "http://localhost:8082")

	index, err := fs.ReadFile(dist, "dist/index.html")
	require.NoError(t, err)
	require.Contains(t, string(index), `<div id="root">`)
	require.Contains(t, string(index), `src="/dynamic/config.js"`, "the page must load its configuration from the service")

	t.Run("the entry page is served at the root", func(t *testing.T) {
		response, body := get(t, router, http.MethodGet, "/", true)
		require.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, string(index), body)
		assert.Equal(t, "text/html; charset=utf-8", response.Header.Get("Content-Type"))
		assert.Equal(t, cacheRevalidate, response.Header.Get("Cache-Control"))
	})

	t.Run("the entry page is served for a page of the dashboard", func(t *testing.T) {
		response, body := get(t, router, http.MethodGet, "/component/ocm.software/demo", true)
		require.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, string(index), body)
		assert.Equal(t, cacheRevalidate, response.Header.Get("Cache-Control"))
	})

	t.Run("every script the entry page names is served with its type", func(t *testing.T) {
		scripts, err := fs.Glob(dist, "dist/assets/*.js")
		require.NoError(t, err)
		require.NotEmpty(t, scripts, "the build has no script")

		named := 0
		for _, script := range scripts {
			target := strings.TrimPrefix(script, "dist")
			if strings.Contains(string(index), strings.TrimPrefix(target, "/")) {
				named++
			}
			content, err := fs.ReadFile(dist, script)
			require.NoError(t, err)

			response, body := get(t, router, http.MethodGet, target, false)
			require.Equal(t, http.StatusOK, response.StatusCode, target)
			assert.Equal(t, "text/javascript; charset=utf-8", response.Header.Get("Content-Type"), target)
			assert.Equal(t, cacheImmutable, response.Header.Get("Cache-Control"), target)
			assert.Len(t, body, len(content), target)
		}
		assert.Positive(t, named, "the entry page names none of the scripts of the build")
	})

	t.Run("the rest of the service is not the dashboard", func(t *testing.T) {
		response, _ := get(t, router, http.MethodPost, "/", true)
		assert.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)

		response, body := get(t, router, http.MethodGet, "/api/v2/x", true)
		assert.Equal(t, http.StatusNotFound, response.StatusCode)
		assert.NotEqual(t, string(index), body)

		response, body = get(t, router, http.MethodGet, PathConfig, false)
		require.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, "window.REACT_APP_DELIVERY_SERVICE_API_URL = 'http://localhost:8082';\n", body)
	})
}
