package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

// TriagePolicyCacheTTL is how long a process works with the triage policy it last read
// as the one in force.
const TriagePolicyCacheTTL = 30 * time.Second

// Runtime is what a running service process shares between its components: the
// environment every command has, and what only the service needs.
type Runtime struct {
	*Environment

	// Scan is the scan.config.ocm.software of the process with defaults applied: the
	// queue settings (lease duration, attempts, intervals, host rate limit).
	Scan *scanv1alpha1.Config
	// HTTPClient is the client for outbound requests other than scans, for example to
	// an OIDC provider: built from http.config.ocm.software and traced. Scanner
	// services are reached through Scanners.
	HTTPClient *http.Client
	// OCM reads component versions and resources from OCM repositories.
	OCM *ocmaccess.Client
	// Scanners holds the clients of the scanner services and what they said they can
	// do. It is polled for as long as the process runs.
	Scanners *scanners.Registry
	// Version is the version of the binary.
	Version string

	policy *activePolicy
}

// TriagePolicy returns the triage policy in force. It is read from the database, never
// from the configuration (which only proposes one), at most every TriagePolicyCacheTTL:
// an activation is seen by every process within that time.
func (rt *Runtime) TriagePolicy(ctx context.Context) (triage.Policy, error) {
	return rt.policy.get(ctx)
}

// activePolicy caches the triage policy in force.
type activePolicy struct {
	read func(ctx context.Context) (triage.Policy, error)
	ttl  time.Duration

	mu     sync.Mutex
	policy triage.Policy
	readAt time.Time
}

func (a *activePolicy) get(ctx context.Context) (triage.Policy, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.readAt.IsZero() && time.Since(a.readAt) < a.ttl {
		return a.policy, nil
	}
	policy, err := a.read(ctx)
	if err != nil {
		return triage.Policy{}, err
	}
	a.policy, a.readAt = policy, time.Now()
	return policy, nil
}

// Component is a part of the service that runs in a process whose configuration names
// its role. Every member is optional.
type Component struct {
	// Mount registers what the component serves on the listener of the process. It is
	// called once, before anything is served.
	Mount func(router Router) error
	// Run does the background work of the component until ctx is done, then stops it
	// and returns: the process waits for that, up to the shutdown grace. A returned
	// error that is not the one of ctx ends the process; returning nil earlier does
	// not.
	Run func(ctx context.Context) error
	// Ready reports whether the component can do its work; an error makes /ready
	// answer 503 with its text. It is called for every readiness probe and must be
	// cheap.
	Ready func(ctx context.Context) error
}

// Factory builds a component for a process. It is called once, when the database is
// migrated, a triage policy is in force and the scanners have been asked once, and
// before anything is served. It must not start work: that is Component.Run.
type Factory func(ctx context.Context, rt *Runtime) (Component, error)

// Registration adds a component to a role: a process whose configuration names the
// role runs every component registered for it.
type Registration struct {
	// Role is the role the component belongs to.
	Role odgv1alpha1.Role
	// Name names the component in logs and errors, for example "scheduler" or "apiv2".
	Name string
	// New builds the component.
	New Factory
}

// Router is where components mount what they serve on the listener of the process.
//
// Patterns are those of http.ServeMux and should name a method ("GET /api/v2/scanners").
// /healthz, /ready and /metrics belong to the process and cannot be mounted. A pattern
// that conflicts with one mounted before fails the start of the process.
//
// A Router has the shape the HTTP servers generated from the OpenAPI contracts mount
// themselves on (BaseRouter of their options), which is how every generated route is
// registered through Handle.
type Router interface {
	// Handle mounts a traced route: its span and its metrics carry the pattern, its
	// requests are logged.
	Handle(pattern string, handler http.Handler)
	// HandleFunc is Handle for a function.
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	// HandleUntraced mounts a route that is neither traced nor logged: static files, a
	// contract document, a redirect target.
	HandleUntraced(pattern string, handler http.Handler)
	// Use adds a middleware around every handler mounted on the router, by whichever
	// component and whenever, traced or not. Middlewares run in the order they were
	// added, inside the trace of the route. It is how authentication guards every
	// route: what is public is the decision of the middleware, not of who mounts.
	Use(middleware func(http.Handler) http.Handler)
	// ServeHTTP serves what is mounted. Before the process serves it answers 503.
	http.Handler
}
