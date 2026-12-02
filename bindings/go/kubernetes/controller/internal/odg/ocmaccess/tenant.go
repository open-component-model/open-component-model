package ocmaccess

import (
	"context"
	"errors"
	"fmt"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// reader is a tenant whose reads are restricted, and what it may read.
type reader struct {
	access *odgv1alpha1.Access
	tenant string
}

// For returns the client as the tenant may use it under the repositories the
// configuration of the service allows its tenants (odg.config.ocm.software, tenants;
// access is what odgv1alpha1.CompileAccess made of them, nil when there are none).
//
// For a tenant that is restricted, every method of the returned client asks before it
// sends a request or hands out something from a cache, and fails with an error matching
// ErrNotAllowed for what the tenant may not read:
//
//   - Versions, Descriptor and Closure ask about the repository each component version
//     is read from: the one a resolver of the configuration names for the component, or
//     else the repository of the call. A closure with a component version from a
//     repository the tenant may not read fails as a whole.
//   - The scan source (Source) asks about the access of every resource it is to
//     download or to find SBOMs for (see ResourceLocation).
//
// What has no location (see LocationOf) is refused. A tenant that is not restricted
// gets a client that asks nothing; it reads archives and access types without location
// as well. The views of a client share its caches.
func (c *Client) For(access *odgv1alpha1.Access, tenant string) *Client {
	if !access.Restricted(tenant) {
		return &Client{shared: c.shared}
	}
	return &Client{shared: c.shared, reader: &reader{access: access, tenant: tenant}}
}

// permit decides about a location that was worked out for what: nil for a client that is
// not restricted and for a location its tenant may read, an error matching ErrNotAllowed
// for another location and for none, and err itself when it says something else than
// that there is no location.
func (c *Client) permit(what string, location odgv1alpha1.Location, err error) error {
	switch {
	case c.reader == nil:
		return nil
	case errors.Is(err, ErrNoLocation):
		return fmt.Errorf("%w: %s: %w", ErrNotAllowed, what, err)
	case err != nil:
		return err
	case !c.reader.access.Allows(c.reader.tenant, location):
		return fmt.Errorf("%w: %s is read from %s", ErrNotAllowed, what, location)
	default:
		return nil
	}
}

// permitComponent asks about the repository a component version is read from.
func (c *Client) permitComponent(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, component, version string) error {
	if c.reader == nil {
		return nil
	}
	location, _, err := componentLocation(ctx, resolver, component, version)
	return c.permit("component "+component, location, err)
}

// permitResource asks about where the content of a resource is read from.
func (c *Client) permitResource(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, desc *descriptor.Descriptor, res *descriptor.Resource) error {
	if c.reader == nil {
		return nil
	}
	location, err := resourceLocation(ctx, resolver, desc, res)
	return c.permit(fmt.Sprintf("resource %q of %s:%s", res.Name, desc.Component.Name, desc.Component.Version), location, err)
}

// CheckRepository reports whether the tenant of the client may read the repository with
// the given specification: nil when it may, an error matching ErrNotAllowed when not.
// It sends no request. It is about the repository as it is named, which is what a scan
// policy carries; which repository a component is then read from is asked again by the
// methods that read.
func (c *Client) CheckRepository(repositorySpecification []byte) error {
	if c.reader == nil {
		return nil
	}
	location, err := RepositoryLocation(repositorySpecification)
	return c.permit("the repository", location, err)
}

// CheckResource reports whether the tenant of the client may read the content of a
// resource of a component version: nil when it may, an error matching ErrNotAllowed when
// not (see ResourceLocation for what is asked about). desc is the descriptor of the
// component version as Descriptor or Closure returned it for the same repository
// specification, res one of its resources. Nothing is downloaded.
func (c *Client) CheckResource(ctx context.Context, repositorySpecification []byte, desc *descriptor.Descriptor, res *descriptor.Resource) error {
	if c.reader == nil {
		return nil
	}
	if desc == nil || res == nil {
		return errors.New("ocm access: a descriptor and a resource are required")
	}
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return err
	}
	return c.permitResource(ctx, resolver, desc, res)
}

// ResourceLocation returns where the content of a resource of a component version is
// read from:
//
//   - an access that is stored with the component version (a local blob): the
//     repository the component version is read from, which is the repository of a
//     resolver of the configuration that names the component, or else the given one;
//   - a relative OCI reference: the repository it names in the registry of that
//     repository;
//   - every other access: what the access itself names (see LocationOf).
//
// The error matches ErrNoLocation for an access without location.
func (c *Client) ResourceLocation(ctx context.Context, repositorySpecification []byte, desc *descriptor.Descriptor, res *descriptor.Resource) (odgv1alpha1.Location, error) {
	if desc == nil || res == nil {
		return odgv1alpha1.Location{}, errors.New("ocm access: a descriptor and a resource are required")
	}
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return odgv1alpha1.Location{}, err
	}
	return resourceLocation(ctx, resolver, desc, res)
}

// ComponentLocation returns the location of the repository a component version is read
// from through the given repository specification: the repository of a resolver of the
// configuration that names the component, or else the given one. The error matches
// ErrNoLocation for a repository without location (an archive).
func (c *Client) ComponentLocation(ctx context.Context, repositorySpecification []byte, component, version string) (odgv1alpha1.Location, error) {
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return odgv1alpha1.Location{}, err
	}
	location, _, err := componentLocation(ctx, resolver, component, version)
	return location, err
}

// guarded returns the resolver as the tenant of the client may use it.
func (c *Client) guarded(resolver resolvers.ComponentVersionRepositoryResolver) resolvers.ComponentVersionRepositoryResolver {
	if c.reader == nil {
		return resolver
	}
	return &guardedResolver{ComponentVersionRepositoryResolver: resolver, client: c}
}

// guardedResolver hands out the repositories a tenant may read, and no other.
type guardedResolver struct {
	resolvers.ComponentVersionRepositoryResolver
	client *Client
}

func (g *guardedResolver) GetComponentVersionRepositoryForComponent(ctx context.Context, component, version string) (repository.ComponentVersionRepository, error) {
	if err := g.client.permitComponent(ctx, g.ComponentVersionRepositoryResolver, component, version); err != nil {
		return nil, err
	}
	return g.ComponentVersionRepositoryResolver.GetComponentVersionRepositoryForComponent(ctx, component, version)
}

func (g *guardedResolver) GetComponentVersionRepositoryForSpecification(ctx context.Context, specification ocmruntime.Typed) (repository.ComponentVersionRepository, error) {
	location, err := LocationOf(specification)
	if err := g.client.permit("the repository", location, err); err != nil {
		return nil, err
	}
	return g.ComponentVersionRepositoryResolver.GetComponentVersionRepositoryForSpecification(ctx, specification)
}
