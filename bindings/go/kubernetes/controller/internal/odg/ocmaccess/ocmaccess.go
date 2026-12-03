package ocmaccess

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/singleflight"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	versioningv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/discovery/componentgraph"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// The bounds of the caches of a Client.
const (
	// ResolverCacheSize is the number of repositories a Client keeps a resolver for.
	ResolverCacheSize = 100
	// ResolverCacheTTL is how long a resolver is kept.
	ResolverCacheTTL = 30 * time.Minute
	// DescriptorCacheSize is the number of component versions a Client keeps the
	// descriptor of.
	DescriptorCacheSize = 1000
	// DescriptorCacheTTL is how long a descriptor is kept.
	DescriptorCacheTTL = 10 * time.Minute

	// descriptorReadTimeout bounds one read of a descriptor from a repository. Callers
	// that wait for the same descriptor share a read, which therefore cannot be bound
	// by the context of one of them.
	descriptorReadTimeout = 2 * time.Minute
)

// ErrNoRepository is matched by the error of every method that is called without a
// repository specification, which is what a resource has that was not found through a
// scan policy (an upload or an import).
var ErrNoRepository = errors.New("no repository specification")

// Options is what a Client is built from.
type Options struct {
	// Config is the OCM configuration of the process. The resolvers and the versioning
	// schemes are read from it.
	Config *genericv1.Config
	// Plugins is the plugin manager of the process: the repository types and the
	// resource access types it knows are the ones the client can read.
	Plugins *manager.PluginManager
	// Credentials is the credential graph of the process. Required; a graph without
	// credentials makes every access anonymous.
	Credentials credentials.Resolver
}

// Client reads OCM repositories. It is safe for concurrent use.
//
// The client New returns reads whatever it is asked for. [Client.For] returns the same
// client as a tenant may use it: it refuses what the tenant is not allowed to read.
type Client struct {
	*shared
	// reader is who the client reads for, nil for a client that is not restricted.
	reader *reader
}

// shared is what every view of a client works with: the configuration and the caches.
type shared struct {
	config      *genericv1.Config
	plugins     *manager.PluginManager
	credentials credentials.Resolver
	versions    *versioning.Registry

	resolverMu sync.Mutex
	resolvers  *expirable.LRU[repositoryKey, resolvers.ComponentVersionRepositoryResolver]

	descriptors *expirable.LRU[descriptorKey, *descriptor.Descriptor]
	// loading collapses concurrent reads of one descriptor into one.
	loading singleflight.Group

	// http is what registries are asked with whether a scanner can fetch from them.
	http registryHTTP
}

// repositoryKey identifies a repository specification: the SHA-256 of its canonical JSON.
type repositoryKey [sha256.Size]byte

type descriptorKey struct {
	repository repositoryKey
	component  string
	version    string
}

// New returns a client.
func New(o Options) (*Client, error) {
	switch {
	case o.Plugins == nil:
		return nil, errors.New("ocm access: a plugin manager is required")
	case o.Credentials == nil:
		return nil, errors.New("ocm access: a credential graph is required")
	}
	versions, err := versioningv1alpha1.RegistryFromConfig(o.Config)
	if err != nil {
		return nil, fmt.Errorf("ocm access: %w", err)
	}
	// The resolvers of the configuration are part of every resolver: a configuration
	// that cannot be used is reported now, not with the first policy.
	if _, _, err := resolvers.ExtractResolvers(o.Config, ocirepository.Scheme); err != nil {
		return nil, fmt.Errorf("ocm access: %w", err)
	}
	return &Client{shared: &shared{
		config:      o.Config,
		plugins:     o.Plugins,
		credentials: o.Credentials,
		versions:    versions,
		resolvers:   expirable.NewLRU[repositoryKey, resolvers.ComponentVersionRepositoryResolver](ResolverCacheSize, nil, ResolverCacheTTL),
		descriptors: expirable.NewLRU[descriptorKey, *descriptor.Descriptor](DescriptorCacheSize, nil, DescriptorCacheTTL),
	}}, nil
}

// parse reads a repository specification. The key of equal specifications is equal,
// however their members are ordered or spaced.
func parse(specification []byte) (*ocmruntime.Raw, repositoryKey, error) {
	if len(bytes.TrimSpace(specification)) == 0 || bytes.Equal(bytes.TrimSpace(specification), []byte("null")) {
		return nil, repositoryKey{}, ErrNoRepository
	}
	raw := &ocmruntime.Raw{}
	if err := json.Unmarshal(specification, raw); err != nil {
		return nil, repositoryKey{}, fmt.Errorf("invalid repository specification: %w", err)
	}
	if raw.GetType().IsEmpty() {
		return nil, repositoryKey{}, errors.New("invalid repository specification: it has no type")
	}
	// Raw holds the document in its canonical form.
	return raw, sha256.Sum256(raw.Data), nil
}

// Resolver returns the resolver for the repository with the given specification: it
// reads a component from the repository a resolver of the configuration names for it,
// and from the given repository otherwise.
func (c *Client) Resolver(ctx context.Context, repositorySpecification []byte) (resolvers.ComponentVersionRepositoryResolver, error) {
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	return resolver, err
}

func (c *Client) resolver(ctx context.Context, specification []byte) (resolvers.ComponentVersionRepositoryResolver, repositoryKey, error) {
	raw, key, err := parse(specification)
	if err != nil {
		return nil, key, err
	}

	c.resolverMu.Lock()
	defer c.resolverMu.Unlock()
	if resolver, ok := c.resolvers.Get(key); ok {
		return resolver, key, nil
	}
	resolver, err := resolvers.NewFromConfig(ctx, c.config, ocirepository.Scheme, resolvers.Options{
		RepoProvider:       c.plugins.ComponentVersionRepositoryRegistry,
		CredentialGraph:    c.credentials,
		VersioningRegistry: c.versions,
	}, raw)
	if err != nil {
		return nil, key, fmt.Errorf("repository %s: %w", raw, err)
	}
	c.resolvers.Add(key, resolver)
	return resolver, key, nil
}

// Versions returns the versions of a component, newest first.
func (c *Client) Versions(ctx context.Context, repositorySpecification []byte, component string) ([]string, error) {
	resolver, _, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return nil, err
	}
	if err := c.permitComponent(ctx, resolver, component, ""); err != nil {
		return nil, err
	}
	repo, err := resolver.GetComponentVersionRepositoryForComponent(ctx, component, "")
	if err != nil {
		return nil, fmt.Errorf("component %s: %w", component, err)
	}
	versions, err := repo.ListComponentVersions(ctx, component)
	if err != nil {
		return nil, fmt.Errorf("listing the versions of component %s: %w", component, err)
	}
	if err := c.versions.SortDescending(versions); err != nil {
		return nil, fmt.Errorf("sorting the versions of component %s: %w", component, err)
	}
	return versions, nil
}

// Descriptor returns the descriptor of a component version. The error matches
// repository.ErrNotFound when the repository has no such component version.
//
// The descriptor is shared with other callers and must not be modified.
func (c *Client) Descriptor(ctx context.Context, repositorySpecification []byte, component, version string) (*descriptor.Descriptor, error) {
	resolver, repositoryKey, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return nil, err
	}
	// Before the cache is asked: a descriptor another tenant had read is there for
	// everybody.
	if err := c.permitComponent(ctx, resolver, component, version); err != nil {
		return nil, err
	}
	key := descriptorKey{repository: repositoryKey, component: component, version: version}
	if desc, ok := c.descriptors.Get(key); ok {
		return desc, nil
	}

	// Read without the context of the first caller: it may give up while others wait
	// for the same descriptor.
	result := c.loading.DoChan(fmt.Sprintf("%x\x00%s\x00%s", repositoryKey, component, version), func() (any, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), descriptorReadTimeout)
		defer cancel()
		desc, err := read(readCtx, resolver, component, version)
		if err != nil {
			return nil, err
		}
		c.descriptors.Add(key, desc)
		return desc, nil
	})
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("component version %s:%s: %w", component, version, ctx.Err())
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*descriptor.Descriptor), nil
	}
}

func read(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, component, version string) (*descriptor.Descriptor, error) {
	repo, err := resolver.GetComponentVersionRepositoryForComponent(ctx, component, version)
	if err != nil {
		return nil, fmt.Errorf("component version %s:%s: %w", component, version, err)
	}
	desc, err := repo.GetComponentVersion(ctx, component, version)
	if err != nil {
		return nil, fmt.Errorf("component version %s:%s: %w", component, version, err)
	}
	if desc == nil {
		return nil, fmt.Errorf("component version %s:%s: the repository returned no descriptor", component, version)
	}
	return desc, nil
}

// Closure returns the descriptors of a component version and of every component
// version it references, directly or transitively: the given one first, the others
// ordered by component name and version. A reference that cannot be resolved is an
// error.
//
// The descriptors are shared with other callers and must not be modified.
func (c *Client) Closure(ctx context.Context, repositorySpecification []byte, component, version string) ([]*descriptor.Descriptor, error) {
	resolver, repositoryKey, err := c.resolver(ctx, repositorySpecification)
	if err != nil {
		return nil, err
	}
	// Every component version on the way is asked about before it is read.
	graph, err := componentgraph.Traverse(ctx, componentgraph.ComponentKey{Name: component, Version: version}, c.guarded(resolver))
	if err != nil {
		return nil, fmt.Errorf("closure of component version %s:%s: %w", component, version, err)
	}

	closure := graph.Descriptors
	root := func(d *descriptor.Descriptor) bool {
		return d.Component.Name == component && d.Component.Version == version
	}
	slices.SortFunc(closure, func(a, b *descriptor.Descriptor) int {
		if ra, rb := root(a), root(b); ra != rb {
			if ra {
				return -1
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(a.Component.Name, b.Component.Name),
			cmp.Compare(a.Component.Version, b.Component.Version),
		)
	})
	// What was just read serves the next Descriptor call.
	for _, desc := range closure {
		c.descriptors.Add(descriptorKey{repository: repositoryKey, component: desc.Component.Name, version: desc.Component.Version}, desc)
	}
	return closure, nil
}

// Host returns the host, with its port when it names one, of the registry a repository
// specification points to, and "" for a repository that is no registry (an archive on
// the file system). It is what content downloads are rate limited by.
func (c *Client) Host(repositorySpecification []byte) (string, error) {
	raw, _, err := parse(repositorySpecification)
	if err != nil {
		return "", err
	}
	typed, err := ocirepository.Scheme.NewObject(raw.GetType())
	if err != nil {
		return "", fmt.Errorf("repository %s: %w", raw, err)
	}
	if err := ocirepository.Scheme.Convert(raw, typed); err != nil {
		return "", fmt.Errorf("repository %s: %w", raw, err)
	}
	registry, ok := typed.(*ociv1.Repository)
	if !ok {
		return "", nil
	}
	parsed, err := ocmruntime.ParseURLAndAllowNoScheme(registry.BaseUrl)
	if err != nil {
		return "", fmt.Errorf("repository %s: invalid baseUrl: %w", raw, err)
	}
	return parsed.Host, nil
}

// localSBOMDiscoverer returns the repository of a component version as what finds the
// SBOMs attached to its local resources, nil when that repository cannot.
func localSBOMDiscoverer(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, desc *descriptor.Descriptor) (repository.LocalSBOMDiscoverer, error) {
	repo, err := resolver.GetComponentVersionRepositoryForComponent(ctx, desc.Component.Name, desc.Component.Version)
	if err != nil {
		return nil, fmt.Errorf("component version %s:%s: %w", desc.Component.Name, desc.Component.Version, err)
	}
	// Not every repository stores artifacts itself; one that does says so.
	discoverer, _ := repo.(repository.LocalSBOMDiscoverer)
	return discoverer, nil
}
