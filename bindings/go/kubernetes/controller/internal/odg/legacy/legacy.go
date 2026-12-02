package legacy

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiv2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The paths of the routes, as odg-core has them.
const (
	PathFeatures           = "/features"
	PathProfiles           = "/profiles"
	PathComponent          = "/ocm/component"
	PathComponentVersions  = "/ocm/component/versions"
	PathComponentDeps      = "/ocm/component/dependencies"
	PathComponentResp      = "/ocm/component/responsibles"
	PathComplianceSummary  = "/components/compliance-summary"
	PathMetadata           = "/artefacts/metadata"
	PathMetadataQuery      = "/artefacts/metadata/query"
	PathRescore            = "/rescore"
	PathServiceExtensions  = "/service-extensions"
	PathContainerStatuses  = "/service-extensions/container-statuses"
	PathBacklogItems       = "/service-extensions/backlog-items"
	unauthenticatedMessage = "the request carries no valid credentials"
)

// Components reads component versions from OCM repositories. The OCM access of the
// service (ocmaccess.Client) is one.
type Components interface {
	// Versions returns the versions of a component, newest first.
	Versions(ctx context.Context, repositorySpecification []byte, component string) ([]string, error)
	// Descriptor returns the descriptor of a component version.
	Descriptor(ctx context.Context, repositorySpecification []byte, component, version string) (*descriptor.Descriptor, error)
	// Closure returns the descriptors of a component version and of everything it
	// references, the given one first.
	Closure(ctx context.Context, repositorySpecification []byte, component, version string) ([]*descriptor.Descriptor, error)
}

// Options is what the legacy API is built from.
type Options struct {
	// Services are the domain services the handlers call.
	Services *service.Services
	// Store is the database, for the uploads the services do not offer (see uploads.go).
	Store *store.Store
	// Components reads component versions for the component routes.
	Components Components
	// TriagePolicy returns the triage policy in force.
	TriagePolicy func(ctx context.Context) (triage.Policy, error)
	// AuthDisabled says that the service runs without authentication: a request whose
	// context carries no principal is the anonymous administrator instead of being
	// refused.
	AuthDisabled bool
}

// API serves the routes of odg-core.
type API struct {
	services   *service.Services
	store      *store.Store
	components Components
	policy     func(ctx context.Context) (triage.Policy, error)
	anonymous  *auth.Principal
}

// NewAPI returns the legacy API.
func NewAPI(o Options) (*API, error) {
	switch {
	case o.Services == nil:
		return nil, errors.New("legacy: the services are required")
	case o.Store == nil:
		return nil, errors.New("legacy: the store is required")
	case o.Components == nil:
		return nil, errors.New("legacy: the access to component versions is required")
	case o.TriagePolicy == nil:
		return nil, errors.New("legacy: the triage policy in force is required")
	}
	api := &API{services: o.Services, store: o.Store, components: o.Components, policy: o.TriagePolicy}
	if o.AuthDisabled {
		anonymous := auth.Anonymous()
		api.anonymous = &anonymous
	}
	return api, nil
}

// New returns the part of the service that serves the routes of odg-core. It belongs to
// the api role and shares the domain services with /api/v2.
func New(_ context.Context, rt *server.Runtime) (server.Component, error) {
	services, err := apiv2.Services(rt)
	if err != nil {
		return server.Component{}, err
	}
	if rt.ODG == nil || rt.ODG.Auth == nil {
		return server.Component{}, errors.New("legacy: the auth section of odg.config.ocm.software is missing")
	}
	api, err := NewAPI(Options{
		Services:     services,
		Store:        rt.Store,
		Components:   rt.OCM,
		TriagePolicy: rt.TriagePolicy,
		AuthDisabled: rt.ODG.Auth.IsDisabled(),
	})
	if err != nil {
		return server.Component{}, err
	}
	return server.Component{
		Mount: func(router server.Router) error {
			api.Mount(router)
			return nil
		},
	}, nil
}

// Mux is what the routes are registered on: a server.Router or an http.ServeMux.
type Mux interface {
	Handle(pattern string, handler http.Handler)
}

// Mount registers the routes, each under its own pattern. A route of odg-core that is
// not registered here is not provided.
func (a *API) Mount(mux Mux) {
	routes := []struct {
		method, path string
		serve        handler
		// public routes are served without a principal, as odg-core serves them
		// without authentication.
		public bool
	}{
		{http.MethodGet, PathFeatures, a.features, false},
		{http.MethodGet, PathProfiles, a.profiles, true},
		{http.MethodGet, PathComponent, a.component, false},
		{http.MethodGet, PathComponentVersions, a.componentVersions, false},
		{http.MethodGet, PathComponentDeps, a.componentDependencies, false},
		{http.MethodGet, PathComponentResp, a.componentResponsibles, false},
		{http.MethodGet, PathComplianceSummary, a.complianceSummary, false},
		{http.MethodPost, PathMetadataQuery, a.queryMetadata, false},
		{http.MethodPut, PathMetadata, a.putMetadata, false},
		{http.MethodDelete, PathMetadata, a.deleteMetadata, false},
		{http.MethodGet, PathRescore, a.proposeRescorings, false},
		{http.MethodPost, PathRescore, a.createRescorings, false},
		{http.MethodGet, PathServiceExtensions, a.serviceExtensions, false},
		{http.MethodGet, PathContainerStatuses, a.containerStatuses, false},
		{http.MethodGet, PathBacklogItems, a.listBacklogItems, false},
		{http.MethodPost, PathBacklogItems, a.createBacklogItems, false},
		{http.MethodPut, PathBacklogItems, a.updateBacklogItem, false},
		{http.MethodDelete, PathBacklogItems, a.deleteBacklogItems, false},
	}
	for _, route := range routes {
		mux.Handle(route.method+" "+route.path, a.route(route.serve, route.public))
	}
}

// Handler returns the API on a router of its own, for callers without one.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	a.Mount(mux)
	return mux
}

// route wraps a handler: it finds out who asks and for which tenant, reads the body to
// its end before any work is done, and writes the answer or the error.
func (a *API) route(serve handler, public bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in := &request{query: r.URL.Query()}
		body, err := readBody(w, r)
		if err != nil {
			errorAnswer(r, err).write(w)
			return
		}
		in.body = body
		principal, known := a.principal(r)
		if !known && !public {
			textAnswer(http.StatusUnauthorized, unauthenticatedMessage).write(w)
			return
		}
		in.caller, in.principal = principal, principal
		if known && in.query.Has(tenantParam) {
			tenant := in.query.Get(tenantParam)
			if err := validTenant(tenant); err != nil {
				errorAnswer(r, err).write(w)
				return
			}
			in.tenant = &tenant
			if in.principal, err = restricted(principal, tenant); err != nil {
				errorAnswer(r, err).write(w)
				return
			}
			if len(in.principal.Bindings) == 0 {
				textAnswer(http.StatusForbidden, fmt.Sprintf("no role of the principal is for tenant %q", tenant)).write(w)
				return
			}
		}
		answered, err := serve(r, in)
		if err != nil {
			answered = errorAnswer(r, err)
		}
		answered.write(w)
	})
}

// principal returns who asks: the principal whatever authenticates requests put into
// the context, or the anonymous administrator of a service without authentication.
func (a *API) principal(r *http.Request) (auth.Principal, bool) {
	if principal, ok := auth.PrincipalFrom(r.Context()); ok {
		return principal, true
	}
	if a.anonymous != nil {
		return *a.anonymous, true
	}
	return auth.Principal{}, false
}
