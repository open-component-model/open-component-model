package componentversion

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	"ocm.software/open-component-model/bindings/go/cli/internal/repository/ocm"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	versioningspec "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/dag"
	syncdag "ocm.software/open-component-model/bindings/go/dag/sync"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// componentVersion is a resolved component version and the repository its local
// resources are read from.
type componentVersion struct {
	descriptor *descriptor.Descriptor
	repository repository.ComponentVersionRepository
}

func (c *componentVersion) referenceGraphKey() string {
	return componentVersionGraphKey(c.descriptor.Component.Name, c.descriptor.Component.Version)
}

// componentVersionGraphKey is the key of a component version in the graph of references.
func componentVersionGraphKey(name, version string) string {
	return runtime.Identity{
		descriptor.IdentityAttributeName:    name,
		descriptor.IdentityAttributeVersion: version,
	}.String()
}

// resolveComponentVersions returns the component version the reference names, as "ocm get
// component-version" resolves it: the latest version when the reference names none, the
// pinned one when it carries a digest. With recursive it is followed by every component
// version it references, directly or indirectly, ordered by name and version.
func resolveComponentVersions(
	ctx context.Context,
	pluginManager *manager.PluginManager,
	credentialGraph credentials.Resolver,
	config *genericv1.Config,
	reference string,
	recursive bool,
) ([]*componentVersion, error) {
	// Versions that are no semantic versions are scanned like any other.
	ref, err := compref.Parse(reference, compref.IgnoreSemverCompatibility())
	if err != nil {
		return nil, fmt.Errorf("parsing component reference %q failed: %w", reference, err)
	}
	pin, err := ocm.DigestPin(ref)
	if err != nil {
		return nil, err
	}

	repoProvider, err := ocm.NewComponentVersionRepositoryForComponentProvider(ctx, pluginManager.ComponentVersionRepositoryRegistry, credentialGraph, config, ref)
	if err != nil {
		return nil, fmt.Errorf("could not initialize ocm repository: %w", err)
	}
	repo, err := repoProvider.GetComponentVersionRepositoryForComponent(ctx, ref.Component, ref.Version)
	if err != nil {
		return nil, fmt.Errorf("could not access ocm repository: %w", err)
	}

	root := &componentVersion{repository: repo}
	if pin != nil {
		// A pinned reference names exactly one component version; what is read of it
		// afterwards is read from what the digest names.
		if root.repository, root.descriptor, err = ocm.GetPinnedComponentVersion(ctx, repo, ref); err != nil {
			return nil, fmt.Errorf("getting pinned component version failed: %w", err)
		}
	} else {
		registry, err := versioningspec.RegistryFromConfig(config)
		if err != nil {
			return nil, fmt.Errorf("could not build versioning registry: %w", err)
		}
		descs, err := ocm.GetComponentVersions(ctx, ocm.GetComponentVersionsOptions{
			VersionOptions: ocm.VersionOptions{LatestOnly: true, Registry: registry},
		}, ref.Component, ref.Version, repo)
		if err != nil {
			return nil, fmt.Errorf("getting component version failed: %w", err)
		}
		if len(descs) != 1 {
			return nil, fmt.Errorf("component %q has no version in the repository", ref.Component)
		}
		root.descriptor = descs[0]
	}
	if !recursive {
		return []*componentVersion{root}, nil
	}

	var (
		mu       sync.Mutex
		resolved = map[string]*componentVersion{root.referenceGraphKey(): root}
	)
	discoverer := syncdag.NewGraphDiscoverer(&syncdag.GraphDiscovererOptions[string, *descriptor.Descriptor]{
		Roots: []string{root.referenceGraphKey()},
		Resolver: syncdag.ResolverFunc[string, *descriptor.Descriptor](func(ctx context.Context, key string) (*descriptor.Descriptor, error) {
			if key == root.referenceGraphKey() {
				return root.descriptor, nil
			}
			id, err := runtime.ParseIdentity(key)
			if err != nil {
				return nil, fmt.Errorf("parsing identity %q failed: %w", key, err)
			}
			name, version := id[descriptor.IdentityAttributeName], id[descriptor.IdentityAttributeVersion]
			repo, err := repoProvider.GetComponentVersionRepositoryForComponent(ctx, name, version)
			if err != nil {
				return nil, fmt.Errorf("getting component version repository for %q failed: %w", id, err)
			}
			desc, err := repo.GetComponentVersion(ctx, name, version)
			if err != nil {
				return nil, fmt.Errorf("getting component version %q failed: %w", id, err)
			}
			mu.Lock()
			defer mu.Unlock()
			resolved[key] = &componentVersion{descriptor: desc, repository: repo}
			return desc, nil
		}),
		Discoverer: syncdag.DiscovererFunc[string, *descriptor.Descriptor](func(_ context.Context, parent *descriptor.Descriptor) ([]string, error) {
			children := make([]string, len(parent.Component.References))
			for i := range parent.Component.References {
				children[i] = parent.Component.References[i].ToComponentIdentity().String()
			}
			return children, nil
		}),
	})
	// A reference that cannot be resolved fails the discovery: nothing is left out
	// silently.
	if err := discoverer.Discover(ctx); err != nil {
		return nil, fmt.Errorf("resolving the referenced component versions failed: %w", err)
	}

	components := []*componentVersion{root}
	err = discoverer.Graph().WithReadLock(func(graph *dag.DirectedAcyclicGraph[string]) error {
		for key := range graph.Vertices {
			if key == root.referenceGraphKey() {
				continue
			}
			component, ok := resolved[key]
			if !ok {
				return fmt.Errorf("referenced component version %q was not resolved", key)
			}
			components = append(components, component)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(components[1:], func(a, b *componentVersion) int {
		return cmp.Or(
			cmp.Compare(a.descriptor.Component.Name, b.descriptor.Component.Name),
			cmp.Compare(a.descriptor.Component.Version, b.descriptor.Component.Version),
		)
	})
	return components, nil
}

// selection is a resource that was selected for scanning.
type selection struct {
	component *componentVersion
	resource  *descriptor.Resource
	// explicit says that the resource was named by an identity, not just not excluded.
	explicit bool
	// skip, when set, says why the resource is not scanned after all.
	skip string
}

// selectResourcesByIdentity returns the resources of the component versions that match one of
// the identities, or all of them without identities. It is an error when an identity
// matches no resource of any component version.
func selectResourcesByIdentity(components []*componentVersion, identities []runtime.Identity) ([]selection, error) {
	var selected []selection
	matched := make([]bool, len(identities))
	for _, component := range components {
		resources := component.descriptor.Component.Resources
		if len(identities) == 0 {
			for i := range resources {
				selected = append(selected, selection{component: component, resource: &resources[i]})
			}
			continue
		}

		artifacts := make([]descriptor.Artifact, len(resources))
		for i := range resources {
			artifacts[i] = &resources[i]
		}
		// In the order of the descriptor, each resource once however many identities
		// match it.
		wanted := make(map[*descriptor.Resource]struct{})
		for i, identity := range identities {
			for _, artifact := range descriptor.FindArtifactsByIdentity(identity, artifacts) {
				if resource, ok := artifact.(*descriptor.Resource); ok {
					wanted[resource] = struct{}{}
					matched[i] = true
				}
			}
		}
		for i := range resources {
			if _, ok := wanted[&resources[i]]; ok {
				selected = append(selected, selection{component: component, resource: &resources[i], explicit: true})
			}
		}
	}
	for i, identity := range identities {
		if !matched[i] {
			return nil, fmt.Errorf("no resource matches --%s %q", FlagIdentity, identity.String())
		}
	}
	return selected, nil
}
