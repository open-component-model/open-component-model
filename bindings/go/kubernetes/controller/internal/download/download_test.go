package download_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/download"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	componentName    = "ocm.software/test-download"
	componentVersion = "1.0.0"
)

var remoteType = ocmruntime.NewVersionedType("TestRemote", "v1")

// remoteAccess is an access type no component repository resolves by value.
type remoteAccess struct {
	Type ocmruntime.Type `json:"type"`
}

func (a *remoteAccess) GetType() ocmruntime.Type        { return a.Type }
func (a *remoteAccess) SetType(typ ocmruntime.Type)     { a.Type = typ }
func (a *remoteAccess) DeepCopyTyped() ocmruntime.Typed { return &remoteAccess{Type: a.Type} }

// remotePlugin is the resource plugin of remoteAccess. It records the credentials it was handed.
type remotePlugin struct {
	content     string
	identityErr error
	credentials []ocmruntime.Typed
}

func (p *remotePlugin) GetResourceRepositoryScheme() *ocmruntime.Scheme {
	scheme := ocmruntime.NewScheme()
	scheme.MustRegisterWithAlias(&remoteAccess{}, remoteType)
	return scheme
}

func (p *remotePlugin) GetResourceCredentialConsumerIdentity(context.Context, *descriptor.Resource) (ocmruntime.Identity, error) {
	if p.identityErr != nil {
		return nil, p.identityErr
	}
	return ocmruntime.Identity{"type": "TestRemote", "hostname": "example.com"}, nil
}

func (p *remotePlugin) UploadResource(context.Context, *descriptor.Resource, blob.ReadOnlyBlob, ocmruntime.Typed) (*descriptor.Resource, error) {
	return nil, errors.New("not supported")
}

func (p *remotePlugin) DownloadResource(_ context.Context, _ *descriptor.Resource, credentials ocmruntime.Typed) (blob.ReadOnlyBlob, error) {
	p.credentials = append(p.credentials, credentials)
	return inmemory.New(bytes.NewReader([]byte(p.content))), nil
}

// resolver hands out one repository for every component and counts how often it is asked.
type resolver struct {
	repo  repository.ComponentVersionRepository
	err   error
	calls int
}

func (r *resolver) GetComponentVersionRepositoryForComponent(context.Context, string, string) (repository.ComponentVersionRepository, error) {
	r.calls++
	return r.repo, r.err
}

func (r *resolver) GetComponentVersionRepositoryForSpecification(context.Context, ocmruntime.Typed) (repository.ComponentVersionRepository, error) {
	return r.repo, r.err
}

func (r *resolver) GetRepositorySpecificationForComponent(context.Context, string, string) (ocmruntime.Typed, error) {
	return nil, errors.New("not supported")
}

// byValueRepository hands out fixed content for every local resource it is asked for.
type byValueRepository struct {
	repository.ComponentVersionRepository
	content    string
	identities []ocmruntime.Identity
}

func (r *byValueRepository) GetLocalResource(_ context.Context, _, _ string, identity ocmruntime.Identity) (blob.ReadOnlyBlob, *descriptor.Resource, error) {
	r.identities = append(r.identities, identity)
	return inmemory.New(bytes.NewReader([]byte(r.content))), &descriptor.Resource{}, nil
}

// credentialResolver answers every identity with fixed credentials or a fixed error.
type credentialResolver struct {
	credentials ocmruntime.Typed
	err         error
	identities  []ocmruntime.Identity
}

func (r *credentialResolver) Resolve(_ context.Context, identity ocmruntime.Identity) (ocmruntime.Typed, error) {
	r.identities = append(r.identities, identity)
	return r.credentials, r.err
}

// localComponent publishes a component version with one local blob resource into a CTF.
func localComponent(t *testing.T, content string) (repository.ComponentVersionRepository, *descriptor.Descriptor) {
	t.Helper()
	r := require.New(t)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))
	r.NoError(err)

	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: componentVersion},
			},
			Provider: descriptor.Provider{Name: "ocm.software"},
		},
	}
	added, err := repo.AddLocalResource(t.Context(), componentName, componentVersion, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "manifest", Version: componentVersion}},
		Type:        "blob",
		Relation:    descriptor.LocalRelation,
		Access: &v2.LocalBlob{
			LocalReference: digest.FromString(content).String(),
			MediaType:      "application/yaml",
		},
	}, inmemory.New(bytes.NewReader([]byte(content))))
	r.NoError(err)
	desc.Component.Resources = append(desc.Component.Resources, *added)
	r.NoError(repo.AddComponentVersion(t.Context(), desc))

	return repo, desc
}

func remoteResource() *descriptor.Resource {
	return &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "remote", Version: componentVersion}},
		Type:        "blob",
		Access:      &remoteAccess{Type: remoteType},
	}
}

func read(t *testing.T, data blob.ReadOnlyBlob) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, blob.Copy(&buf, data))
	return buf.String()
}

func TestResource(t *testing.T) {
	t.Run("a local blob is read from the component repository, without plugin or credentials", func(t *testing.T) {
		r := require.New(t)
		repo, desc := localComponent(t, "kind: ConfigMap")
		resolver := &resolver{repo: repo}

		data, err := download.Resource(t.Context(), resolver, desc, &desc.Component.Resources[0], nil, nil)
		r.NoError(err)
		r.Equal("kind: ConfigMap", read(t, data))
		r.Equal(1, resolver.calls)
	})

	t.Run("a local blob whose repository cannot be resolved fails", func(t *testing.T) {
		r := require.New(t)
		_, desc := localComponent(t, "kind: ConfigMap")
		cause := errors.New("no repository")

		_, err := download.Resource(t.Context(), &resolver{err: cause}, desc, &desc.Component.Resources[0], nil, nil)
		r.ErrorIs(err, cause)
		r.ErrorContains(err, "failed to get repository for component "+componentName+":"+componentVersion)
	})

	t.Run("a local blob recording another digest than the resolved component version fails", func(t *testing.T) {
		r := require.New(t)
		repo, desc := localComponent(t, "kind: ConfigMap")
		moved := desc.Component.Resources[0]
		moved.Digest = &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: "0000"}

		_, err := download.Resource(t.Context(), &resolver{repo: repo}, desc, &moved, nil, nil)
		r.ErrorContains(err, "failed to get local resource")
	})

	t.Run("a relativeOciReference is read from the component repository, without plugin or credentials", func(t *testing.T) {
		r := require.New(t)
		repo := &byValueRepository{content: "by value"}
		resolver := &resolver{repo: repo}
		resource := &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "chart", Version: componentVersion}},
			Type:        "helmChart",
			Access: &ociv1.RelativeOCIReference{
				Type:      ocmruntime.NewVersionedType(ociv1.RelativeOCIReferenceType, ociv1.Version),
				Reference: "charts/app:1.0.0",
			},
		}

		data, err := download.Resource(t.Context(), resolver, &descriptor.Descriptor{}, resource, nil, nil)
		r.NoError(err)
		r.Equal("by value", read(t, data))
		r.Equal(1, resolver.calls)
		r.Equal([]ocmruntime.Identity{resource.ToIdentity()}, repo.identities)
	})

	t.Run("another access type is downloaded by its resource plugin, anonymously without a credential resolver", func(t *testing.T) {
		r := require.New(t)
		plugin := &remotePlugin{content: "remote content"}
		pm := manager.NewPluginManager(t.Context())
		r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(plugin))
		resolver := &resolver{}

		data, err := download.Resource(t.Context(), resolver, &descriptor.Descriptor{}, remoteResource(), nil, pm)
		r.NoError(err)
		r.Equal("remote content", read(t, data))
		r.Equal([]ocmruntime.Typed{nil}, plugin.credentials)
		r.Zero(resolver.calls, "the component repository is not involved")
	})

	t.Run("another access type is downloaded with the credentials resolved for its consumer identity", func(t *testing.T) {
		r := require.New(t)
		plugin := &remotePlugin{content: "remote content"}
		pm := manager.NewPluginManager(t.Context())
		r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(plugin))
		token := &credentialsv1.DirectCredentials{Properties: map[string]string{"token": "s3cr3t"}}
		creds := &credentialResolver{credentials: token}

		data, err := download.Resource(t.Context(), &resolver{}, &descriptor.Descriptor{}, remoteResource(), creds, pm)
		r.NoError(err)
		r.Equal("remote content", read(t, data))
		r.Equal([]ocmruntime.Typed{token}, plugin.credentials)
		r.Equal([]ocmruntime.Identity{{"type": "TestRemote", "hostname": "example.com"}}, creds.identities)
	})

	t.Run("another access type without credentials is downloaded anonymously", func(t *testing.T) {
		for name, notFound := range map[string]error{
			"plain":   credentials.ErrNotFound,
			"wrapped": errors.Join(credentials.ErrNotFound, errors.New("no match for identity")),
		} {
			r := require.New(t)
			plugin := &remotePlugin{content: "remote content"}
			pm := manager.NewPluginManager(t.Context())
			r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(plugin))

			data, err := download.Resource(t.Context(), &resolver{}, &descriptor.Descriptor{}, remoteResource(), &credentialResolver{err: notFound}, pm)
			r.NoError(err, name)
			r.Equal("remote content", read(t, data), name)
			r.Equal([]ocmruntime.Typed{nil}, plugin.credentials, name)
		}
	})

	t.Run("a failing credential resolution fails the download", func(t *testing.T) {
		r := require.New(t)
		plugin := &remotePlugin{content: "remote content"}
		pm := manager.NewPluginManager(t.Context())
		r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(plugin))
		cause := errors.New("vault unavailable")

		_, err := download.Resource(t.Context(), &resolver{}, &descriptor.Descriptor{}, remoteResource(), &credentialResolver{err: cause}, pm)
		r.ErrorIs(err, cause)
		r.ErrorContains(err, "failed to resolve credentials")
		r.Empty(plugin.credentials, "nothing is downloaded when credentials could not be looked up")
	})

	t.Run("a local blob never asks for credentials", func(t *testing.T) {
		r := require.New(t)
		repo, desc := localComponent(t, "kind: ConfigMap")
		creds := &credentialResolver{err: errors.New("must not be asked")}

		data, err := download.Resource(t.Context(), &resolver{repo: repo}, desc, &desc.Component.Resources[0], creds, nil)
		r.NoError(err)
		r.Equal("kind: ConfigMap", read(t, data))
		r.Empty(creds.identities)
	})

	t.Run("an access type without resource plugin fails", func(t *testing.T) {
		r := require.New(t)

		_, err := download.Resource(t.Context(), &resolver{}, &descriptor.Descriptor{}, remoteResource(), nil, manager.NewPluginManager(t.Context()))
		r.ErrorContains(err, "failed to get resource plugin")
	})

	t.Run("a resource without access type fails", func(t *testing.T) {
		r := require.New(t)
		for name, access := range map[string]ocmruntime.Typed{
			"no access":  nil,
			"empty type": &ocmruntime.Raw{},
		} {
			resource := remoteResource()
			resource.Access = access

			_, err := download.Resource(t.Context(), &resolver{}, &descriptor.Descriptor{}, resource, nil, manager.NewPluginManager(t.Context()))
			r.ErrorContains(err, "failed to resolve access type", name)
		}
	})
}

func TestResolveCredentials(t *testing.T) {
	t.Run("no resolver means no credentials and no plugin lookup", func(t *testing.T) {
		creds, err := download.ResolveCredentials(t.Context(), nil, remoteResource(), nil)
		require.NoError(t, err)
		require.Nil(t, creds)
	})

	t.Run("credentials that are not found mean anonymous access", func(t *testing.T) {
		r := require.New(t)
		pm := manager.NewPluginManager(t.Context())
		r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(&remotePlugin{}))

		creds, err := download.ResolveCredentials(t.Context(), pm, remoteResource(), &credentialResolver{err: credentials.ErrNotFound})
		r.NoError(err)
		r.Nil(creds)
	})

	t.Run("a resource without credential consumer identity fails", func(t *testing.T) {
		r := require.New(t)
		cause := errors.New("no identity")
		pm := manager.NewPluginManager(t.Context())
		r.NoError(pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(&remotePlugin{identityErr: cause}))

		_, err := download.ResolveCredentials(t.Context(), pm, remoteResource(), &credentialResolver{})
		r.ErrorIs(err, cause)
		r.ErrorContains(err, "failed to get resource credential consumer identity")
	})
}
