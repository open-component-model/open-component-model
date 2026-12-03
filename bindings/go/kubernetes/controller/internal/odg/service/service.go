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
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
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
	// ErrRepositoryNotAllowed: the tenant the request is for may not read the repository
	// it names (the registry allow-list of the service configuration). It is not
	// ErrPermissionDenied: who asks plays no part in it, and asking again is no use
	// until the configuration changes.
	ErrRepositoryNotAllowed = errors.New("repository not allowed")
)

// Error is an error of a request with a text for the caller. It matches the one of
// ErrInvalidArgument, ErrPermissionDenied, ErrNotFound, ErrConflict and
// ErrRepositoryNotAllowed it was made for.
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

func notAllowedf(format string, args ...any) error {
	return &Error{Kind: ErrRepositoryNotAllowed, Message: fmt.Sprintf(format, args...)}
}

// The roles that permit the operations, as the contract of /api/v2 lists them.
var (
	// readers may read.
	readers = []string{odgv1alpha1.AccessReader, odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	// writers may change scan policies, rescorings and the queue.
	writers = []string{odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	// admins may put a triage policy in force.
	admins = []string{odgv1alpha1.AccessAdmin}
	// pushers may push scan reports, when their binding covers every tenant.
	pushers = []string{odgv1alpha1.AccessScanner, odgv1alpha1.AccessAdmin}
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
	// Access is the registry allow-list of the tenants (odg.config.ocm.software
	// `tenants`), compiled once. Nil restricts nobody.
	Access *odgv1alpha1.Access
	// Versioning is how the process compares and filters component versions; a version
	// constraint of a scan policy is checked with it. Nil is versioning.Default().
	Versioning *versioning.Registry
}

// The most a request may name. More is answered as an invalid argument: the limits are
// part of the contract of /api/v2.
const (
	// MaxSelectors is how many resources a request names by selector.
	MaxSelectors = 200
	// MaxComponents is how many component versions a request names.
	MaxComponents = 200
	// MaxResourceIDs is how many resources a request names by id, and how many
	// resources the name filters of an event list may select.
	MaxResourceIDs = 1000
	// MaxSelectedResources is how many resources the selectors and components of a
	// query of findings may select together.
	MaxSelectedResources = 10000
)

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
	Exchange        Exchange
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
	c := &core{
		store: o.Store, scanners: o.Scanners, policy: o.TriagePolicy, access: o.Access, versioning: o.Versioning,
		pushed: &pushedTypes{},
	}
	// What the scanners answer this process is kept for all processes of the service,
	// and what they declared is recalled from there: a process that starts while a
	// scanner is down can still say what the findings of that scanner are, and which
	// resources it is asked about (Scanner).
	o.Scanners.KeepDeclarations(o.Store)
	if c.versioning == nil {
		c.versioning = versioning.Default()
	}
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
		Exchange:        Exchange{c},
	}, nil
}

// core is what every service works with.
type core struct {
	store      *store.Store
	scanners   *scanners.Registry
	policy     func(ctx context.Context) (triage.Policy, error)
	access     *odgv1alpha1.Access
	versioning *versioning.Registry
	// pushed is what the scanners that only push have findings of (Scanners.PushOnly).
	pushed *pushedTypes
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

// narrowed returns what is visible of one tenant alone: that tenant when the scope
// covers it, nothing otherwise. Without a tenant it returns visible as it is.
func narrowed(scope auth.Scope, visible store.Tenants, tenant *string) store.Tenants {
	switch {
	case tenant == nil:
		return visible
	case scope.Matches(*tenant):
		return store.OnlyTenants(*tenant)
	default:
		return store.OnlyTenants()
	}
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

// resourceVisible reports whether the scope covers the tenant of the resource.
func (c *core) resourceVisible(ctx context.Context, resourceID int64, scope auth.Scope) (bool, error) {
	if scope.All() {
		return true, nil
	}
	resource, err := c.store.GetResource(ctx, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return scope.Matches(resource.Tenant), nil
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
