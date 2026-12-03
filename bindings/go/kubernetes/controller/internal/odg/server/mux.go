package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// The endpoints every process serves itself. They are neither traced nor logged and
// need no authentication.
const (
	// PathHealth answers 200 as long as the process runs.
	PathHealth = "/healthz"
	// PathReady answers 200 when the process does its work, and 503 while it starts,
	// when it cannot reach the database, when one of its components is not ready, and
	// while it shuts down. The answer names what is not ready (a state of the process,
	// or the check that failed); why a check failed is written to the log.
	PathReady = "/ready"
	// PathMetrics exposes the metrics of the process in the Prometheus format.
	PathMetrics = "/metrics"
)

// readyTimeout bounds the checks of one readiness probe.
const readyTimeout = 2 * time.Second

// readyLogInterval is how often the log repeats that a check keeps failing for the
// same reason.
const readyLogInterval = time.Minute

// corsMaxAge is how long a browser may remember the answer to a preflight request.
const corsMaxAge = 10 * time.Minute

// corsMethods are the methods the API is called with from other origins.
const corsMethods = "GET, POST, PUT, PATCH, DELETE"

// corsExposedHeaders are the headers of an answer a page of another origin may read
// beside the few a browser always shows it: the name an exported document is saved
// under and how many findings it could not carry (exportScanPolicy), when a refused
// request is worth repeating (429, 503), and the digest of a piece of evidence
// (getScanEvidence). Without them a dashboard that is served from another origin sees
// the answers and none of these.
const corsExposedHeaders = "Content-Disposition, ODG-Omitted-Findings, Retry-After, Repr-Digest, ETag"

// internalError is what a request is answered with whose handler panicked.
const internalError = `{"error":{"code":"internal","message":"internal error"}}` + "\n"

// route is a handler a component mounted.
type route struct {
	pattern   string
	handler   http.Handler
	traced    bool
	component string
}

// router collects what the components mount and serves it once it is built.
type router struct {
	mu          sync.Mutex
	component   string
	routes      []route
	middlewares []func(http.Handler) http.Handler
	errs        []error
	built       bool

	app atomic.Pointer[http.Handler]
}

var _ Router = (*router)(nil)

func (r *router) Handle(pattern string, handler http.Handler) {
	r.add(pattern, handler, true)
}

func (r *router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	r.add(pattern, http.HandlerFunc(handler), true)
}

func (r *router) HandleUntraced(pattern string, handler http.Handler) {
	r.add(pattern, handler, false)
}

func (r *router) Use(middleware func(http.Handler) http.Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.built:
		r.errs = append(r.errs, fmt.Errorf("component %q adds a middleware after the routes were built", r.component))
	case middleware == nil:
		r.errs = append(r.errs, fmt.Errorf("component %q adds a nil middleware", r.component))
	default:
		r.middlewares = append(r.middlewares, middleware)
	}
}

func (r *router) add(pattern string, handler http.Handler, traced bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.built:
		// Too late to fail the start: say so where somebody will look.
		slog.Error("a route was mounted after the routes were built and is not served", "component", r.component, "pattern", pattern)
	case handler == nil:
		r.errs = append(r.errs, fmt.Errorf("component %q mounts no handler on %q", r.component, pattern))
	case reserved(pattern):
		r.errs = append(r.errs, fmt.Errorf("component %q mounts %q, which belongs to the process", r.component, pattern))
	default:
		r.routes = append(r.routes, route{pattern: pattern, handler: handler, traced: traced, component: r.component})
	}
}

// mounting names the component whose routes are added next.
func (r *router) mounting(component string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.component = component
}

// reserved reports whether a pattern is one for an endpoint of the process.
func reserved(pattern string) bool {
	path := pattern
	if _, rest, ok := strings.Cut(pattern, " "); ok {
		path = strings.TrimSpace(rest)
	}
	if i := strings.Index(path, "/"); i > 0 {
		path = path[i:] // a pattern may name a host
	}
	return slices.Contains([]string{PathHealth, PathReady, PathMetrics}, path)
}

// build puts everything that was mounted together and starts serving it: panics of a
// handler are caught, requests from the allowed origins get their CORS answers, then
// the route is found, traced and logged, and the middlewares run before its handler.
func (r *router) build(server *odgv1alpha1.Server) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	errs := slices.Clone(r.errs)

	mux := http.NewServeMux()
	for _, mounted := range r.routes {
		handler := mounted.handler
		for i := len(r.middlewares) - 1; i >= 0; i-- {
			handler = r.middlewares[i](handler)
		}
		if mounted.traced {
			handler = telemetry.Route(mounted.pattern, logged(handler))
		}
		if err := register(mux, mounted.pattern, handler); err != nil {
			errs = append(errs, fmt.Errorf("component %q: %w", mounted.component, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	app := recovered(cors(origins(server), mux))
	r.app.Store(&app)
	r.built = true
	return nil
}

// register adds a pattern to a mux. A pattern the mux refuses (it is malformed, or it
// conflicts with one registered before) is an error instead of a panic.
func register(mux *http.ServeMux, pattern string, handler http.Handler) (err error) {
	defer func() {
		if refused := recover(); refused != nil {
			err = fmt.Errorf("cannot mount %q: %v", pattern, refused)
		}
	}()
	mux.Handle(pattern, handler)
	return nil
}

func (r *router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	app := r.app.Load()
	if app == nil {
		unavailable(w, "the service is starting")
		return
	}
	(*app).ServeHTTP(w, req)
}

// unavailable answers 503 with the reason.
func unavailable(w http.ResponseWriter, reason string) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "not ready: "+reason, http.StatusServiceUnavailable)
}

// recorder notes what a handler answered.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

// Flush lets a handler that streams keep doing so through the recorder.
func (r *recorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap gives http.ResponseController the writer behind the recorder.
func (r *recorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// recovered turns a panic of a handler into a 500 and an error in the log, so that one
// broken request neither kills the process nor passes unnoticed.
func recovered(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec := &recorder{ResponseWriter: w}
		defer func() {
			panicked := recover()
			if panicked == nil {
				return
			}
			if err, ok := panicked.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				// The handler asked for the connection to be dropped.
				panic(panicked)
			}
			slog.ErrorContext(req.Context(), "panic while serving a request",
				"method", req.Method, "path", req.URL.Path, "panic", fmt.Sprint(panicked), "stack", string(debug.Stack()))
			if rec.status == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, internalError)
			}
		}()
		next.ServeHTTP(rec, req)
	})
}

// logged writes one log line per request. It runs inside the trace of the route, so
// the line carries the ids of the trace.
func logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec := &recorder{ResponseWriter: w}
		start := time.Now()
		defer func() {
			// A panic is logged with the request it broke and goes on to where it is
			// answered.
			panicked := recover()
			status := rec.status
			switch {
			case status != 0:
			case panicked != nil:
				status = http.StatusInternalServerError
			default:
				// Nothing was written: the handler left the answer to the server.
				status = http.StatusOK
			}
			level := slog.LevelInfo
			if status >= http.StatusInternalServerError {
				level = slog.LevelWarn
			}
			slog.Log(req.Context(), level, "request",
				"method", req.Method, "path", req.URL.Path, "route", req.Pattern,
				"status", status, "bytes", rec.bytes, "duration", time.Since(start).String(),
				"user_agent", req.UserAgent())
			if panicked != nil {
				panic(panicked)
			}
		}()
		next.ServeHTTP(rec, req)
	})
}

// origins returns the origins browsers may call the API from: the one of the base URL
// and the allowed ones, each in the form of [OriginOf].
func origins(server *odgv1alpha1.Server) []string {
	if server == nil {
		return nil
	}
	var allowed []string
	for _, raw := range append([]string{server.BaseURL}, server.AllowedOrigins...) {
		parsed, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if origin := OriginOf(parsed); origin != "" {
			allowed = append(allowed, origin)
		}
	}
	return allowed
}

// cors answers cross-origin requests of the allowed origins: a preflight request is
// answered here, any other request gets the headers that let the browser hand the
// answer to the page. Credentials (the session cookie) are allowed. A request of an
// origin that is not allowed gets no such header, and its browser refuses the answer.
//
// Origins are compared in the form of [OriginOf], so that an allowed origin written
// with the default port of its scheme is the one a browser names without it. What is
// answered is the origin as the request spelled it, which is what a browser compares.
func cors(allowed []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		origin := req.Header.Get("Origin")
		if named := RequestOrigin(origin); named == "" || !slices.Contains(allowed, named) {
			next.ServeHTTP(w, req)
			return
		}
		header := w.Header()
		header.Add("Vary", "Origin")
		header.Set("Access-Control-Allow-Origin", origin)
		header.Set("Access-Control-Allow-Credentials", "true")
		if req.Method != http.MethodOptions || req.Header.Get("Access-Control-Request-Method") == "" {
			header.Set("Access-Control-Expose-Headers", corsExposedHeaders)
			next.ServeHTTP(w, req)
			return
		}
		header.Set("Access-Control-Allow-Methods", corsMethods)
		if requested := req.Header.Get("Access-Control-Request-Headers"); requested != "" {
			header.Add("Vary", "Access-Control-Request-Headers")
			header.Set("Access-Control-Allow-Headers", requested)
		}
		header.Set("Access-Control-Max-Age", strconv.Itoa(int(corsMaxAge.Seconds())))
		w.WriteHeader(http.StatusNoContent)
	})
}

// health is what the readiness endpoint answers from.
type health struct {
	mu     sync.RWMutex
	reason string
	checks []check

	// reported and reportedAt say what the log was last told about a failing check, so
	// that a probe every few seconds does not write a line every few seconds.
	reported   string
	reportedAt time.Time
}

// check is one thing a ready process can do.
type check struct {
	name string
	run  func(ctx context.Context) error
}

// newHealth returns the health of a process that is starting.
func newHealth() *health {
	return &health{reason: "the service is starting"}
}

// serving marks the process as doing its work, as long as the checks pass.
func (h *health) serving(checks []check) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reason, h.checks = "", checks
}

// stopping marks the process as shutting down.
func (h *health) stopping() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reason, h.checks = "the service is shutting down", nil
}

// ready returns why the process is not ready: empty when it is, else what a caller of
// the readiness endpoint is told. That is a fixed text of this package or the name of
// the check that failed, never the error of the check: the error of a database names
// its host and user, and whoever can reach the endpoint may ask it. The error goes to
// the log.
func (h *health) ready(ctx context.Context) string {
	h.mu.RLock()
	reason, checks := h.reason, h.checks
	h.mu.RUnlock()
	if reason != "" {
		return reason
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for _, c := range checks {
		if err := c.run(ctx); err != nil {
			h.report(ctx, c.name, err)
			return c.name
		}
	}
	return ""
}

// report logs a failing check: when it fails for another reason than the one logged
// last, and once per readyLogInterval while it keeps failing for the same.
func (h *health) report(ctx context.Context, name string, err error) {
	failure := name + ": " + err.Error()
	now := time.Now()
	h.mu.Lock()
	repeated := failure == h.reported && now.Sub(h.reportedAt) < readyLogInterval
	if !repeated {
		h.reported, h.reportedAt = failure, now
	}
	h.mu.Unlock()
	if !repeated {
		slog.WarnContext(ctx, "the process is not ready: a check failed", "check", name, "error", err)
	}
}

// root serves the endpoints of the process and hands everything else to the router.
func root(metrics prometheus.Gatherer, h *health, app http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PathHealth, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET "+PathReady, func(w http.ResponseWriter, req *http.Request) {
		if reason := h.ready(req.Context()); reason != "" {
			unavailable(w, reason)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("GET "+PathMetrics, promhttp.HandlerFor(metrics, promhttp.HandlerOpts{}))
	mux.Handle("/", app)
	return mux
}
