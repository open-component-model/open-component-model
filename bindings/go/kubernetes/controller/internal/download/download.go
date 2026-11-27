// Package download fetches the content of a resource of a component version, either from the component
// repository (accesses resolved by value) or through the resource plugin of its access type.
//
// It has no Kubernetes dependency, so that it serves reconcilers and Kubernetes-free services alike.
package download

import (
	"context"
	"errors"
	"fmt"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// localAccessScheme classifies the access types the component repository resolves locally
// (by value): local blobs and the v1 compatibility relativeOciReference. It deliberately
// does NOT register OCIImage or other remote accesses, which must go through the plugin
// manager instead.
var localAccessScheme = ocmruntime.NewScheme()

func init() {
	v2.MustAddToScheme(localAccessScheme)
	ociaccess.MustAddRelativeOCIReferenceToScheme(localAccessScheme)
}

// Resource downloads a resource blob using either the repository (for local blobs)
// or the plugin manager (for external access types like OCI images).
// creds may be nil: no credentials are resolved and the access is anonymous.
func Resource(
	ctx context.Context,
	repoResolver resolvers.ComponentVersionRepositoryResolver,
	componentDescriptor *descriptor.Descriptor,
	resource *descriptor.Resource,
	creds credentials.Resolver,
	pm *manager.PluginManager,
) (blob.ReadOnlyBlob, error) {
	if resource.Access == nil || resource.Access.GetType().IsEmpty() {
		return nil, fmt.Errorf("failed to resolve access type: resource %q has no access type", resource.Name)
	}

	// Everything registered in localAccessScheme is a repository-local access resolved by the
	// component repository: local blobs and relativeOciReference, a v1 compatibility access
	// migrated into v2 descriptors. Any other access type belongs to a resource plugin.
	if localAccessScheme.IsRegistered(resource.Access.GetType()) {
		repo, err := repoResolver.GetComponentVersionRepositoryForComponent(ctx,
			componentDescriptor.Component.Name,
			componentDescriptor.Component.Version)
		if err != nil {
			return nil, fmt.Errorf("failed to get repository for component %s:%s: %w",
				componentDescriptor.Component.Name, componentDescriptor.Component.Version, err)
		}
		// The component version is read again by version, so the local resource must record
		// the digest of the resolved one; otherwise a moved tag could substitute content.
		blob, err := repository.GetLocalResource(ctx, repo,
			componentDescriptor.Component.Name,
			componentDescriptor.Component.Version,
			resource)
		if err != nil {
			return nil, fmt.Errorf("failed to get local resource: %w", err)
		}

		return blob, nil
	}

	// non-local access types use the plugin manager
	resourcePlugin, err := pm.ResourcePluginRegistry.GetResourcePlugin(ctx, resource.Access)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource plugin: %w", err)
	}

	resolved, err := ResolveCredentials(ctx, pm, resource, creds)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve credentials: %w", err)
	}

	return resourcePlugin.DownloadResource(ctx, resource, resolved)
}

// ResolveCredentials resolves credentials for accessing a resource.
// It returns no credentials, meaning anonymous access, when creds is nil or holds none
// for the resource.
func ResolveCredentials(
	ctx context.Context,
	pm *manager.PluginManager,
	resource *descriptor.Resource,
	creds credentials.Resolver,
) (ocmruntime.Typed, error) {
	if creds == nil {
		return nil, nil
	}

	resourcePlugin, err := pm.ResourcePluginRegistry.GetResourcePlugin(ctx, resource.Access)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource plugin: %w", err)
	}

	id, err := resourcePlugin.GetResourceCredentialConsumerIdentity(ctx, resource)
	if err != nil {
		return nil, fmt.Errorf("failed to get resource credential consumer identity: %w", err)
	}

	resolved, err := creds.Resolve(ctx, id)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to resolve credentials: %w", err)
	}

	return resolved, nil
}
