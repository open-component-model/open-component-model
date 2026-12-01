//go:build !odg_ui

package ui

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStubSaysTheDashboardIsNotBuilt(t *testing.T) {
	require.False(t, Built)
	router := mount(t, "http://localhost:8082")

	response, body := get(t, router, http.MethodGet, "/", true)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, "UI not built; build with -tags odg_ui\n", body)
	assert.Equal(t, "text/plain; charset=utf-8", response.Header.Get("Content-Type"))

	response, body = get(t, router, http.MethodHead, "/", true)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Empty(t, body)

	// There is no dashboard to route in: no other path exists.
	response, body = get(t, router, http.MethodGet, "/component", true)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	assert.NotContains(t, body, NotBuiltHint)

	response, _ = get(t, Handler(), http.MethodPost, "/", true)
	assert.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
}
