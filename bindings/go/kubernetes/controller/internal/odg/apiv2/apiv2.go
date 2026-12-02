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
// there by whatever authenticates requests. A request without one is answered 401,
// unless the service runs with authentication turned off: it is then the anonymous
// administrator.
package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
)

// PathSpec is where the contract is served, byte for byte.
const PathSpec = "/api/v2/openapi.yaml"

// Options is what the API is built from.
type Options struct {
	// Services are the domain services the handlers call.
	Services *service.Services
	// AuthDisabled says that the service runs without authentication: a request whose
	// context carries no principal is the anonymous administrator instead of being
	// refused.
	AuthDisabled bool
}

// API implements the server interface of the contract.
type API struct {
	services  *service.Services
	anonymous *auth.Principal
}

var _ odgv2.ServerInterface = (*API)(nil)

// NewAPI returns the API.
func NewAPI(o Options) (*API, error) {
	if o.Services == nil {
		return nil, errors.New("apiv2: the services are required")
	}
	api := &API{services: o.Services}
	if o.AuthDisabled {
		anonymous := auth.Anonymous()
		api.anonymous = &anonymous
	}
	return api, nil
}

// Services returns the domain services of a service process: the ones the API of this
// package serves, for the other HTTP surface of the process to share the wiring.
func Services(rt *server.Runtime) (*service.Services, error) {
	if rt == nil || rt.Environment == nil || rt.Store == nil || rt.OCM == nil {
		return nil, errors.New("apiv2: the runtime of the service is incomplete")
	}
	return service.New(service.Options{
		Store:        rt.Store,
		Scanners:     rt.Scanners,
		TriagePolicy: rt.TriagePolicy,
		ValidateRepository: func(specification []byte) error {
			// Reading the registry host of a specification checks, without a request,
			// that its type is one the service reads and that it has the form of it.
			_, err := rt.OCM.Host(specification)
			return err
		},
	})
}

// New returns the part of the service that serves /api/v2. It belongs to the api role.
func New(_ context.Context, rt *server.Runtime) (server.Component, error) {
	services, err := Services(rt)
	if err != nil {
		return server.Component{}, err
	}
	if rt.ODG == nil || rt.ODG.Auth == nil {
		return server.Component{}, errors.New("apiv2: the auth section of odg.config.ocm.software is missing")
	}
	api, err := NewAPI(Options{Services: services, AuthDisabled: rt.ODG.Auth.IsDisabled()})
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
	if a.anonymous != nil {
		return *a.anonymous, true
	}
	writeError(w, http.StatusUnauthorized, odgv2.ErrorCodeUnauthenticated, "the request carries no valid credentials")
	return auth.Principal{}, false
}
