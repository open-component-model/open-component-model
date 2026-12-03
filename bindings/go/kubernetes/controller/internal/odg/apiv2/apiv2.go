// Package apiv2 serves /api/v2, the API of the Open Delivery Gear service: it implements
// the server interface generated from the contract (package odgv2) on the domain
// services (package service).
//
// The handlers do what generated code does not: they read request bodies strictly (a
// member the contract does not know is an error), check what the contract requires
// (required members, enumerations, ranges, page sizes), convert between the types of the
// contract and those of the services, and answer with the status codes and the Error
// shape of the contract. Every decision about what a principal may see or change, and
// every rule about the data, is made by the services.
//
// The principal of a request is the one its context carries (auth.PrincipalFrom), put
// there by what authenticates requests (the middleware of package auth, which with
// authentication turned off puts the anonymous administrator there). A request without
// one is answered 401: this package knows no principal of its own.
package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	versioningv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// PathSpec is where the contract is served, byte for byte.
const PathSpec = "/api/v2/openapi.yaml"

// MaxConcurrentReports is how many pushed scan reports the API reads and commits at a
// time. A report may be as large as the body limit of ingestScanReport, and is held in
// memory while it is committed; further pushes are answered 429 until one is done.
const MaxConcurrentReports = 4

// Options is what the API is built from.
type Options struct {
	// Services are the domain services the handlers call.
	Services *service.Services
}

// API implements the server interface of the contract.
type API struct {
	services *service.Services
	// reports holds one token per pushed report that is being read or committed.
	reports chan struct{}
	// exports holds one token per export that is being built or written.
	exports chan struct{}
}

var _ odgv2.ServerInterface = (*API)(nil)

// NewAPI returns the API.
func NewAPI(o Options) (*API, error) {
	if o.Services == nil {
		return nil, errors.New("apiv2: the services are required")
	}
	return &API{
		services: o.Services,
		reports:  make(chan struct{}, MaxConcurrentReports),
		exports:  make(chan struct{}, MaxConcurrentExports),
	}, nil
}

// Services returns the domain services of a service process: the ones the API of this
// package serves, for the other HTTP surface of the process to share the wiring. The
// registry allow-list of the tenants is compiled here, once.
func Services(rt *server.Runtime) (*service.Services, error) {
	if rt == nil || rt.Environment == nil || rt.Store == nil || rt.ODG == nil {
		return nil, errors.New("apiv2: the runtime of the service is incomplete")
	}
	access, err := odgv1alpha1.CompileAccess(rt.ODG.Tenants)
	if err != nil {
		return nil, fmt.Errorf("apiv2: the tenants of odg.config.ocm.software: %w", err)
	}
	versions, err := versioningv1alpha1.RegistryFromConfig(rt.Config)
	if err != nil {
		return nil, fmt.Errorf("apiv2: %w", err)
	}
	return service.New(service.Options{
		Store:        rt.Store,
		Scanners:     rt.Scanners,
		TriagePolicy: rt.TriagePolicy,
		Access:       access,
		Versioning:   versions,
	})
}

// New returns the part of the service that serves /api/v2. It belongs to the api role.
func New(_ context.Context, rt *server.Runtime) (server.Component, error) {
	services, err := Services(rt)
	if err != nil {
		return server.Component{}, err
	}
	api, err := NewAPI(Options{Services: services})
	if err != nil {
		return server.Component{}, err
	}
	return server.Component{
		Mount: func(router server.Router) error {
			api.Mount(router, router.HandleUntraced)
			return nil
		},
	}, nil
}

// Mount registers every route of the contract on a router, each under its own pattern,
// and the contract itself at PathSpec through untraced: the document is no operation.
func (a *API) Mount(router odgv2.ServeMux, untraced func(pattern string, handler http.Handler)) {
	odgv2.HandlerWithOptions(a, odgv2.StdHTTPServerOptions{BaseRouter: router, ErrorHandlerFunc: badParameter})
	untraced(http.MethodGet+" "+PathSpec, SpecHandler())
}

// Handler returns the API on a router of its own, for callers without one.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	a.Mount(mux, mux.Handle)
	return mux
}

// SpecHandler serves the contract as it is embedded in the binary.
func SpecHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		header := w.Header()
		header.Set("Content-Type", "application/yaml")
		header.Set("Content-Length", strconv.Itoa(len(odgv2.Spec)))
		header.Set("Cache-Control", "no-cache")
		header.Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(odgv2.Spec)
	})
}

// principal returns who asks. It answers 401 itself for a request nobody authenticated.
func (a *API) principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	if principal, ok := auth.PrincipalFrom(r.Context()); ok {
		return principal, true
	}
	writeError(w, http.StatusUnauthorized, odgv2.ErrorCodeUnauthenticated, "the request carries no valid credentials")
	return auth.Principal{}, false
}
