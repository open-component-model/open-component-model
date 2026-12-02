package ocmaccess_test

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// typed reads a specification as a descriptor or a scan policy carries it.
func typed(t *testing.T, document string) ocmruntime.Typed {
	t.Helper()
	raw := &ocmruntime.Raw{}
	require.NoError(t, json.Unmarshal([]byte(document), raw), document)
	return raw
}

func TestLocationOf(t *testing.T) {
	const digest = "sha256:1dce0ddb3a6efe3bc7be374e0c079ce7cbcdadf2f7343d265e65655bfdb329c9"
	for name, tc := range map[string]struct {
		specification string
		// want is the location as it is written; empty when there is none.
		want string
	}{
		"an OCI repository":                          {`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io", "subPath": "acme/components"}`, "ghcr.io/acme/components"},
		"its short type, a scheme, the default port": {`{"type": "oci", "baseUrl": "https://Registry.Example.org:443/base/"}`, "registry.example.org/base"},
		"a registry on a port of its own":            {`{"type": "OCIRepository/v1", "baseUrl": "http://localhost:5000"}`, "localhost:5000"},
		"plain http on its default port":             {`{"type": "OCIRepository/v1", "baseUrl": "http://registry.internal:80", "subPath": "/x/"}`, "registry.internal/x"},
		"a sub path that leaves the base":            {`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io/acme", "subPath": "../other"}`, ""},
		"a base URL with a user":                     {`{"type": "OCIRepository/v1", "baseUrl": "https://someone@ghcr.io/acme"}`, ""},
		"an archive":                                 {`{"type": "CommonTransportFormat/v1", "filePath": "/var/lib/ctf"}`, ""},

		"an image":                           {`{"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/app:1.0.0@` + digest + `"}`, "ghcr.io/acme/app"},
		"an image by its legacy type":        {`{"type": "ociArtifact", "imageReference": "ghcr.io/acme/app:1.0.0"}`, "ghcr.io/acme/app"},
		"an image of a registry on a port":   {`{"type": "OCIImage/v1", "imageReference": "http://localhost:5000/open/app:1"}`, "localhost:5000/open/app"},
		"an image with the oci scheme":       {`{"type": "OCIImage/v1", "imageReference": "oci://GHCR.io:443/acme/app:1"}`, "ghcr.io/acme/app"},
		"an image without registry":          {`{"type": "OCIImage/v1", "imageReference": "alpine:3"}`, ""},
		"an image whose reference is broken": {`{"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/app:1:2"}`, ""},
		"a layer of an image":                {`{"type": "OCIImageLayer/v1", "ref": "ghcr.io/acme/charts/app", "digest": "` + digest + `", "size": 7}`, "ghcr.io/acme/charts/app"},

		"a download":                           {`{"type": "wget/v1", "url": "https://downloads.example.org:8443/tools/a.tgz?token=x#top"}`, "downloads.example.org:8443/tools/a.tgz"},
		"a download with an encoded separator": {`{"type": "wget/v1", "url": "https://downloads.example.org/tools%2Fa.tgz"}`, ""},
		"a git repository":                     {`{"type": "Git/v1", "repository": "https://github.com/acme/app.git#branch=main"}`, "github.com/acme/app.git"},
		"a git repository over ssh, scp-like":  {`{"type": "Git/v1", "repository": "git@github.com:acme/app.git"}`, ""},
		"a GitHub repository":                  {`{"type": "GitHub/v1", "repoUrl": "github.com/acme/app", "commit": "0123456789012345678901234567890123456789"}`, "github.com/acme/app"},
		"an object of an S3-compatible store":  {`{"type": "S3/v2", "bucketName": "releases", "objectKey": "app/1.0.0/app.tgz", "endpoint": "https://minio.internal:9000"}`, "minio.internal:9000/releases/app/1.0.0/app.tgz"},
		"an object of AWS S3":                  {`{"type": "S3/v2", "bucketName": "releases", "objectKey": "app.tgz", "region": "eu-central-1"}`, ""},

		"content that is stored with the component version": {`{"type": "localBlob/v1", "localReference": "` + digest + `", "mediaType": "text/plain"}`, ""},
		"a relative reference":                              {`{"type": "relativeOciReference", "reference": "acme/app:1.0.0"}`, ""},
		"a type nobody knows the place of":                  {`{"type": "helm/v1", "helmRepository": "https://charts.example.org", "helmChart": "app:1.0.0"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			location, err := ocmaccess.LocationOf(typed(t, tc.specification))
			if tc.want == "" {
				require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
				assert.True(t, location.IsZero())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, location.String())
		})
	}

	t.Run("nothing has no location", func(t *testing.T) {
		_, err := ocmaccess.LocationOf(nil)
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
		_, err = ocmaccess.LocationOf(&ocmruntime.Raw{})
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
	})

	t.Run("the repository of a scan policy", func(t *testing.T) {
		location, err := ocmaccess.RepositoryLocation([]byte(`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io/acme"}`))
		require.NoError(t, err)
		assert.Equal(t, "ghcr.io/acme", location.String())
		_, err = ocmaccess.RepositoryLocation([]byte(`{"type": "CommonTransportFormat/v1", "filePath": "/x"}`))
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
		_, err = ocmaccess.RepositoryLocation([]byte(`{"baseUrl": "ghcr.io"}`))
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
		_, err = ocmaccess.RepositoryLocation(nil)
		require.ErrorIs(t, err, ocmaccess.ErrNoRepository)
	})
}

// allowed compiles what tenants may read.
func allowed(t *testing.T, tenants ...odgv1alpha1.Tenant) *odgv1alpha1.Access {
	t.Helper()
	access, err := odgv1alpha1.CompileAccess(tenants)
	require.NoError(t, err)
	return access
}

// withAccess adds a resource with the given access to a component version that is not
// published: what a check about an access needs is the descriptor, not the content.
func (c *componentVersion) withAccess(name string, access ocmruntime.Typed) *componentVersion {
	c.resources = append(c.resources, descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: c.version}},
		Type:        "blob",
		Access:      access,
	})
	return c
}

// TestTenantsOfAnArchive pins what a tenant may read of a repository without location:
// everything when the tenant is not restricted, nothing when it is.
func TestTenantsOfAnArchive(t *testing.T) {
	archive := newArchive(t)
	component(app, "1.0.0").referencing(base, "3.1.0").
		withLocalBlob(t, archive.repo, "manifest", "application/yaml", "kind: ConfigMap").
		publish(t, archive.repo)
	component(base, "3.1.0").publish(t, archive.repo)
	client := newClient(t, nil)
	ctx := t.Context()
	access := allowed(t,
		odgv1alpha1.Tenant{Pattern: "team-a", Repositories: []string{"ghcr.io/acme"}},
		odgv1alpha1.Tenant{Pattern: "platform", Repositories: []string{odgv1alpha1.AllRepositories}},
	)

	for _, tenant := range []string{"team-b", "platform", ""} {
		t.Run("a tenant that is not restricted reads it: "+tenant, func(t *testing.T) {
			reader := client.For(access, tenant)
			require.NoError(t, reader.CheckRepository(archive.specification()))
			versions, err := reader.Versions(ctx, archive.specification(), app)
			require.NoError(t, err)
			require.Equal(t, []string{"1.0.0"}, versions)
			closure, err := reader.Closure(ctx, archive.specification(), app, "1.0.0")
			require.NoError(t, err)
			require.Len(t, closure, 2)
			require.NoError(t, reader.CheckResource(ctx, archive.specification(), closure[0], resource(t, closure[0], "manifest")))
			source, err := reader.Source(ctx, archive.specification(), closure[0])
			require.NoError(t, err)
			content, err := source.Download(ctx, resource(t, closure[0], "manifest"))
			require.NoError(t, err)
			require.Equal(t, "kind: ConfigMap", read(t, content))
		})
	}
	t.Run("without any restriction in the configuration nobody is restricted", func(t *testing.T) {
		_, err := client.For(nil, "team-a").Versions(ctx, archive.specification(), app)
		require.NoError(t, err)
	})

	t.Run("a tenant that is restricted reads nothing of it", func(t *testing.T) {
		// Another tenant has read everything: what the client keeps is not handed out.
		desc, err := client.Descriptor(ctx, archive.specification(), app, "1.0.0")
		require.NoError(t, err)

		reader := client.For(access, "team-a")
		err = reader.CheckRepository(archive.specification())
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation, "the cause is named")
		assert.True(t, strings.HasPrefix(err.Error(), "location not allowed for the tenant"), err.Error())

		_, err = reader.Versions(ctx, archive.specification(), app)
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = reader.Descriptor(ctx, archive.specification(), app, "1.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = reader.Closure(ctx, archive.specification(), app, "1.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)

		manifest := resource(t, desc, "manifest")
		require.ErrorIs(t, reader.CheckResource(ctx, archive.specification(), desc, manifest), ocmaccess.ErrNotAllowed)
		source, err := reader.Source(ctx, archive.specification(), desc)
		require.NoError(t, err)
		_, err = source.Download(ctx, manifest)
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = source.SBOMs(ctx, manifest)
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
	})
}

// TestResourcesOfATenant pins which accesses of resources a restricted tenant may read:
// those whose own location is one of its repositories, wherever the descriptor came from.
func TestResourcesOfATenant(t *testing.T) {
	client := newClient(t, nil)
	ctx := t.Context()
	repository := []byte(`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io", "subPath": "acme/components"}`)
	elsewhere := []byte(`{"type": "OCIRepository/v1", "baseUrl": "ghcr.io", "subPath": "other/components"}`)
	desc := component(app, "1.0.0").
		withAccess("own", typed(t, `{"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/app:1.0.0"}`)).
		withAccess("deeper", typed(t, `{"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/team/app:1.0.0"}`)).
		withAccess("sibling", typed(t, `{"type": "OCIImage/v1", "imageReference": "ghcr.io/acme-evil/app:1.0.0"}`)).
		withAccess("foreign", typed(t, `{"type": "OCIImage/v1", "imageReference": "registry.internal/secret/app:1.0.0"}`)).
		withAccess("download", typed(t, `{"type": "wget/v1", "url": "https://downloads.example.org/tools/a.tgz"}`)).
		withAccess("chart", typed(t, `{"type": "helm/v1", "helmRepository": "https://charts.example.org", "helmChart": "app:1.0.0"}`)).
		withAccess("local", typed(t, `{"type": "localBlob/v1", "localReference": "sha256:0", "mediaType": "text/plain"}`)).
		withAccess("relative", typed(t, `{"type": "relativeOciReference", "reference": "acme/mirror/app:1.0.0"}`)).
		withAccess("relative-out", typed(t, `{"type": "relativeOciReference", "reference": "other/app:1.0.0"}`)).
		descriptor()
	access := allowed(t, odgv1alpha1.Tenant{Pattern: "team-.*", Repositories: []string{"ghcr.io/acme", "downloads.example.org/tools"}})
	restricted := client.For(access, "team-a")

	for name, want := range map[string]string{
		"own":          "ghcr.io/acme/app",
		"deeper":       "ghcr.io/acme/team/app",
		"sibling":      "ghcr.io/acme-evil/app",
		"foreign":      "registry.internal/secret/app",
		"download":     "downloads.example.org/tools/a.tgz",
		"local":        "ghcr.io/acme/components",
		"relative":     "ghcr.io/acme/mirror/app",
		"relative-out": "ghcr.io/other/app",
	} {
		t.Run("where the resource "+name+" is read from", func(t *testing.T) {
			location, err := client.ResourceLocation(ctx, repository, desc, resource(t, desc, name))
			require.NoError(t, err)
			assert.Equal(t, want, location.String())
		})
	}
	t.Run("an access of an unknown type has no location", func(t *testing.T) {
		_, err := client.ResourceLocation(ctx, repository, desc, resource(t, desc, "chart"))
		require.ErrorIs(t, err, ocmaccess.ErrNoLocation)
	})

	for name, permitted := range map[string]bool{
		"own": true, "deeper": true, "download": true, "local": true, "relative": true,
		"sibling": false, "foreign": false, "chart": false, "relative-out": false,
	} {
		t.Run(fmt.Sprintf("the restricted tenant may read %s: %t", name, permitted), func(t *testing.T) {
			res := resource(t, desc, name)
			err := restricted.CheckResource(ctx, repository, desc, res)
			if permitted {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
			assert.Contains(t, err.Error(), fmt.Sprintf("resource %q of %s:1.0.0", name, app), "the error names what is refused")

			// The source refuses the same before it asks anybody.
			source, sourceErr := restricted.Source(ctx, repository, desc)
			require.NoError(t, sourceErr)
			_, err = source.Download(ctx, res)
			require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
			_, err = source.SBOMs(ctx, res)
			require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		})
	}

	t.Run("content that is stored with the component version is where the component version is", func(t *testing.T) {
		require.ErrorIs(t, restricted.CheckResource(ctx, elsewhere, desc, resource(t, desc, "local")), ocmaccess.ErrNotAllowed)
		// An image names its own place, whatever repository its descriptor came from.
		require.NoError(t, restricted.CheckResource(ctx, elsewhere, desc, resource(t, desc, "own")))
	})

	t.Run("a tenant that is not restricted may read all of them", func(t *testing.T) {
		for i := range desc.Component.Resources {
			require.NoError(t, client.For(access, "platform").CheckResource(ctx, repository, desc, &desc.Component.Resources[i]))
			require.NoError(t, client.CheckResource(ctx, repository, desc, &desc.Component.Resources[i]))
		}
	})

	t.Run("the repository a resolver of the configuration names is the one that is asked about", func(t *testing.T) {
		routed := newClient(t, configuration(t,
			"  - type: resolvers.config.ocm.software/v1alpha1\n    resolvers:\n      - componentNamePattern: example.org/lib/*\n"+
				"        repository: {type: OCIRepository/v1, baseUrl: registry.internal, subPath: libraries}\n"))
		location, err := routed.ComponentLocation(ctx, repository, library, "2.0.0")
		require.NoError(t, err)
		assert.Equal(t, "registry.internal/libraries", location.String())
		location, err = routed.ComponentLocation(ctx, repository, app, "1.0.0")
		require.NoError(t, err)
		assert.Equal(t, "ghcr.io/acme/components", location.String())

		// Refused before a request is sent: the registry of the resolver does not exist.
		reader := routed.For(access, "team-a")
		_, err = reader.Versions(ctx, repository, library)
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		assert.Contains(t, err.Error(), "component "+library+" is read from registry.internal/libraries")
		_, err = reader.Descriptor(ctx, repository, library, "2.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		_, err = reader.Closure(ctx, repository, library, "2.0.0")
		require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
		// Content stored with a component version of that repository is there, too.
		libraryDesc := component(library, "2.0.0").withAccess("local", typed(t, `{"type": "localBlob/v1", "localReference": "sha256:0", "mediaType": "text/plain"}`)).descriptor()
		require.ErrorIs(t, reader.CheckResource(ctx, repository, libraryDesc, &libraryDesc.Component.Resources[0]), ocmaccess.ErrNotAllowed)
	})
}
