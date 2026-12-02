package ocmaccess

import (
	"context"
	"errors"
	"log/slog"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/download"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sbom"
)

// Source returns the resources of a component version as a scan source: what
// scan.Prepare turns a resource into a scan target with.
//
// desc is the descriptor of the component version, as Descriptor or Closure returned it
// for the same repository specification; the resources passed to the source are
// resources of desc.
//
// The source of a client that reads for a tenant (see For) asks about the access of a
// resource before it downloads it or looks for its SBOMs, and about every repository it
// reads on the way.
func (c *Client) Source(ctx context.Context, repositorySpecification []byte, desc *descriptor.Descriptor) (scan.Source, error) {
	if desc == nil {
		return nil, errors.New("ocm access: a descriptor is required")
	}
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return nil, err
	}
	return &source{client: c, resolver: c.guarded(resolver), descriptor: desc}, nil
}

// source reads the resources of one component version.
type source struct {
	client     *Client
	resolver   resolvers.ComponentVersionRepositoryResolver
	descriptor *descriptor.Descriptor
}

var _ scan.Source = (*source)(nil)

// Download returns the content of a resource: every platform of it, as the repository
// or the resource plugin of its access type hands it out. It is accessed with the
// credentials the credential graph has for it, anonymously without any.
func (s *source) Download(ctx context.Context, res *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	if err := s.client.permitResource(ctx, s.resolver, s.descriptor, res); err != nil {
		return nil, err
	}
	return download.Resource(ctx, s.resolver, s.descriptor, res, s.client.credentials, s.client.plugins)
}

// SBOMs returns the SBOMs that describe a resource and provably cover every platform of
// it: none when nothing is attached, an error matching
// repository.ErrIncompleteSBOMCoverage when only some platforms are covered.
func (s *source) SBOMs(ctx context.Context, res *descriptor.Resource) ([]repository.SBOM, error) {
	// SBOMs that are attached to an image are read from where the image is.
	if err := s.client.permitResource(ctx, s.resolver, s.descriptor, res); err != nil {
		return nil, err
	}
	local, err := localSBOMDiscoverer(ctx, s.resolver, s.descriptor)
	if err != nil {
		return nil, err
	}
	sboms, err := sbom.Discover(ctx, sbom.Request{
		Descriptor:    s.descriptor,
		Resource:      res,
		PluginManager: s.client.plugins,
		Credentials:   s.client.credentials,
		Logger:        slog.Default(),
		Download: func(ctx context.Context, res *descriptor.Resource, _ ocmruntime.Identity) (blob.ReadOnlyBlob, error) {
			return s.Download(ctx, res)
		},
		DiscoverLocal: local,
		Options: []repository.SBOMOption{
			repository.WithAllSBOMPlatforms(),
			repository.WithCompleteSBOMCoverage(),
			repository.WithSBOMPredicateTypes(repository.PredicateTypeCycloneDX, repository.PredicateTypeSPDX),
		},
	})
	if errors.Is(err, sbom.ErrNoSBOM) {
		return nil, nil
	}
	return sboms, err
}
