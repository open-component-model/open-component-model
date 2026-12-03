package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// syncBuffer is a buffer several goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs makes the default logger write to a buffer for the test. Tests that use
// it do not run in parallel.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// answer returns a handler that answers with the given text.
func answer(text string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, text) })
}

// do sends a request to a handler and returns the answer.
func do(t *testing.T, handler http.Handler, method, target string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func TestRouterServesWhatComponentsMount(t *testing.T) {
	logs := captureLogs(t)
	routes := new(router)

	t.Run("nothing is served before the routes are built", func(t *testing.T) {
		response := do(t, routes, http.MethodGet, "/api/v2/scanners")
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
		require.Contains(t, response.Body.String(), "the service is starting")
	})

	var order []string
	note := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name+" sees "+r.Pattern)
				next.ServeHTTP(w, r)
			})
		}
	}
	routes.mounting("apiv2")
	routes.Handle("GET /api/v2/scanners", answer("scanners"))
	routes.HandleFunc("GET /api/v2/scan-tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "task "+r.PathValue("id"))
	})
	routes.Use(note("first"))
	routes.mounting("ui")
	routes.HandleUntraced("GET /api/v2/openapi.yaml", answer("openapi: 3.0.3"))
	routes.HandleUntraced("GET /", answer("index"))
	// A middleware guards every route, also those mounted before it was added.
	routes.Use(note("second"))
	require.NoError(t, routes.build(&odgv1alpha1.Server{}))

	t.Run("a traced route is served, logged and passes the middlewares in order", func(t *testing.T) {
		order = nil
		response := do(t, routes, http.MethodGet, "/api/v2/scan-tasks/42")
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, "task 42", response.Body.String())
		require.Equal(t, []string{
			"first sees GET /api/v2/scan-tasks/{id}",
			"second sees GET /api/v2/scan-tasks/{id}",
		}, order)
		require.Contains(t, logs.String(), `msg=request method=GET path=/api/v2/scan-tasks/42 route="GET /api/v2/scan-tasks/{id}" status=200 bytes=7`)
	})

	t.Run("an untraced route passes the middlewares and is not logged", func(t *testing.T) {
		order = nil
		before := logs.String()
		response := do(t, routes, http.MethodGet, "/api/v2/openapi.yaml")
		require.Equal(t, "openapi: 3.0.3", response.Body.String())
		require.Equal(t, []string{"first sees GET /api/v2/openapi.yaml", "second sees GET /api/v2/openapi.yaml"}, order)
		require.Equal(t, before, logs.String())

		require.Equal(t, "index", do(t, routes, http.MethodGet, "/some/page").Body.String())
	})

	t.Run("a method no route has is answered by the router", func(t *testing.T) {
		order = nil
		response := do(t, routes, http.MethodDelete, "/api/v2/scanners")
		require.Equal(t, http.StatusMethodNotAllowed, response.Code)
		require.Empty(t, order)
	})

	t.Run("what is mounted too late is not served, and said so", func(t *testing.T) {
		routes.mounting("late")
		routes.Handle("GET /late", answer("late"))
		require.Contains(t, logs.String(), "a route was mounted after the routes were built and is not served")
		require.Contains(t, logs.String(), "component=late")
	})
}

func TestRouterRefusesWhatCannotBeServed(t *testing.T) {
	tests := []struct {
		name    string
		mount   func(r *router)
		wantErr string
	}{
		{
			name:    "an endpoint of the process",
			mount:   func(r *router) { r.Handle("GET /healthz", answer("mine")) },
			wantErr: `component "broken" mounts "GET /healthz", which belongs to the process`,
		},
		{
			name:    "an endpoint of the process, for every method and a host",
			mount:   func(r *router) { r.HandleUntraced("example.org/metrics", answer("mine")) },
			wantErr: `mounts "example.org/metrics", which belongs to the process`,
		},
		{
			name:    "the readiness endpoint",
			mount:   func(r *router) { r.HandleFunc("/ready", func(http.ResponseWriter, *http.Request) {}) },
			wantErr: `mounts "/ready", which belongs to the process`,
		},
		{
			name: "a pattern another component mounted",
			mount: func(r *router) {
				r.Handle("GET /api/v2/scanners", answer("one"))
				r.mounting("other")
				r.Handle("GET /api/v2/scanners", answer("two"))
			},
			wantErr: `component "other": cannot mount "GET /api/v2/scanners"`,
		},
		{
			name:    "a pattern that is none",
			mount:   func(r *router) { r.Handle("GET /tasks/{", answer("x")) },
			wantErr: `component "broken": cannot mount "GET /tasks/{"`,
		},
		{
			name:    "no handler",
			mount:   func(r *router) { r.Handle("GET /nothing", nil) },
			wantErr: `component "broken" mounts no handler on "GET /nothing"`,
		},
		{
			name:    "no middleware",
			mount:   func(r *router) { r.Use(nil) },
			wantErr: `component "broken" adds a nil middleware`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			routes := new(router)
			routes.mounting("broken")
			tc.mount(routes)
			require.ErrorContains(t, routes.build(&odgv1alpha1.Server{}), tc.wantErr)
			require.Equal(t, http.StatusServiceUnavailable, do(t, routes, http.MethodGet, "/").Code, "nothing is served when a route is refused")
		})
	}
}

func TestRouterAnswersCrossOriginRequests(t *testing.T) {
	var served int
	routes := new(router)
	routes.Handle("GET /api/v2/scanners", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		_, _ = io.WriteString(w, "scanners")
	}))
	require.NoError(t, routes.build(&odgv1alpha1.Server{
		BaseURL:        "https://odg.example.org/",
		AllowedOrigins: []string{"https://ui.example.org", "http://localhost:3000", "https://Portal.example.org:443/", "http://intranet.example.org:80"},
	}))

	t.Run("a preflight request of an allowed origin is answered without reaching a handler", func(t *testing.T) {
		served = 0
		response := do(t, routes, http.MethodOptions, "/api/v2/scanners",
			"Origin", "https://ui.example.org", "Access-Control-Request-Method", "PATCH", "Access-Control-Request-Headers", "content-type, authorization")
		require.Equal(t, http.StatusNoContent, response.Code)
		require.Equal(t, "https://ui.example.org", response.Header().Get("Access-Control-Allow-Origin"))
		require.Equal(t, "true", response.Header().Get("Access-Control-Allow-Credentials"))
		require.Equal(t, "GET, POST, PUT, PATCH, DELETE", response.Header().Get("Access-Control-Allow-Methods"))
		require.Equal(t, "content-type, authorization", response.Header().Get("Access-Control-Allow-Headers"))
		require.Equal(t, "600", response.Header().Get("Access-Control-Max-Age"))
		require.Contains(t, response.Header().Values("Vary"), "Origin")
		require.Empty(t, response.Header().Get("Access-Control-Expose-Headers"), "a preflight answer has no headers to expose")
		require.Zero(t, served)
	})

	t.Run("a request of an allowed origin gets the headers that let the page read the answer", func(t *testing.T) {
		for _, origin := range []string{"https://ui.example.org", "http://localhost:3000", "https://odg.example.org"} {
			response := do(t, routes, http.MethodGet, "/api/v2/scanners", "Origin", origin)
			require.Equal(t, "scanners", response.Body.String())
			require.Equal(t, origin, response.Header().Get("Access-Control-Allow-Origin"))
			require.Equal(t, "true", response.Header().Get("Access-Control-Allow-Credentials"))
			// What the page may read of the answer beside its body: the file name and
			// the count of an export, when to repeat a refused request, the digest of
			// a piece of evidence.
			require.Equal(t, "Content-Disposition, ODG-Omitted-Findings, Retry-After, Repr-Digest, ETag",
				response.Header().Get("Access-Control-Expose-Headers"))
		}
	})

	t.Run("an origin is the same with and without the default port of its scheme", func(t *testing.T) {
		// A browser names an origin without the default port and in lower case, however
		// the configuration spells it.
		for _, origin := range []string{"https://portal.example.org", "http://intranet.example.org", "https://odg.example.org:443"} {
			response := do(t, routes, http.MethodGet, "/api/v2/scanners", "Origin", origin)
			require.Equal(t, origin, response.Header().Get("Access-Control-Allow-Origin"), "the answer repeats the origin as the request spelled it")
			require.Equal(t, "true", response.Header().Get("Access-Control-Allow-Credentials"))
		}
		for _, origin := range []string{
			"http://portal.example.org", "https://portal.example.org:8443", "https://intranet.example.org", "http://odg.example.org:443",
			"null", "https://ui.example.org/page", "https://user@ui.example.org", "ui.example.org",
		} {
			response := do(t, routes, http.MethodGet, "/api/v2/scanners", "Origin", origin)
			require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"), origin)
		}
	})

	t.Run("another origin gets no such header", func(t *testing.T) {
		response := do(t, routes, http.MethodGet, "/api/v2/scanners", "Origin", "https://evil.example.org")
		require.Equal(t, http.StatusOK, response.Code, "the browser refuses the answer, not the service the request")
		require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
		require.Empty(t, response.Header().Get("Access-Control-Allow-Credentials"))
		require.Empty(t, response.Header().Get("Access-Control-Expose-Headers"))

		preflight := do(t, routes, http.MethodOptions, "/api/v2/scanners", "Origin", "https://evil.example.org", "Access-Control-Request-Method", "GET")
		require.Equal(t, http.StatusMethodNotAllowed, preflight.Code)
		require.Empty(t, preflight.Header().Get("Access-Control-Allow-Methods"))
	})

	t.Run("a request without origin is none of this", func(t *testing.T) {
		response := do(t, routes, http.MethodGet, "/api/v2/scanners")
		require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
		require.Empty(t, response.Header().Get("Access-Control-Expose-Headers"))
		require.Empty(t, response.Header().Values("Vary"))
	})
}

func TestRouterSurvivesAPanickingHandler(t *testing.T) {
	logs := captureLogs(t)
	routes := new(router)
	routes.Handle("GET /broken", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("the handler is broken") }))
	routes.Handle("GET /half", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		panic(errors.New("broken after the answer began"))
	}))
	routes.HandleUntraced("GET /abort", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	require.NoError(t, routes.build(&odgv1alpha1.Server{}))

	t.Run("the request is answered 500 and the panic is logged with its stack", func(t *testing.T) {
		response := do(t, routes, http.MethodGet, "/broken")
		require.Equal(t, http.StatusInternalServerError, response.Code)
		require.JSONEq(t, `{"error":{"code":"internal","message":"internal error"}}`, response.Body.String())
		require.Equal(t, "application/json", response.Header().Get("Content-Type"))
		require.Contains(t, logs.String(), `msg="panic while serving a request" method=GET path=/broken panic="the handler is broken"`)
		require.Contains(t, logs.String(), "mux_internal_test.go", "the stack names where it happened")
		require.Contains(t, logs.String(), `route="GET /broken" status=500`, "the request log says what the caller got")
	})

	t.Run("an answer that had begun is left as it is", func(t *testing.T) {
		response := do(t, routes, http.MethodGet, "/half")
		require.Equal(t, http.StatusAccepted, response.Code)
		require.Empty(t, response.Body.String())
		require.Contains(t, logs.String(), "broken after the answer began")
	})

	t.Run("a handler that asks for the connection to be dropped gets that", func(t *testing.T) {
		require.PanicsWithValue(t, http.ErrAbortHandler, func() { do(t, routes, http.MethodGet, "/abort") })
	})
}

func TestProcessEndpoints(t *testing.T) {
	logs := captureLogs(t)
	metrics := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "odg_test_total", Help: "A counter of the test."})
	metrics.MustRegister(counter)
	counter.Inc()

	state := newHealth()
	routes := new(router)
	routes.HandleUntraced("/", answer("app"))
	handler := root(metrics, state, routes)

	body := func(response *httptest.ResponseRecorder) string { return strings.TrimSpace(response.Body.String()) }

	t.Run("a starting process is alive, not ready, and has metrics", func(t *testing.T) {
		require.Equal(t, http.StatusOK, do(t, handler, http.MethodGet, PathHealth).Code)
		ready := do(t, handler, http.MethodGet, PathReady)
		require.Equal(t, http.StatusServiceUnavailable, ready.Code)
		require.Equal(t, "not ready: the service is starting", body(ready))
		require.Equal(t, "1", ready.Header().Get("Retry-After"))
		require.Contains(t, do(t, handler, http.MethodGet, PathMetrics).Body.String(), "odg_test_total 1")
		require.Equal(t, http.StatusServiceUnavailable, do(t, handler, http.MethodGet, "/api/v2/scanners").Code)
	})

	require.NoError(t, routes.build(&odgv1alpha1.Server{}))
	var databaseErr, schedulerErr error
	state.serving([]check{
		{name: "database", run: func(context.Context) error { return databaseErr }},
		{name: "scheduler", run: func(context.Context) error { return schedulerErr }},
	})

	t.Run("a serving process is ready while its checks pass", func(t *testing.T) {
		require.Equal(t, http.StatusOK, do(t, handler, http.MethodGet, PathReady).Code)
		require.Equal(t, "app", do(t, handler, http.MethodGet, "/anything").Body.String())

		// What a check says is for the log: the error of a database names its host and
		// its user, and the endpoint answers anybody.
		schedulerErr = errors.New("no lease")
		ready := do(t, handler, http.MethodGet, PathReady)
		require.Equal(t, http.StatusServiceUnavailable, ready.Code)
		require.Equal(t, "not ready: scheduler", body(ready))
		require.Contains(t, logs.String(), "check=scheduler")
		require.Contains(t, logs.String(), "no lease")

		databaseErr, schedulerErr = errors.New(`failed to connect to "host=10.1.2.3 user=odg database=odg": connection refused`), nil
		for range 3 {
			ready = do(t, handler, http.MethodGet, PathReady)
			require.Equal(t, "not ready: database", body(ready))
			require.NotContains(t, ready.Body.String(), "10.1.2.3")
			require.NotContains(t, ready.Body.String(), "user=")
		}
		require.Equal(t, 1, strings.Count(logs.String(), "host=10.1.2.3"), "a check that keeps failing for one reason is logged once a minute, not once a probe")
		require.Equal(t, "ok", body(do(t, handler, http.MethodGet, PathHealth)), "alive is not ready, and says nothing else")
		databaseErr = nil
	})

	t.Run("a check is given a bounded time", func(t *testing.T) {
		state.serving([]check{{name: "slow", run: func(ctx context.Context) error {
			_, bounded := ctx.Deadline()
			if !bounded {
				return errors.New("the check has no deadline")
			}
			return nil
		}}})
		require.Equal(t, http.StatusOK, do(t, handler, http.MethodGet, PathReady).Code)
	})

	t.Run("a process that shuts down is not ready", func(t *testing.T) {
		state.stopping()
		require.Equal(t, "not ready: the service is shutting down", body(do(t, handler, http.MethodGet, PathReady)))
		require.Equal(t, http.StatusOK, do(t, handler, http.MethodGet, PathHealth).Code)
	})

	t.Run("the endpoints of the process only answer GET", func(t *testing.T) {
		require.Equal(t, "app", do(t, handler, http.MethodPost, PathHealth).Body.String(), "anything else is the application's")
	})
}
