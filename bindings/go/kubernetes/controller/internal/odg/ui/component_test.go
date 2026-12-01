package ui

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// testRouter mounts routes on a mux, as the router of the service does.
type testRouter struct {
	*http.ServeMux

	untraced []string
}

var _ server.Router = (*testRouter)(nil)

func (r *testRouter) HandleUntraced(pattern string, handler http.Handler) {
	r.untraced = append(r.untraced, pattern)
	r.Handle(pattern, handler)
}

func (r *testRouter) Use(func(http.Handler) http.Handler) {}

// mount returns the routes of the component for a base URL, next to a route of the API.
func mount(t *testing.T, baseURL string) *testRouter {
	t.Helper()
	component, err := New(t.Context(), &server.Runtime{Environment: &server.Environment{
		ODG: &odgv1alpha1.Config{Server: &odgv1alpha1.Server{BaseURL: baseURL}},
	}})
	require.NoError(t, err)
	require.NotNil(t, component.Mount)
	assert.Nil(t, component.Run)
	assert.Nil(t, component.Ready)

	router := &testRouter{ServeMux: http.NewServeMux()}
	router.HandleFunc("GET /api/v2/scanners", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	require.NoError(t, component.Mount(router))
	return router
}

func TestComponentNeedsTheServerSection(t *testing.T) {
	_, err := New(t.Context(), &server.Runtime{Environment: &server.Environment{ODG: &odgv1alpha1.Config{}}})
	require.ErrorContains(t, err, "odg.config.ocm.software")
}

func TestComponentMountsUntracedRoutes(t *testing.T) {
	router := mount(t, "http://localhost:8082")

	assert.Equal(t, []string{"GET /dynamic/config.js", "GET /"}, router.untraced)
}

func TestConfigScript(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		body    string
	}{
		{
			name:    "a base URL",
			baseURL: "http://localhost:8082",
			body:    "window.REACT_APP_DELIVERY_SERVICE_API_URL = 'http://localhost:8082';\n",
		},
		{
			name:    "a trailing slash is not part of the base URL",
			baseURL: "https://odg.example.org/gear/",
			body:    "window.REACT_APP_DELIVERY_SERVICE_API_URL = 'https://odg.example.org/gear';\n",
		},
		{
			name:    "a quote cannot end the literal",
			baseURL: "https://odg.example.org/it's';alert(1);'",
			body:    `window.REACT_APP_DELIVERY_SERVICE_API_URL = 'https://odg.example.org/it\'s\';alert(1);\'';` + "\n",
		},
		{
			name:    "a backslash, a line end and a tag cannot leave the literal",
			baseURL: "https://odg.example.org/a\\b\nc\u2028d</script>",
			body:    `window.REACT_APP_DELIVERY_SERVICE_API_URL = 'https://odg.example.org/a\\b\nc\u2028d\x3c/script>';` + "\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := mount(t, test.baseURL)

			response, body := get(t, router, http.MethodGet, PathConfig, false)

			require.Equal(t, http.StatusOK, response.StatusCode)
			assert.Equal(t, test.body, body)
			assert.Equal(t, "text/javascript; charset=utf-8", response.Header.Get("Content-Type"))
			assert.Equal(t, cacheRevalidate, response.Header.Get("Cache-Control"))
			assert.Equal(t, "nosniff", response.Header.Get("X-Content-Type-Options"))

			response, body = get(t, router, http.MethodHead, PathConfig, false)
			require.Equal(t, http.StatusOK, response.StatusCode)
			assert.Empty(t, body)
		})
	}
}

func TestComponentLeavesTheAPIAlone(t *testing.T) {
	router := mount(t, "http://localhost:8082")

	tests := []struct {
		name   string
		method string
		target string
		status int
	}{
		{name: "a route of the API is the API's", method: http.MethodGet, target: "/api/v2/scanners", status: http.StatusNoContent},
		{name: "a write to the root is refused", method: http.MethodPost, target: "/", status: http.StatusMethodNotAllowed},
		{name: "a wrong method on the API is refused", method: http.MethodDelete, target: "/api/v2/scanners", status: http.StatusMethodNotAllowed},
		{name: "a write to the configuration is refused", method: http.MethodPut, target: PathConfig, status: http.StatusMethodNotAllowed},
		{name: "an unknown path of the API is missing", method: http.MethodGet, target: "/api/v2/x", status: http.StatusNotFound},
		{name: "an unknown script is missing", method: http.MethodGet, target: "/dynamic/other.js", status: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// As a browser navigating: the most the dashboard would answer.
			response, body := get(t, router, test.method, test.target, true)

			assert.Equal(t, test.status, response.StatusCode)
			assert.NotContains(t, body, "<html", "the API must never answer with a page")
			assert.NotContains(t, body, NotBuiltHint)
		})
	}
}
