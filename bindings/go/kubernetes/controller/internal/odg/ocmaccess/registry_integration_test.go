package ocmaccess_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/registry"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// registryImage is the registry the integration tests of the bindings run against.
const registryImage = "registry:3.0.0"

// registryStart bounds starting the registry (the image is expected to be local).
const registryStart = 3 * time.Minute

// startRegistry starts an OCI registry that is reachable over plain HTTP without
// credentials, and returns its host:port.
func startRegistry(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), registryStart)
	defer cancel()
	container, err := registry.Run(ctx, registryImage)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testcontainers.TerminateContainer(container)) })
	address, err := container.HostAddress(ctx)
	require.NoError(t, err)
	return address
}

// pushTagged stores a multi-platform image under address/name:tag and returns its
// reference.
func pushTagged(t *testing.T, address, name, tag string, platforms ...platformImage) string {
	t.Helper()
	repo, err := remote.NewRepository(address + "/" + name)
	require.NoError(t, err)
	repo.Registry.PlainHTTP = true
	index := pushImage(t, repo, platforms...)
	require.NoError(t, repo.Tag(t.Context(), index, tag))
	return address + "/" + name + ":" + tag
}

// withImage adds an image in a registry as a resource.
func (c *componentVersion) withImage(name, reference string) *componentVersion {
	c.resources = append(c.resources, descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: c.version}},
		Type:        "ociImage",
		Relation:    descriptor.ExternalRelation,
		Access: &ociaccessv1.OCIImage{
			Type:           ocmruntime.NewVersionedType("OCIImage", "v1"),
			ImageReference: reference,
		},
	})
	return c
}

// Test_Integration_Registry reads component versions and their resources from a real
// registry, without credentials: what a policy for an OCI registry makes the service do.
func Test_Integration_Registry(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a registry in a container")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	address := startRegistry(t)
	// A registry without TLS has to be named as such; nothing else is configured, in
	// particular no credentials.
	client := newClient(t, configuration(t, fmt.Sprintf(
		"  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", address)))
	specification := fmt.Appendf(nil, `{"type": "OCIRepository/v1", "baseUrl": "http://%s", "subPath": "components"}`, address)

	t.Run("the host of the registry", func(t *testing.T) {
		host, err := client.Host(specification)
		require.NoError(t, err)
		require.Equal(t, address, host)
	})

	// The repository is written through the same access the service reads with.
	resolver, err := client.Resolver(ctx, specification)
	require.NoError(t, err)
	repo, err := resolver.GetComponentVersionRepositoryForComponent(ctx, app, "1.0.0")
	require.NoError(t, err)

	component(base, "3.1.0").publish(t, repo)
	component(app, "0.9.0").publish(t, repo)
	component(app, "1.0.0").
		referencing(base, "3.1.0").
		withLocalBlob(t, repo, "manifest", "application/yaml", "kind: ConfigMap").
		withImage("covered", pushTagged(t, address, "images/covered", "1.0.0", covered...)).
		withImage("partial", pushTagged(t, address, "images/partial", "1.0.0", partial...)).
		withImage("bare", pushTagged(t, address, "images/bare", "1.0.0", bare...)).
		publish(t, repo)

	t.Run("versions, descriptor and closure", func(t *testing.T) {
		versions, err := client.Versions(ctx, specification, app)
		require.NoError(t, err)
		require.Equal(t, []string{"1.0.0", "0.9.0"}, versions)

		desc, err := client.Descriptor(ctx, specification, app, "1.0.0")
		require.NoError(t, err)
		require.Len(t, desc.Component.Resources, 4)

		closure, err := client.Closure(ctx, specification, app, "1.0.0")
		require.NoError(t, err)
		require.Len(t, closure, 2)
		require.Equal(t, app, closure[0].Component.Name)
		require.Equal(t, base, closure[1].Component.Name)

		_, err = client.Descriptor(ctx, specification, app, "7.0.0")
		require.ErrorIs(t, err, repository.ErrNotFound)
	})

	desc, err := client.Descriptor(ctx, specification, app, "1.0.0")
	require.NoError(t, err)
	source, err := client.Source(ctx, specification, desc)
	require.NoError(t, err)

	t.Run("a local blob is downloaded from the component repository", func(t *testing.T) {
		content, err := source.Download(ctx, resource(t, desc, "manifest"))
		require.NoError(t, err)
		require.Equal(t, "kind: ConfigMap", read(t, content))
	})

	t.Run("an image of a registry is downloaded with every platform", func(t *testing.T) {
		content, err := source.Download(ctx, resource(t, desc, "covered"))
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64"}, platformsOf(t, content))
	})

	for name, image := range map[string][]platformImage{"covered": covered, "partial": partial, "bare": bare} {
		t.Run("the SBOMs attached to the image "+name+" decide what is scanned", func(t *testing.T) {
			sboms, err := source.SBOMs(ctx, resource(t, desc, name))
			switch name {
			case "covered":
				require.NoError(t, err)
				require.Len(t, sboms, 2)
			case "partial":
				require.ErrorIs(t, err, repository.ErrIncompleteSBOMCoverage)
			default:
				require.NoError(t, err)
				require.Empty(t, sboms)
			}
			checkPreparations(t, source, resource(t, desc, name), preparationsOf(image)...)
		})
	}

	t.Run("an image that is not there fails the download", func(t *testing.T) {
		missing := component(app, "1.0.0").withImage("gone", address+"/images/gone:1.0.0").descriptor()
		_, err := source.Download(ctx, &missing.Component.Resources[0])
		require.Error(t, err)
		_, err = source.SBOMs(ctx, &missing.Component.Resources[0])
		require.Error(t, err, "a registry that cannot say whether there is an SBOM is a failure, not \"no SBOM\"")
	})

	t.Run("a tenant reads what its repositories allow", func(t *testing.T) {
		access := allowed(t,
			odgv1alpha1.Tenant{Pattern: "team-a", Repositories: []string{address + "/components", address + "/images/covered"}},
			odgv1alpha1.Tenant{Pattern: "team-b", Repositories: []string{address + "/images"}},
		)
		reader := client.For(access, "team-a")
		require.NoError(t, reader.CheckRepository(specification))
		versions, err := reader.Versions(ctx, specification, app)
		require.NoError(t, err)
		require.Equal(t, []string{"1.0.0", "0.9.0"}, versions)
		closure, err := reader.Closure(ctx, specification, app, "1.0.0")
		require.NoError(t, err)
		require.Len(t, closure, 2)

		own, err := reader.Source(ctx, specification, closure[0])
		require.NoError(t, err)
		content, err := own.Download(ctx, resource(t, desc, "manifest"))
		require.NoError(t, err)
		require.Equal(t, "kind: ConfigMap", read(t, content))
		content, err = own.Download(ctx, resource(t, desc, "covered"))
		require.NoError(t, err)
		require.Equal(t, []string{"linux/amd64", "linux/arm64"}, platformsOf(t, content))
		sboms, err := own.SBOMs(ctx, resource(t, desc, "covered"))
		require.NoError(t, err)
		require.Len(t, sboms, 2)

		// The image next to it is not one of its repositories.
		require.ErrorIs(t, reader.CheckResource(ctx, specification, desc, resource(t, desc, "bare")), ocmaccess.ErrNotAllowed)
		_, err = own.Download(ctx, resource(t, desc, "bare"))
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		require.ErrorContains(t, err, address+"/images/bare")
		_, err = own.SBOMs(ctx, resource(t, desc, "partial"))
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)

		// A tenant that may read the images and not the component repository gets
		// nothing of the descriptors, also not those the client has read for others.
		other := client.For(access, "team-b")
		require.ErrorIs(t, other.CheckRepository(specification), ocmaccess.ErrNotAllowed)
		_, err = other.Versions(ctx, specification, app)
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = other.Descriptor(ctx, specification, app, "1.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = other.Closure(ctx, specification, app, "1.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		// What it may read, it may read: the image, wherever its descriptor is from.
		require.NoError(t, other.CheckResource(ctx, specification, desc, resource(t, desc, "bare")))
		require.ErrorIs(t, other.CheckResource(ctx, specification, desc, resource(t, desc, "manifest")), ocmaccess.ErrNotAllowed)
	})
}
