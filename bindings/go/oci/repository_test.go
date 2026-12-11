package oci_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "crypto/sha512" // SHA-384 and SHA-512 OCI roots

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/oci/internal/identity"
	"ocm.software/open-component-model/bindings/go/oci/internal/pack"
	"ocm.software/open-component-model/bindings/go/oci/resolver/url"
	"ocm.software/open-component-model/bindings/go/oci/spec"
	access "ocm.software/open-component-model/bindings/go/oci/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci/spec/annotations"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	ocistream "ocm.software/open-component-model/bindings/go/oci/stream"
	"ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var testScheme = runtime.NewScheme()

func init() {
	access.MustAddToScheme(testScheme)
	v2.MustAddToScheme(testScheme)
}

func Repository(t *testing.T, options ...oci.RepositoryOption) *oci.Repository {
	t.Helper()
	opts := append([]oci.RepositoryOption{oci.WithTempDir(t.TempDir())}, options...)
	repo, err := oci.NewRepository(opts...)
	require.NoError(t, err, "Failed to create repository")
	return repo
}

func TestRepository_AddComponentVersion(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Create a test component descriptor
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{
				Name: "test-provider",
			},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}
	_, err = repo.GetComponentVersion(ctx, desc.Component.Name, desc.Component.Version)
	r.Error(err)
	r.ErrorIs(err, repository.ErrNotFound)

	// Test adding component version
	err = repo.AddComponentVersion(ctx, desc)
	r.NoError(err, "Failed to add component version when it should succeed")

	err = repo.AddComponentVersion(ctx, desc)
	r.NoError(err, "Failed to add component version when it should succeed")

	desc2, err := repo.GetComponentVersion(ctx, desc.Component.Name, desc.Component.Version)
	r.NoError(err, "Failed to get component version after adding it")

	r.NotNil(desc2, "Component version should not be nil after adding it")
	r.Equal(desc.Component.Name, desc2.Component.Name, "Component name should match")
}

func TestRepository_GetComponentVersion(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Test getting non-existent component version
	desc, err := repo.GetComponentVersion(ctx, "ocm.software/test-component", "1.0.0")
	r.Error(err, "Expected error when getting non-existent component version")
	r.Nil(desc, "Expected nil descriptor when getting non-existent component version")

	// Create a test component descriptor
	desc = &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{
				Name: "test-provider",
			},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}
	// Test adding component version
	err = repo.AddComponentVersion(ctx, desc)
	r.NoError(err, "Failed to add component version when it should succeed")

	desc, err = repo.GetComponentVersion(ctx, "ocm.software/test-component", "1.0.0")
	r.NoError(err, "No error expected when getting existing component version")
	r.NotNil(desc, "Expected non-nil descriptor when getting existing component version")
}

func TestRepository_ReadLegacyOCIArtifactDigest(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store), oci.WithScheme(testScheme))
	artifact, root := buildTestManifestStream(t)
	resourceStore, err := store.StoreForReference(ctx, "test-image:1.0.0")
	r.NoError(err)
	r.NoError(oras.CopyGraph(ctx, artifact, resourceStore, root, oras.DefaultCopyGraphOptions))
	r.NoError(resourceStore.Tag(ctx, root, "1.0.0"))

	legacyDigest := &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "genericBlobDigest/v1",
		Value:                  root.Digest.Encoded(),
	}
	component := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/legacy-digest", Version: "1.0.0"}},
			Provider:      descriptor.Provider{Name: "test-provider"},
			Resources: []descriptor.Resource{{
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "artifact", Version: "1.0.0"}},
				Type:        "ociImage",
				Relation:    descriptor.ExternalRelation,
				Access: &v1.OCIImage{
					Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
					ImageReference: "test-image:1.0.0",
				},
				Digest: legacyDigest,
			}},
		},
	}
	r.NoError(repo.AddComponentVersion(ctx, component))

	got, err := repo.GetComponentVersion(ctx, component.Component.Name, component.Component.Version)
	r.NoError(err)
	r.Len(got.Component.Resources, 1)
	r.Equal(legacyDigest, got.Component.Resources[0].Digest)
	var ociAccess v1.OCIImage
	r.NoError(testScheme.Convert(got.Component.Resources[0].Access, &ociAccess))
	got.Component.Resources[0].Access = &ociAccess
	processed, err := repo.ProcessResourceDigest(ctx, &got.Component.Resources[0])
	r.NoError(err)
	r.Equal(legacyDigest, processed.Digest)

	stream, err := repo.DownloadResourceStream(ctx, &got.Component.Resources[0])
	r.NoError(err)
	layout, err := stream.Materialize(ctx)
	r.NoError(err)
	downloadedRoot, err := tar.CopyOCILayoutWithIndex(ctx, memory.New(), layout, tar.CopyOCILayoutWithIndexOptions{})
	r.NoError(err)
	r.Equal(root.Digest, downloadedRoot.Digest)

	got, err = repo.GetComponentVersion(ctx, component.Component.Name, component.Component.Version)
	r.NoError(err)
	r.Equal(legacyDigest, got.Component.Resources[0].Digest)
}

func TestRepository_GetLocalResource(t *testing.T) {
	type getLocalResourceTestCase struct {
		name                     string
		resource                 *descriptor.Resource
		content                  []byte
		identity                 map[string]string
		expectError              bool
		errorContains            string
		setupComponent           bool
		setupComponentLikeOldOCM bool
		checkContent             func(t *testing.T, original []byte, actual []byte)
	}

	// Create test resources with different configurations
	testCases := []getLocalResourceTestCase{
		{
			name: "non-existent component",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: "sha256:1234567890",
					MediaType:      "application/octet-stream",
				},
			},
			identity: map[string]string{
				"name":    "test-resource",
				"version": "1.0.0",
			},
			expectError:    true,
			setupComponent: false,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "non-existent resource in existing component",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("test content").String(),
					MediaType:      "application/octet-stream",
				},
			},
			identity: map[string]string{
				"name":    "test-resource",
				"version": "1.0.0",
			},
			setupComponent: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "resource with platform-specific identity",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "platform-resource",
						Version: "1.0.0",
					},
					ExtraIdentity: map[string]string{
						"architecture": "amd64",
						"os":           "linux",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("platform specific content").String(),
					MediaType:      "application/octet-stream",
				},
			},
			content: []byte("platform specific content"),
			identity: map[string]string{
				"name":         "platform-resource",
				"version":      "1.0.0",
				"architecture": "amd64",
				"os":           "linux",
			},
			setupComponent: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "resource from legacy component version without top-level index",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "legacy-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("legacy content").String(),
					MediaType:      "application/octet-stream",
				},
			},
			content: []byte("legacy content"),
			identity: map[string]string{
				"name":    "legacy-resource",
				"version": "1.0.0",
			},
			setupComponentLikeOldOCM: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "resource with invalid identity",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "platform-resource",
						Version: "1.0.0",
					},
					ExtraIdentity: map[string]string{
						"architecture": "amd64",
						"os":           "linux",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("platform specific content").String(),
					MediaType:      "application/octet-stream",
				},
			},
			identity: map[string]string{
				"name":    "test-resource",
				"version": "1.0.0",
			},
			expectError:    true,
			errorContains:  "found 0 candidates while looking for resource \"name=test-resource,version=1.0.0\", but expected exactly one",
			setupComponent: true,
		},
		{
			name: "single layer image manifest",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "single-layer-manifest",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("single layer manifest content").String(),
					MediaType:      ociImageSpecV1.MediaTypeImageManifest,
				},
			},
			content: []byte("single layer manifest content"),
			identity: map[string]string{
				"name":    "single-layer-manifest",
				"version": "1.0.0",
			},
			setupComponent: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "oci layout resource",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "oci-layout-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("oci layout content").String(),
					MediaType:      layout.MediaTypeOCIImageLayoutV1 + "+tar+gzip",
				},
			},
			content: func(t *testing.T) []byte {
				t.Helper()
				// Create a buffer to hold the OCI layout
				buf := bytes.NewBuffer(nil)
				layout, err := tar.NewOCILayoutWriterWithTempFile(buf, t.TempDir())
				require.NoError(t, err)

				// Create a descriptor for our content
				content := []byte("oci layout content")
				desc := ociImageSpecV1.Descriptor{
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    digest.FromBytes(content),
					Size:      int64(len(content)),
				}

				// Push the content
				require.NoError(t, layout.Push(t.Context(), desc, bytes.NewReader(content)))

				// Create a manifest
				manifest, err := oras.PackManifest(t.Context(), layout, oras.PackManifestVersion1_1, ociImageSpecV1.MediaTypeImageManifest, oras.PackManifestOptions{
					Layers: []ociImageSpecV1.Descriptor{desc},
				})
				require.NoError(t, err, "Failed to create manifest")

				// Tag the manifest
				require.NoError(t, layout.Tag(t.Context(), manifest, "test-tag"))

				// Close the layout
				require.NoError(t, layout.Close())

				return buf.Bytes()
			}(t),
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				r := require.New(t)
				store, err := tar.ReadOCILayout(t.Context(), inmemory.New(bytes.NewReader(original)))
				r.NoError(err, "Failed to read OCI layout")
				t.Cleanup(func() {
					r.NoError(store.Close(), "Failed to close blob reader")
				})
				r.Len(store.Index.Manifests, 1, "Expected one manifest in the OCI layout")
			},
			identity: map[string]string{
				"name":    "oci-layout-resource",
				"version": "1.0.0",
			},
			expectError:    false,
			setupComponent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			// Create a test component descriptor
			desc := &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					Provider: descriptor.Provider{
						Name: "test-provider",
					},
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{
							Name:    "ocm.software/test-component",
							Version: "1.0.0",
						},
					},
				},
			}
			desc.Component.Resources = append(desc.Component.Resources, *tc.resource)

			// Setup component if needed
			if tc.setupComponent {
				// Add the resource first
				b := inmemory.New(bytes.NewReader(tc.content))
				newRes, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, tc.resource, b)
				r.NoError(err, "Failed to add test resource")
				r.NotNil(newRes, "Resource should not be nil after adding")
				desc.Component.Resources[0] = *newRes

				// Then add the component version
				err = repo.AddComponentVersion(ctx, desc)
				r.NoError(err, "Failed to setup test component")
			} else if tc.setupComponentLikeOldOCM {
				// Setup legacy component version
				setupLegacyComponentVersion(t, store, ctx, tc.content, tc.resource)
			}

			// Test getting the resource
			blob, _, err := repo.GetLocalResource(ctx, desc.Component.Name, desc.Component.Version, tc.identity)
			if tc.expectError {
				r.Error(err, "Expected error but got none")
				if tc.errorContains != "" {
					r.Contains(err.Error(), tc.errorContains, "Error message should contain expected text")
				}
				r.Nil(blob, "Blob should be nil when error occurs")
			} else {
				r.NoError(err, "Unexpected error when getting resource")
				r.NotNil(blob, "Blob should not be nil for successful retrieval")

				// Verify blob content if it was provided
				if tc.content != nil {
					reader, err := blob.ReadCloser()
					r.NoError(err, "Failed to get blob reader")
					defer reader.Close()

					content, err := io.ReadAll(reader)
					r.NotErrorIs(err, fmt.Errorf("failed to read blob content: %w", err))

					// If the content is gzipped (starts with gzip magic number), decompress it
					if len(content) >= 2 && content[0] == 0x1f && content[1] == 0x8b {
						gzipReader, err := gzip.NewReader(bytes.NewReader(content))
						r.NoError(err, "Failed to create gzip reader")
						defer gzipReader.Close()
						content, err = io.ReadAll(gzipReader)
						r.NoError(err, "Failed to decompress content")
					}
					tc.checkContent(t, tc.content, content)
				}
			}
		})
	}
}

// TestRepository_GetLocalResource_MultipleResourcesSameNameVersion tests that GetLocalResource
// correctly resolves a resource when multiple resources share the same name+version but differ
// by extraIdentity. This is the bug described in the OCM spec issue where CTFGetLocalResource
// lookup was matching all candidates instead of exactly one.
func TestRepository_GetLocalResource_MultipleResourcesSameNameVersion(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{Name: "test-provider"},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}

	content1 := []byte("content for resource 1 - no extraIdentity")
	content2 := []byte("content for resource 2 - type=helmChart")
	content3 := []byte("content for resource 3 - type=helmChartImagemap")

	res1 := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "my-resource", Version: "v1.0.0"},
		},
		Type: "ociImage",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(content1).String(),
			MediaType:      "application/octet-stream",
		},
	}
	res2 := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta:    descriptor.ObjectMeta{Name: "my-resource", Version: "v1.0.0"},
			ExtraIdentity: map[string]string{"type": "helmChart"},
		},
		Type: "helmChart",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(content2).String(),
			MediaType:      "application/octet-stream",
		},
	}
	res3 := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta:    descriptor.ObjectMeta{Name: "my-resource", Version: "v1.0.0"},
			ExtraIdentity: map[string]string{"type": "helmChartImagemap"},
		},
		Type: "helmChart",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(content3).String(),
			MediaType:      "application/octet-stream",
		},
	}

	newRes1, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, res1, inmemory.New(bytes.NewReader(content1)))
	r.NoError(err)
	newRes2, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, res2, inmemory.New(bytes.NewReader(content2)))
	r.NoError(err)
	newRes3, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, res3, inmemory.New(bytes.NewReader(content3)))
	r.NoError(err)

	desc.Component.Resources = []descriptor.Resource{*newRes1, *newRes2, *newRes3}
	r.NoError(repo.AddComponentVersion(ctx, desc))

	tests := []struct {
		name            string
		identity        runtime.Identity
		expectedContent []byte
	}{
		{
			name:            "resource with no extraIdentity",
			identity:        newRes1.ToIdentity(),
			expectedContent: content1,
		},
		{
			name:            "resource with type=helmChart extraIdentity",
			identity:        newRes2.ToIdentity(),
			expectedContent: content2,
		},
		{
			name:            "resource with type=helmChartImagemap extraIdentity",
			identity:        newRes3.ToIdentity(),
			expectedContent: content3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			b, _, err := repo.GetLocalResource(ctx, desc.Component.Name, desc.Component.Version, tc.identity)
			r.NoError(err, "GetLocalResource must resolve exactly one resource when extraIdentity distinguishes them")
			r.NotNil(b)

			reader, err := b.ReadCloser()
			r.NoError(err)
			defer reader.Close()
			got, err := io.ReadAll(reader)
			r.NoError(err)
			r.Equal(string(tc.expectedContent), string(got))
		})
	}
}

func TestRepository_DownloadUploadResource(t *testing.T) {
	artifactMediaType := "application/custom"
	tests := []struct {
		name           string
		resource       *descriptor.Resource
		content        []byte
		wantErr        bool
		useLocalUpload bool
	}{
		{
			name: "resource with valid OCI image access",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "ociImage",
				Access: &v1.OCIImage{
					ImageReference: "test-image:latest",
				},
			},
			content:        []byte("test content"),
			wantErr:        false,
			useLocalUpload: false,
		},
		{
			name: "resource with valid OCI image layer access",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-layer-resource",
						Version: "1.0.0",
					},
				},
				Type: "ociImageLayer",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("test layer content").String(),
					MediaType:      artifactMediaType,
				},
			},
			content:        []byte("test layer content"),
			wantErr:        false,
			useLocalUpload: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			// Create a mock resolver with a memory store
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			// Create a test component descriptor
			desc := &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					Provider: descriptor.Provider{
						Name: "test-provider",
					},
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{
							Name:    "ocm.software/test-component",
							Version: "1.0.0",
						},
					},
				},
			}

			// Add the resource to the component descriptor
			desc.Component.Resources = append(desc.Component.Resources, *tc.resource)

			b := inmemory.New(bytes.NewReader(tc.content))

			var downloadedRes blob.ReadOnlyBlob
			if tc.useLocalUpload {
				// Use AddLocalResource for local uploads
				var newRes *descriptor.Resource
				newRes, err = repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, tc.resource, b)
				r.NoError(err, "Failed to add local resource")
				r.NotNil(newRes, "Resource should not be nil after adding")

				r.NotNil(newRes.Access)
				r.IsType(&v2.LocalBlob{}, newRes.Access)
				r.Nil(newRes.Access.(*v2.LocalBlob).GlobalAccess, "in CTF, there should not be any global access")

				// Add the component version
				err = repo.AddComponentVersion(ctx, desc)
				r.NoError(err, "Failed to add component version")

				// Try to get the resource back using GetResource with the global access
				downloadedRes, newRes, err = repo.GetLocalResource(ctx, desc.Component.Name, desc.Component.Version, newRes.ToIdentity())
				r.NoError(err, "Failed to download resource")
				r.NotNil(newRes, "received resource should not be nil")
				r.NotNil(downloadedRes, "downloaded resource blob should not be nil")
			} else {
				// Use UploadResource for global uploads
				// Create a temporary OCI store
				buf := bytes.NewBuffer(nil)
				store, storeErr := tar.NewOCILayoutWriterWithTempFile(buf, t.TempDir())
				r.NoError(storeErr)

				base := content.NewDescriptorFromBytes("", tc.content)
				r.NoError(store.Push(ctx, base, bytes.NewReader(tc.content)), "Failed to push content to store")
				var manifestDesc ociImageSpecV1.Descriptor
				manifestDesc, err = oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, artifactMediaType, oras.PackManifestOptions{
					Layers: []ociImageSpecV1.Descriptor{base},
				})
				r.NoError(err, "Failed to create manifest descriptor")

				// Tag the manifest
				err = store.Tag(ctx, manifestDesc, "test-image:latest")
				r.NoError(err, "Failed to tag manifest")

				r.NoError(store.Close())

				// Upload the resource with the store content
				b := inmemory.New(buf)
				newRes, err := repo.UploadResource(ctx, tc.resource, b)
				r.NoError(err, "Failed to upload test resource")
				r.NotNil(newRes, "Resource should not be nil after uploading")

				// Download the resource
				downloadedRes, err = repo.DownloadResource(ctx, newRes)
				r.NoError(err, "Failed to download resource")
				r.NotNil(downloadedRes, "Downloaded resource should not be nil")
			}

			if tc.wantErr {
				r.Error(err, "Expected error but got none")
				return
			}

			if tc.useLocalUpload {
				// for local resources, the resource is opinionated as single layer oci artifact, so we can directly
				// use the data
				var data bytes.Buffer
				r.NoError(blob.Copy(&data, downloadedRes), "Failed to copy blob content")
				r.Equal(tc.content, data.Bytes(), "Downloaded content should match original content")
			} else {
				// for global resources, the access is a generic oci layout that is not opinionated
				imageLayout, err := tar.ReadOCILayout(ctx, downloadedRes)
				r.NoError(err, "Failed to read OCI layout")
				t.Cleanup(func() {
					r.NoError(imageLayout.Close(), "Failed to close blob reader")
				})

				r.Len(imageLayout.Index.Manifests, 1, "Expected one manifest in the OCI layout")
				// Verify the downloaded content
				manifestRaw, err := imageLayout.Fetch(ctx, imageLayout.Index.Manifests[0])
				r.NoError(err, "Failed to fetch manifest")
				t.Cleanup(func() {
					r.NoError(manifestRaw.Close(), "Failed to close manifest reader")
				})
				var manifest ociImageSpecV1.Manifest
				r.NoError(json.UnmarshalRead(manifestRaw, &manifest), "Failed to unmarshal manifest")

				r.Equal(manifest.ArtifactType, artifactMediaType)

				r.Len(manifest.Layers, 1, "Expected one layer in the OCI layout")

				layer := manifest.Layers[0]

				layerRaw, err := imageLayout.Fetch(ctx, layer)
				r.NoError(err, "Failed to fetch layer")
				t.Cleanup(func() {
					r.NoError(layerRaw.Close(), "Failed to close layer reader")
				})

				downloadedContent, err := io.ReadAll(layerRaw)
				r.NoError(err, "Failed to read blob content")
				r.Equal(tc.content, downloadedContent, "Downloaded content should match original content")
			}
		})
	}
}

func TestRepository_DownloadUploadSource(t *testing.T) {
	artifactMediaType := "application/custom"
	tests := []struct {
		name           string
		source         *descriptor.Source
		content        []byte
		wantErr        bool
		useLocalUpload bool
	}{
		{
			name: "source with valid OCI image access",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-source",
						Version: "1.0.0",
					},
				},
				Type: "ociImage",
				Access: &v1.OCIImage{
					ImageReference: "test-image:latest",
				},
			},
			content:        []byte("test content"),
			wantErr:        false,
			useLocalUpload: false,
		},
		{
			name: "source with valid OCI image layer access",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-layer-source",
						Version: "1.0.0",
					},
				},
				Type: "ociImageLayer",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("test layer content").String(),
					MediaType:      artifactMediaType,
				},
			},
			content:        []byte("test layer content"),
			wantErr:        false,
			useLocalUpload: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			// Create a mock resolver with a memory store
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			// Create a test component descriptor
			desc := &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					Provider: descriptor.Provider{
						Name: "test-provider",
					},
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{
							Name:    "ocm.software/test-component",
							Version: "1.0.0",
						},
					},
				},
			}

			// Add the source to the component descriptor
			desc.Component.Sources = append(desc.Component.Sources, *tc.source)

			b := inmemory.New(bytes.NewReader(tc.content))

			var downloadedSrc blob.ReadOnlyBlob
			if tc.useLocalUpload {
				// Use AddLocalSource for local uploads
				var newSrc *descriptor.Source
				newSrc, err = repo.AddLocalSource(ctx, desc.Component.Name, desc.Component.Version, tc.source, b)
				r.NoError(err, "Failed to add local source")
				r.NotNil(newSrc, "Source should not be nil after adding")

				r.NotNil(newSrc.Access)
				r.IsType(&v2.LocalBlob{}, newSrc.Access)
				r.Nil(newSrc.Access.(*v2.LocalBlob).GlobalAccess, "in CTF, there should not be any global access")

				// Add the component version
				err = repo.AddComponentVersion(ctx, desc)
				r.NoError(err, "Failed to add component version")

				// Try to get the source back using GetSource with the global access
				downloadedSrc, newSrc, err = repo.GetLocalSource(ctx, desc.Component.Name, desc.Component.Version, newSrc.ToIdentity())
				r.NoError(err, "Failed to download source")
				r.NotNil(newSrc, "received source should not be nil")
				r.NotNil(downloadedSrc, "downloaded source blob should not be nil")
			} else {
				// Use UploadSource for global uploads
				// Create a temporary OCI store
				buf := bytes.NewBuffer(nil)
				store, storeErr := tar.NewOCILayoutWriterWithTempFile(buf, t.TempDir())
				r.NoError(storeErr)

				base := content.NewDescriptorFromBytes("", tc.content)
				r.NoError(store.Push(ctx, base, bytes.NewReader(tc.content)), "Failed to push content to store")
				var manifestDesc ociImageSpecV1.Descriptor
				manifestDesc, err = oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, artifactMediaType, oras.PackManifestOptions{
					Layers: []ociImageSpecV1.Descriptor{base},
				})
				r.NoError(err, "Failed to create manifest descriptor")

				// Tag the manifest
				err = store.Tag(ctx, manifestDesc, "test-image:latest")
				r.NoError(err, "Failed to tag manifest")

				r.NoError(store.Close())

				// Upload the source with the store content
				b := inmemory.New(buf)
				newSrc, err := repo.UploadSource(ctx, tc.source, b)
				r.NoError(err, "Failed to upload test source")
				r.NotNil(newSrc, "Source should not be nil after uploading")

				// Download the source
				downloadedSrc, err = repo.DownloadSource(ctx, newSrc)
				r.NoError(err, "Failed to download source")
				r.NotNil(downloadedSrc, "Downloaded source should not be nil")
			}

			if tc.wantErr {
				r.Error(err, "Expected error but got none")
				return
			}

			if tc.useLocalUpload {
				// for local resources, the resource is opinionated as single layer oci artifact, so we can directly
				// use the data
				var data bytes.Buffer
				r.NoError(blob.Copy(&data, downloadedSrc), "Failed to copy blob content")
				r.Equal(tc.content, data.Bytes(), "Downloaded content should match original content")
			} else {
				// for global resources, the access is a generic oci layout that is not opinionated
				imageLayout, err := tar.ReadOCILayout(ctx, downloadedSrc)
				r.NoError(err, "Failed to read OCI layout")
				t.Cleanup(func() {
					r.NoError(imageLayout.Close(), "Failed to close blob reader")
				})

				r.Len(imageLayout.Index.Manifests, 1, "Expected one manifest in the OCI layout")
				// Verify the downloaded content
				manifestRaw, err := imageLayout.Fetch(ctx, imageLayout.Index.Manifests[0])
				r.NoError(err, "Failed to fetch manifest")
				t.Cleanup(func() {
					r.NoError(manifestRaw.Close(), "Failed to close manifest reader")
				})
				var manifest ociImageSpecV1.Manifest
				r.NoError(json.UnmarshalRead(manifestRaw, &manifest), "Failed to unmarshal manifest")

				r.Equal(manifest.ArtifactType, artifactMediaType)

				r.Len(manifest.Layers, 1, "Expected one layer in the OCI layout")

				layer := manifest.Layers[0]

				layerRaw, err := imageLayout.Fetch(ctx, layer)
				r.NoError(err, "Failed to fetch layer")
				t.Cleanup(func() {
					r.NoError(layerRaw.Close(), "Failed to close layer reader")
				})

				downloadedContent, err := io.ReadAll(layerRaw)
				r.NoError(err, "Failed to read blob content")
				r.Equal(tc.content, downloadedContent, "Downloaded content should match original content")
			}
		})
	}
}

func TestRepository_AddLocalResourceOCILayout(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Create a test component descriptor
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{
				Name: "test-provider",
			},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}

	data, _ := createSingleLayerOCIImage(t, []byte("test content"), "test-image:latest")

	// Create a resource with OCI layout media type
	resource := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{
				Name:    "test-resource",
				Version: "1.0.0",
			},
		},
		Type: "test-type",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(data).String(),
			MediaType:      layout.MediaTypeOCIImageLayoutV1 + "+tar",
		},
	}

	// Add the resource to the component descriptor
	desc.Component.Resources = append(desc.Component.Resources, *resource)

	// Add the OCI layout as a local resource
	b := inmemory.New(bytes.NewReader(data))
	newRes, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, resource, b)
	r.NoError(err, "Failed to add OCI layout resource")
	r.NotNil(newRes, "Resource should not be nil after adding")
	desc.Component.Resources[0] = *newRes

	// Add the component version
	err = repo.AddComponentVersion(ctx, desc)
	r.NoError(err, "Failed to add component version")

	// Try to get the resource back
	blob, _, err := repo.GetLocalResource(ctx, desc.Component.Name, desc.Component.Version, map[string]string{
		"name":    "test-resource",
		"version": "1.0.0",
	})
	r.NoError(err, "Failed to get OCI layout resource")
	r.NotNil(blob, "Blob should not be nil")

	layout, err := tar.ReadOCILayout(ctx, blob)
	r.NoError(err, "Failed to read OCI layout")
	t.Cleanup(func() {
		r.NoError(layout.Close(), "Failed to close OCI layout")
	})
	r.Len(layout.Index.Manifests, 1)
}

func TestRepository_AddLocalResourceOCIImageLayer(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Create a test component descriptor
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{
				Name: "test-provider",
			},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}

	content := []byte("test layer content")
	contentDigest := digest.FromBytes(content)

	// Create a resource with OCI image layer media type
	resource := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{
				Name:    "test-layer-resource",
				Version: "1.0.0",
			},
		},
		Type: "ociImageLayer",
		Access: &v2.LocalBlob{
			LocalReference: contentDigest.String(),
			ReferenceName:  "ocm/oci/repo:latest",
			MediaType:      ociImageSpecV1.MediaTypeImageLayer,
		},
	}

	// Add the resource to the component descriptor
	desc.Component.Resources = append(desc.Component.Resources, *resource)

	// Add the OCI image layer as a local resource
	b := inmemory.New(bytes.NewReader(content))
	newRes, err := repo.AddLocalResource(ctx, desc.Component.Name, desc.Component.Version, resource, b)
	r.NoError(err, "Failed to add OCI image layer resource")
	r.NotNil(newRes, "Resource should not be nil after adding")

	// Add the component version
	err = repo.AddComponentVersion(ctx, desc)
	r.NoError(err, "Failed to add component version")

	// Try to get the resource back
	blob, resource, err := repo.GetLocalResource(ctx, desc.Component.Name, desc.Component.Version, map[string]string{
		"name":    "test-layer-resource",
		"version": "1.0.0",
	})
	r.NotNil(resource)
	var localAccess v2.LocalBlob
	r.NoError(v2.Scheme.Convert(resource.Access, &localAccess))
	r.Equal("ocm/oci/repo:latest", localAccess.ReferenceName, "Resource reference name should match expected value")

	r.NoError(err, "Failed to get OCI image layer resource")
	r.NotNil(blob, "Blob should not be nil")

	// Verify the content
	reader, err := blob.ReadCloser()
	r.NoError(err, "Failed to get blob reader")
	defer reader.Close()

	downloadedContent, err := io.ReadAll(reader)
	r.NoError(err, "Failed to read blob content")
	r.Equal(content, downloadedContent, "Downloaded content should match original content")
}

func createSingleLayerOCIImage(t *testing.T, data []byte, ref string) ([]byte, *v1.OCIImage) {
	t.Helper()
	r := require.New(t)
	var buf bytes.Buffer
	w, err := tar.NewOCILayoutWriterWithTempFile(&buf, t.TempDir())
	r.NoError(err)

	desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, data)
	r.NoError(w.Push(t.Context(), desc, bytes.NewReader(data)))

	manifest, err := oras.PackManifest(t.Context(), w, oras.PackManifestVersion1_1, ociImageSpecV1.MediaTypeImageLayer, oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{desc},
	})
	r.NoError(err)

	r.NoError(w.Push(t.Context(), desc, bytes.NewReader(data)))

	r.NoError(w.Tag(t.Context(), manifest, ref))

	r.NoError(w.Close())

	return buf.Bytes(), &v1.OCIImage{
		ImageReference: ref,
	}
}

func TestRepository_GetLocalResource_VerifiesResourceDigest(t *testing.T) {
	const component, version = "ocm.software/test-component", "1.0.0"
	other := digest.FromString("other").Encoded()
	withValue := func(value string) func(*descriptor.Digest) *descriptor.Digest {
		return func(added *descriptor.Digest) *descriptor.Digest {
			changed := *added
			changed.Value = value
			return &changed
		}
	}
	legacyDigest := func(value string) func(*descriptor.Digest) *descriptor.Digest {
		return func(*descriptor.Digest) *descriptor.Digest {
			return &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: value}
		}
	}
	layoutData, _ := createSingleLayerOCIImage(t, []byte("test content"), "test-image:latest")
	legacyData, err := os.ReadFile("../ctf/testdata/compatibility/02/with-resource/blobs/sha256.e40e3a2f1ab1a98328dfd14539a79d27aff5c4d5c34cd16a85f0288bfa76490b")
	require.NoError(t, err)
	const legacyMediaType = "application/vnd.oci.image.manifest.v1+tar+gzip"
	const legacyRoot = "62be4af3382a4493cb7f1dd4ec47bcb28f1863b615fc9e4a1dceefbe93898dd0"

	tests := []struct {
		name      string
		data      []byte
		mediaType string
		// digest returns the digest the component version records, given the one AddLocalResource set.
		digest      func(added *descriptor.Digest) *descriptor.Digest
		wantGetErr  string
		wantReadErr string
	}{
		{name: "blob of its digest", data: []byte("test content"), mediaType: "application/octet-stream", digest: func(d *descriptor.Digest) *descriptor.Digest { return d }},
		{name: "blob of another digest", data: []byte("test content"), mediaType: "application/octet-stream", digest: withValue(other), wantGetErr: "digest mismatch"},
		{name: "OCI layout of its digest", data: layoutData, mediaType: layout.MediaTypeOCIImageLayoutV1 + "+tar", digest: func(d *descriptor.Digest) *descriptor.Digest { return d }},
		{name: "OCI layout of another digest", data: layoutData, mediaType: layout.MediaTypeOCIImageLayoutV1 + "+tar", digest: withValue(other), wantGetErr: "OCI artifact digest mismatch"},
		{name: "legacy artifact set of its digest", data: legacyData, mediaType: legacyMediaType, digest: legacyDigest(legacyRoot)},
		{name: "legacy artifact set of another digest", data: legacyData, mediaType: legacyMediaType, digest: legacyDigest(other), wantReadErr: "layout main artifact is"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			repo := Repository(t, ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))

			resource := &descriptor.Resource{
				Relation:    descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "test-resource", Version: "1.0.0"}},
				Type:        "test-type",
				Access:      &v2.LocalBlob{LocalReference: digest.FromBytes(tt.data).String(), MediaType: tt.mediaType},
			}
			added, err := repo.AddLocalResource(ctx, component, version, resource, inmemory.New(bytes.NewReader(tt.data), inmemory.WithMediaType(tt.mediaType)))
			r.NoError(err)
			added.Digest = tt.digest(added.Digest)
			r.NoError(repo.AddComponentVersion(ctx, &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: component, Version: version}},
					Provider:      descriptor.Provider{Name: "test-provider"},
					Resources:     []descriptor.Resource{*added},
				},
			}))

			b, _, err := repo.GetLocalResource(ctx, component, version, runtime.Identity{"name": "test-resource", "version": "1.0.0"})
			if tt.wantGetErr != "" {
				r.ErrorContains(err, tt.wantGetErr)
				return
			}
			r.NoError(err)
			rc, err := b.ReadCloser()
			r.NoError(err)
			_, readErr := io.ReadAll(rc)
			readErr = errors.Join(readErr, rc.Close())
			if tt.wantReadErr != "" {
				r.ErrorContains(readErr, tt.wantReadErr)
				return
			}
			r.NoError(readErr)
		})
	}
}

func TestRepository_DownloadResource_VerifiesOCIArtifactDigest(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store), oci.WithScheme(testScheme))
	artifact, root := buildTestManifestStream(t)
	imageStore, err := store.StoreForReference(ctx, "test-image:1.0.0")
	r.NoError(err)
	r.NoError(oras.CopyGraph(ctx, artifact, imageStore, root, oras.DefaultCopyGraphOptions))
	r.NoError(imageStore.Tag(ctx, root, "1.0.0"))

	resourceOf := func(value string) *descriptor.Resource {
		return &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "artifact", Version: "1.0.0"}},
			Type:        "ociImage",
			Relation:    descriptor.ExternalRelation,
			Access:      &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: "test-image:1.0.0"},
			Digest:      &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: value},
		}
	}

	downloaded, err := repo.DownloadResource(ctx, resourceOf(root.Digest.Encoded()))
	r.NoError(err)
	rc, err := downloaded.ReadCloser()
	r.NoError(err)
	_, err = io.ReadAll(rc)
	r.NoError(err)
	r.NoError(rc.Close())

	_, err = repo.DownloadResource(ctx, resourceOf(digest.FromString("other").Encoded()))
	r.ErrorContains(err, "OCI artifact digest mismatch")
}

func TestRepository_DownloadResource_OCIImageLayer_VerifiesResourceDigest(t *testing.T) {
	testdata := []byte("test layer content")
	dig := digest.FromBytes(testdata)

	for name, tc := range map[string]struct {
		digest      descriptor.Digest
		downloadErr func(r *require.Assertions, err error)
		readErr     string
	}{
		"matching generic digest": {
			digest: descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: dig.Encoded()},
		},
		"mismatching generic sha256 digest": {
			digest: descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: digest.FromString("other").Encoded()},
			downloadErr: func(r *require.Assertions, err error) {
				r.ErrorContains(err, "digest mismatch")
			},
		},
		// A sha512 digest cannot be compared with the sha256 layer digest up front, so it is checked while reading.
		"mismatching generic sha512 digest": {
			digest:  descriptor.Digest{HashAlgorithm: "SHA-512", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: digest.SHA512.FromString("other").Encoded()},
			readErr: "digest mismatch",
		},
		"oci artifact digest on plain layer": {
			digest: descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: dig.Encoded()},
			downloadErr: func(r *require.Assertions, err error) {
				r.ErrorIs(err, integrity.ErrUnverifiable)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))
			layerStore, err := store.StoreForReference(ctx, "test-registry/test-layer")
			r.NoError(err)
			desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
			r.NoError(layerStore.Push(ctx, desc, bytes.NewReader(testdata)))

			dgst := tc.digest
			downloaded, err := repo.DownloadResource(ctx, &descriptor.Resource{
				Relation:    descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "layer", Version: "1.0.0"}},
				Type:        "blob",
				Access: &v1.OCIImageLayer{
					Type:      runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version),
					Reference: "test-registry/test-layer@" + dig.String(),
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
					Size:      int64(len(testdata)),
				},
				Digest: &dgst,
			})
			if tc.downloadErr != nil {
				r.Error(err)
				tc.downloadErr(r, err)
				return
			}
			r.NoError(err)
			rc, err := downloaded.ReadCloser()
			r.NoError(err)
			t.Cleanup(func() { _ = rc.Close() })
			data, err := io.ReadAll(rc)
			if tc.readErr != "" {
				r.ErrorContains(err, tc.readErr)
				return
			}
			r.NoError(err)
			r.Equal(testdata, data)
		})
	}
}

func TestRepository_GetLocalResource_RelativeOCIReference_VerifiesResourceDigest(t *testing.T) {
	const component, version = "acme.org/compo", "v1.0.0"

	for name, tc := range map[string]struct {
		value   func(root digest.Digest) string
		wantErr string
	}{
		"matching root": {value: func(root digest.Digest) string { return root.Encoded() }},
		"wrong root": {
			value:   func(digest.Digest) string { return digest.FromString("other").Encoded() },
			wantErr: "OCI artifact digest mismatch",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			manifest := stageOCIImage(t, ctx, store, "ctf.ocm.software/ocm/value:v2.0", []byte("relative payload"))
			desc := &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					Provider: descriptor.Provider{Name: "test-provider"},
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{Name: component, Version: version},
					},
					Resources: []descriptor.Resource{{
						Relation:    descriptor.LocalRelation,
						ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: version}},
						Type:        "ociImage",
						Access: &v1.RelativeOCIReference{
							Type:      runtime.NewUnversionedType(v1.RelativeOCIReferenceType),
							Reference: "ocm/value:v2.0",
						},
						Digest: &descriptor.Digest{
							HashAlgorithm:          "SHA-256",
							NormalisationAlgorithm: descriptor.OCIArtifactDigestV1,
							Value:                  tc.value(manifest.Digest),
						},
					}},
				},
			}
			r.NoError(repo.AddComponentVersion(ctx, desc))

			blb, _, err := repo.GetLocalResource(ctx, component, version, runtime.Identity{"name": "image"})
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			requireLayoutContainsManifest(t, ctx, blb, manifest)
		})
	}
}

func TestRepository_ListComponentVersions(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Test listing versions for non-existent component
	versions, err := repo.ListComponentVersions(ctx, "non-existent-component")
	r.NoError(err, "Listing versions for non-existent component should not error")
	r.Empty(versions, "Should return empty list for non-existent component")

	// Add multiple component versions
	versionsToAdd := []string{"1.0.0", "2.0.0", "1.1.0", "2.1.0"}
	for _, version := range versionsToAdd {
		desc := &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider: descriptor.Provider{
					Name: "test-provider",
				},
				ComponentMeta: descriptor.ComponentMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "ocm.software/test-component",
						Version: version,
					},
				},
			},
		}
		err := repo.AddComponentVersion(ctx, desc)
		r.NoError(err, "Failed to add component version %s", version)
	}

	// Test listing versions
	versions, err = repo.ListComponentVersions(ctx, "ocm.software/test-component")
	r.NoError(err, "Failed to list component versions")
	r.Len(versions, len(versionsToAdd), "Should return all added versions")

	// Verify versions are sorted in descending order
	expectedOrder := []string{"2.1.0", "2.0.0", "1.1.0", "1.0.0"}
	r.Equal(expectedOrder, versions, "Versions should be sorted in descending order")
}

// TestRepository_ListComponentVersions_PreservesNonSemver guards against the
// regression where ListComponentVersions dropped versions that are valid OCI
// tags but do not parse as loose semver (e.g. "build-1837", "ubuntu22.04").
// Such versions are legal under a configured versioning scheme, and the OCI
// binding must return them so the CLI can order them with the active registry.
func TestRepository_ListComponentVersions_PreservesNonSemver(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	const componentName = "ocm.software/non-semver-component"
	versionsToAdd := []string{"2.0.0", "build-1837", "ubuntu22.04", "1.0.0"}
	for _, version := range versionsToAdd {
		desc := &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider: descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{
					ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version},
				},
			},
		}
		r.NoError(repo.AddComponentVersion(ctx, desc), "adding %s must succeed (valid OCI tag)", version)
	}

	versions, err := repo.ListComponentVersions(ctx, componentName)
	r.NoError(err)
	r.ElementsMatch(versionsToAdd, versions, "non-semver versions must not be dropped from the listing")

	// The default comparator keeps semver versions ranked ahead of non-semver
	// ones and orders semver newest-first.
	r.Equal([]string{"2.0.0", "1.0.0"}, []string{versions[0], versions[1]},
		"semver versions must sort newest-first ahead of non-semver entries")
}

// TestRepository_ListComponentVersions_UppercaseVersion guards against the
// regression where a CTF could store a version with upper-case letters (a valid
// OCI tag) but failed to list it, because the bare tag was parsed as a
// repository name, and repository names must be lower-case.
func TestRepository_ListComponentVersions_UppercaseVersion(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	const componentName = "ocm.software/uppercase-component"
	versionsToAdd := []string{"1.0.0-T0", "1.0.0"}
	for _, version := range versionsToAdd {
		desc := &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider: descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{
					ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version},
				},
			},
		}
		r.NoError(repo.AddComponentVersion(ctx, desc))
	}

	versions, err := repo.ListComponentVersions(ctx, componentName)
	r.NoError(err)
	r.ElementsMatch(versionsToAdd, versions)
}

func setupLegacyComponentVersion(t *testing.T, store *ocictf.Store, ctx context.Context, content []byte, resource *descriptor.Resource) {
	t.Helper()
	r := require.New(t)
	// Get a repository store for the component
	repoStore, err := store.StoreForReference(t.Context(), store.ComponentVersionReference(t.Context(), "ocm.software/test-component", "1.0.0"))
	r.NoError(err)

	// Create a descriptor for the component version
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{
				Name: "test-provider",
			},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}
	desc.Component.Resources = append(desc.Component.Resources, *resource)

	// Create a layer descriptor for the component version
	layerDesc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	res := resource.DeepCopy()
	res.Version = ""
	r.NoError(identity.Adopt(&layerDesc, res))

	// Push the component version as a layer
	r.NoError(repoStore.Push(ctx, layerDesc, bytes.NewReader(content)))

	topDesc, err := oci.AddDescriptorToStore(ctx, repoStore, desc, oci.AddDescriptorOptions{
		Scheme:           oci.DefaultRepositoryScheme,
		Author:           "OLD OCM",
		AdditionalLayers: []ociImageSpecV1.Descriptor{layerDesc},
	})
	r.NoError(err)
	r.NoError(repoStore.Tag(ctx, *topDesc, "1.0.0"))
}

func setupLegacyComponentVersionWithSource(t *testing.T, store *ocictf.Store, ctx context.Context, content []byte, source *descriptor.Source) {
	t.Helper()
	r := require.New(t)
	// Get a repository store for the component
	repoStore, err := store.StoreForReference(t.Context(), store.ComponentVersionReference(t.Context(), "ocm.software/test-component", "1.0.0"))
	r.NoError(err)

	// Create a descriptor for the component version
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component",
					Version: "1.0.0",
				},
			},
		},
	}
	desc.Component.Sources = append(desc.Component.Sources, *source)

	// Create a layer descriptor for the component version
	layerDesc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	r.NoError(identity.Adopt(&layerDesc, source))

	// Push the component version as a layer
	r.NoError(repoStore.Push(ctx, layerDesc, bytes.NewReader(content)))

	topDesc, err := oci.AddDescriptorToStore(ctx, repoStore, desc, oci.AddDescriptorOptions{
		Author:           "OLD OCM",
		AdditionalLayers: []ociImageSpecV1.Descriptor{layerDesc},
	})
	r.NoError(err)
	r.NoError(repoStore.Tag(ctx, *topDesc, "1.0.0"))
}

func TestRepository_GetLocalSource(t *testing.T) {
	type getLocalSourceTestCase struct {
		name                     string
		source                   *descriptor.Source
		content                  []byte
		identity                 map[string]string
		expectError              bool
		errorContains            string
		setupComponent           bool
		setupComponentLikeOldOCM bool
		checkContent             func(t *testing.T, original []byte, actual []byte)
	}

	// Create test sources with different configurations
	testCases := []getLocalSourceTestCase{
		{
			name: "non-existent component",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-source",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: "sha256:1234567890",
					MediaType:      "application/octet-stream",
				},
			},
			identity: map[string]string{
				"name":    "test-source",
				"version": "1.0.0",
			},
			expectError:    true,
			setupComponent: false,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "non-existent source in existing component",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-source",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("test content").String(),
				},
			},
			identity: map[string]string{
				"name":    "test-source",
				"version": "1.0.0",
			},
			setupComponent: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "source with platform-specific identity",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "platform-source",
						Version: "1.0.0",
					},
					ExtraIdentity: map[string]string{
						"architecture": "amd64",
						"os":           "linux",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("platform specific content").String(),
				},
			},
			content: []byte("platform specific content"),
			identity: map[string]string{
				"name":         "platform-source",
				"version":      "1.0.0",
				"architecture": "amd64",
				"os":           "linux",
			},
			setupComponent: true,
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				assert.Equal(t, string(original), string(actual))
			},
		},
		{
			name: "source with invalid identity",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "platform-source",
						Version: "1.0.0",
					},
					ExtraIdentity: map[string]string{
						"architecture": "amd64",
						"os":           "linux",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("platform specific content").String(),
				},
			},
			identity: map[string]string{
				"name":    "test-source",
				"version": "1.0.0",
			},
			expectError:    true,
			errorContains:  "found 0 candidates while looking for source \"name=test-source,version=1.0.0\", but expected exactly one",
			setupComponent: true,
		},
		{
			name: "oci layout source",
			source: &descriptor.Source{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "oci-layout-source",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: digest.FromString("oci layout content").String(),
					MediaType:      layout.MediaTypeOCIImageLayoutV1 + "+tar+gzip",
				},
			},
			content: func(t *testing.T) []byte {
				t.Helper()
				// Create a buffer to hold the OCI layout
				buf := bytes.NewBuffer(nil)
				layout, err := tar.NewOCILayoutWriterWithTempFile(buf, t.TempDir())
				require.NoError(t, err)

				// Create a descriptor for our content
				content := []byte("oci layout content")
				desc := ociImageSpecV1.Descriptor{
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    digest.FromBytes(content),
					Size:      int64(len(content)),
				}

				// Push the content
				err = layout.Push(t.Context(), desc, bytes.NewReader(content))
				require.NoError(t, err)

				// Create a manifest
				manifest, err := oras.PackManifest(t.Context(), layout, oras.PackManifestVersion1_1, ociImageSpecV1.MediaTypeImageManifest, oras.PackManifestOptions{
					Layers: []ociImageSpecV1.Descriptor{desc},
				})
				require.NoError(t, err)

				// Tag the manifest
				require.NoError(t, layout.Tag(t.Context(), manifest, "test-tag"))

				// Close the layout
				require.NoError(t, layout.Close())

				return buf.Bytes()
			}(t),
			checkContent: func(t *testing.T, original []byte, actual []byte) {
				t.Helper()
				r := require.New(t)
				store, err := tar.ReadOCILayout(t.Context(), inmemory.New(bytes.NewReader(original)))
				r.NoError(err, "Failed to read OCI layout")
				t.Cleanup(func() {
					r.NoError(store.Close(), "Failed to close blob reader")
				})
				r.Len(store.Index.Manifests, 1, "Expected one manifest in the OCI layout")
			},
			identity: map[string]string{
				"name":    "oci-layout-source",
				"version": "1.0.0",
			},
			expectError:    false,
			setupComponent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			// Create a test component descriptor
			desc := &descriptor.Descriptor{
				Meta: descriptor.Meta{Version: "v2"},
				Component: descriptor.Component{
					Provider: descriptor.Provider{
						Name: "test-provider",
					},
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{
							Name:    "ocm.software/test-component",
							Version: "1.0.0",
						},
					},
				},
			}
			desc.Component.Sources = append(desc.Component.Sources, *tc.source)

			// Setup component if needed
			if tc.setupComponent {
				// Add the source first
				b := inmemory.New(bytes.NewReader(tc.content))
				newSrc, err := repo.AddLocalSource(ctx, desc.Component.Name, desc.Component.Version, tc.source, b)
				r.NoError(err, "Failed to add test source")
				r.NotNil(newSrc, "Source should not be nil after adding")
				desc.Component.Sources[0] = *newSrc

				// Then add the component version
				err = repo.AddComponentVersion(ctx, desc)
				r.NoError(err, "Failed to setup test component")
			} else if tc.setupComponentLikeOldOCM {
				// Setup legacy component version
				setupLegacyComponentVersionWithSource(t, store, ctx, tc.content, tc.source)
			}

			// Test getting the source
			blob, _, err := repo.GetLocalSource(ctx, desc.Component.Name, desc.Component.Version, tc.identity)

			if tc.expectError {
				r.Error(err, "Expected error but got none")
				if tc.errorContains != "" {
					r.Contains(err.Error(), tc.errorContains, "Error message should contain expected text")
				}
				r.Nil(blob, "Blob should be nil when error occurs")
			} else {
				r.NoError(err, "Unexpected error when getting source")
				r.NotNil(blob, "Blob should not be nil for successful retrieval")

				// Verify blob content if it was provided
				if tc.content != nil {
					reader, err := blob.ReadCloser()
					r.NoError(err, "Failed to get blob reader")
					defer reader.Close()

					content, err := io.ReadAll(reader)
					r.NoError(err, "Failed to read blob content")

					// If the content is gzipped (starts with gzip magic number), decompress it
					if len(content) >= 2 && content[0] == 0x1f && content[1] == 0x8b {
						gzipReader, err := gzip.NewReader(bytes.NewReader(content))
						r.NoError(err, "Failed to create gzip reader")
						defer gzipReader.Close()
						content, err = io.ReadAll(gzipReader)
						r.NoError(err, "Failed to decompress content")
					}
					tc.checkContent(t, tc.content, content)
				}
			}
		})
	}
}

func TestRepository_ProcessResourceDigest(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	ctf := ctf.NewFileSystemCTF(fs)
	store := ocictf.NewFromCTF(ctf)
	repo := Repository(t, ocictf.WithCTF(store))

	testdata := []byte("test content")
	dig := digest.FromBytes(testdata)

	tests := []struct {
		name     string
		resource *descriptor.Resource
		setup    func(t *testing.T)
		check    func(*descriptor.Resource) error
		err      assert.ErrorAssertionFunc
	}{
		{
			name: "local blob without global access",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v2.LocalBlob{
					LocalReference: "test-ref",
					MediaType:      "application/octet-stream",
				},
			},
			err: assert.Error,
		},
		{
			name: "oci image with differing actual content and specified digest",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImage{
					ImageReference: "test-registry/test-image:v2.0.0@" + dig.String(),
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-image:v2.0.0")
				r.NoError(err, "Failed to get store for test registry")

				testdata := []byte("test content with differing digest")
				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				data := bytes.NewReader(testdata)

				r.NoError(store.Push(ctx, desc, data))
				r.NoError(store.Tag(ctx, desc, "v2.0.0"))
			},
			err: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.ErrorContains(t, err, "failed to verify existence of pinned digest")
			},
		},
		{
			name: "oci image with digest",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImage{
					ImageReference: "test-registry/test-image:v2.0.0@" + dig.String(),
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-image:v2.0.0")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				data := bytes.NewReader(testdata)

				r.NoError(store.Push(ctx, desc, data))
				r.NoError(store.Tag(ctx, desc, "v2.0.0"))
			},
			check: func(resource *descriptor.Resource) error {
				r := require.New(t)
				// Check if the resource has the expected access
				ociImage, ok := resource.Access.(*v1.OCIImage)
				r.True(ok, "Access should be of type v1.OCIImage")
				r.Equal("test-registry/test-image:v2.0.0@"+dig.String(), ociImage.ImageReference, "Image reference should match expected value")
				return nil
			},
		},
		{
			name: "oci image without digest gets processed and is validated",
			resource: &descriptor.Resource{
				Relation: descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImage{
					ImageReference: "test-registry/test-image:v2.0.0",
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-image:v2.0.0")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				data := bytes.NewReader(testdata)

				r.NoError(store.Push(ctx, desc, data))
				r.NoError(store.Tag(ctx, desc, "v2.0.0"))
			},
			check: func(resource *descriptor.Resource) error {
				r := require.New(t)
				// Check if the resource has the expected access
				ociImage, ok := resource.Access.(*v1.OCIImage)
				r.True(ok, "Access should be of type v1.OCIImage")
				r.Equal("test-registry/test-image:v2.0.0@"+dig.String(), ociImage.ImageReference, "Image reference should match expected value")
				return nil
			},
		},
		{
			name: "oci image layer takes the digest from the access",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					Reference: "test-registry/test-layer@" + dig.String(),
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
					Size:      int64(len(testdata)),
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-layer")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				r.NoError(store.Push(ctx, desc, bytes.NewReader(testdata)))
			},
			check: func(resource *descriptor.Resource) error {
				r := require.New(t)
				layer, ok := resource.Access.(*v1.OCIImageLayer)
				r.True(ok, "Access should be of type v1.OCIImageLayer")
				r.Equal("test-registry/test-layer@"+dig.String(), layer.Reference)
				r.NotNil(resource.Digest, "digest should have been applied from the access")
				r.Equal(dig.Encoded(), resource.Digest.Value)
				return nil
			},
		},
		{
			// The reference documented for OCIImageLayer is a bare repository, with the
			// layer addressed by the digest field alone.
			name: "oci image layer with a reference that carries no digest",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					Reference: "test-registry/test-layer",
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
					Size:      int64(len(testdata)),
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-layer")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				r.NoError(store.Push(ctx, desc, bytes.NewReader(testdata)))
			},
			check: func(resource *descriptor.Resource) error {
				r := require.New(t)
				r.NotNil(resource.Digest, "digest should have been applied from the access")
				r.Equal(dig.Encoded(), resource.Digest.Value)
				return nil
			},
		},
		{
			name: "oci image layer with a size that does not match the blob",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					Reference: "test-registry/test-layer",
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
					Size:      int64(len(testdata)) + 1,
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-layer")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				r.NoError(store.Push(ctx, desc, bytes.NewReader(testdata)))
			},
			err: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.ErrorContains(t, err, "but the access declares 13")
			},
		},
		{
			name: "oci image layer without a size takes it from the blob",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					Reference: "test-registry/test-layer",
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
				},
			},
			setup: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()
				r := require.New(t)
				store, err := store.StoreForReference(ctx, "test-registry/test-layer")
				r.NoError(err, "Failed to get store for test registry")

				desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
				r.NoError(store.Push(ctx, desc, bytes.NewReader(testdata)))
			},
			check: func(resource *descriptor.Resource) error {
				r := require.New(t)
				r.Equal(int64(len(testdata)), resource.Access.(*v1.OCIImageLayer).Size, "the size should have been taken from the blob")
				r.Equal(dig.Encoded(), resource.Digest.Value)
				return nil
			},
		},
		{
			name: "oci image layer that is not present in the repository",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					Reference: "test-registry/absent-layer@" + digest.FromString("absent").String(),
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    digest.FromString("absent"),
					Size:      6,
				},
			},
			err: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.ErrorContains(t, err, "does not exist")
			},
		},
		{
			name: "oci image layer without a reference",
			resource: &descriptor.Resource{
				Relation: descriptor.ExternalRelation,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test-resource",
						Version: "1.0.0",
					},
				},
				Type: "test-type",
				Access: &v1.OCIImageLayer{
					MediaType: ociImageSpecV1.MediaTypeImageLayer,
					Digest:    dig,
					Size:      int64(len(testdata)),
				},
			},
			err: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.ErrorContains(t, err, `set it in field "ref"`)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}

			res, err := repo.ProcessResourceDigest(ctx, tt.resource)
			if tt.err != nil {
				if !tt.err(t, err) {
					return
				}
			} else {
				r.NoError(err)
			}

			if tt.check != nil {
				err := tt.check(res)
				r.NoError(err)
			}
		})
	}
}

// TestRepository_DownloadResourceOCIImageLayer asserts that a layer access yields
// the raw content rather than an OCI layout tar: a bare blob has no manifest that
// a layout could point at.
func TestRepository_DownloadResourceOCIImageLayer(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	testdata := []byte("test layer content")
	dig := digest.FromBytes(testdata)

	layerStore, err := store.StoreForReference(ctx, "test-registry/test-layer")
	r.NoError(err)
	desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
	r.NoError(layerStore.Push(ctx, desc, bytes.NewReader(testdata)))

	res := &descriptor.Resource{
		Relation: descriptor.ExternalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "test-layer-resource", Version: "1.0.0"},
		},
		Type: "test-type",
		Access: &v1.OCIImageLayer{
			Type:      runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version),
			Reference: "test-registry/test-layer@" + dig.String(),
			MediaType: ociImageSpecV1.MediaTypeImageLayer,
			Digest:    dig,
			Size:      int64(len(testdata)),
		},
	}

	downloaded, err := repo.DownloadResource(ctx, res)
	r.NoError(err)

	reader, err := downloaded.ReadCloser()
	r.NoError(err)
	t.Cleanup(func() { r.NoError(reader.Close()) })

	data, err := io.ReadAll(reader)
	r.NoError(err)
	r.Equal(testdata, data, "downloaded content should be the layer itself")

	aware, ok := downloaded.(blob.MediaTypeAware)
	r.True(ok, "layer blob should carry its media type")
	mediaType, ok := aware.MediaType()
	r.True(ok)
	r.Equal(ociImageSpecV1.MediaTypeImageLayer, mediaType)

	for _, reference := range []string{"test-layer", "test-layer@" + dig.String()} {
		t.Run("CTF reference without registry "+reference, func(t *testing.T) {
			r := require.New(t)
			local := res.DeepCopy()
			local.Access.(*v1.OCIImageLayer).Reference = reference

			processed, err := repo.ProcessResourceDigest(t.Context(), local)
			r.NoError(err)
			r.Equal(dig.Encoded(), processed.Digest.Value)

			downloaded, err := repo.DownloadResource(t.Context(), local)
			r.NoError(err)
			reader, err := downloaded.ReadCloser()
			r.NoError(err)
			data, err := io.ReadAll(reader)
			r.NoError(err)
			r.NoError(reader.Close())
			r.Equal(testdata, data)
		})
	}

	t.Run("without a media type the blob keeps its default", func(t *testing.T) {
		r := require.New(t)
		untyped := res.DeepCopy()
		untyped.Access.(*v1.OCIImageLayer).MediaType = ""

		downloaded, err := repo.DownloadResource(ctx, untyped)
		r.NoError(err)
		aware, ok := downloaded.(blob.MediaTypeAware)
		r.True(ok)
		mediaType, ok := aware.MediaType()
		r.True(ok)
		r.Equal("application/octet-stream", mediaType, "an empty media type must not overwrite the default")
	})

	t.Run("a size that does not match the blob is rejected on read", func(t *testing.T) {
		r := require.New(t)
		wrongSize := res.DeepCopy()
		wrongSize.Access.(*v1.OCIImageLayer).Size = int64(len(testdata)) + 1

		downloaded, err := repo.DownloadResource(ctx, wrongSize)
		r.NoError(err)
		reader, err := downloaded.ReadCloser()
		r.NoError(err)
		_, err = io.ReadAll(reader)
		r.ErrorContains(err, "size mismatch")
		r.Error(reader.Close())
	})

	t.Run("the resource digest binds the layer", func(t *testing.T) {
		withDigest := func(value string) *descriptor.Resource {
			bound := res.DeepCopy()
			bound.Digest = &descriptor.Digest{
				HashAlgorithm:          "SHA-256",
				NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
				Value:                  value,
			}
			return bound
		}

		t.Run("a matching digest reads back", func(t *testing.T) {
			r := require.New(t)
			downloaded, err := repo.DownloadResource(t.Context(), withDigest(dig.Encoded()))
			r.NoError(err)
			rc, err := downloaded.ReadCloser()
			r.NoError(err)
			data, err := io.ReadAll(rc)
			r.NoError(err)
			r.NoError(rc.Close())
			r.Equal(testdata, data)
		})

		t.Run("a wrong digest fails", func(t *testing.T) {
			r := require.New(t)
			_, err := repo.DownloadResource(t.Context(), withDigest(digest.FromString("other").Encoded()))
			r.ErrorContains(err, "digest mismatch")
		})

		t.Run("a wrong digest fails before fetching", func(t *testing.T) {
			r := require.New(t)
			absent := withDigest(digest.FromString("other").Encoded())
			absentDig := digest.FromString("absent")
			layer := absent.Access.(*v1.OCIImageLayer)
			layer.Reference = "test-registry/test-layer@" + absentDig.String()
			layer.Digest = absentDig
			_, err := repo.DownloadResource(t.Context(), absent)
			r.ErrorContains(err, "digest mismatch")
		})
	})

	t.Run("a layer cannot be streamed", func(t *testing.T) {
		r := require.New(t)
		_, err := repo.DownloadResourceStream(ctx, res)
		r.ErrorContains(err, "cannot be streamed")
	})

	t.Run("a raw layer access is rejected as upload target", func(t *testing.T) {
		r := require.New(t)
		raw := &runtime.Raw{}
		r.NoError(runtime.NewScheme(runtime.WithAllowUnknown()).Convert(res.Access, raw))
		target := res.DeepCopy()
		target.Access = raw

		_, err := repo.UploadResource(ctx, target, inmemory.New(bytes.NewReader(testdata)))
		r.ErrorContains(err, "as upload target")
	})

	t.Run("a stream rooted at a blob is not pushed or tagged", func(t *testing.T) {
		r := require.New(t)
		target := &descriptor.Resource{
			ElementMeta: res.ElementMeta,
			Type:        res.Type,
			Access: &v1.OCIImage{
				Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
				ImageReference: "test-registry/blob-target:1.0.0",
			},
		}
		_, err := repo.UploadResourceStream(ctx, target, &blobRootStream{ReadOnlyGraphStorage: layerStore, root: desc})
		r.ErrorContains(err, "not an OCI manifest or index")

		targetStore, err := store.StoreForReference(ctx, "test-registry/blob-target")
		r.NoError(err)
		_, err = targetStore.Resolve(ctx, "1.0.0")
		r.Error(err, "a blob must never be tagged in the target")
	})
}

// blobRootStream is a ResourceStream whose root is a plain blob instead of a manifest.
type blobRootStream struct {
	content.ReadOnlyGraphStorage
	root ociImageSpecV1.Descriptor
}

func (s *blobRootStream) Root() ociImageSpecV1.Descriptor { return s.root }

func (s *blobRootStream) Materialize(context.Context) (blob.ReadOnlyBlob, error) {
	return nil, errors.New("not implemented")
}

var _ ocistream.ResourceStream = (*blobRootStream)(nil)

func TestRepository_AddComponentVersionAlias(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"

	// Helper to create descriptor
	makeDesc := func(version string) *descriptor.Descriptor {
		return &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version}},
			},
		}
	}

	// Add versions 1.0.0 and 2.0.0
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("1.0.0")))
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("2.0.0")))

	// Add multiple aliases to 1.0.0
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "stable"))

	// Verify aliases resolve correctly
	for _, alias := range []string{"latest", "stable"} {
		got, err := repo.GetComponentVersion(ctx, componentName, alias)
		r.NoError(err)
		r.Equal("1.0.0", got.Component.Version)
	}

	got, err := repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err, "original version must be retrievable after aliasing")
	r.Equal("1.0.0", got.Component.Version)

	// Move "latest" to 2.0.0
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "2.0.0", "latest"))

	got, err = repo.GetComponentVersion(ctx, componentName, "latest")
	r.NoError(err)
	r.Equal("2.0.0", got.Component.Version, "latest should now point to 2.0.0")

	// Both versions must still be retrievable after alias move
	got, err = repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err, "1.0.0 must be retrievable after alias moved")
	r.Equal("1.0.0", got.Component.Version)

	got, err = repo.GetComponentVersion(ctx, componentName, "2.0.0")
	r.NoError(err, "2.0.0 must be retrievable")
	r.Equal("2.0.0", got.Component.Version)

	// "stable" should still point to 1.0.0
	got, err = repo.GetComponentVersion(ctx, componentName, "stable")
	r.NoError(err)
	r.Equal("1.0.0", got.Component.Version, "stable should still point to 1.0.0")
}

func TestRepository_AddComponentVersionAlias_NonExistent(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Must fail for non-existent component
	err = repo.AddComponentVersionAlias(ctx, "non-existent", "1.0.0", "latest")
	r.Error(err)
	r.ErrorIs(err, repository.ErrNotFound)
}

func TestRepository_AddComponentVersionAlias_ChainedAndIdempotent(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider:      descriptor.Provider{Name: "test-provider"},
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: "1.0.0"}},
		},
	}
	r.NoError(repo.AddComponentVersion(ctx, desc))

	// Chain: version -> latest -> stable -> production
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "latest", "stable"))
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "stable", "production"))

	// All must resolve to 1.0.0
	for _, ref := range []string{"1.0.0", "latest", "stable", "production"} {
		got, err := repo.GetComponentVersion(ctx, componentName, ref)
		r.NoError(err, "ref %s should resolve", ref)
		r.Equal("1.0.0", got.Component.Version)
	}

	// Idempotent: adding same alias multiple times should work
	for i := 0; i < 3; i++ {
		r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))
		got, err := repo.GetComponentVersion(ctx, componentName, "latest")
		r.NoError(err)
		r.Equal("1.0.0", got.Component.Version)
	}

	// version still retrievable after repeated operations
	got, err := repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err)
	r.Equal("1.0.0", got.Component.Version)
}

func TestRepository_AddComponentVersionAlias_ManyVersionsStayRetrievable(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"
	versions := []string{"1.0.0", "1.1.0", "2.0.0", "2.1.0"}

	// Add all versions
	for _, v := range versions {
		desc := &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: v}},
			},
		}
		r.NoError(repo.AddComponentVersion(ctx, desc))
	}

	// Move "latest" through all versions
	for _, v := range versions {
		r.NoError(repo.AddComponentVersionAlias(ctx, componentName, v, "latest"))
	}

	// ALL versions must still be retrievable
	for _, v := range versions {
		got, err := repo.GetComponentVersion(ctx, componentName, v)
		r.NoError(err, "version %s must be retrievable after alias operations", v)
		r.Equal(v, got.Component.Version)
	}

	// "latest" should point to last version
	got, err := repo.GetComponentVersion(ctx, componentName, "latest")
	r.NoError(err)
	r.Equal("2.1.0", got.Component.Version)
}

func TestRepository_AddComponentVersionAlias_OCIImageIndex(t *testing.T) {
	// This test exercises the OCI image index code path in AddComponentVersionAlias.
	// When a component version has a local resource with an OCI layout media type,
	// AddComponentVersion wraps the manifest in an OCI image index. Aliasing must
	// work correctly through this index-based structure.
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"

	// Helper to create a component version with an OCI layout resource,
	// which triggers OCI image index creation in AddDescriptorToStore.
	addVersionWithOCILayoutResource := func(version string) {
		desc := &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version}},
			},
		}

		data, _ := createSingleLayerOCIImage(t, []byte("content-"+version), "image:"+version)

		resource := &descriptor.Resource{
			Relation: descriptor.LocalRelation,
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "test-resource", Version: version},
			},
			Type: "ociImage",
			Access: &v2.LocalBlob{
				LocalReference: digest.FromBytes(data).String(),
				MediaType:      layout.MediaTypeOCIImageLayoutV1 + "+tar",
			},
		}
		desc.Component.Resources = append(desc.Component.Resources, *resource)

		newRes, err := repo.AddLocalResource(ctx, componentName, version, resource, inmemory.New(bytes.NewReader(data)))
		r.NoError(err)
		desc.Component.Resources[0] = *newRes

		r.NoError(repo.AddComponentVersion(ctx, desc))
	}

	addVersionWithOCILayoutResource("1.0.0")
	addVersionWithOCILayoutResource("2.0.0")

	// Alias "latest" to 1.0.0 (stored as an OCI image index)
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))

	// Verify the alias resolves to the correct component version
	got, err := repo.GetComponentVersion(ctx, componentName, "latest")
	r.NoError(err)
	r.Equal("1.0.0", got.Component.Version)

	// Original version must still be retrievable
	got, err = repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err)
	r.Equal("1.0.0", got.Component.Version)

	// Move alias to 2.0.0
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "2.0.0", "latest"))

	got, err = repo.GetComponentVersion(ctx, componentName, "latest")
	r.NoError(err)
	r.Equal("2.0.0", got.Component.Version, "latest should now point to 2.0.0")

	// Both original versions must remain retrievable after alias move
	got, err = repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err, "1.0.0 must be retrievable after alias moved away")
	r.Equal("1.0.0", got.Component.Version)

	got, err = repo.GetComponentVersion(ctx, componentName, "2.0.0")
	r.NoError(err, "2.0.0 must be retrievable")
	r.Equal("2.0.0", got.Component.Version)

	// Resources must be accessible through the alias
	b, _, err := repo.GetLocalResource(ctx, componentName, "latest", map[string]string{
		"name":    "test-resource",
		"version": "2.0.0",
	})
	r.NoError(err, "resource should be accessible through alias")
	r.NotNil(b)

	// Chain alias through index-backed versions: latest -> stable
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "latest", "stable"))
	got, err = repo.GetComponentVersion(ctx, componentName, "stable")
	r.NoError(err)
	r.Equal("2.0.0", got.Component.Version, "stable should resolve through latest to 2.0.0")
}

func TestRepository_ListComponentVersions_WithAliases(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"

	makeDesc := func(version string) *descriptor.Descriptor {
		return &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version}},
			},
		}
	}

	// Add three versions
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("1.0.0")))
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("2.0.0")))
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("3.0.0")))

	// Create multiple aliases pointing to 1.0.0
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "stable"))

	// ListComponentVersions must return exactly the 3 unique versions, no duplicates from aliases
	versions, err := repo.ListComponentVersions(ctx, componentName)
	r.NoError(err)
	r.Equal([]string{"3.0.0", "2.0.0", "1.0.0"}, versions,
		"aliases must not produce duplicate entries in version listing")

	// Move "latest" to 3.0.0 — listing should still show exactly 3 unique versions
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "3.0.0", "latest"))

	versions, err = repo.ListComponentVersions(ctx, componentName)
	r.NoError(err)
	r.Equal([]string{"3.0.0", "2.0.0", "1.0.0"}, versions,
		"moving an alias must not change the set of listed versions")
}

func TestRepository_AddComponentVersionAlias_RejectsSemverAlias(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"

	makeDesc := func(version string) *descriptor.Descriptor {
		return &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version}},
			},
		}
	}

	r.NoError(repo.AddComponentVersion(ctx, makeDesc("1.0.0")))
	r.NoError(repo.AddComponentVersion(ctx, makeDesc("2.0.0")))

	// Attempting to alias 1.0.0 as "2.0.0" should fail because "2.0.0" is semver-formatted
	err = repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "2.0.0")
	r.Error(err)
	r.Contains(err.Error(), "uses semantic version format")

	// Verify both versions are still independently accessible
	got, err := repo.GetComponentVersion(ctx, componentName, "1.0.0")
	r.NoError(err)
	r.Equal("1.0.0", got.Component.Version)

	got, err = repo.GetComponentVersion(ctx, componentName, "2.0.0")
	r.NoError(err)
	r.Equal("2.0.0", got.Component.Version)

	// Both versions should be listed
	versions, err := repo.ListComponentVersions(ctx, componentName)
	r.NoError(err)
	r.ElementsMatch([]string{"1.0.0", "2.0.0"}, versions)
}

func TestRepository_RemoveComponentVersionAlias(t *testing.T) {
	const componentName = "ocm.software/test-component"

	makeDesc := func(version string) *descriptor.Descriptor {
		return &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: version}},
			},
		}
	}

	newRepo := func(t *testing.T) *oci.Repository {
		t.Helper()
		fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
		require.NoError(t, err)
		return Repository(t, ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))
	}

	tests := []struct {
		name   string
		setup  func(t *testing.T, repo *oci.Repository)
		alias  string
		assert func(t *testing.T, repo *oci.Repository, removeErr error)
	}{
		{
			name: "removes alias leaving sibling alias and semver intact",
			setup: func(t *testing.T, repo *oci.Repository) {
				t.Helper()
				r := require.New(t)
				r.NoError(repo.AddComponentVersion(t.Context(), makeDesc("1.0.0")))
				r.NoError(repo.AddComponentVersionAlias(t.Context(), componentName, "1.0.0", "latest"))
				r.NoError(repo.AddComponentVersionAlias(t.Context(), componentName, "1.0.0", "stable"))
			},
			alias: "latest",
			assert: func(t *testing.T, repo *oci.Repository, removeErr error) {
				t.Helper()
				r := require.New(t)
				r.NoError(removeErr)

				_, err := repo.GetComponentVersion(t.Context(), componentName, "latest")
				r.ErrorIs(err, repository.ErrNotFound, "removed alias must not resolve")

				got, err := repo.GetComponentVersion(t.Context(), componentName, "stable")
				r.NoError(err)
				r.Equal("1.0.0", got.Component.Version, "sibling alias must still resolve")

				got, err = repo.GetComponentVersion(t.Context(), componentName, "1.0.0")
				r.NoError(err, "underlying semver version must still be accessible")
				r.Equal("1.0.0", got.Component.Version)
			},
		},
		{
			name:  "returns ErrNotFound when the alias does not exist",
			setup: func(*testing.T, *oci.Repository) {},
			alias: "nonexistent",
			assert: func(t *testing.T, _ *oci.Repository, removeErr error) {
				t.Helper()
				require.ErrorIs(t, removeErr, repository.ErrNotFound)
			},
		},
		{
			name: "rejects a semver version string and leaves it accessible",
			setup: func(t *testing.T, repo *oci.Repository) {
				t.Helper()
				require.NoError(t, repo.AddComponentVersion(t.Context(), makeDesc("1.0.0")))
			},
			alias: "1.0.0",
			assert: func(t *testing.T, repo *oci.Repository, removeErr error) {
				t.Helper()
				r := require.New(t)
				r.Error(removeErr)
				r.Contains(removeErr.Error(), "not an alias")

				got, err := repo.GetComponentVersion(t.Context(), componentName, "1.0.0")
				r.NoError(err, "version must be unaffected after rejected removal")
				r.Equal("1.0.0", got.Component.Version)
			},
		},
		{
			name: "removed alias does not appear in ListComponentVersions",
			setup: func(t *testing.T, repo *oci.Repository) {
				t.Helper()
				r := require.New(t)
				r.NoError(repo.AddComponentVersion(t.Context(), makeDesc("1.0.0")))
				r.NoError(repo.AddComponentVersion(t.Context(), makeDesc("2.0.0")))
				r.NoError(repo.AddComponentVersionAlias(t.Context(), componentName, "1.0.0", "latest"))
			},
			alias: "latest",
			assert: func(t *testing.T, repo *oci.Repository, removeErr error) {
				t.Helper()
				r := require.New(t)
				r.NoError(removeErr)

				versions, err := repo.ListComponentVersions(t.Context(), componentName)
				r.NoError(err)
				r.ElementsMatch([]string{"1.0.0", "2.0.0"}, versions, "removed alias must not appear in version list")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			tc.setup(t, repo)
			err := repo.RemoveComponentVersionAlias(t.Context(), componentName, tc.alias)
			tc.assert(t, repo, err)
		})
	}
}

func TestRepository_AddComponentVersionAlias_GetLocalResource(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	componentName := "ocm.software/test-component"
	resourceContent := []byte("hello from the resource layer")
	contentDigest := digest.FromBytes(resourceContent)

	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider:      descriptor.Provider{Name: "test-provider"},
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: "1.0.0"}},
		},
	}

	resource := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "my-resource", Version: "1.0.0"},
		},
		Type: "plainData",
		Access: &v2.LocalBlob{
			LocalReference: contentDigest.String(),
			MediaType:      ociImageSpecV1.MediaTypeImageLayer,
		},
	}
	desc.Component.Resources = append(desc.Component.Resources, *resource)

	newRes, err := repo.AddLocalResource(ctx, componentName, "1.0.0", resource, inmemory.New(bytes.NewReader(resourceContent)))
	r.NoError(err)
	desc.Component.Resources[0] = *newRes

	r.NoError(repo.AddComponentVersion(ctx, desc))

	// Alias 1.0.0 as "latest"
	r.NoError(repo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "latest"))

	identity := map[string]string{"name": "my-resource", "version": "1.0.0"}

	// GetLocalResource through the alias must return the correct content
	blob, _, err := repo.GetLocalResource(ctx, componentName, "latest", identity)
	r.NoError(err, "GetLocalResource through alias must succeed")
	r.NotNil(blob)

	reader, err := blob.ReadCloser()
	r.NoError(err)
	defer reader.Close()
	downloaded, err := io.ReadAll(reader)
	r.NoError(err)
	r.Equal(resourceContent, downloaded, "content retrieved through alias must match original")

	// GetLocalResource through the original version must still work
	blob, _, err = repo.GetLocalResource(ctx, componentName, "1.0.0", identity)
	r.NoError(err, "GetLocalResource through original version must still succeed")
	r.NotNil(blob)

	reader2, err := blob.ReadCloser()
	r.NoError(err)
	defer reader2.Close()
	downloaded2, err := io.ReadAll(reader2)
	r.NoError(err)
	r.Equal(resourceContent, downloaded2, "content retrieved through original version must match")
}

func TestRepositoryHealthCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("CTF health check succeeds", func(t *testing.T) {
		// Create a temporary CTF repository
		tmpdir := t.TempDir()
		fs, err := filesystem.NewFS(tmpdir, os.O_RDWR)
		require.NoError(t, err, "Failed to create filesystem")
		archive := ctf.NewFileSystemCTF(fs)

		// Create a repository with CTF
		repo := Repository(t,
			ocictf.WithCTF(ocictf.NewFromCTF(archive)),
			oci.WithScheme(testScheme),
		)

		// Test health check - should always succeed for CTF
		err = repo.CheckHealth(ctx)
		require.NoError(t, err)
	})

	t.Run("URL resolver health check with invalid URL fails", func(t *testing.T) {
		// Create a repository with URL resolver pointing to invalid URL
		resolver, err := url.New(url.WithBaseURL("http://invalid.nonexistent.domain"), url.WithPlainHTTP(true))
		require.NoError(t, err)

		repo := Repository(t,
			oci.WithResolver(resolver),
			oci.WithScheme(testScheme),
		)

		// Test health check - should fail for unreachable URL
		err = repo.CheckHealth(ctx)
		require.Error(t, err)
		// Should fail with ping error containing the domain
		assert.Contains(t, err.Error(), "failed to ping registry")
	})

	t.Run("URL resolver health check with malformed URL fails", func(t *testing.T) {
		// Create a repository with URL resolver pointing to malformed URL
		resolver, err := url.New(url.WithBaseURL("not-a-valid-url"))
		require.NoError(t, err)

		repo := Repository(t,
			oci.WithResolver(resolver),
			oci.WithScheme(testScheme),
		)

		// Test health check - should fail for malformed URL
		err = repo.CheckHealth(ctx)
		require.Error(t, err)
		// Should fail with ping error containing the URL
		assert.Contains(t, err.Error(), "failed to ping registry")
	})
}

// TestRepository_AddLocalSource_OCILayoutBody pins the regression that
// AddLocalSource must not create an ownership referrer for any OCI-packed
// source body. uploadAndUpdateLocalArtifact is shared with AddLocalResource,
// but it only builds a referrer for a *descriptor.Resource with local
// relation; a source is never a resource, so OwnershipReferrer is never
// invoked for sources.
func TestRepository_AddLocalSource_OCILayoutBody(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t,
		ocictf.WithCTF(store),
	)

	// Build an OCI-layout source body (single layer + manifest, tagged). The
	// pack pipeline routes OCI-compliant bodies down the manifest branch,
	// which is exactly where OwnershipReferrer would have been invoked.
	buf := bytes.NewBuffer(nil)
	layoutWriter, err := tar.NewOCILayoutWriterWithTempFile(buf, t.TempDir())
	r.NoError(err)
	layerBytes := []byte("source layer content")
	layerDesc := content.NewDescriptorFromBytes("application/octet-stream", layerBytes)
	r.NoError(layoutWriter.Push(ctx, layerDesc, bytes.NewReader(layerBytes)))
	manifestDesc, err := oras.PackManifest(ctx, layoutWriter, oras.PackManifestVersion1_1, "application/custom", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{layerDesc},
	})
	r.NoError(err)
	r.NoError(layoutWriter.Tag(ctx, manifestDesc, "test-image:latest"))
	r.NoError(layoutWriter.Close())
	layoutBytes := buf.Bytes()

	source := &descriptor.Source{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "oci-packed-source", Version: "1.0.0"},
		},
		Type: "ociImage",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(layoutBytes).String(),
			MediaType:      layout.MediaTypeOCIImageLayoutV1 + "+tar+gzip",
		},
	}

	_, err = repo.AddLocalSource(ctx, "ocm.software/test-component", "1.0.0", source, inmemory.New(bytes.NewReader(layoutBytes)))
	r.NoError(err, "AddLocalSource must not invoke OwnershipReferrer for sources")
}

func buildTestManifestStream(t *testing.T) (*memory.Store, ociImageSpecV1.Descriptor) {
	t.Helper()
	ctx := t.Context()
	r := require.New(t)

	store := memory.New()
	layerBytes := []byte("stream layer content")
	layerDesc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerBytes)
	r.NoError(store.Push(ctx, layerDesc, bytes.NewReader(layerBytes)))
	manifestDesc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, "application/custom", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{layerDesc},
	})
	r.NoError(err)
	return store, manifestDesc
}

func buildTestIndexStream(t *testing.T) (*memory.Store, ociImageSpecV1.Descriptor) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()
	store, amd64 := buildTestManifestStream(t)
	amd64.Platform = &ociImageSpecV1.Platform{OS: "linux", Architecture: "amd64"}
	arm64, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, "application/custom", oras.PackManifestOptions{
		ManifestAnnotations: map[string]string{"architecture": "arm64"},
	})
	r.NoError(err)
	arm64.Platform = &ociImageSpecV1.Platform{OS: "linux", Architecture: "arm64"}
	body, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: []ociImageSpecV1.Descriptor{amd64, arm64},
	}, runtime.JSONOptions)

	r.NoError(err)
	root := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageIndex, body)
	r.NoError(store.Push(ctx, root, bytes.NewReader(body)))
	return store, root
}

func TestRepository_ProcessResourceDigest_OCIArtifact(t *testing.T) {
	testRepositoryResourceDigest(t, "ProcessResourceDigest")
}

func TestRepository_UploadPreservesResourceDigest(t *testing.T) {
	for _, operation := range []string{"UploadResource", "UploadResourceStream"} {
		t.Run(operation, func(t *testing.T) {
			testRepositoryResourceDigest(t, operation)
		})
	}
}

func testRepositoryResourceDigest(t *testing.T, operation string) {
	t.Helper()
	for _, artifact := range []struct {
		name  string
		build func(*testing.T) (*memory.Store, ociImageSpecV1.Descriptor)
	}{
		{name: "manifest", build: buildTestManifestStream},
		{name: "multi-platform index", build: buildTestIndexStream},
	} {
		t.Run(artifact.name, func(t *testing.T) {
			memStore, root := artifact.build(t)
			correct := descriptor.Digest{
				HashAlgorithm:          "SHA-256",
				NormalisationAlgorithm: "ociArtifactDigest/v1",
				Value:                  root.Digest.Encoded(),
			}
			type testCase struct {
				name   string
				digest *descriptor.Digest
				err    string
			}
			tests := []testCase{
				{name: "generate OCI artifact digest"},
				{name: "excluded from signature", digest: descriptor.NewExcludeFromSignatureDigest()},
				// Either marker excludes, as on download and in signing; the value is not verified.
				{name: "no digest marker with a value", digest: &descriptor.Digest{
					HashAlgorithm:          descriptor.NoDigest,
					NormalisationAlgorithm: "ociArtifactDigest/v1",
					Value:                  digest.FromString("different content").Encoded(),
				}},
				{name: "excluded marker with a value", digest: &descriptor.Digest{
					HashAlgorithm:          "SHA-256",
					NormalisationAlgorithm: descriptor.ExcludeFromSignature,
					Value:                  digest.FromString("different content").Encoded(),
				}},
			}
			for _, normalization := range []string{"ociArtifactDigest/v1", "genericBlobDigest/v1", "unexpected/v1", ""} {
				existing := correct
				existing.NormalisationAlgorithm = normalization
				for _, mismatch := range []string{"none", "algorithm", "value"} {
					candidate := existing.DeepCopy()
					var wantErr string
					switch mismatch {
					case "algorithm":
						candidate.HashAlgorithm = "SHA-512"
						wantErr = "invalid digest"
						if normalization == "" {
							wantErr = "hash algorithm mismatch"
						}
					case "value":
						candidate.Value = digest.FromString("different content").Encoded()
						wantErr = "OCI artifact digest mismatch"
						if normalization == "" {
							wantErr = "digest value mismatch"
						}
					}
					if normalization == "unexpected/v1" {
						wantErr = "unsupported normalisation algorithm"
					}
					// An empty normalization is completed, but set fields must still match.
					// Incomplete metadata copied from OCI descriptors uses the OCI spelling (Helm does).
					if normalization == "" && mismatch != "algorithm" {
						candidate.HashAlgorithm = "sha256"
					}
					tests = append(tests, testCase{
						name:   fmt.Sprintf("normalization=%s/mismatch=%s", normalization, mismatch),
						digest: candidate,
						err:    wantErr,
					})
				}
			}
			for _, missing := range []string{"hash", "value", "hash and value"} {
				for _, mismatch := range []bool{false, true} {
					candidate := correct.DeepCopy()
					var wantErr string
					if mismatch {
						candidate.Value = digest.FromString("different content").Encoded()
						if missing == "hash" {
							wantErr = "digest value mismatch"
						}
					}
					if missing == "hash" || missing == "hash and value" {
						candidate.HashAlgorithm = ""
					}
					if missing == "value" || missing == "hash and value" {
						candidate.Value = ""
					}
					tests = append(tests, testCase{
						name:   fmt.Sprintf("missing=%s/mismatch=%t", missing, mismatch),
						digest: candidate,
						err:    wantErr,
					})
				}
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					r := require.New(t)
					ctx := t.Context()
					fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
					r.NoError(err)
					store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
					repo := Repository(t, ocictf.WithCTF(store), oci.WithScheme(testScheme))
					targetStore, err := store.StoreForReference(ctx, "test-repo:1.0.0")
					r.NoError(err)
					stream := &ocistream.OCIResourceStream{
						ReadOnlyGraphStorage: memStore,
						Descriptor:           root,
						TempDir:              t.TempDir(),
						Tags:                 []string{"test-repo:1.0.0"},
					}

					resource := &descriptor.Resource{
						Access: &v1.OCIImage{ImageReference: "test-repo:1.0.0"},
						Digest: tt.digest.DeepCopy(),
					}
					originalManifest, err := content.FetchAll(ctx, memStore, root)
					r.NoError(err)
					// Seed a different root so rejection must preserve an existing tag.
					existingManifest := append(bytes.Clone(originalManifest), '\n')
					existingRoot := root
					existingRoot.Digest = digest.FromBytes(existingManifest)
					existingRoot.Size = int64(len(existingManifest))
					r.NoError(targetStore.Push(ctx, existingRoot, bytes.NewReader(existingManifest)))
					r.NoError(targetStore.Tag(ctx, existingRoot, "1.0.0"))

					original := resource.DeepCopy()
					var result *descriptor.Resource
					switch operation {
					case "ProcessResourceDigest":
						r.NoError(oras.CopyGraph(ctx, memStore, targetStore, root, oras.DefaultCopyGraphOptions))
						r.NoError(targetStore.Tag(ctx, root, "1.0.0"))
						result, err = repo.ProcessResourceDigest(ctx, resource)
					case "UploadResourceStream":
						result, err = repo.UploadResourceStream(ctx, resource, stream)
					case "UploadResource":
						b, materializeErr := stream.Materialize(ctx)
						r.NoError(materializeErr)
						result, err = repo.UploadResource(ctx, resource, b)
					default:
						t.Fatalf("unknown operation %q", operation)
					}

					r.Equal(original, resource, "input resource, including access and digest, must not be mutated")
					if tt.err != "" {
						r.ErrorContains(err, tt.err)
						if operation != "ProcessResourceDigest" {
							exists, err := targetStore.Exists(ctx, root)
							r.NoError(err)
							r.False(exists, "rejected upload must not copy the root")
							taggedRoot, err := targetStore.Resolve(ctx, "1.0.0")
							r.NoError(err)
							r.Equal(existingRoot.Digest, taggedRoot.Digest, "rejected upload must not change the tag")
						}
						return
					}
					r.NoError(err)
					r.NotNil(result)
					if tt.digest == nil || tt.digest.HashAlgorithm == "" || tt.digest.NormalisationAlgorithm == "" || tt.digest.Value == "" {
						r.Equal(&correct, result.Digest, "new and incomplete digests must use OCI normalization and the root hash")
					} else {
						r.Equal(tt.digest, result.Digest, "existing digest triples must be preserved")
					}
					copiedRoot, err := targetStore.Resolve(ctx, "1.0.0")
					r.NoError(err)
					r.Equal(root.Digest, copiedRoot.Digest, "copying must preserve the OCI root digest")
					copiedManifest, err := content.FetchAll(ctx, targetStore, copiedRoot)
					r.NoError(err)
					r.Equal(originalManifest, copiedManifest, "copying must preserve manifest/index bytes")
				})
			}
		})
	}
}

// TestRepository_UploadDigestControls covers the target access digest pin and the
// root hash algorithm on every upload path; rejection must precede all writes.
func TestRepository_UploadDigestControls(t *testing.T) {
	// go-digest v1.0.0 accepts SHA-384 by default, so the transport handles it,
	// but OCM's SHAMapping deliberately omits it, so resource digests reject it.
	type testCase struct {
		method, state, pin string
		algorithm          digest.Algorithm
		untagged           bool
		err                string
	}
	var tests []testCase
	for _, method := range []string{"resource", "stream", "source"} {
		states := []string{"absent", "incomplete", "correct"}
		if method == "source" {
			states = states[:1] // sources carry no digest
		}
		for _, state := range states {
			for _, untagged := range []bool{false, true} {
				tests = append(tests,
					testCase{method: method, state: state, pin: "conflicting", untagged: untagged, err: "target access digest mismatch"},
					testCase{method: method, state: state, pin: "matching", untagged: untagged})
			}
			sha384 := testCase{method: method, state: state, algorithm: digest.SHA384}
			if method != "source" { // the transport accepts SHA-384, OCM resource digests do not
				sha384.err = "unknown algorithm"
				if state == "correct" {
					sha384.err = "unsupported hash algorithm"
				}
			}
			tests = append(tests, testCase{method: method, state: state, algorithm: digest.SHA512}, sha384)
		}
	}
	for _, tt := range tests {
		if tt.algorithm == "" {
			tt.algorithm = digest.SHA256
		}
		t.Run(fmt.Sprintf("%s/%s/%s/pin=%s/untagged=%t", tt.method, tt.algorithm, tt.state, tt.pin, tt.untagged), func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			resolver := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(resolver), oci.WithScheme(testScheme))
			dst, err := resolver.StoreForReference(ctx, "test-repo")
			r.NoError(err)
			oldRoot := pushDigestUploadRoot(t, dst, digest.SHA256, "existing")
			r.NoError(dst.Tag(ctx, oldRoot, "stable"))
			src := memory.New()
			root := pushDigestUploadRoot(t, src, tt.algorithm, "replacement")
			ref := "test-repo"
			if !tt.untagged {
				ref += ":stable"
			}
			switch tt.pin {
			case "conflicting":
				ref += "@" + oldRoot.Digest.String()
			case "matching":
				ref += "@" + root.Digest.String()
			}
			targetAccess := &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: ref}
			hashAlgorithm := map[digest.Algorithm]string{digest.SHA256: "SHA-256", digest.SHA512: "SHA-512", digest.SHA384: "SHA-384"}[tt.algorithm]
			wantDigest := &descriptor.Digest{HashAlgorithm: hashAlgorithm, NormalisationAlgorithm: "ociArtifactDigest/v1", Value: root.Digest.Encoded()}
			stream := &ocistream.OCIResourceStream{ReadOnlyGraphStorage: src, Descriptor: root, TempDir: t.TempDir()}

			resource := &descriptor.Resource{Access: targetAccess}
			if tt.state != "absent" {
				resource.Digest = wantDigest.DeepCopy()
				if tt.state == "incomplete" {
					resource.Digest.NormalisationAlgorithm = ""
				}
			}
			original := resource.DeepCopy() // the source shares targetAccess, so this also guards it
			var result *descriptor.Resource
			var source *descriptor.Source
			switch tt.method {
			case "source":
				b, materializeErr := stream.Materialize(ctx)
				r.NoError(materializeErr)
				if source, err = repo.UploadSource(ctx, &descriptor.Source{Access: targetAccess}, b); err == nil {
					result = &descriptor.Resource{Access: source.Access, Digest: wantDigest}
				}
			case "stream":
				// Don't materialize the blob here that we don't read, otherwise the fd leaks
				result, err = repo.UploadResourceStream(ctx, resource, stream)
			case "resource":
				b, materializeErr := stream.Materialize(ctx)
				r.NoError(materializeErr)
				result, err = repo.UploadResource(ctx, resource, b)
			}
			r.Equal(original, resource, "input must not be mutated")
			if tt.err != "" {
				r.ErrorContains(err, tt.err)
				r.Nil(result)
			} else {
				r.NoError(err)
				r.Equal(wantDigest, result.Digest)
				wantRef := ref
				if tt.pin == "" {
					wantRef += "@" + root.Digest.String()
				}
				r.Equal(wantRef, result.Access.(*v1.OCIImage).ImageReference, "a matching pin must be preserved, a reference without one must be pinned to the uploaded root")
			}
			tagged, err := dst.Resolve(ctx, "stable")
			r.NoError(err)
			wantTag := oldRoot.Digest
			if tt.err == "" && !tt.untagged {
				wantTag = root.Digest
			}
			r.Equal(wantTag, tagged.Digest, "a rejected or untagged upload must not move the existing tag")
			exists, err := dst.Exists(ctx, root)
			r.NoError(err)
			r.Equal(tt.err == "", exists, "a rejected upload must not write the root")
		})
	}
}

// pushDigestUploadRoot pushes a manifest hashed with algorithm; its unique SHA-256
// config lets marker distinguish existing from replacement content.
func pushDigestUploadRoot(t *testing.T, store content.Pusher, algorithm digest.Algorithm, marker string) ociImageSpecV1.Descriptor {
	t.Helper()
	r := require.New(t)
	configData, err := json.Marshal(map[string]string{"marker": marker}, runtime.JSONOptions)
	r.NoError(err)
	config := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageConfig, configData)
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config: config, Layers: []ociImageSpecV1.Descriptor{},
	}, runtime.JSONOptions)

	r.NoError(err)
	root := ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: algorithm.FromBytes(manifest), Size: int64(len(manifest))}
	r.NoError(store.Push(t.Context(), config, bytes.NewReader(configData)))
	r.NoError(store.Push(t.Context(), root, bytes.NewReader(manifest)))
	return root
}

func TestRepository_UploadResourceStream(t *testing.T) {
	tests := []struct {
		name        string
		imageRef    string                                              // empty = use digest-only form built from manifest
		refFunc     func(manifestDesc ociImageSpecV1.Descriptor) string // overrides imageRef when set
		wantErr     bool
		wantErrMsg  string
		checkResult func(t *testing.T, res *descriptor.Resource, manifestDesc ociImageSpecV1.Descriptor)
	}{
		{
			name:     "tag-only reference uploads, preserves tag and is pinned",
			imageRef: "test-repo:v1.0.0",
			checkResult: func(t *testing.T, res *descriptor.Resource, manifestDesc ociImageSpecV1.Descriptor) {
				t.Helper()
				r := require.New(t)
				access := res.Access.(*v1.OCIImage)
				r.Equal("test-repo:v1.0.0@"+manifestDesc.Digest.String(), access.ImageReference, "tag preserved, pinned to the uploaded digest")
				r.NotNil(res.Digest)
				r.NotEmpty(res.Digest.Value)
			},
		},
		{
			name: "digest-only reference uploads without tagging and preserves digest",
			checkResult: func(t *testing.T, res *descriptor.Resource, manifestDesc ociImageSpecV1.Descriptor) {
				t.Helper()
				r := require.New(t)
				access := res.Access.(*v1.OCIImage)
				r.Contains(access.ImageReference, manifestDesc.Digest.String(), "digest preserved")
				r.NotNil(res.Digest)
			},
		},
		{
			name: "tag+digest reference (OCM form) uploads and preserves both",
			refFunc: func(manifestDesc ociImageSpecV1.Descriptor) string {
				return "test-repo:v1.0.0@" + manifestDesc.Digest.String()
			},
			checkResult: func(t *testing.T, res *descriptor.Resource, manifestDesc ociImageSpecV1.Descriptor) {
				t.Helper()
				r := require.New(t)
				access := res.Access.(*v1.OCIImage)
				r.Contains(access.ImageReference, "v1.0.0", "tag preserved")
				r.Contains(access.ImageReference, manifestDesc.Digest.String(), "digest preserved")
				r.NotNil(res.Digest)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			ctfStore := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(ctfStore), oci.WithScheme(testScheme))

			memStore, manifestDesc := buildTestManifestStream(t)

			imageRef := tc.imageRef
			switch {
			case tc.refFunc != nil:
				imageRef = tc.refFunc(manifestDesc)
			case imageRef == "":
				// Form A: digest-only
				imageRef = "test-repo@" + manifestDesc.Digest.String()
			}

			resource := &descriptor.Resource{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{Name: "stream-res", Version: "1.0.0"},
				},
				Type:   "ociImage",
				Access: &v1.OCIImage{ImageReference: imageRef},
			}

			stream := &ocistream.OCIResourceStream{
				ReadOnlyGraphStorage: memStore,
				Descriptor:           manifestDesc,
				ExtendedCopyOpts:     oras.DefaultExtendedCopyGraphOptions,
			}

			res, err := repo.UploadResourceStream(ctx, resource, stream)
			if tc.wantErr {
				r.Error(err)
				if tc.wantErrMsg != "" {
					r.ErrorContains(err, tc.wantErrMsg)
				}
				return
			}
			r.NoError(err)
			r.NotNil(res)
			if tc.checkResult != nil {
				tc.checkResult(t, res, manifestDesc)
			}
		})
	}
}

// TestRepository_UploadResourceStream_MissingSubject verifies that a streamed
// OCI artifact whose manifest references a subject that does not exist in the
// source store is uploaded without the subject.
func TestRepository_UploadResourceStream_MissingSubject(t *testing.T) {
	newDanglingSubjectStream := func(t *testing.T) (*memory.Store, ociImageSpecV1.Descriptor) {
		t.Helper()
		ctx := t.Context()
		r := require.New(t)

		store := memory.New()
		layerBytes := []byte("stream layer content")
		layerDesc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerBytes)
		r.NoError(store.Push(ctx, layerDesc, bytes.NewReader(layerBytes)))
		danglingSubject := &ociImageSpecV1.Descriptor{
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Digest:    digest.FromString("subject that was never pushed"),
			Size:      42,
		}
		manifestDesc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, "application/custom", oras.PackManifestOptions{
			Layers:  []ociImageSpecV1.Descriptor{layerDesc},
			Subject: danglingSubject,
		})
		r.NoError(err)
		return store, manifestDesc
	}

	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store), oci.WithScheme(testScheme))

	src, manifestDesc := newDanglingSubjectStream(t)
	resource := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "stream-res", Version: "1.0.0"},
		},
		Type:   "ociImage",
		Access: &v1.OCIImage{ImageReference: "test-repo:v1.0.0"},
	}

	stream := &ocistream.OCIResourceStream{
		ReadOnlyGraphStorage: src,
		Descriptor:           manifestDesc,
	}

	res, err := repo.UploadResourceStream(ctx, resource, stream)
	r.NoError(err)
	r.NotNil(res)

	targetStore, err := store.StoreForReference(ctx, "test-repo")
	r.NoError(err)
	exists, err := targetStore.Exists(ctx, manifestDesc)
	r.NoError(err)
	r.True(exists, "manifest must have been copied into the target store")
}

// ownershipArtifactAnnotation is a representative software.ocm.artifact value in
// the shape pack.OwnershipReferrer marshals for a resource subject.
const ownershipArtifactAnnotation = `[{"identity":{"name":"backend","version":"1.0.0"},"kind":"resource"}]`

func buildLayoutWithOwnershipReferrer(t *testing.T, tag, component, version string) (layoutBytes []byte, main, referrer ociImageSpecV1.Descriptor) {
	t.Helper()
	r := require.New(t)
	ctx := context.Background()

	var buf bytes.Buffer
	w, err := tar.NewOCILayoutWriterWithTempFile(&buf, t.TempDir())
	r.NoError(err)

	layerData := []byte("layer-" + component)
	layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerData)
	r.NoError(w.Push(ctx, layer, bytes.NewReader(layerData)))

	main, err = oras.PackManifest(ctx, w, oras.PackManifestVersion1_1, "application/vnd.test.artifact", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{layer},
	})
	r.NoError(err)

	// PackManifest (v1.1) already pushed the empty config; tolerate the duplicate.
	empty := ociImageSpecV1.DescriptorEmptyJSON
	if err := w.Push(ctx, empty, bytes.NewReader(empty.Data)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		r.NoError(err)
	}

	refBody, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: annotations.OwnershipArtifactType,
		Config:       empty,
		Layers:       []ociImageSpecV1.Descriptor{empty},
		Subject:      &main,
		Annotations: map[string]string{
			annotations.OwnershipComponentName:    component,
			annotations.OwnershipComponentVersion: version,
			annotations.ArtifactAnnotationKey:     ownershipArtifactAnnotation,
		},
	}, runtime.JSONOptions)

	r.NoError(err)
	referrer = ociImageSpecV1.Descriptor{
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: annotations.OwnershipArtifactType,
		Digest:       digest.FromBytes(refBody),
		Size:         int64(len(refBody)),
	}
	r.NoError(w.Push(ctx, referrer, bytes.NewReader(refBody)))

	r.NoError(w.Tag(ctx, main, tag))
	r.NoError(w.Close())
	return buf.Bytes(), main, referrer
}

func TestRepository_AddLocalResource_CopiesOwnershipReferrer(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		tag       = "latest"
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	layoutBytes, main, referrer := buildLayoutWithOwnershipReferrer(t, tag, component, version)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// External relation => no referrer is created, so a referrer landing in the
	// target can only have come from the copy path, never from creation.
	resource := &descriptor.Resource{
		Relation:    descriptor.ExternalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend", Version: version}},
		Type:        "ociArtifact",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(layoutBytes).String(),
			MediaType:      layout.MediaTypeOCIImageLayoutTarV1,
		},
	}

	_, err = repo.AddLocalResource(ctx, component, version, resource, inmemory.New(bytes.NewReader(layoutBytes)))
	r.NoError(err)

	componentStore, err := store.StoreForReference(ctx, store.ComponentVersionReference(ctx, component, version))
	r.NoError(err)

	mainExists, err := componentStore.Exists(ctx, main)
	r.NoError(err)
	r.True(mainExists, "the main artifact must be stored")

	referrerExists, err := componentStore.Exists(ctx, referrer)
	r.NoError(err)
	r.True(referrerExists, "ownership referrer must be copied to the target even when no referrer is created")

	// Existence isn't enough: the copied referrer must carry its ownership
	// annotations verbatim, so fetch the manifest and check all three.
	rc, err := componentStore.Fetch(ctx, referrer)
	r.NoError(err)
	defer func() { r.NoError(rc.Close()) }()
	var copied ociImageSpecV1.Manifest
	r.NoError(json.UnmarshalRead(rc, &copied))
	r.Equal(component, copied.Annotations[annotations.OwnershipComponentName], "copied referrer must retain its component name")
	r.Equal(version, copied.Annotations[annotations.OwnershipComponentVersion], "copied referrer must retain its component version")
	r.JSONEq(ownershipArtifactAnnotation, copied.Annotations[annotations.ArtifactAnnotationKey], "copied referrer must retain its software.ocm.artifact annotation")
}

// TestRepository_DownloadResourceStream_DigestPinnedWithReferrer covers a
// digest-pinned OCI image that carries a referrer (e.g. an SBOM attestation).
// ExtendedCopyGraph pulls the referrer along, so the materialized layout holds
// more than one manifest and the index alone no longer says which one was
// requested. The layout must therefore name the requested artifact, otherwise
// packing it back in (--copy-resources) fails with "multiple manifests found in
// oci store, but no manifest could be identified as the top level parent".
func TestRepository_DownloadResourceStream_DigestPinnedWithReferrer(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	const imageRef = "ghcr.io/acme/backend:latest"
	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)

	layerData := []byte("layer")
	layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerData)
	r.NoError(imgStore.Push(ctx, layer, bytes.NewReader(layerData)))

	main, err := oras.PackManifest(ctx, imgStore, oras.PackManifestVersion1_1, "application/vnd.test.artifact", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{layer},
	})
	r.NoError(err)
	r.NoError(imgStore.Tag(ctx, main, "latest"))

	// An SBOM-style referrer: a separate manifest whose subject is the image.
	// It is not contained by the image, only weakly associated with it.
	empty := ociImageSpecV1.DescriptorEmptyJSON
	r.NoError(imgStore.Push(ctx, empty, bytes.NewReader(empty.Data)))
	refBody, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: "application/spdx+json",
		Config:       empty,
		Layers:       []ociImageSpecV1.Descriptor{empty},
		Subject:      &main,
	}, runtime.JSONOptions)

	r.NoError(err)
	referrer := ociImageSpecV1.Descriptor{
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: "application/spdx+json",
		Digest:       digest.FromBytes(refBody),
		Size:         int64(len(refBody)),
	}
	r.NoError(imgStore.Push(ctx, referrer, bytes.NewReader(refBody)))

	// Digest-pinned access, no tag — this is what puts two unnamed manifests in
	// the layout.
	resource := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend-sbom", Version: "1.0.0"}},
		Type:        "ociArtifact",
		Access: &v1.OCIImage{
			Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: "ghcr.io/acme/backend@" + main.Digest.String(),
		},
	}

	stream, err := repo.DownloadResourceStream(ctx, resource)
	r.NoError(err)
	layoutBlob, err := stream.Materialize(ctx)
	r.NoError(err)

	ociStore, err := tar.ReadOCILayout(ctx, layoutBlob)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(ociStore.Close()) })
	r.Greater(len(ociStore.Index.Manifests), 1, "referrer must travel with the subject, otherwise this test proves nothing")

	top, err := tar.CopyOCILayoutWithIndex(ctx, memory.New(), layoutBlob, tar.CopyOCILayoutWithIndexOptions{})
	r.NoError(err)
	r.Equal(main.Digest, top.Digest, "the requested artifact must be the top level, not its referrer")
}

// TestRepository_DownloadResourceStream_MultiArchByDigest is the referrer-free
// twin of the test above. A multi-arch index pinned by digest puts the index
// and each of its children into the layout's index.json, so the ambiguity is
// not specific to referrers.
func TestRepository_DownloadResourceStream_MultiArchByDigest(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	imgStore, err := store.StoreForReference(ctx, "ghcr.io/acme/multi:latest")
	r.NoError(err)

	var children []ociImageSpecV1.Descriptor
	for _, arch := range []string{"amd64", "arm64"} {
		layerData := []byte("layer-" + arch)
		layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerData)
		r.NoError(imgStore.Push(ctx, layer, bytes.NewReader(layerData)))
		m, err := oras.PackManifest(ctx, imgStore, oras.PackManifestVersion1_1, "application/vnd.test.artifact",
			oras.PackManifestOptions{Layers: []ociImageSpecV1.Descriptor{layer}})
		r.NoError(err)
		m.Platform = &ociImageSpecV1.Platform{OS: "linux", Architecture: arch}
		children = append(children, m)
	}

	idxBody, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: children,
	}, runtime.JSONOptions)

	r.NoError(err)
	idx := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Digest:    digest.FromBytes(idxBody),
		Size:      int64(len(idxBody)),
	}
	r.NoError(imgStore.Push(ctx, idx, bytes.NewReader(idxBody)))

	resource := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "multi", Version: "1.0.0"}},
		Type:        "ociArtifact",
		Access: &v1.OCIImage{
			Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: "ghcr.io/acme/multi@" + idx.Digest.String(),
		},
	}

	stream, err := repo.DownloadResourceStream(ctx, resource)
	r.NoError(err)
	layoutBlob, err := stream.Materialize(ctx)
	r.NoError(err)

	ociStore, err := tar.ReadOCILayout(ctx, layoutBlob)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(ociStore.Close()) })
	r.Greater(len(ociStore.Index.Manifests), 1, "index and children must all be listed, otherwise this test proves nothing")

	top, err := tar.CopyOCILayoutWithIndex(ctx, memory.New(), layoutBlob, tar.CopyOCILayoutWithIndexOptions{})
	r.NoError(err)
	r.Equal(idx.Digest, top.Digest, "the index must be the top level, not one of its children")
}

// TestRepository_DownloadResourceStream_ReferrerIsTheRequestedArtifact pins the
// access at the referrer rather than at its subject, which is what an SBOM
// resource looks like. The layout holds both, and the subject-based heuristic
// would answer with the subject here — so this is the case that separates a
// recorded root from a guessed one.
func TestRepository_DownloadResourceStream_ReferrerIsTheRequestedArtifact(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	imgStore, err := store.StoreForReference(ctx, "ghcr.io/acme/backend:latest")
	r.NoError(err)

	layerData := []byte("layer")
	layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerData)
	r.NoError(imgStore.Push(ctx, layer, bytes.NewReader(layerData)))
	subject, err := oras.PackManifest(ctx, imgStore, oras.PackManifestVersion1_1, "application/vnd.test.artifact",
		oras.PackManifestOptions{Layers: []ociImageSpecV1.Descriptor{layer}})
	r.NoError(err)
	r.NoError(imgStore.Tag(ctx, subject, "latest"))

	empty := ociImageSpecV1.DescriptorEmptyJSON
	r.NoError(imgStore.Push(ctx, empty, bytes.NewReader(empty.Data)))
	refBody, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: "application/spdx+json",
		Config:       empty,
		Layers:       []ociImageSpecV1.Descriptor{empty},
		Subject:      &subject,
	}, runtime.JSONOptions)

	r.NoError(err)
	referrer := ociImageSpecV1.Descriptor{
		MediaType:    ociImageSpecV1.MediaTypeImageManifest,
		ArtifactType: "application/spdx+json",
		Digest:       digest.FromBytes(refBody),
		Size:         int64(len(refBody)),
	}
	r.NoError(imgStore.Push(ctx, referrer, bytes.NewReader(refBody)))

	resource := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend-sbom", Version: "1.0.0"}},
		Type:        "ociArtifact",
		Access: &v1.OCIImage{
			Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: "ghcr.io/acme/backend@" + referrer.Digest.String(),
		},
	}

	stream, err := repo.DownloadResourceStream(ctx, resource)
	r.NoError(err)
	layoutBlob, err := stream.Materialize(ctx)
	r.NoError(err)

	ociStore, err := tar.ReadOCILayout(ctx, layoutBlob)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(ociStore.Close()) })
	r.Greater(len(ociStore.Index.Manifests), 1,
		"the subject must travel with the referrer, otherwise this test proves nothing")

	top, err := tar.CopyOCILayoutWithIndex(ctx, memory.New(), layoutBlob, tar.CopyOCILayoutWithIndexOptions{})
	r.NoError(err)
	r.Equal(referrer.Digest, top.Digest,
		"the referrer was requested, so it is the top level — not the subject it describes")
}

// TestRepository_UploadResource_CopiesOwnershipReferrer is the by-reference twin
// of TestRepository_AddLocalResource_CopiesOwnershipReferrer: it proves the
// UploadResource path (-> uploadOCIImage) carries an ADR-0016 ownership referrer
// that travels inside the resource's layout through to the target. The referrer
// is injected as a successor of the main artifact, so the single CopyGraph that
// uploads the image lands the referrer in the same traversal — there is no
// separate copy step. External relation means no referrer is created, so one
// landing in the target can only have come from the copy path.
func TestRepository_UploadResource_CopiesOwnershipReferrer(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		imageRef  = "test-image:latest"
		tag       = "latest"
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	layoutBytes, main, referrer := buildLayoutWithOwnershipReferrer(t, tag, component, version)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	resource := &descriptor.Resource{
		Relation:    descriptor.ExternalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend", Version: version}},
		Type:        "ociImage",
		Access:      &v1.OCIImage{ImageReference: imageRef},
	}

	_, err = repo.UploadResource(ctx, resource, inmemory.New(bytes.NewReader(layoutBytes)))
	r.NoError(err)

	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)

	mainExists, err := imgStore.Exists(ctx, main)
	r.NoError(err)
	r.True(mainExists, "the main artifact must be uploaded")

	referrerExists, err := imgStore.Exists(ctx, referrer)
	r.NoError(err)
	r.True(referrerExists, "ownership referrer must ride along in the same CopyGraph as the main artifact")

	// Existence is not enough: the referrer must arrive with its ADR-0016
	// ownership annotations intact.
	rc, err := imgStore.Fetch(ctx, referrer)
	r.NoError(err)
	defer func() { r.NoError(rc.Close()) }()
	var copied ociImageSpecV1.Manifest
	r.NoError(json.UnmarshalRead(rc, &copied))
	r.Equal(component, copied.Annotations[annotations.OwnershipComponentName], "copied referrer must retain its component name")
	r.Equal(version, copied.Annotations[annotations.OwnershipComponentVersion], "copied referrer must retain its component version")
	r.JSONEq(ownershipArtifactAnnotation, copied.Annotations[annotations.ArtifactAnnotationKey], "copied referrer must retain its software.ocm.artifact annotation")
}

// TestRepository_AddOwnershipByReference proves the by-reference attach path (ADR
// 0016): a resource kept by reference as an OCI image gets an ownership referrer
// pushed into the registry that hosts the image, without modifying the image
// itself. This is the half that backs OwnershipAwareRepository.AddOwnership for
// by-reference resources.
func TestRepository_AddOwnershipByReference(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		imageRef  = "ghcr.io/acme/backend:latest"
		tag       = "latest"
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Stage a one-layer image in the hosting store and tag it, mimicking an
	// image that already lives in the registry and is referenced by the resource.
	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)

	layerData := []byte("layer")
	layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layerData)
	r.NoError(imgStore.Push(ctx, layer, bytes.NewReader(layerData)))

	main, err := oras.PackManifest(ctx, imgStore, oras.PackManifestVersion1_1, "application/vnd.test.artifact", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{layer},
	})
	r.NoError(err)
	r.NoError(imgStore.Tag(ctx, main, tag))

	resource := &descriptor.Resource{
		Relation:    descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend-image", Version: version}},
		Type:        "ociArtifact",
		Access:      &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: imageRef},
	}

	r.NoError(repo.AddOwnership(ctx, component, version, resource, nil))

	// The expected referrer is content-addressed off the resolved subject; build
	// it the same way the repository does and assert it now exists in the store.
	resolved, err := imgStore.Resolve(ctx, tag)
	r.NoError(err)
	referrerDesc, referrerBody, err := pack.OwnershipReferrer(ctx, resolved, resource, component, version)
	r.NoError(err)
	r.NotNil(referrerBody, "ownership referrer must be produced for an OCI manifest subject")

	exists, err := imgStore.Exists(ctx, referrerDesc)
	r.NoError(err)
	r.True(exists, "ownership referrer manifest must be pushed into the hosting store")

	// The referenced image manifest must be untouched (still resolvable, same digest).
	stillThere, err := imgStore.Exists(ctx, main)
	r.NoError(err)
	r.True(stillThere, "the referenced image must remain present and unchanged")

	// Re-running attaches the same content-addressed referrer (idempotent). NoError
	// alone wouldn't prove that, so also assert the referrer is still present and the
	// subject is untouched after the second run. Enumeration ("exactly one referrer")
	// needs the live Referrers API, which the CTF store has no index for; that
	// guarantee is covered by Test_Integration_Ownership.
	r.NoError(repo.AddOwnership(ctx, component, version, resource, nil))

	stillExists, err := imgStore.Exists(ctx, referrerDesc)
	r.NoError(err)
	r.True(stillExists, "the same content-addressed referrer must remain after an idempotent re-run")

	resolvedAfter, err := imgStore.Resolve(ctx, tag)
	r.NoError(err)
	r.Equal(resolved, resolvedAfter, "the subject must be unchanged by re-running the attach")
}

func TestRepository_AddOwnership_ResolveErrors(t *testing.T) {
	const (
		component = "ocm.software/test-component"
		version   = "1.0.0"
		// a well-formed but absent digest, so resolution fails rather than parsing.
		missingDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	)
	tests := []struct {
		name    string
		access  runtime.Typed
		wantErr string
	}{
		{
			name:    "by-reference subject does not resolve",
			access:  &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: "ghcr.io/acme/missing:latest"},
			wantErr: "failed to resolve subject",
		},
		{
			name:    "by-value local blob does not resolve",
			access:  &v2.LocalBlob{Type: runtime.NewVersionedType(descriptor.LocalBlobAccessType, descriptor.LocalBlobAccessTypeVersion), LocalReference: missingDigest, MediaType: "application/octet-stream"},
			wantErr: "failed to resolve uploaded artifact",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
			r.NoError(err)
			store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
			repo := Repository(t, ocictf.WithCTF(store))

			resource := &descriptor.Resource{
				Relation:    descriptor.LocalRelation,
				ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend-image", Version: version}},
				Type:        "ociArtifact",
				Access:      tt.access,
			}

			err = repo.AddOwnership(ctx, component, version, resource, nil)
			r.Error(err)
			r.ErrorContains(err, tt.wantErr)
		})
	}
}

// redeployDisabledResolver hands out stores that emulate an immutable OCI
// repo (e.g. Nexus with "redeploy" disabled): once a reference carries a tag,
// re-pointing it is rejected, even to identical content.
type redeployDisabledResolver struct{ oci.Resolver }

func (r redeployDisabledResolver) StoreForReference(ctx context.Context, reference string) (spec.Store, error) {
	s, err := r.Resolver.StoreForReference(ctx, reference)
	if err != nil {
		return nil, err
	}
	return &redeployDisabledStore{Store: s}, nil
}

// redeployDisabledStore rejects a Tag write when the reference already resolves,
// mirroring a write-once policy. Reads and digest-addressed pushes pass through.
type redeployDisabledStore struct{ spec.Store }

func (s *redeployDisabledStore) Tag(ctx context.Context, desc ociImageSpecV1.Descriptor, reference string) error {
	if _, err := s.Resolve(ctx, reference); err == nil {
		return fmt.Errorf("redeploy disabled: %q cannot be updated as asset already exists", reference)
	}
	return s.Store.Tag(ctx, desc, reference)
}

func TestRepository_AddComponentVersion_ImmutableRegistry(t *testing.T) {
	newRepo := func(t *testing.T) *oci.Repository {
		t.Helper()
		fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
		require.NoError(t, err)
		store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
		return Repository(t, oci.WithResolver(redeployDisabledResolver{Resolver: store}))
	}

	desc := func(provider string) *descriptor.Descriptor {
		return &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider: descriptor.Provider{Name: provider},
				ComponentMeta: descriptor.ComponentMeta{
					ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/test-component", Version: "1.0.0"},
				},
			},
		}
	}

	// Unchanged content yields the same manifest digest, so the tag already
	// points where we would write it: the redeploy rejection is a no-op.
	t.Run("identical content re-add is idempotent", func(t *testing.T) {
		r := require.New(t)
		ctx := t.Context()
		repo := newRepo(t)

		r.NoError(repo.AddComponentVersion(ctx, desc("test-provider")))
		r.NoError(repo.AddComponentVersion(ctx, desc("test-provider")),
			"re-adding identical content must succeed despite redeploy being disabled")
	})

	// Changed content yields a different digest, so the tag points elsewhere: a
	// genuine conflict that must surface rather than be skipped.
	t.Run("changed content surfaces the conflict", func(t *testing.T) {
		r := require.New(t)
		ctx := t.Context()
		repo := newRepo(t)

		r.NoError(repo.AddComponentVersion(ctx, desc("test-provider")))
		err := repo.AddComponentVersion(ctx, desc("other-provider"))
		r.Error(err, "re-tagging different content on an immutable registry must fail")
		r.ErrorContains(err, "failed to tag manifest")
	})
}

// UploadResourceStream (the by-reference ociArtifact transfer path) must also
// tolerate re-tagging an identical artifact on a redeploy-disabled registry.
func TestRepository_UploadResourceStream_ImmutableRegistry(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, oci.WithResolver(redeployDisabledResolver{Resolver: store}), oci.WithScheme(testScheme))

	memStore, root := buildTestManifestStream(t)
	newStream := func() *ocistream.OCIResourceStream {
		return &ocistream.OCIResourceStream{
			ReadOnlyGraphStorage: memStore,
			Descriptor:           root,
			TempDir:              t.TempDir(),
			Tags:                 []string{"test-image:1.0.0"},
		}
	}
	res := &descriptor.Resource{Access: &v1.OCIImage{ImageReference: "test-image:1.0.0"}}

	_, err = repo.UploadResourceStream(ctx, res, newStream())
	r.NoError(err, "first upload must succeed")
	_, err = repo.UploadResourceStream(ctx, res, newStream())
	r.NoError(err, "identical re-upload must be idempotent despite redeploy being disabled")
}

// blobValidatingResolver wraps a resolver so the stores it hands out reject a
// manifest whose referenced config/layer blobs are not yet present — the
// MANIFEST_BLOB_UNKNOWN behaviour of a conformant OCI registry, which the CTF
// store does not emulate.
type blobValidatingResolver struct{ oci.Resolver }

func (r blobValidatingResolver) StoreForReference(ctx context.Context, reference string) (spec.Store, error) {
	s, err := r.Resolver.StoreForReference(ctx, reference)
	if err != nil {
		return nil, err
	}
	return &blobValidatingStore{Store: s}, nil
}

// blobValidatingStore rejects a manifest push when a referenced blob is missing.
type blobValidatingStore struct{ spec.Store }

func (s *blobValidatingStore) Push(ctx context.Context, expected ociImageSpecV1.Descriptor, r io.Reader) error {
	if expected.MediaType != ociImageSpecV1.MediaTypeImageManifest {
		return s.Store.Push(ctx, expected, r)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	var m ociImageSpecV1.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	for _, ref := range append([]ociImageSpecV1.Descriptor{m.Config}, m.Layers...) {
		exists, err := s.Exists(ctx, ref)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("manifest %s references missing blob %s: MANIFEST_BLOB_UNKNOWN", expected.Digest, ref.Digest)
		}
	}
	return s.Store.Push(ctx, expected, bytes.NewReader(raw))
}

func TestRepository_AddOwnershipByReference_PushesBlobBeforeManifest(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		imageRef  = "ghcr.io/acme/backend:latest"
		tag       = "latest"
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, oci.WithResolver(blobValidatingResolver{Resolver: store}))

	// Stage the subject image directly on the CTF store (bypassing validation), with
	// an explicit non-empty config so the empty-JSON blob is not already present.
	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)
	layer := []byte("layer")
	layerDesc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, layer)
	r.NoError(imgStore.Push(ctx, layerDesc, bytes.NewReader(layer)))
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	configDesc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageConfig, config)
	r.NoError(imgStore.Push(ctx, configDesc, bytes.NewReader(config)))
	manifestRaw, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ociImageSpecV1.Descriptor{layerDesc},
	}, runtime.JSONOptions)

	r.NoError(err)
	manifestDesc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageManifest, manifestRaw)
	r.NoError(imgStore.Push(ctx, manifestDesc, bytes.NewReader(manifestRaw)))
	r.NoError(imgStore.Tag(ctx, manifestDesc, tag))

	emptyExists, err := imgStore.Exists(ctx, ociImageSpecV1.DescriptorEmptyJSON)
	r.NoError(err)
	r.False(emptyExists, "precondition: the empty config blob must be absent before the attach")

	resource := &descriptor.Resource{
		Relation:    descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend-image", Version: version}},
		Type:        "ociArtifact",
		Access:      &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: imageRef},
	}

	// With the old manifest-first push order this fails MANIFEST_BLOB_UNKNOWN.
	r.NoError(repo.AddOwnership(ctx, component, version, resource, nil))

	emptyExists, err = imgStore.Exists(ctx, ociImageSpecV1.DescriptorEmptyJSON)
	r.NoError(err)
	r.True(emptyExists, "the empty config/layer blob must be pushed during the attach")
}

func TestRepository_AddOwnership_CreatesByValueReferrer(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	// A single-manifest OCI layout with no ownership referrer of its own.
	layoutBytes, _ := createSingleLayerOCIImage(t, []byte("by-value payload"), "irrelevant:latest")

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	resource := &descriptor.Resource{
		Relation:    descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend", Version: version}},
		Type:        "ociArtifact",
		Access: &v2.LocalBlob{
			LocalReference: digest.FromBytes(layoutBytes).String(),
			MediaType:      layout.MediaTypeOCIImageLayoutTarV1,
		},
	}

	uploaded, err := repo.AddLocalResource(ctx, component, version, resource, inmemory.New(bytes.NewReader(layoutBytes)))
	r.NoError(err)

	// After upload, the resource's local reference points at the unpacked manifest
	// in the component store; that manifest is the ownership referrer subject.
	componentStore, err := store.StoreForReference(ctx, store.ComponentVersionReference(ctx, component, version))
	r.NoError(err)
	subject, err := componentStore.Resolve(ctx, uploaded.Access.(*v2.LocalBlob).LocalReference)
	r.NoError(err)
	expectedDesc, expectedBody, err := pack.OwnershipReferrer(ctx, subject, uploaded, component, version)
	r.NoError(err)
	r.NotNil(expectedBody, "an OCI manifest subject must yield an ownership referrer")

	existsBefore, err := componentStore.Exists(ctx, expectedDesc)
	r.NoError(err)
	r.False(existsBefore, "no ownership referrer must exist before AddOwnership (the layout carried none)")

	// credentials are unused for the repository's own store.
	r.NoError(repo.AddOwnership(ctx, component, version, uploaded, nil))

	existsAfter, err := componentStore.Exists(ctx, expectedDesc)
	r.NoError(err)
	r.True(existsAfter, "AddOwnership must create and push an ownership referrer for the uploaded manifest")

	// Idempotent: the content-addressed referrer is unchanged by a second run.
	r.NoError(repo.AddOwnership(ctx, component, version, uploaded, nil))
	stillExists, err := componentStore.Exists(ctx, expectedDesc)
	r.NoError(err)
	r.True(stillExists, "re-running AddOwnership must converge on the same referrer")
}

// The OCI-level opt-in gate was intentionally removed: AddOwnership now
// builds a referrer unconditionally for the resource it is handed, and the
// opt-in decision (options.ownershipPolicy: Always) lives in the constructor.
// That gate is covered by the constructor tests (TestDefaultConstructor_attachOwnership_CallSiteGating
// and the relocated-policy-gate case in construct_resource_test.go).

// TestRepository_AddOwnership_RawBlobSubjectSkipped locks the no-op contract (ADR
// 0016): when the resolved subject is a raw blob rather than an OCI manifest,
// AddOwnership records no referrer and returns nil instead of failing. A by-value
// resource whose local reference points at a plain blob exercises that branch.
func TestRepository_AddOwnership_RawBlobSubjectSkipped(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	const (
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	// Stage a raw, non-manifest blob in the component store and reference it by digest.
	componentStore, err := store.StoreForReference(ctx, store.ComponentVersionReference(ctx, component, version))
	r.NoError(err)
	raw := []byte("not a manifest")
	rawDesc := content.NewDescriptorFromBytes("application/octet-stream", raw)
	r.NoError(componentStore.Push(ctx, rawDesc, bytes.NewReader(raw)))

	resource := &descriptor.Resource{
		Relation:    descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend", Version: version}},
		Type:        "blob",
		Access: &v2.LocalBlob{
			Type:           runtime.NewVersionedType(descriptor.LocalBlobAccessType, descriptor.LocalBlobAccessTypeVersion),
			LocalReference: rawDesc.Digest.String(),
			MediaType:      "application/octet-stream",
		},
	}

	r.NoError(repo.AddOwnership(ctx, component, version, resource, nil))

	// The contract: a raw-blob subject yields no referrer, so nothing was pushed.
	_, body, err := pack.OwnershipReferrer(ctx, rawDesc, resource, component, version)
	r.NoError(err)
	r.Nil(body, "a raw-blob subject must yield no ownership referrer")
}

// TestRepository_UploadResource_DigestOnlyAccess verifies that the
// materialized upload path accepts digest-only and bare image references
// (mirroring UploadResourceStream): no tag is applied, a warning is logged,
// and the resulting access is pinned to the pushed digest when the reference
// did not already carry one, with or without a tag.
func TestRepository_UploadResource_DigestOnlyAccess(t *testing.T) {
	r := require.New(t)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, oci.WithResolver(store))

	newLayoutBlob := func(t *testing.T, layerContent string) (blob.ReadOnlyBlob, ociImageSpecV1.Descriptor) {
		t.Helper()
		var buf bytes.Buffer
		w, err := tar.NewOCILayoutWriterWithTempFile(&buf, t.TempDir())
		require.NoError(t, err)
		layer := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, []byte(layerContent))
		require.NoError(t, w.Push(t.Context(), layer, bytes.NewReader([]byte(layerContent))))
		manifest, err := oras.PackManifest(t.Context(), w, oras.PackManifestVersion1_1, "application/artifact", oras.PackManifestOptions{
			Layers: []ociImageSpecV1.Descriptor{layer},
		})
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return inmemory.New(bytes.NewReader(buf.Bytes())), manifest
	}

	newResource := func(ref string) *descriptor.Resource {
		return &descriptor.Resource{
			Relation:    descriptor.LocalRelation,
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "img", Version: "1.0.0"}},
			Type:        "ociImage",
			Access: &v1.OCIImage{
				Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
				ImageReference: ref,
			},
		}
	}

	t.Run("bare reference uploads untagged and pins the pushed digest", func(t *testing.T) {
		r := require.New(t)
		b, manifest := newLayoutBlob(t, "layer")

		updated, err := repo.UploadResource(t.Context(), newResource("ghcr.io/acme/dst"), b)
		r.NoError(err)

		access, ok := updated.Access.(*v1.OCIImage)
		r.True(ok, "expected an OCIImage access, got %T", updated.Access)
		r.Equal("ghcr.io/acme/dst@"+manifest.Digest.String(), access.ImageReference,
			"the access must be pinned to the pushed digest")

		dstStore, err := store.StoreForReference(t.Context(), "ghcr.io/acme/dst")
		r.NoError(err)
		exists, err := dstStore.Exists(t.Context(), manifest)
		r.NoError(err)
		r.True(exists, "the pushed root must be content-addressable")
		_, err = dstStore.Resolve(t.Context(), "latest")
		r.ErrorIs(err, errdef.ErrNotFound, "no tag must be present for a digest-only upload")
	})

	t.Run("digest-only reference is preserved as-is and not tagged", func(t *testing.T) {
		r := require.New(t)
		b, manifest := newLayoutBlob(t, "layer")

		ref := "ghcr.io/acme/dst-digest@" + manifest.Digest.String()
		updated, err := repo.UploadResource(t.Context(), newResource(ref), b)
		r.NoError(err)
		r.Equal(ref, updated.Access.(*v1.OCIImage).ImageReference,
			"a digest-only reference must be preserved, not re-pinned")

		dstStore, err := store.StoreForReference(t.Context(), ref)
		r.NoError(err)
		resolved, err := dstStore.Resolve(t.Context(), manifest.Digest.String())
		r.NoError(err)
		r.Equal(manifest.Digest, resolved.Digest)
		_, err = dstStore.Resolve(t.Context(), "latest")
		r.ErrorIs(err, errdef.ErrNotFound, "no tag must be created for a digest-only upload")
	})

	t.Run("tagged access is applied as a tag and pinned to the pushed digest", func(t *testing.T) {
		r := require.New(t)
		b, manifest := newLayoutBlob(t, "layer")

		updated, err := repo.UploadResource(t.Context(), newResource("ghcr.io/acme/dst-tagged:v1"), b)
		r.NoError(err)
		r.Equal("ghcr.io/acme/dst-tagged:v1@"+manifest.Digest.String(), updated.Access.(*v1.OCIImage).ImageReference)

		dstStore, err := store.StoreForReference(t.Context(), "ghcr.io/acme/dst-tagged")
		r.NoError(err)
		resolved, err := dstStore.Resolve(t.Context(), "v1")
		r.NoError(err)
		r.Equal(manifest.Digest, resolved.Digest, "the tag must point at the pushed root")
	})

	t.Run("a tag moved by a later upload leaves the earlier access on its own digest", func(t *testing.T) {
		r := require.New(t)
		const ref = "ghcr.io/acme/dst-moved:v1"

		blobA, manifestA := newLayoutBlob(t, "a")
		first, err := repo.UploadResource(t.Context(), newResource(ref), blobA)
		r.NoError(err)
		blobB, manifestB := newLayoutBlob(t, "b")
		second, err := repo.UploadResource(t.Context(), newResource(ref), blobB)
		r.NoError(err)
		r.NotEqual(manifestA.Digest, manifestB.Digest)

		dstStore, err := store.StoreForReference(t.Context(), ref)
		r.NoError(err)
		resolved, err := dstStore.Resolve(t.Context(), "v1")
		r.NoError(err)
		r.Equal(manifestB.Digest, resolved.Digest, "the tag must follow the later upload")

		r.Equal(ref+"@"+manifestA.Digest.String(), first.Access.(*v1.OCIImage).ImageReference)
		r.Equal(ref+"@"+manifestB.Digest.String(), second.Access.(*v1.OCIImage).ImageReference)
		_, err = repo.DownloadResource(t.Context(), first)
		r.NoError(err, "the earlier resource must still download as its own digest")
	})
}

// TestRepository_AddOwnership_OCIImageLayerSubjectRejected asserts that ownership cannot
// be attached to a layer access: a referrer needs a manifest as subject, and a layer is a
// blob. The constructor only calls AddOwnership for ownershipPolicy Always, which must fail
// when the ownership cannot be recorded instead of silently recording nothing.
func TestRepository_AddOwnership_OCIImageLayerSubjectRejected(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	const (
		component = "ocm.software/test-component"
		version   = "1.0.0"
	)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	testdata := []byte("test layer content")
	dig := digest.FromBytes(testdata)
	layerStore, err := store.StoreForReference(ctx, "test-registry/test-layer")
	r.NoError(err)
	desc := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageLayer, testdata)
	r.NoError(layerStore.Push(ctx, desc, bytes.NewReader(testdata)))

	resource := &descriptor.Resource{
		Relation:    descriptor.ExternalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "chart", Version: version}},
		Type:        "helmChart",
		Access: &v1.OCIImageLayer{
			Type:      runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version),
			Reference: "test-registry/test-layer@" + dig.String(),
			MediaType: ociImageSpecV1.MediaTypeImageLayer,
			Digest:    dig,
			Size:      int64(len(testdata)),
		},
	}

	err = repo.AddOwnership(ctx, component, version, resource, nil)
	r.ErrorContains(err, "cannot be the subject of an ownership referrer")

	// The media type on a layer access is not trusted to decide this: a layer is a
	// blob whatever it claims to be, so it is rejected without consulting the store.
	manifestTyped := resource.DeepCopy()
	manifestTyped.Access.(*v1.OCIImageLayer).MediaType = ociImageSpecV1.MediaTypeImageManifest
	err = repo.AddOwnership(ctx, component, version, manifestTyped, nil)
	r.ErrorContains(err, "cannot be the subject of an ownership referrer")

	// Pushing a referrer always writes the empty config/layer blob first, so its
	// absence proves nothing was pushed against the layer.
	pushed, err := layerStore.Exists(ctx, ociImageSpecV1.DescriptorEmptyJSON)
	r.NoError(err)
	r.False(pushed, "no ownership referrer may be pushed against a layer")
}

// stagingProbeBlob is a blob with neither a known size nor a known digest. When its
// content is fully read it records whether a staged upload file exists in the CTF blobs
// directory, which only happens when the blob is streamed to disk rather than buffered.
type stagingProbeBlob struct {
	content  []byte
	blobsDir string
	sawStage bool
}

func (b *stagingProbeBlob) ReadCloser() (io.ReadCloser, error) {
	return io.NopCloser(&stagingProbeReader{blob: b, r: bytes.NewReader(b.content)}), nil
}

type stagingProbeReader struct {
	blob *stagingProbeBlob
	r    io.Reader
}

func (p *stagingProbeReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if errors.Is(err, io.EOF) {
		entries, _ := os.ReadDir(p.blob.blobsDir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".upload.") {
				p.blob.sawStage = true
			}
		}
	}
	return n, err
}

func TestRepository_AddLocalResource_StreamsUnknownDigestBlobIntoCTF(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	content := []byte("streamed local blob of unknown digest and size")
	want := digest.FromBytes(content)

	dir := t.TempDir()
	fs, err := filesystem.NewFS(dir, os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	blobsDir := filepath.Join(dir, ctf.BlobsDirectoryName)
	probe := &stagingProbeBlob{content: content, blobsDir: blobsDir}
	resource := &descriptor.Resource{
		Relation:    descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "r", Version: "1.0.0"}},
		Type:        "blob",
		Access:      &v2.LocalBlob{MediaType: "application/octet-stream"},
	}

	newRes, err := repo.AddLocalResource(ctx, "ocm.software/test-component", "1.0.0", resource, probe)
	r.NoError(err)
	r.True(probe.sawStage, "the blob must be streamed into a staged file, not buffered in memory")
	r.Equal(want.String(), newRes.Access.(*v2.LocalBlob).LocalReference)

	stored, err := os.ReadFile(filepath.Join(blobsDir, "sha256."+want.Encoded()))
	r.NoError(err)
	r.Equal(content, stored)

	entries, err := os.ReadDir(blobsDir)
	r.NoError(err)
	for _, e := range entries {
		r.False(strings.HasPrefix(e.Name(), ".upload."), "no staged file may remain: %s", e.Name())
	}
}

// TestRepository_NestedManifestLocalResource_CopiedFromSourceStore covers a local resource
// holding a nested OCI manifest that is added to a component version or uploaded as an OCI
// image. Both must copy the graph from the source store instead of packing it into an OCI
// layout tar: the reading repository cannot create the temporary file the tar is built in.
func TestRepository_NestedManifestLocalResource_CopiedFromSourceStore(t *testing.T) {
	const (
		component = "ocm.software/test-component"
		target    = "ocm.software/target-component"
		version   = "1.0.0"
		imageRef  = "test-image:latest"
	)
	layoutBytes, main, referrer := buildLayoutWithOwnershipReferrer(t, "latest", component, version)
	resourceIdentity := runtime.Identity{"name": "backend", "version": version}

	newStore := func(t *testing.T) *ocictf.Store {
		t.Helper()
		fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
		require.NoError(t, err)
		return ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	}
	// source stores the layout as a nested-manifest local resource and opens it through a
	// repository that fails to build any OCI layout tar.
	source := func(t *testing.T) (*ocictf.Store, blob.ReadOnlyBlob, *descriptor.Resource) {
		t.Helper()
		r := require.New(t)
		store := newStore(t)
		setup := Repository(t, ocictf.WithCTF(store))
		added, err := setup.AddLocalResource(t.Context(), component, version, &descriptor.Resource{
			Relation:    descriptor.ExternalRelation,
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "backend", Version: version}},
			Type:        "ociArtifact",
			Access: &v2.LocalBlob{
				LocalReference: digest.FromBytes(layoutBytes).String(),
				MediaType:      layout.MediaTypeOCIImageLayoutTarV1,
			},
		}, inmemory.New(bytes.NewReader(layoutBytes)))
		r.NoError(err)
		r.NoError(setup.AddComponentVersion(t.Context(), &descriptor.Descriptor{
			Meta: descriptor.Meta{Version: "v2"},
			Component: descriptor.Component{
				Provider:      descriptor.Provider{Name: "test-provider"},
				ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: component, Version: version}},
				Resources:     []descriptor.Resource{*added},
			},
		}))

		noLayout := Repository(t, ocictf.WithCTF(store), oci.WithTempDir(filepath.Join(t.TempDir(), "missing")))
		b, res, err := noLayout.GetLocalResource(t.Context(), component, version, resourceIdentity)
		r.NoError(err)
		return store, b, res
	}
	requireGraph := func(t *testing.T, store spec.Store) {
		t.Helper()
		r := require.New(t)
		for _, desc := range []ociImageSpecV1.Descriptor{main, referrer} {
			exists, err := store.Exists(t.Context(), desc)
			r.NoError(err)
			r.True(exists, "%s must be copied to the target", desc.Digest)
		}
	}

	t.Run("the layout tar cannot be built", func(t *testing.T) {
		_, b, _ := source(t)
		_, err := b.ReadCloser()
		require.ErrorContains(t, err, "temp file", "otherwise the cases below prove nothing")
	})

	for _, tc := range []struct {
		name      string
		sameStore bool
	}{
		{name: "add local resource to another CTF"},
		{name: "add local resource within the same CTF", sameStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			src, b, res := source(t)
			dst := src
			if !tc.sameStore {
				dst = newStore(t)
			}
			added, err := Repository(t, ocictf.WithCTF(dst)).AddLocalResource(t.Context(), target, version, res, b)
			r.NoError(err)
			r.Equal(main.Digest.String(), added.Access.(*v2.LocalBlob).LocalReference)

			componentStore, err := dst.StoreForReference(t.Context(), dst.ComponentVersionReference(t.Context(), target, version))
			r.NoError(err)
			requireGraph(t, componentStore)
		})
	}

	t.Run("upload as OCI image", func(t *testing.T) {
		r := require.New(t)
		_, b, res := source(t)
		dst := newStore(t)
		res.Access = &v1.OCIImage{ImageReference: imageRef}
		_, err := Repository(t, ocictf.WithCTF(dst)).UploadResource(t.Context(), res, b)
		r.NoError(err)

		imgStore, err := dst.StoreForReference(t.Context(), imageRef)
		r.NoError(err)
		requireGraph(t, imgStore)
		tagged, err := imgStore.Resolve(t.Context(), "latest")
		r.NoError(err)
		r.Equal(main.Digest, tagged.Digest)
	})
}

// TestRepository_DownloadResource_HelmChartLayerDigest covers an oci:// helm chart read as
// an OCI artifact. OCM v1 records such a chart by the genericBlobDigest/v1 of its chart
// layer, so the read accepts that digest, and fails when the tag moved to another chart.
func TestRepository_DownloadResource_HelmChartLayerDigest(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	const imageRef = "ghcr.io/charts/my-chart:1.0.0"
	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)
	chartData := []byte("chart archive")
	chartLayer := content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", chartData)
	r.NoError(imgStore.Push(ctx, chartLayer, bytes.NewReader(chartData)))
	manifest, err := oras.PackManifest(ctx, imgStore, oras.PackManifestVersion1_1, "application/vnd.cncf.helm.config.v1+json", oras.PackManifestOptions{
		Layers: []ociImageSpecV1.Descriptor{chartLayer},
	})
	r.NoError(err)
	r.NoError(imgStore.Tag(ctx, manifest, "1.0.0"))

	for _, tc := range []struct {
		name      string
		algorithm string
		value     string
		wantError string
	}{
		{name: "chart layer digest", value: chartLayer.Digest.Encoded()},
		{name: "uppercase chart layer digest", value: strings.ToUpper(chartLayer.Digest.Encoded())},
		{name: "SHA-512 chart layer digest", algorithm: "SHA-512", value: digest.SHA512.FromBytes(chartData).Encoded()},
		{name: "manifest digest", value: manifest.Digest.Encoded()},
		{name: "tag moved", value: digest.FromString("another chart").Encoded(), wantError: "digest value mismatch"},
		{name: "tag moved, SHA-512", algorithm: "SHA-512", value: digest.SHA512.FromString("another chart").Encoded(), wantError: "digest value mismatch"},
	} {
		if tc.algorithm == "" {
			tc.algorithm = "SHA-256"
		}
		resource := &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "my-chart", Version: "1.0.0"}},
			Type:        "helmChart",
			Access: &v1.OCIImage{
				Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
				ImageReference: imageRef,
			},
			Digest: &descriptor.Digest{HashAlgorithm: tc.algorithm, NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: tc.value},
		}
		t.Run(tc.name+", download", func(t *testing.T) {
			r := require.New(t)
			_, err := repo.DownloadResource(t.Context(), resource)
			if tc.wantError != "" {
				r.ErrorContains(err, tc.wantError)
				return
			}
			r.NoError(err)
		})
		t.Run(tc.name+", stream", func(t *testing.T) {
			r := require.New(t)
			stream, err := repo.DownloadResourceStream(t.Context(), resource)
			if tc.wantError != "" {
				r.ErrorContains(err, tc.wantError)
				return
			}
			r.NoError(err)
			r.Equal(manifest.Digest, stream.Root().Digest)
		})
	}
}

// TestRepository_DownloadResource_InvalidHelmChartLayerDigest checks that a chart layer
// digest a registry serves in a broken form is an error, not a panic.
func TestRepository_DownloadResource_InvalidHelmChartLayerDigest(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, ocictf.WithCTF(store))

	const imageRef = "ghcr.io/charts/my-chart:1.0.0"
	imgStore, err := store.StoreForReference(ctx, imageRef)
	r.NoError(err)
	raw, err := json.Marshal(ociImageSpecV1.Manifest{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Layers:    []ociImageSpecV1.Descriptor{{MediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip", Digest: "bogus"}},
	})
	r.NoError(err)
	manifest := content.NewDescriptorFromBytes(ociImageSpecV1.MediaTypeImageManifest, raw)
	r.NoError(imgStore.Push(ctx, manifest, bytes.NewReader(raw)))
	r.NoError(imgStore.Tag(ctx, manifest, "1.0.0"))

	_, err = repo.DownloadResource(ctx, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "my-chart", Version: "1.0.0"}},
		Type:        "helmChart",
		Access: &v1.OCIImage{
			Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: imageRef,
		},
		Digest: &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: digest.FromString("chart archive").Encoded()},
	})
	r.ErrorContains(err, "invalid digest \"bogus\"")
}
