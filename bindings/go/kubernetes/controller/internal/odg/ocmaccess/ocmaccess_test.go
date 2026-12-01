package ocmaccess_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
)

const (
	app     = "example.org/app"
	library = "example.org/lib/tls"
	base    = "example.org/lib/base"
)

func TestNew(t *testing.T) {
	plugins := manager.NewPluginManager(t.Context())
	client := newClient(t, nil)
	require.NotNil(t, client)

	_, err := ocmaccess.New(ocmaccess.Options{})
	require.ErrorContains(t, err, "a plugin manager is required")
	_, err = ocmaccess.New(ocmaccess.Options{Plugins: plugins})
	require.ErrorContains(t, err, "a credential graph is required")

	t.Run("resolvers that cannot be used are reported when the client is built", func(t *testing.T) {
		_, err := ocmaccess.New(ocmaccess.Options{
			Plugins: plugins, Credentials: noCredentials{},
			Config: configuration(t, "  - type: resolvers.config.ocm.software/v1alpha1\n    resolvers: not-a-list\n"),
		})
		require.Error(t, err)
	})
}

func TestRepositorySpecifications(t *testing.T) {
	client := newClient(t, nil)
	ctx := t.Context()

	t.Run("what was not found through a repository has none", func(t *testing.T) {
		for _, none := range [][]byte{nil, {}, []byte("null"), []byte("  \n")} {
			_, err := client.Resolver(ctx, none)
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
			_, err = client.Versions(ctx, none, app)
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
			_, err = client.Descriptor(ctx, none, app, "1.0.0")
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
			_, err = client.Closure(ctx, none, app, "1.0.0")
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
			_, err = client.Source(ctx, none, component(app, "1.0.0").descriptor())
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
			_, err = client.Host(none)
			require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
		}
	})

	t.Run("a specification that is none", func(t *testing.T) {
		_, err := client.Resolver(ctx, []byte(`{"type": `))
		require.ErrorContains(t, err, "invalid repository specification")
		_, err = client.Resolver(ctx, []byte(`{"baseUrl": "ghcr.io"}`))
		require.ErrorContains(t, err, "it has no type")
		_, err = client.Versions(ctx, []byte(`{"type": "Unknown/v1"}`), app)
		require.Error(t, err, "a repository type no plugin knows")
	})

	t.Run("equal specifications share a resolver, however they are written", func(t *testing.T) {
		first, err := client.Resolver(ctx, []byte(`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io", "subPath": "acme"}`))
		require.NoError(t, err)
		second, err := client.Resolver(ctx, []byte("{\n  \"subPath\": \"acme\",\n  \"baseUrl\": \"ghcr.io\",\n  \"type\": \"OCIRepository/v1\"\n}"))
		require.NoError(t, err)
		require.Same(t, first, second)

		other, err := client.Resolver(ctx, []byte(`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io", "subPath": "other"}`))
		require.NoError(t, err)
		require.NotSame(t, first, other)
	})

	t.Run("the host of a registry is what its downloads are rate limited by", func(t *testing.T) {
		for specification, want := range map[string]string{
			`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io"}`:                              "ghcr.io",
			`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io/acme/components"}`:              "ghcr.io",
			`{"type": "OCI/v1", "baseUrl": "https://registry.example.org:5000"}`:              "registry.example.org:5000",
			`{"type": "oci", "baseUrl": "http://ocm-odg-registry:5000", "subPath": "ocm"}`:    "ocm-odg-registry:5000",
			`{"type": "CommonTransportFormat/v1", "filePath": "/var/lib/components/archive"}`: "",
		} {
			host, err := client.Host([]byte(specification))
			require.NoError(t, err, specification)
			require.Equal(t, want, host, specification)
		}
		_, err := client.Host([]byte(`{"type": "Unknown/v1"}`))
		require.Error(t, err)
	})
}

func TestVersionsAndDescriptors(t *testing.T) {
	archive := newArchive(t)
	for _, version := range []string{"1.0.0", "1.10.0", "1.2.0"} {
		component(app, version).publish(t, archive.repo)
	}
	client := newClient(t, nil)
	ctx := t.Context()

	t.Run("versions are listed newest first", func(t *testing.T) {
		versions, err := client.Versions(ctx, archive.specification(), app)
		require.NoError(t, err)
		require.Equal(t, []string{"1.10.0", "1.2.0", "1.0.0"}, versions)
	})

	t.Run("a component the repository does not have has no versions", func(t *testing.T) {
		versions, err := client.Versions(ctx, archive.specification(), "example.org/unknown")
		require.NoError(t, err)
		require.Empty(t, versions)
	})

	t.Run("a descriptor is read once and then shared", func(t *testing.T) {
		desc, err := client.Descriptor(ctx, archive.specification(), app, "1.2.0")
		require.NoError(t, err)
		require.Equal(t, app, desc.Component.Name)
		require.Equal(t, "1.2.0", desc.Component.Version)

		// The repository changes; the client keeps what it read for a while.
		component(app, "1.2.0").withLocalBlob(t, archive.repo, "late", "text/plain", "added later").publish(t, archive.repo)
		again, err := client.Descriptor(ctx, archive.specification(), app, "1.2.0")
		require.NoError(t, err)
		require.Same(t, desc, again)
		require.Empty(t, again.Component.Resources)

		// Another client, as a restarted process has, reads the repository.
		fresh, err := newClient(t, nil).Descriptor(ctx, archive.specification(), app, "1.2.0")
		require.NoError(t, err)
		require.Len(t, fresh.Component.Resources, 1)
	})

	t.Run("callers that ask for one descriptor at the same time get the same one", func(t *testing.T) {
		concurrent := newClient(t, nil)
		results := make([]*descriptor.Descriptor, 16)
		var group sync.WaitGroup
		for i := range results {
			group.Go(func() {
				desc, err := concurrent.Descriptor(ctx, archive.specification(), app, "1.10.0")
				if err != nil {
					t.Errorf("descriptor: %v", err)
				}
				results[i] = desc
			})
		}
		group.Wait()
		for _, desc := range results {
			require.Same(t, results[0], desc)
		}
	})

	t.Run("a version the repository does not have is not found", func(t *testing.T) {
		_, err := client.Descriptor(ctx, archive.specification(), app, "9.9.9")
		require.ErrorIs(t, err, repository.ErrNotFound)
		require.ErrorContains(t, err, "component version example.org/app:9.9.9")

		// A failure is not remembered: once the version is there, it is found.
		component(app, "9.9.9").publish(t, archive.repo)
		desc, err := client.Descriptor(ctx, archive.specification(), app, "9.9.9")
		require.NoError(t, err)
		require.Equal(t, "9.9.9", desc.Component.Version)
	})

	t.Run("a caller that gave up gets its own error", func(t *testing.T) {
		cancelled, cancel := newCancelled(t)
		defer cancel()
		_, err := newClient(t, nil).Descriptor(cancelled, archive.specification(), app, "1.0.0")
		require.ErrorIs(t, err, cancelled.Err())
	})
}

func TestClosure(t *testing.T) {
	archive := newArchive(t)
	component(app, "1.0.0").referencing(library, "2.0.0").referencing(base, "3.1.0").publish(t, archive.repo)
	component(library, "2.0.0").referencing(base, "3.1.0").publish(t, archive.repo)
	component(base, "3.1.0").publish(t, archive.repo)
	component(base, "3.0.0").publish(t, archive.repo)
	client := newClient(t, nil)
	ctx := t.Context()

	identities := func(closure []*descriptor.Descriptor) []string {
		ids := make([]string, 0, len(closure))
		for _, desc := range closure {
			ids = append(ids, desc.Component.Name+":"+desc.Component.Version)
		}
		return ids
	}

	t.Run("the component version first, then everything it references, each once", func(t *testing.T) {
		closure, err := client.Closure(ctx, archive.specification(), app, "1.0.0")
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/app:1.0.0", "example.org/lib/base:3.1.0", "example.org/lib/tls:2.0.0"}, identities(closure))

		// What the closure read serves the descriptors asked for next.
		desc, err := client.Descriptor(ctx, archive.specification(), library, "2.0.0")
		require.NoError(t, err)
		require.Same(t, closure[2], desc)
	})

	t.Run("a component version without references is its own closure", func(t *testing.T) {
		closure, err := client.Closure(ctx, archive.specification(), base, "3.0.0")
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/lib/base:3.0.0"}, identities(closure))
	})

	t.Run("a reference that cannot be resolved fails the closure and names what is missing", func(t *testing.T) {
		component(app, "2.0.0").referencing(library, "9.0.0").publish(t, archive.repo)
		_, err := client.Closure(ctx, archive.specification(), app, "2.0.0")
		require.ErrorContains(t, err, "closure of component version example.org/app:2.0.0")
		require.ErrorContains(t, err, "example.org/lib/tls")
	})

	t.Run("a component a resolver of the configuration names is read from its repository", func(t *testing.T) {
		libraries := newArchive(t)
		// The same version exists in both repositories; they differ in what they reference.
		component(library, "2.0.0").publish(t, libraries.repo)
		routed := newClient(t, configuration(t, fmt.Sprintf(
			"  - type: resolvers.config.ocm.software/v1alpha1\n    resolvers:\n      - componentNamePattern: example.org/lib/tls\n        repository: %s\n",
			libraries.specification())))

		closure, err := routed.Closure(ctx, archive.specification(), app, "1.0.0")
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/app:1.0.0", "example.org/lib/base:3.1.0", "example.org/lib/tls:2.0.0"}, identities(closure))
		require.Empty(t, closure[2].Component.References, "the library is the one of the resolver's repository")

		// The same repository specification finds it again, there.
		desc, err := routed.Descriptor(ctx, archive.specification(), library, "2.0.0")
		require.NoError(t, err)
		require.Empty(t, desc.Component.References)
		// Everything else is read from the repository of the call.
		desc, err = routed.Descriptor(ctx, archive.specification(), base, "3.1.0")
		require.NoError(t, err)
		require.Equal(t, base, desc.Component.Name)
	})
}
