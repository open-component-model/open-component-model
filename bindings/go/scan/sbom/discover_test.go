package sbom_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ocmblob "ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	artifactref "ocm.software/open-component-model/bindings/go/descriptor/runtime/labels/artifactref/v1alpha1"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/sbom"
)

const (
	componentName    = "ocm.software/test-sbom"
	componentVersion = "1.0.0"
	targetName       = "image"
)

const spdxDocument = `{"spdxVersion":"SPDX-2.3","name":"image-sbom"}`

// localDiscoverer stands in for a repository inspecting the local artifact of a resource.
type localDiscoverer struct {
	sboms   []repository.SBOM
	err     error
	options *repository.SBOMOptions
}

func (d *localDiscoverer) DiscoverLocalSBOM(_ context.Context, _, _ string, _ runtime.Identity, opts ...repository.SBOMOption) ([]repository.SBOM, error) {
	d.options = repository.NewSBOMOptions(opts...)
	return d.sboms, d.err
}

// target is the resource SBOMs are requested for, a local blob so that the artifact
// inspection needs no plugin.
func target() descriptor.Resource {
	return descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: targetName, Version: componentVersion}},
		Type:        "ociImage",
		Access: &v2.LocalBlob{
			Type:           runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
			LocalReference: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
			MediaType:      "application/vnd.oci.image.index.v1+json",
		},
	}
}

// sbomResource is a resource of type sbom declaring that it describes the target.
func sbomResource(t *testing.T, name string, extraIdentity runtime.Identity) descriptor.Resource {
	t.Helper()
	value, err := json.Marshal(artifactref.References{{
		Identity: runtime.Identity{"name": targetName, "version": componentVersion},
	}}, runtime.JSONOptions)
	require.NoError(t, err)
	return descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{
				Name:    name,
				Version: componentVersion,
				Labels:  []descriptor.Label{{Name: artifactref.LabelName, Version: artifactref.Version, Value: value}},
			},
			ExtraIdentity: extraIdentity,
		},
		Type: sbom.ResourceTypeSBOM,
	}
}

func request(local repository.LocalSBOMDiscoverer, downloads *[]string, resources ...descriptor.Resource) sbom.Request {
	desc := &descriptor.Descriptor{
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: componentVersion}},
			Resources:     resources,
		},
	}
	req := sbom.Request{
		Descriptor: desc,
		Resource:   &desc.Component.Resources[0],
		Logger:     slog.New(slog.DiscardHandler),
		Download: func(_ context.Context, res *descriptor.Resource, _ runtime.Identity) (ocmblob.ReadOnlyBlob, error) {
			*downloads = append(*downloads, res.Name)
			return inmemory.New(bytes.NewReader([]byte(spdxDocument))), nil
		},
	}
	if local != nil {
		req.DiscoverLocal = local
	}
	return req
}

func with(req sbom.Request, opts []repository.SBOMOption) sbom.Request {
	req.Options = opts
	return req
}

func completeCoverage() []repository.SBOMOption {
	return []repository.SBOMOption{repository.WithAllSBOMPlatforms(), repository.WithCompleteSBOMCoverage()}
}

func TestDiscover_ArtifactReferences(t *testing.T) {
	amd64 := runtime.Identity{"os": "linux", "architecture": "amd64"}
	attested := []repository.SBOM{
		{Platform: repository.Platform{OS: "linux", Architecture: "amd64"}, ID: "sha256:a"},
		{Platform: repository.Platform{OS: "linux", Architecture: "arm64"}, ID: "sha256:b"},
	}

	tests := []struct {
		name          string
		sbomResources []runtime.Identity // extra identities, one sbom resource each
		options       []repository.SBOMOption
		local         *localDiscoverer
		wantIDs       []string
		wantPlatforms []string
		wantDownloads int
		wantInspected bool
	}{
		{
			name:          "a platform specific sbom resource is returned without complete coverage",
			sbomResources: []runtime.Identity{amd64},
			options:       []repository.SBOMOption{repository.WithAllSBOMPlatforms()},
			local:         &localDiscoverer{sboms: attested},
			wantIDs:       []string{"architecture=amd64,name=image-sbom-0,os=linux,version=1.0.0"},
			wantPlatforms: []string{"linux/amd64"},
			wantDownloads: 1,
		},
		{
			name:          "a platform specific sbom resource is ignored under complete coverage",
			sbomResources: []runtime.Identity{amd64},
			options:       completeCoverage(),
			local:         &localDiscoverer{sboms: attested},
			wantIDs:       []string{"sha256:a", "sha256:b"},
			wantPlatforms: []string{"linux/amd64", "linux/arm64"},
			wantInspected: true,
		},
		{
			name:          "an architecture alone already names a platform",
			sbomResources: []runtime.Identity{{"architecture": "amd64"}},
			options:       completeCoverage(),
			local:         &localDiscoverer{sboms: attested},
			wantIDs:       []string{"sha256:a", "sha256:b"},
			wantPlatforms: []string{"linux/amd64", "linux/arm64"},
			wantInspected: true,
		},
		{
			name:          "one platform specific sbom resource among platform-less ones spoils the proof",
			sbomResources: []runtime.Identity{nil, amd64},
			options:       completeCoverage(),
			local:         &localDiscoverer{sboms: attested},
			wantIDs:       []string{"sha256:a", "sha256:b"},
			wantPlatforms: []string{"linux/amd64", "linux/arm64"},
			wantInspected: true,
		},
		{
			name:          "a platform-less sbom resource covers the artifact as a whole under complete coverage",
			sbomResources: []runtime.Identity{nil},
			options:       completeCoverage(),
			local:         &localDiscoverer{sboms: attested},
			wantIDs:       []string{"name=image-sbom-0,version=1.0.0"},
			wantPlatforms: []string{""},
			wantDownloads: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resources := []descriptor.Resource{target()}
			for i, extraIdentity := range tc.sbomResources {
				resources = append(resources, sbomResource(t, "image-sbom-"+string(rune('0'+i)), extraIdentity))
			}
			var downloads []string

			sboms, err := sbom.Discover(t.Context(), with(request(tc.local, &downloads, resources...), tc.options))
			require.NoError(t, err)

			ids := make([]string, 0, len(sboms))
			platforms := make([]string, 0, len(sboms))
			for _, found := range sboms {
				ids = append(ids, found.ID)
				platforms = append(platforms, found.Platform.String())
			}
			assert.Equal(t, tc.wantIDs, ids)
			assert.Equal(t, tc.wantPlatforms, platforms)
			assert.Len(t, downloads, tc.wantDownloads, "sbom resources that are no proof of coverage must not be downloaded")
			assert.Equal(t, tc.wantInspected, tc.local.options != nil)
			if tc.wantInspected {
				assert.True(t, tc.local.options.AllPlatforms && tc.local.options.CompleteCoverage,
					"the options reach the artifact inspection")
			}
		})
	}

	t.Run("detects the predicate type of a referencing sbom resource", func(t *testing.T) {
		var downloads []string
		sboms, err := sbom.Discover(t.Context(), request(nil, &downloads, target(), sbomResource(t, "image-sbom", nil)))
		require.NoError(t, err)
		require.Len(t, sboms, 1)
		assert.Equal(t, repository.PredicateTypeSPDX, sboms[0].PredicateType)
		assert.Equal(t, "image-sbom", sboms[0].Name)
		assert.JSONEq(t, spdxDocument, string(sboms[0].Data))
	})
}

func TestDiscover_Errors(t *testing.T) {
	t.Run("incomplete coverage of the artifact is returned unchanged", func(t *testing.T) {
		incomplete := &repository.IncompleteSBOMCoverageError{Missing: []repository.Platform{{OS: "linux", Architecture: "arm64"}}}
		var downloads []string

		_, err := sbom.Discover(t.Context(), with(request(&localDiscoverer{err: incomplete}, &downloads,
			target(), sbomResource(t, "image-sbom", runtime.Identity{"architecture": "amd64"})), completeCoverage()))

		require.ErrorIs(t, err, repository.ErrIncompleteSBOMCoverage)
		require.NotErrorIs(t, err, sbom.ErrNoSBOM, "sboms that do not cover every platform are not absent sboms")
		assert.Equal(t, "sbom coverage is incomplete: no sbom for linux/arm64", err.Error())
		assert.Empty(t, downloads)
	})

	t.Run("a resource without access has no sbom", func(t *testing.T) {
		resource := target()
		resource.Access = nil
		var downloads []string

		_, err := sbom.Discover(t.Context(), request(nil, &downloads, resource))

		require.ErrorIs(t, err, sbom.ErrNoSBOM)
		assert.Equal(t, `no sbom found for resource "name=image,version=1.0.0": nothing in the component version references it, and it has no access to inspect for an attached one`, err.Error())
	})

	t.Run("a local blob in a repository without local discovery has no sbom", func(t *testing.T) {
		var downloads []string

		_, err := sbom.Discover(t.Context(), request(nil, &downloads, target()))

		require.ErrorIs(t, err, sbom.ErrNoSBOM)
		assert.Equal(t, `no sbom found for resource "name=image,version=1.0.0": nothing in the component version references it, and its access type "LocalBlob/v1" cannot be inspected for an attached sbom (repository does not support local sbom discovery)`, err.Error())
	})

	t.Run("a failing inspection of the local artifact has no sbom and keeps its cause", func(t *testing.T) {
		cause := errors.New("no buildx SBOM attestation found")
		var downloads []string

		_, err := sbom.Discover(t.Context(), request(&localDiscoverer{err: cause}, &downloads, target()))

		require.ErrorIs(t, err, sbom.ErrNoSBOM)
		require.ErrorIs(t, err, cause)
	})

	t.Run("a failing download of a referencing sbom resource is not an absent sbom", func(t *testing.T) {
		cause := errors.New("registry unavailable")
		var downloads []string
		req := request(nil, &downloads, target(), sbomResource(t, "image-sbom", nil))
		req.Download = func(context.Context, *descriptor.Resource, runtime.Identity) (ocmblob.ReadOnlyBlob, error) {
			return nil, cause
		}

		_, err := sbom.Discover(t.Context(), req)

		require.ErrorIs(t, err, cause)
		require.NotErrorIs(t, err, sbom.ErrNoSBOM)
	})
}

var remoteType = runtime.NewVersionedType("TestRemote", "v1")

// remoteAccess is an access type only remotePlugin knows.
type remoteAccess struct {
	Type runtime.Type `json:"type"`
}

func (a *remoteAccess) GetType() runtime.Type        { return a.Type }
func (a *remoteAccess) SetType(typ runtime.Type)     { a.Type = typ }
func (a *remoteAccess) DeepCopyTyped() runtime.Typed { return &remoteAccess{Type: a.Type} }

// remotePlugin is a resource plugin inspecting the artifact behind a remoteAccess.
type remotePlugin struct {
	sboms []repository.SBOM
	err   error
}

func (p *remotePlugin) GetResourceRepositoryScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	scheme.MustRegisterWithAlias(&remoteAccess{}, remoteType)
	return scheme
}

func (p *remotePlugin) GetResourceCredentialConsumerIdentity(context.Context, *descriptor.Resource) (runtime.Identity, error) {
	return nil, errors.New("anonymous")
}

func (p *remotePlugin) UploadResource(context.Context, *descriptor.Resource, ocmblob.ReadOnlyBlob, runtime.Typed) (*descriptor.Resource, error) {
	return nil, errors.New("not supported")
}

func (p *remotePlugin) DownloadResource(context.Context, *descriptor.Resource, runtime.Typed) (ocmblob.ReadOnlyBlob, error) {
	return nil, errors.New("not supported")
}

func (p *remotePlugin) DiscoverSBOM(context.Context, *descriptor.Resource, runtime.Typed, ...repository.SBOMOption) ([]repository.SBOM, error) {
	return p.sboms, p.err
}

func TestDiscover_DiscovererErrors(t *testing.T) {
	incomplete := &repository.IncompleteSBOMCoverageError{Missing: []repository.Platform{{OS: "linux", Architecture: "arm64"}}}

	tests := []struct {
		name           string
		err            error
		wantNoSBOM     bool
		wantIncomplete bool
	}{
		{name: "no attestation", err: fmt.Errorf("%w: %q", notFound("no buildx SBOM attestation found"), "ghcr.io/acme/app:1"), wantNoSBOM: true},
		{name: "not an image index", err: fmt.Errorf("%w: %q", notFound("reference does not resolve to an image index"), "ghcr.io/acme/app:1"), wantNoSBOM: true},
		{name: "platform not in the index", err: fmt.Errorf("%w: %q", notFound("platform not present in index"), "ghcr.io/acme/app:1"), wantNoSBOM: true},
		{name: "any other failure", err: errors.New("boom")},
		{name: "incomplete coverage", err: incomplete, wantIncomplete: true},
	}

	paths := map[string]func(t *testing.T, err error) sbom.Request{
		"remote access": func(t *testing.T, err error) sbom.Request {
			t.Helper()
			pm := manager.NewPluginManager(t.Context())
			require.NoError(t, pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(&remotePlugin{err: err}))
			resource := target()
			resource.Access = &remoteAccess{Type: remoteType}
			var downloads []string
			req := request(nil, &downloads, resource)
			req.PluginManager = pm
			return req
		},
		"local blob": func(_ *testing.T, err error) sbom.Request {
			var downloads []string
			return request(&localDiscoverer{err: err}, &downloads, target())
		},
	}

	for path, newRequest := range paths {
		for _, tc := range tests {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				_, err := sbom.Discover(t.Context(), with(newRequest(t, tc.err), completeCoverage()))

				require.ErrorIs(t, err, tc.err, "the cause stays in the chain")
				assert.Contains(t, err.Error(), tc.err.Error())
				assert.Equal(t, tc.wantIncomplete, errors.Is(err, repository.ErrIncompleteSBOMCoverage))
				if path == "remote access" {
					assert.Equal(t, tc.wantNoSBOM, errors.Is(err, sbom.ErrNoSBOM))
					assert.Equal(t, tc.err.Error(), err.Error(), "what a user reads is the discoverer's own message")
					return
				}
				// A local blob the repository cannot inspect has always been reported as having no
				// sbom, whatever the reason; only incomplete coverage passes through.
				assert.Equal(t, !tc.wantIncomplete, errors.Is(err, sbom.ErrNoSBOM))
			})
		}
	}

	t.Run("sboms attached to a remote artifact are returned", func(t *testing.T) {
		pm := manager.NewPluginManager(t.Context())
		require.NoError(t, pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(&remotePlugin{sboms: []repository.SBOM{{ID: "sha256:a"}}}))
		resource := target()
		resource.Access = &remoteAccess{Type: remoteType}
		var downloads []string
		req := request(nil, &downloads, resource)
		req.PluginManager = pm

		sboms, err := sbom.Discover(t.Context(), req)
		require.NoError(t, err)
		require.Len(t, sboms, 1)
	})
}

// notFound stands in for a sentinel of a discoverer that matches repository.ErrSBOMNotFound.
func notFound(message string) error {
	return fmt.Errorf("%s%w", message, absent{})
}

// absent matches repository.ErrSBOMNotFound without adding to the message.
type absent struct{}

func (absent) Error() string        { return "" }
func (absent) Is(target error) bool { return target == repository.ErrSBOMNotFound }
