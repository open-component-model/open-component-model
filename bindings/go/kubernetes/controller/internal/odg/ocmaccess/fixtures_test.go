package ocmaccess_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// The marks of the attestations "docker buildx build --sbom=true" attaches to an image.
const (
	mediaTypeInTotoStatement        = "application/vnd.in-toto+json"
	annotationInTotoPredicateType   = "in-toto.io/predicate-type"
	annotationDockerReferenceType   = "vnd.docker.reference.type"
	annotationDockerReferenceDigest = "vnd.docker.reference.digest"
	referenceTypeAttestation        = "attestation-manifest"
)

// configuration decodes a generic configuration made of the given entries.
func configuration(t *testing.T, entries ...string) *genericv1.Config {
	t.Helper()
	var generic genericv1.Config
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n" + strings.Join(entries, "")
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(document), &generic), document)
	return &generic
}

// newClient returns a client built the way the service builds it: with the plugin set
// and the credential graph of a process.
func newClient(t *testing.T, cfg *genericv1.Config) *ocmaccess.Client {
	t.Helper()
	plugins, err := setup.NewPluginManager(t.Context(), cfg, slog.Default(), setup.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	graph, err := setup.NewCredentialGraph(t.Context(), cfg, setup.CredentialGraphOptions{PluginManager: plugins})
	require.NoError(t, err)
	client, err := ocmaccess.New(ocmaccess.Options{Config: cfg, Plugins: plugins, Credentials: graph})
	require.NoError(t, err)
	return client
}

// archive is a component repository in a directory (a CTF) that a test fills.
type archive struct {
	t     *testing.T
	path  string
	store *ocictf.Store
	repo  *oci.Repository
}

func newArchive(t *testing.T) *archive {
	t.Helper()
	path := t.TempDir()
	fs, err := filesystem.NewFS(path, os.O_RDWR)
	require.NoError(t, err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo, err := oci.NewRepository(ocictf.WithCTF(store), oci.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	return &archive{t: t, path: path, store: store, repo: repo}
}

// specification returns the repository specification of the archive.
func (a *archive) specification() []byte {
	return fmt.Appendf(nil, `{"type": "CommonTransportFormat/v1", "filePath": %q}`, a.path)
}

// componentVersion is a component version a test publishes.
type componentVersion struct {
	name, version string
	resources     []descriptor.Resource
	references    []descriptor.Reference
}

func component(name, version string) *componentVersion {
	return &componentVersion{name: name, version: version}
}

// referencing adds a reference to another component version.
func (c *componentVersion) referencing(name, version string) *componentVersion {
	c.references = append(c.references, descriptor.Reference{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name[strings.LastIndex(name, "/")+1:], Version: version}},
		Component:   name,
	})
	return c
}

// descriptor returns the descriptor of the component version as it is so far.
func (c *componentVersion) descriptor() *descriptor.Descriptor {
	return &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: c.name, Version: c.version}},
			Provider:      descriptor.Provider{Name: "example.org"},
			Resources:     c.resources,
			References:    c.references,
		},
	}
}

// publish stores the component version in a repository.
func (c *componentVersion) publish(t *testing.T, repo repository.ComponentVersionRepository) {
	t.Helper()
	require.NoError(t, repo.AddComponentVersion(t.Context(), c.descriptor()))
}

// withLocalBlob stores content as a local resource of the component version.
func (c *componentVersion) withLocalBlob(t *testing.T, repo repository.ComponentVersionRepository, name, mediaType, data string) *componentVersion {
	t.Helper()
	added, err := repo.AddLocalResource(t.Context(), c.name, c.version, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: c.version}},
		Type:        "blob",
		Relation:    descriptor.LocalRelation,
		Access:      &v2.LocalBlob{LocalReference: digest.FromString(data).String(), MediaType: mediaType},
	}, inmemory.New(strings.NewReader(data)))
	require.NoError(t, err)
	c.resources = append(c.resources, *added)
	return c
}

// withLocalImage adds an image that is stored in the repository of the component
// version itself (a local artifact) as a resource.
func (c *componentVersion) withLocalImage(name string, index ociImageSpecV1.Descriptor) *componentVersion {
	c.resources = append(c.resources, descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: c.version}},
		Type:        "ociImage",
		Relation:    descriptor.LocalRelation,
		Access: &v2.LocalBlob{
			Type:           ocmruntime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
			LocalReference: index.Digest.String(),
			MediaType:      index.MediaType,
		},
	})
	return c
}

// pusher is where the blobs of an image are stored: a registry repository, or the
// store of a component version in an archive.
type pusher interface {
	Push(ctx context.Context, expected ociImageSpecV1.Descriptor, content io.Reader) error
}

// platformImage describes one platform of a multi-platform image.
type platformImage struct {
	os, architecture string
	// sbom says that the image has an SBOM attestation.
	sbom bool
}

func (p platformImage) String() string { return p.os + "/" + p.architecture }

// pushImage stores a multi-platform image index, in the layout buildx produces: one
// image manifest per platform and, for the platforms that have one, an attestation
// manifest with an SPDX document. It returns the descriptor of the index.
func pushImage(t *testing.T, target pusher, platforms ...platformImage) ociImageSpecV1.Descriptor {
	t.Helper()
	ctx := t.Context()

	pushBytes := func(mediaType string, raw []byte) ociImageSpecV1.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, raw)
		require.NoError(t, target.Push(ctx, desc, bytes.NewReader(raw)))
		return desc
	}
	pushJSON := func(mediaType string, value any) ociImageSpecV1.Descriptor {
		raw, err := json.Marshal(value, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return pushBytes(mediaType, raw)
	}

	var entries []ociImageSpecV1.Descriptor
	for _, p := range platforms {
		platform := ociImageSpecV1.Platform{OS: p.os, Architecture: p.architecture}
		// Every platform has content of its own, as a real image does.
		layer := pushBytes(ociImageSpecV1.MediaTypeImageLayer, []byte("the layer of "+p.String()))
		config := pushJSON(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
			"architecture": p.architecture,
			"os":           p.os,
			"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{layer.Digest.String()}},
		})
		image := pushJSON(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    config,
			Layers:    []ociImageSpecV1.Descriptor{layer},
		})
		image.Platform = &platform
		entries = append(entries, image)
		if !p.sbom {
			continue
		}

		statement := pushJSON(mediaTypeInTotoStatement, map[string]any{
			"_type":         "https://in-toto.io/Statement/v0.1",
			"predicateType": repository.PredicateTypeSPDX,
			"predicate":     map[string]any{"spdxVersion": "SPDX-2.3", "name": p.String()},
		})
		statement.Annotations = map[string]string{annotationInTotoPredicateType: repository.PredicateTypeSPDX}
		attestationConfig := pushJSON(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
			"architecture": "unknown", "os": "unknown", "attested": p.String(),
		})
		attestation := pushJSON(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    attestationConfig,
			Layers:    []ociImageSpecV1.Descriptor{statement},
		})
		attestation.Annotations = map[string]string{
			annotationDockerReferenceType:   referenceTypeAttestation,
			annotationDockerReferenceDigest: image.Digest.String(),
		}
		attestation.Platform = &ociImageSpecV1.Platform{OS: "unknown", Architecture: "unknown"}
		entries = append(entries, attestation)
	}

	return pushJSON(ociImageSpecV1.MediaTypeImageIndex, ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: entries,
	})
}

// read returns the content of a blob.
func read(t *testing.T, data blob.ReadOnlyBlob) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, blob.Copy(&buf, data))
	return buf.String()
}

// platformsOf extracts a downloaded image (an OCI layout) and returns the platforms of
// the images in it.
func platformsOf(t *testing.T, layout blob.ReadOnlyBlob) []string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, ocilayout.Extract(t.Context(), layout, dir))
	images, err := ocilayout.Images(dir)
	require.NoError(t, err)
	platforms := make([]string, 0, len(images))
	for _, image := range images {
		platforms = append(platforms, image.Platform)
	}
	return platforms
}

// resource returns the resource of a descriptor with the given name.
func resource(t *testing.T, desc *descriptor.Descriptor, name string) *descriptor.Resource {
	t.Helper()
	for i := range desc.Component.Resources {
		if desc.Component.Resources[i].Name == name {
			return &desc.Component.Resources[i]
		}
	}
	require.FailNow(t, "no resource "+name)
	return nil
}
