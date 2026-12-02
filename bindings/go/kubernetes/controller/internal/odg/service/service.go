package service

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Errors a request fails with for a reason the caller can do something about. They are
// matched with errors.Is; the text of the error that matches says what is wrong.
var (
	// ErrInvalidArgument: the request is malformed or breaks a rule of the operation.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrPermissionDenied: no role of the principal permits the request.
	ErrPermissionDenied = errors.New("permission denied")
	// ErrNotFound: what the request names does not exist or is not visible to the
	// principal.
	ErrNotFound = errors.New("not found")
	// ErrConflict: the request contradicts the state of what it names.
	ErrConflict = errors.New("conflict")
)

// Error is an error of a request with a text for the caller. It matches the one of
// ErrInvalidArgument, ErrPermissionDenied, ErrNotFound and ErrConflict it was made for.
type Error struct {
	// Kind is the sentinel the error matches.
	Kind error
	// Message says what is wrong, for the caller.
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Kind
}

func invalidf(format string, args ...any) error {
	return &Error{Kind: ErrInvalidArgument, Message: fmt.Sprintf(format, args...)}
}

func deniedf(format string, args ...any) error {
	return &Error{Kind: ErrPermissionDenied, Message: fmt.Sprintf(format, args...)}
}

func notFoundf(format string, args ...any) error {
	return &Error{Kind: ErrNotFound, Message: fmt.Sprintf(format, args...)}
}

func conflictf(format string, args ...any) error {
	return &Error{Kind: ErrConflict, Message: fmt.Sprintf(format, args...)}
}

// The roles that permit the operations, as the contract of /api/v2 lists them.
var (
	// readers may read.
	readers = []string{odgv1alpha1.AccessReader, odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	// writers may change scan policies, rescorings and the queue.
	writers = []string{odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	// admins may put a triage policy in force.
	admins = []string{odgv1alpha1.AccessAdmin}
	// pushers may push scan reports.
	pushers = []string{odgv1alpha1.AccessScanner, odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	// everyone holds any role at all.
	everyone = odgv1alpha1.AccessRoles()
)

// Options is what the services are built from.
type Options struct {
	// Store is the database of the service.
	Store *store.Store
	// Scanners are the configured scanners and what they declared.
	Scanners *scanners.Registry
	// TriagePolicy returns the triage policy in force.
	TriagePolicy func(ctx context.Context) (triage.Policy, error)
	// ValidateRepository checks an OCM repository specification as the service would
	// use it, without contacting the repository. Nil accepts every specification that
	// is a JSON object.
	ValidateRepository func(specification []byte) error
}

// Services are the domain services, one per subject. They share nothing but what they
// were built from and are safe for concurrent use.
type Services struct {
	Policies        Policies
	Inventory       Inventory
	Findings        Findings
	Rescorings      Rescorings
	Scans           Scans
	Reports         Reports
	TriagePolicies  TriagePolicies
	Events          Events
	Scanners        Scanners
	Operations      Operations
	ResourceReports ResourceReports
}

// New returns the services.
func New(o Options) (*Services, error) {
	switch {
	case o.Store == nil:
		return nil, errors.New("service: a store is required")
	case o.Scanners == nil:
		return nil, errors.New("service: the scanner registry is required")
	case o.TriagePolicy == nil:
		return nil, errors.New("service: the triage policy in force is required")
	}
	c := &core{store: o.Store, scanners: o.Scanners, policy: o.TriagePolicy, validateRepository: o.ValidateRepository}
	return &Services{
		Policies:        Policies{c},
		Inventory:       Inventory{c},
		Findings:        Findings{c},
		Rescorings:      Rescorings{c},
		Scans:           Scans{c},
		Reports:         Reports{c},
		TriagePolicies:  TriagePolicies{c},
		Events:          Events{c},
		Scanners:        Scanners{c},
		Operations:      Operations{c},
		ResourceReports: ResourceReports{c},
	}, nil
}

// core is what every service works with.
type core struct {
	store              *store.Store
	scanners           *scanners.Registry
	policy             func(ctx context.Context) (triage.Policy, error)
	validateRepository func(specification []byte) error
}

// scopeOf returns the tenants a request of the principal is about: those of its bindings
// of a role that permits the operation. A principal without such a binding is refused.
func scopeOf(p auth.Principal, roles []string) (auth.Scope, error) {
	scope := p.Scope(roles...)
	if scope.Empty() {
		return scope, deniedf("no role of the principal permits the operation")
	}
	return scope, nil
}

// visible returns the scope as the store restricts reads by it.
func (c *core) visible(ctx context.Context, scope auth.Scope) (store.Tenants, error) {
	if scope.All() {
		return store.AllTenants(), nil
	}
	known, err := c.store.ListTenants(ctx)
	if err != nil {
		return store.Tenants{}, err
	}
	return scope.Tenants(known), nil
}

// reading returns what a principal sees with an operation the given roles permit.
func (c *core) reading(ctx context.Context, p auth.Principal, roles []string) (auth.Scope, store.Tenants, error) {
	scope, err := scopeOf(p, roles)
	if err != nil {
		return scope, store.Tenants{}, err
	}
	visible, err := c.visible(ctx, scope)
	return scope, visible, err
}

// policyVisible returns the scan policy with the given id when the scope covers its
// tenant, nil when there is none or it is another tenant's.
func (c *core) policyVisible(ctx context.Context, id string, scope auth.Scope) (*store.Policy, error) {
	policy, err := c.store.GetPolicy(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !scope.Matches(policy.Tenant) {
		return nil, nil
	}
	return policy, nil
}

// artifactVisible reports whether a resource that is the artifact is visible.
func (c *core) artifactVisible(ctx context.Context, digest string, visible store.Tenants) (bool, error) {
	resources, _, err := c.store.ListResources(ctx, store.ResourceFilter{Visible: visible, Digest: digest}, store.Page{Size: 1})
	return len(resources) > 0, err
}

// resourceVisible reports whether the scope covers a tenant the resource is visible with.
func (c *core) resourceVisible(ctx context.Context, resourceID int64, scope auth.Scope) (bool, error) {
	if scope.All() {
		return true, nil
	}
	tenants, err := c.store.ResourceTenants(ctx, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, tenant := range tenants {
		if scope.Matches(tenant) {
			return true, nil
		}
	}
	return false, nil
}

// badToken turns the error of a list about a page token it did not issue into the error
// of a request.
func badToken(err error) error {
	if errors.Is(err, store.ErrInvalidPageToken) {
		return invalidf("page_token is not a token this list returned")
	}
	return err
}

// eventData returns the data of an event.
func eventData(members map[string]any) (jsontext.Value, error) {
	return json.Marshal(members, ocmruntime.JSONOptions)
}
