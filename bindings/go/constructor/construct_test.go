package constructor

import (
	"bytes"
	"crypto"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	constructorv1 "ocm.software/open-component-model/bindings/go/constructor/spec/v1"
	"ocm.software/open-component-model/bindings/go/dag"
	syncdag "ocm.software/open-component-model/bindings/go/dag/sync"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/algorithms"
	jsonv1 "ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v1"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha2"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha3"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/repository"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
)

//nolint:tparallel // subtests share mock input providers/constructor and must run sequentially (see TestConstruct* mocks)
func TestConstructWithSourceAndResourceAndReferences(t *testing.T) {
	t.Parallel()

	// Mock source input method - returns blob data instead of processed source
	mockSourceInput := &mockSourceInputMethod{
		processedBlob: &mockBlob{
			mediaType: "application/octet-stream",
			data:      []byte("test source data"),
		},
	}

	// Mock resource input method - returns blob data instead of processed resource
	mockResourceInput := &mockInputMethod{
		processedBlob: &mockBlob{
			mediaType: "application/json",
			data:      []byte(`{"test": "resource"}`),
		},
	}

	sourceProvider := &mockSourceInputMethodProvider{
		methods: map[runtime.Type]SourceInputMethod{
			runtime.NewVersionedType("mock", "v1"): mockSourceInput,
		},
	}

	resourceProvider := &mockInputMethodProvider{
		methods: map[runtime.Type]ResourceInputMethod{
			runtime.NewVersionedType("mock", "v1"): mockResourceInput,
		},
	}

	// Example component structure:
	//    A
	//   / \
	//  B   C
	//   \ /
	//    D
	yamlData := `
components:
  - name: ocm.software/test-component
    version: v1.0.0
    provider:
      name: test-provider
    resources:
      - name: test-resource
        version: v1.0.0
        relation: local
        type: json
        input:
          type: mock/v1
    sources:
      - name: test-source
        version: v1.0.0
        type: git
        input:
          type: mock/v1
    componentReferences:
      - name: test-component-ref
        version: v1.0.0
        componentName: ocm.software/test-component-ref-a
      - name: test-component-ref-2
        version: v1.0.0
        componentName: ocm.software/test-component-ref-b
  - name: ocm.software/test-component-ref-a
    version: v1.0.0
    provider:
      name: test-provider
    resources:
      - name: test-resource
        version: v1.0.0
        relation: local
        type: json
        input:
          type: mock/v1
    sources:
      - name: test-source
        version: v1.0.0
        type: git
        input:
          type: mock/v1
    componentReferences:
      - name: test-component-external-ref-a
        version: v1.0.0
        componentName: ocm.software/test-component-external-ref-a
  - name: ocm.software/test-component-ref-b
    version: v1.0.0
    provider:
      name: test-provider
    resources:
      - name: test-resource
        version: v1.0.0
        relation: local
        type: json
        input:
          type: mock/v1
    sources:
      - name: test-source
        version: v1.0.0
        type: git
        input:
          type: mock/v1
    componentReferences:
      - name: test-component-external-ref-a
        version: v1.0.0
        componentName: ocm.software/test-component-external-ref-a
`

	var constructor constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(yamlData), &constructor))
	converted := constructorruntime.ConvertToRuntimeConstructor(&constructor)

	// Create an actual OCI repository for external components
	externalRepo, err := ocirepository.NewFromCTFRepoV1(t.Context(), &ctf.Repository{
		FilePath:   t.TempDir(),
		AccessMode: ctf.AccessModeReadWrite,
	})
	require.NoError(t, err)

	externalDescriptor := &descriptor.Descriptor{
		Meta: descriptor.Meta{
			Version: "v2",
		},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/test-component-external-ref-a",
					Version: "v1.0.0",
				},
			},
			Provider: descriptor.Provider{Name: "external-provider"},
			Resources: []descriptor.Resource{
				{
					ElementMeta: descriptor.ElementMeta{
						ObjectMeta: descriptor.ObjectMeta{
							Name:    "external-local-resource",
							Version: "v1.0.0",
						},
					},
					Type:     "ociImage",
					Relation: descriptor.LocalRelation,
					Access: &v2.LocalBlob{
						MediaType: "application/json",
					},
				},
			},
		},
	}

	// Add local resource to the external repository first (required by OCI repository)
	externalResourceData := &mockBlob{
		mediaType: "application/json",
		data:      []byte(`{"external": "resource data"}`),
	}

	// Add the local resource BEFORE adding the component version
	// The AddLocalResource call updates the resource descriptor with storage information
	updatedResource, err := externalRepo.AddLocalResource(t.Context(),
		externalDescriptor.Component.Name,
		externalDescriptor.Component.Version,
		&externalDescriptor.Component.Resources[0],
		externalResourceData)
	require.NoError(t, err)

	// Update the descriptor with the modified resource (which now has the correct LocalBlob access)
	externalDescriptor.Component.Resources[0] = *updatedResource

	// Now add the component version (this will validate that the local blob exists)
	err = externalRepo.AddComponentVersion(t.Context(), externalDescriptor)
	require.NoError(t, err)

	runAssertions := func(t *testing.T, descMap map[string]*descriptor.Descriptor) {
		t.Helper()

		// ocm.software/test-component
		desc := descMap["ocm.software/test-component"]
		require.NotNil(t, desc)
		assert.Equal(t, "test-provider", desc.Component.Provider.Name)
		assert.Len(t, desc.Component.Resources, 1)
		assert.Len(t, desc.Component.Sources, 1)
		// Check that resources have proper access (LocalBlob when using blob data from input methods)
		assert.NotNil(t, desc.Component.Resources[0].Access, "resource should have access")
		assert.NotNil(t, desc.Component.Sources[0].Access, "source should have access")

		// ocm.software/test-component-ref-a
		descA := descMap["ocm.software/test-component-ref-a"]
		require.NotNil(t, descA)
		assert.Equal(t, "test-provider", descA.Component.Provider.Name)
		assert.Len(t, descA.Component.Resources, 1)
		assert.Len(t, descA.Component.Sources, 1)
		assert.NotNil(t, descA.Component.Resources[0].Access, "resource should have access")
		assert.NotNil(t, descA.Component.Sources[0].Access, "source should have access")

		// ocm.software/test-component-ref-b
		descB := descMap["ocm.software/test-component-ref-b"]
		require.NotNil(t, descB)
		assert.Equal(t, "test-provider", descB.Component.Provider.Name)
		assert.Len(t, descB.Component.Resources, 1)
		assert.Len(t, descB.Component.Sources, 1)
		assert.NotNil(t, descB.Component.Resources[0].Access, "resource should have access")
		assert.NotNil(t, descB.Component.Sources[0].Access, "source should have access")
	}

	t.Run("with external references", func(t *testing.T) {
		// Use mock repository to focus on testing the copying logic
		mockRepo := newMockTargetRepository()

		opts := Options{
			SourceInputMethodProvider:           sourceProvider,
			ResourceInputMethodProvider:         resourceProvider,
			TargetRepositoryProvider:            &mockTargetRepositoryProvider{repo: mockRepo},
			ExternalComponentRepositoryProvider: RepositoryAsExternalComponentVersionRepositoryProvider(externalRepo),
			ExternalComponentVersionCopyPolicy:  ExternalComponentVersionCopyPolicyCopyOrFail,
		}
		constructorInstance := NewDefaultConstructor(converted, opts)
		graph := constructorInstance.GetGraph()

		err = constructorInstance.Construct(t.Context())
		require.NoError(t, err)
		descs := collectDescriptors(t, graph)
		require.Len(t, descs, 4)

		descMap := make(map[string]*descriptor.Descriptor)
		for _, d := range descs {
			descMap[d.Component.Name] = d
		}
		runAssertions(t, descMap)

		// Verify external component was uploaded to target mock repository
		uploaded, err := mockRepo.GetComponentVersion(t.Context(), externalDescriptor.Component.Name, externalDescriptor.Component.Version)
		require.NoError(t, err, "external reference should have been uploaded")
		require.NotNil(t, uploaded)
		assert.Equal(t, externalDescriptor.Component.Name, uploaded.Component.Name)
		assert.Equal(t, externalDescriptor.Component.Version, uploaded.Component.Version)
		assert.Equal(t, "external-provider", uploaded.Component.Provider.Name)

		// Verify external component's local resources were copied
		require.Len(t, uploaded.Component.Resources, 1, "external component's resources should be copied")
		externalResource := uploaded.Component.Resources[0]
		assert.Equal(t, "external-local-resource", externalResource.Name)
		assert.Equal(t, "v1.0.0", externalResource.Version)
		assert.Equal(t, descriptor.LocalRelation, externalResource.Relation)

		// Verify that the local resource was added to the mock repository
		hasExternalResource := false
		for _, res := range mockRepo.addedLocalResources {
			if res.Name == "external-local-resource" {
				hasExternalResource = true

				// Verify the actual data was copied correctly
				copiedData, exists := mockRepo.addedLocalResourceData[res.ToIdentity().String()]
				assert.True(t, exists, "resource data should be stored")
				if exists && copiedData != nil {
					// Read the actual data from the blob
					reader, err := copiedData.ReadCloser()
					require.NoError(t, err, "should be able to get reader for copied blob")
					if reader != nil {
						actualBytes, err := io.ReadAll(reader)
						require.NoError(t, err, "should be able to read copied blob data")
						_ = reader.Close() // Close after reading

						expectedData := `{"external": "resource data"}`
						assert.Equal(t, expectedData, string(actualBytes), "copied resource data should match original")
					}

					// Verify media type is preserved
					if mediaTypeAware, ok := copiedData.(blob.MediaTypeAware); ok {
						mediaType, _ := mediaTypeAware.MediaType()
						assert.Equal(t, "application/json", mediaType, "media type should be preserved")
					}
				}
				break
			}
		}
		assert.True(t, hasExternalResource, "external component's local resource should be added to repository")
	})

	t.Run("external local blobs are read while their context lasts", func(t *testing.T) {
		// Repositories may bind a blob's reads to the context it was fetched with, and
		// discovery's context ends before processing uploads the blobs.
		target := &readingTargetRepository{mockTargetRepository: newMockTargetRepository()}
		opts := Options{
			SourceInputMethodProvider:           sourceProvider,
			ResourceInputMethodProvider:         resourceProvider,
			TargetRepositoryProvider:            &mockTargetRepositoryProvider{repo: target},
			ExternalComponentRepositoryProvider: RepositoryAsExternalComponentVersionRepositoryProvider(contextBoundRepository{externalRepo}),
			ExternalComponentVersionCopyPolicy:  ExternalComponentVersionCopyPolicyCopyOrFail,
		}
		require.NoError(t, NewDefaultConstructor(converted, opts).Construct(t.Context()))
		require.JSONEq(t, `{"external": "resource data"}`, string(target.read["external-local-resource"]))
	})

	t.Run("skip external references", func(t *testing.T) {
		mockRepo := newMockTargetRepository()
		opts := Options{
			SourceInputMethodProvider:           sourceProvider,
			ResourceInputMethodProvider:         resourceProvider,
			TargetRepositoryProvider:            &mockTargetRepositoryProvider{repo: mockRepo},
			ExternalComponentRepositoryProvider: RepositoryAsExternalComponentVersionRepositoryProvider(externalRepo),
			ExternalComponentVersionCopyPolicy:  ExternalComponentVersionCopyPolicySkip,
		}

		constructorInstance := NewDefaultConstructor(converted, opts)
		graph := constructorInstance.GetGraph()

		err := constructorInstance.Construct(t.Context())
		require.NoError(t, err)
		descs := collectDescriptors(t, graph)
		require.Len(t, descs, 4)

		descMap := make(map[string]*descriptor.Descriptor)
		for _, d := range descs {
			descMap[d.Component.Name] = d
		}
		runAssertions(t, descMap)

		_, err = mockRepo.GetComponentVersion(t.Context(), externalDescriptor.Component.Name, externalDescriptor.Component.Version)
		assert.Error(t, err, "external component should not be uploaded when SkipExternalReferences is true")
	})
}

func TestComponentVersionConflictPolicies(t *testing.T) {
	tests := []struct {
		name           string
		policy         ComponentVersionConflictPolicy
		existing       bool
		expectError    bool
		expectReplaced bool
		components     []*constructorruntime.Component
	}{
		{
			name:           "AbortAndFail with existing component",
			policy:         ComponentVersionConflictAbortAndFail,
			existing:       true,
			expectError:    true,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "AbortAndFail with no existing component",
			policy:         ComponentVersionConflictAbortAndFail,
			existing:       false,
			expectError:    false,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Skip with existing component",
			policy:         ComponentVersionConflictSkip,
			existing:       true,
			expectError:    false,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Skip with no existing component",
			policy:         ComponentVersionConflictSkip,
			existing:       false,
			expectError:    false,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Replace with existing component",
			policy:         ComponentVersionConflictReplace,
			existing:       true,
			expectError:    false,
			expectReplaced: true,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Replace with no existing component",
			policy:         ComponentVersionConflictReplace,
			existing:       false,
			expectError:    false,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Multiple components with different versions",
			policy:         ComponentVersionConflictReplace,
			existing:       true,
			expectError:    false,
			expectReplaced: true,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component-1",
							Version: "1.0.0",
						},
					},
				},
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component-2",
							Version: "2.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Same component different versions",
			policy:         ComponentVersionConflictReplace,
			existing:       true,
			expectError:    false,
			expectReplaced: true,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "1.0.0",
						},
					},
				},
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "2.0.0",
						},
					},
				},
			},
		},
		{
			name:           "Empty component list",
			policy:         ComponentVersionConflictReplace,
			existing:       false,
			expectError:    false,
			expectReplaced: false,
			components:     []*constructorruntime.Component{},
		},
		{
			name:           "Invalid component version",
			policy:         ComponentVersionConflictReplace,
			existing:       false,
			expectError:    true,
			expectReplaced: false,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component",
							Version: "", // Empty version is rejected by version validation
						},
					},
				},
			},
		},
		{
			name:           "Multiple components with mixed policies",
			policy:         ComponentVersionConflictReplace,
			existing:       true,
			expectError:    false,
			expectReplaced: true,
			components: []*constructorruntime.Component{
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component-1",
							Version: "1.0.0",
						},
					},
				},
				{
					ComponentMeta: constructorruntime.ComponentMeta{
						ObjectMeta: constructorruntime.ObjectMeta{
							Name:    "test-component-2",
							Version: "1.0.0",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockTargetRepository()
			opts := Options{
				ComponentVersionConflictPolicy: tt.policy,
				TargetRepositoryProvider:       &mockTargetRepositoryProvider{repo: repo},
			}

			if tt.existing {
				for _, component := range tt.components {
					existingDesc := &descriptor.Descriptor{
						Component: descriptor.Component{
							ComponentMeta: descriptor.ComponentMeta{
								ObjectMeta: descriptor.ObjectMeta{
									Name:    component.Name,
									Version: component.Version,
								},
							},
						},
					}
					err := repo.AddComponentVersion(t.Context(), existingDesc)
					require.NoError(t, err)
				}
			}

			compConstructor := &constructorruntime.ComponentConstructor{
				Components: make([]constructorruntime.Component, len(tt.components)),
			}
			for i, comp := range tt.components {
				compConstructor.Components[i] = *comp
			}

			constructorInstance := NewDefaultConstructor(compConstructor, opts)
			graph := constructorInstance.GetGraph()

			err := constructorInstance.Construct(t.Context())
			if tt.expectError {
				require.Error(t, err)
			} else {
				descs := collectDescriptors(t, graph)
				require.NoError(t, err)
				if len(tt.components) > 0 {
					assert.Len(t, descs, len(tt.components))

					// sort by name and version
					slices.SortFunc(descs, func(a, b *descriptor.Descriptor) int {
						if a.Component.Name == b.Component.Name {
							return bytes.Compare([]byte(a.Component.Version), []byte(b.Component.Version))
						}
						return bytes.Compare([]byte(a.Component.Name), []byte(b.Component.Name))
					})

					for i, component := range tt.components {
						assert.Equal(t, component.Name, descs[i].Component.Name)
						assert.Equal(t, component.Version, descs[i].Component.Version)
					}
				} else {
					assert.Empty(t, descs)
				}
			}

			if tt.expectReplaced || tt.existing && tt.policy == ComponentVersionConflictSkip {
				for _, component := range tt.components {
					desc, err := repo.GetComponentVersion(t.Context(), component.Name, component.Version)
					require.NoError(t, err)
					assert.NotNil(t, desc)
				}
			}
		})
	}
}

// TestConstructWithSharedReferenceNameAcrossComponents is a regression test for
// https://github.com/open-component-model/open-component-model/issues/2838.
// Two components use the SAME local reference name ("leaf") to point at DIFFERENT
// referenced components. The component digest cache must be keyed by the referenced
// component identity, not by the local reference name, otherwise the second parent
// gets the first parent's referenced digest. That, of course, fails later
// by a recursive transfer with a digest mismatch.
func TestConstructWithSharedReferenceNameAcrossComponents(t *testing.T) {
	t.Parallel()

	yamlData := `
components:
  - name: ocm.software/repro/leaf-a
    version: 1.0.0
    provider:
      name: ocm.software
  - name: ocm.software/repro/leaf-b
    version: 1.0.0
    provider:
      name: ocm.software
  - name: ocm.software/repro/parent-a
    version: 1.0.0
    provider:
      name: ocm.software
    componentReferences:
      - name: leaf
        version: 1.0.0
        componentName: ocm.software/repro/leaf-a
  - name: ocm.software/repro/parent-b
    version: 1.0.0
    provider:
      name: ocm.software
    componentReferences:
      - name: leaf
        version: 1.0.0
        componentName: ocm.software/repro/leaf-b
`

	var constructor constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(yamlData), &constructor))
	converted := constructorruntime.ConvertToRuntimeConstructor(&constructor)

	mockRepo := newMockTargetRepository()
	opts := Options{
		TargetRepositoryProvider: &mockTargetRepositoryProvider{repo: mockRepo},
	}
	constructorInstance := NewDefaultConstructor(converted, opts)
	graph := constructorInstance.GetGraph()

	require.NoError(t, constructorInstance.Construct(t.Context()))

	descMap := make(map[string]*descriptor.Descriptor)
	for _, d := range collectDescriptors(t, graph) {
		descMap[d.Component.Name] = d
	}

	refDigest := func(componentName, referencedComponentName string) descriptor.Digest {
		t.Helper()
		desc := descMap[componentName]
		require.NotNil(t, desc, "component %q not constructed", componentName)
		for _, ref := range desc.Component.References {
			if ref.Component == referencedComponentName {
				return ref.Digest
			}
		}
		t.Fatalf("component %q has no reference to %q", componentName, referencedComponentName)
		return descriptor.Digest{}
	}

	expectedDigest := func(referencedComponentName string) descriptor.Digest {
		t.Helper()
		referenced := descMap[referencedComponentName]
		require.NotNil(t, referenced)
		digest, err := calculateDigest(referenced)
		require.NoError(t, err)
		return *digest
	}

	digestA := refDigest("ocm.software/repro/parent-a", "ocm.software/repro/leaf-a")
	digestB := refDigest("ocm.software/repro/parent-b", "ocm.software/repro/leaf-b")

	assert.Equal(t, expectedDigest("ocm.software/repro/leaf-a"), digestA,
		"parent-a must stamp leaf-a's digest into its reference")
	assert.Equal(t, expectedDigest("ocm.software/repro/leaf-b"), digestB,
		"parent-b must stamp leaf-b's digest into its reference")
	assert.NotEqual(t, digestA.Value, digestB.Value,
		"references to different components must not share a digest despite the same local reference name")

	// Child reference digests must use the current default normalisation
	// (v4alpha3) so a parent signed with the default covers the child's versioned
	// signing labels; v4alpha1 (the previous hardcoded value) dropped
	// label.version.
	assert.Equal(t, v4alpha3.Algorithm, digestA.NormalisationAlgorithm,
		"child reference digest must use the current default normalisation (v4alpha3)")
}

func TestConstructWithSourceBlobToCTF(t *testing.T) {
	t.Parallel()

	sourceData := inmemory.New(
		bytes.NewReader([]byte("test source data")),
		inmemory.WithMediaType("application/octet-stream"),
	)

	mockSourceInput := &mockSourceInputMethod{
		processedBlob: sourceData,
	}

	sourceProvider := &mockSourceInputMethodProvider{
		methods: map[runtime.Type]SourceInputMethod{
			runtime.NewVersionedType("mock", "v1"): mockSourceInput,
		},
	}

	yamlData := `
components:
  - name: ocm.software/test-ctf-source
    version: v1.0.0
    provider:
      name: test-provider
    resources: []
    sources:
      - name: test-source
        version: v1.0.0
        type: git
        input:
          type: mock/v1
`

	var comp constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(yamlData), &comp))
	converted := constructorruntime.ConvertToRuntimeConstructor(&comp)

	// Create a real CTF repository as the target
	ctfRepo, err := ocirepository.NewFromCTFRepoV1(t.Context(), &ctf.Repository{
		FilePath:   t.TempDir(),
		AccessMode: ctf.AccessModeReadWrite,
	})
	require.NoError(t, err)

	opts := Options{
		SourceInputMethodProvider: sourceProvider,
		TargetRepositoryProvider:  &mockTargetRepositoryProvider{repo: ctfRepo},
	}

	constructorInstance := NewDefaultConstructor(converted, opts)
	graph := constructorInstance.GetGraph()

	err = constructorInstance.Construct(t.Context())
	require.NoError(t, err)

	descs := collectDescriptors(t, graph)
	require.Len(t, descs, 1)

	desc := descs[0]
	assert.Equal(t, "ocm.software/test-ctf-source", desc.Component.Name)
	assert.Equal(t, "v1.0.0", desc.Component.Version)
	assert.Len(t, desc.Component.Sources, 1)

	source := desc.Component.Sources[0]
	assert.Equal(t, "test-source", source.Name)
	assert.Equal(t, "git", source.Type)
	assert.NotNil(t, source.Access)

	// Verify the component version was persisted in the CTF
	retrieved, err := ctfRepo.GetComponentVersion(t.Context(), "ocm.software/test-ctf-source", "v1.0.0")
	require.NoError(t, err)
	assert.Equal(t, "ocm.software/test-ctf-source", retrieved.Component.Name)
	assert.Len(t, retrieved.Component.Sources, 1)
	assert.NotNil(t, retrieved.Component.Sources[0].Access)
}

func TestConstructComponent_DuplicateResourceIdentity(t *testing.T) {
	t.Parallel()

	repo := newMockTargetRepository()
	opts := Options{
		ComponentVersionConflictPolicy: ComponentVersionConflictReplace,
		TargetRepositoryProvider:       &mockTargetRepositoryProvider{repo: repo},
	}

	access := &mockAccess{Type: "mock/v1", Reference: "example.com/test:latest"}
	comp := &constructorruntime.Component{
		ComponentMeta: constructorruntime.ComponentMeta{
			ObjectMeta: constructorruntime.ObjectMeta{
				Name:    "test-component",
				Version: "1.0.0",
			},
		},
		Resources: []constructorruntime.Resource{
			{
				ElementMeta: constructorruntime.ElementMeta{
					ObjectMeta: constructorruntime.ObjectMeta{
						Name:    "payload",
						Version: "1.0.0",
					},
				},
				Type:          "ociImage",
				Relation:      constructorruntime.ExternalRelation,
				AccessOrInput: constructorruntime.AccessOrInput{Access: access},
			},
			{
				ElementMeta: constructorruntime.ElementMeta{
					ObjectMeta: constructorruntime.ObjectMeta{
						Name:    "payload",
						Version: "1.0.0",
					},
				},
				Type:          "ociImage",
				Relation:      constructorruntime.ExternalRelation,
				AccessOrInput: constructorruntime.AccessOrInput{Access: access},
			},
		},
	}

	compConstructor := &constructorruntime.ComponentConstructor{
		Components: []constructorruntime.Component{*comp},
	}

	constructorInstance := NewDefaultConstructor(compConstructor, opts)
	err := constructorInstance.Construct(t.Context())
	require.Error(t, err)
	assert.ErrorContains(t, err, "duplicate resource identities found")
}

func collectDescriptors(t *testing.T, graph *syncdag.SyncedDirectedAcyclicGraph[string]) []*descriptor.Descriptor {
	t.Helper()
	var descs []*descriptor.Descriptor
	_ = graph.WithReadLock(func(d *dag.DirectedAcyclicGraph[string]) error {
		for id, vert := range d.Vertices {
			val, ok := vert.Attributes[AttributeDescriptor]
			if !ok {
				t.Fatalf("no attributes found for vertex %s", id)
			}
			desc, ok := val.(*descriptor.Descriptor)
			if !ok {
				t.Fatalf("attribute value for vertex %s is not of type *descriptor.Descriptor", id)
			}
			descs = append(descs, desc)
		}
		return nil
	})
	return descs
}

// TestConstruct_InvalidComponentVersionFailsBeforeUpload verifies that an
// invalid component version is rejected before processDescriptor uploads any
// resource content, so a bad version never leaves orphaned blobs in the target.
func TestConstruct_InvalidComponentVersionFailsBeforeUpload(t *testing.T) {
	t.Parallel()

	resourceProvider := &mockInputMethodProvider{
		methods: map[runtime.Type]ResourceInputMethod{
			runtime.NewVersionedType("mock", "v1"): &mockInputMethod{
				processedBlob: &mockBlob{mediaType: "application/json", data: []byte(`{"test":"resource"}`)},
			},
		},
	}

	yamlData := `
components:
  - name: ocm.software/invalid-version
    version: not a valid version
    provider:
      name: test-provider
    resources:
      - name: test-resource
        version: v1.0.0
        relation: local
        type: json
        input:
          type: mock/v1
`

	var comp constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(yamlData), &comp))
	converted := constructorruntime.ConvertToRuntimeConstructor(&comp)

	repo := newMockTargetRepository()
	opts := Options{
		ResourceInputMethodProvider: resourceProvider,
		TargetRepositoryProvider:    &mockTargetRepositoryProvider{repo: repo},
	}

	err := NewDefaultConstructor(converted, opts).Construct(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, `invalid version "not a valid version"`)

	// The invalid version must be caught before any content is uploaded.
	assert.Empty(t, repo.addedLocalResources, "no resource blob should be uploaded when the component version is invalid")
	assert.Empty(t, repo.addedVersions, "no component version should be added when the version is invalid")
}

// TestConstruct_InvalidResourceVersionRejected verifies that an invalid element
// version (defaulted or explicit) is still rejected after processing.
func TestConstruct_InvalidResourceVersionRejected(t *testing.T) {
	t.Parallel()

	resourceProvider := &mockInputMethodProvider{
		methods: map[runtime.Type]ResourceInputMethod{
			runtime.NewVersionedType("mock", "v1"): &mockInputMethod{
				processedBlob: &mockBlob{mediaType: "application/json", data: []byte(`{"test":"resource"}`)},
			},
		},
	}

	yamlData := `
components:
  - name: ocm.software/valid-component
    version: v1.0.0
    provider:
      name: test-provider
    resources:
      - name: test-resource
        version: not a valid version
        relation: local
        type: json
        input:
          type: mock/v1
`

	var comp constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(yamlData), &comp))
	converted := constructorruntime.ConvertToRuntimeConstructor(&comp)

	repo := newMockTargetRepository()
	opts := Options{
		ResourceInputMethodProvider: resourceProvider,
		TargetRepositoryProvider:    &mockTargetRepositoryProvider{repo: repo},
	}

	err := NewDefaultConstructor(converted, opts).Construct(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, `resource "test-resource" has an invalid version "not a valid version"`)

	// The component version is added only after successful validation.
	assert.Empty(t, repo.addedVersions, "no component version should be added when a resource version is invalid")
}

// TestProcessReference_DigestAlgorithmSelection pins the reference-digest
// normalisation policy for `ocm add cv`: a reference without a digest is minted
// with the current default (v4alpha3) so a parent signed with the default covers
// the child's versioned signing labels, while a reference that already carries a
// digest keeps its own recorded algorithm (we recompute under it only to verify,
// never rewrite an existing child's digest to the default).
func TestProcessReference_DigestAlgorithmSelection(t *testing.T) {
	r := require.New(t)
	c := &DefaultConstructor{componentDigestCache: make(map[string]*descriptor.Digest)}

	child := &descriptor.Descriptor{
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "ocm.software/child",
					Version: "1.0.0",
					// A versioned signing label makes v4alpha1 (drops version) and
					// v4alpha3 (keeps version) produce different bytes, so the test
					// proves the pinned algorithm is honoured rather than coinciding.
					Labels: []descriptor.Label{{Name: "sig", Value: []byte(`"v"`), Signing: true, Version: "v1"}},
				},
			},
			Provider: descriptor.Provider{Name: "ocm.software"},
		},
	}
	mkRef := func(dig *constructorruntime.Digest) *constructorruntime.Reference {
		return &constructorruntime.Reference{
			ElementMeta: constructorruntime.ElementMeta{
				ObjectMeta: constructorruntime.ObjectMeta{Name: "child", Version: "1.0.0"},
			},
			Component: "ocm.software/child",
			Digest:    dig,
		}
	}

	// No supplied digest -> minted with the default (v4alpha3).
	got, err := c.processReference(t.Context(), mkRef(nil), child)
	r.NoError(err)
	r.Equal(v4alpha3.Algorithm, got.Digest.NormalisationAlgorithm)

	// A pinned digest is verified under its own recorded algorithms and kept,
	// never rewritten to the default. Only its spelling is canonicalised
	// (lowercase hex, SHA-256/SHA-512), so every verifier accepts it.
	mustDigest := func(norm, hash string) *constructorruntime.Digest {
		d, err := algorithms.Digest(child, norm, hash)
		r.NoError(err)
		return &constructorruntime.Digest{HashAlgorithm: d.HashAlgorithm, NormalisationAlgorithm: d.NormalisationAlgorithm, Value: d.Value}
	}
	a1 := mustDigest(v4alpha1.Algorithm, crypto.SHA256.String())
	r.NotEqual(got.Digest.Value, a1.Value, "v4alpha1 and v4alpha3 must differ for this child or the test proves nothing")
	a2 := mustDigest(v4alpha2.Algorithm, crypto.SHA256.String())
	legacyV3 := &constructorruntime.Digest{HashAlgorithm: a2.HashAlgorithm, NormalisationAlgorithm: algorithms.LegacyV3, Value: a2.Value}
	sha512 := mustDigest(v4alpha3.Algorithm, crypto.SHA512.String())

	for name, tt := range map[string]struct{ pinned, want *constructorruntime.Digest }{
		"v4alpha1":        {pinned: a1, want: a1},
		"v4alpha2":        {pinned: a2, want: a2},
		"legacy v3 alias": {pinned: legacyV3, want: legacyV3},
		"sha512":          {pinned: sha512, want: sha512},
		"legacy hash name": {
			pinned: &constructorruntime.Digest{HashAlgorithm: "sha256", NormalisationAlgorithm: a1.NormalisationAlgorithm, Value: a1.Value},
			want:   a1,
		},
		"uppercase hex": {
			pinned: &constructorruntime.Digest{HashAlgorithm: a1.HashAlgorithm, NormalisationAlgorithm: a1.NormalisationAlgorithm, Value: strings.ToUpper(a1.Value)},
			want:   a1,
		},
	} {
		gotPinned, err := c.processReference(t.Context(), mkRef(tt.pinned), child)
		r.NoError(err, name)
		r.Equal(descriptor.Digest{HashAlgorithm: tt.want.HashAlgorithm, NormalisationAlgorithm: tt.want.NormalisationAlgorithm, Value: tt.want.Value}, gotPinned.Digest,
			"%s: pinned digest must be kept, canonically spelled", name)
	}

	// The verify-only jsonNormalisation/v1 must not be recorded in a new
	// descriptor, even when it matches.
	_, err = c.processReference(t.Context(), mkRef(mustDigest(jsonv1.Algorithm, crypto.SHA256.String())), child)
	r.ErrorIs(err, ErrVerifyOnlyReferenceDigest)

	// An unsupported hash name fails instead of being recorded.
	_, err = c.processReference(t.Context(), mkRef(&constructorruntime.Digest{
		HashAlgorithm: "MD5", NormalisationAlgorithm: a1.NormalisationAlgorithm, Value: a1.Value,
	}), child)
	r.ErrorIs(err, algorithms.ErrUnsupportedHash)

	// A pinned digest whose value does not match the referenced component fails.
	_, err = c.processReference(t.Context(), mkRef(&constructorruntime.Digest{
		HashAlgorithm:          a1.HashAlgorithm,
		NormalisationAlgorithm: a1.NormalisationAlgorithm,
		Value:                  a2.Value,
	}), child)
	r.ErrorIs(err, ErrDigestMismatch)
}

// A constructed tree whose reference digests are not all the default must warn
// for each such reference, so users rebuild with a current CLI; a default-only
// tree must not.
func TestConstructWarnsAboutNonDefaultReferenceDigests(t *testing.T) {
	r := require.New(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	construct := func(t *testing.T, pin string) []*descriptor.Descriptor {
		t.Helper()
		yamlData := `
components:
  - name: ocm.software/leaf
    version: 1.0.0
    provider:
      name: ocm.software
  - name: ocm.software/parent
    version: 1.0.0
    provider:
      name: ocm.software
    componentReferences:
      - name: leaf
        version: 1.0.0
        componentName: ocm.software/leaf
` + pin
		var spec constructorv1.ComponentConstructor
		require.NoError(t, yaml.Unmarshal([]byte(yamlData), &spec))
		c := NewDefaultConstructor(constructorruntime.ConvertToRuntimeConstructor(&spec), Options{
			TargetRepositoryProvider: &mockTargetRepositoryProvider{repo: newMockTargetRepository()},
		})
		require.NoError(t, c.Construct(t.Context()))
		return collectDescriptors(t, c.GetGraph())
	}
	const warning = "component reference digest was computed with an older normalisation algorithm"

	var leaf *descriptor.Descriptor
	for _, d := range construct(t, "") {
		if d.Component.Name == "ocm.software/leaf" {
			leaf = d
		}
	}
	r.NotNil(leaf)
	r.NotContains(logs.String(), warning, "a tree with only default reference digests must not warn")

	a1, err := algorithms.Digest(leaf, v4alpha1.Algorithm, crypto.SHA256.String())
	r.NoError(err)
	construct(t, `        digest:
          hashAlgorithm: `+a1.HashAlgorithm+`
          normalisationAlgorithm: `+a1.NormalisationAlgorithm+`
          value: `+a1.Value+`
`)
	r.Equal(1, strings.Count(logs.String(), warning), "a pinned v4alpha1 reference must warn once")
	r.Contains(logs.String(), "normalisationAlgorithm="+v4alpha1.Algorithm)
}

// References of an external component version belong to its publisher: the
// user cannot change them and they do not affect the parent being built, so
// they must not warn (they are logged at debug level).
func TestDiscoverDoesNotWarnAboutExternalReferenceDigests(t *testing.T) {
	r := require.New(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	external := &descriptor.Descriptor{Component: descriptor.Component{
		ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/external", Version: "1.0.0"}},
		References: []descriptor.Reference{{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "old", Version: "1.0.0"}},
			Component:   "ocm.software/old",
			Digest:      descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: v4alpha1.Algorithm, Value: "aa"},
		}},
	}}
	_, err := (&resolverAndDiscoverer{}).Discover(t.Context(), &ConstructorOrExternalComponent{
		ExternalComponent: &DescriptorWithLocalBlobs{Descriptor: external},
	})
	r.NoError(err)
	r.Contains(logs.String(), "component reference digest was computed with an older normalisation algorithm")
	r.NotContains(logs.String(), "level=WARN")
	r.Contains(logs.String(), "level=DEBUG")
}

// TestConstruct_CreationTime mirrors the cc-utils behaviour: an absent
// creationTime is stamped with the construction time as %Y-%m-%dT%H:%M:%SZ
// (UTC, second precision), a valid RFC 3339 one is kept as is, and an
// unparseable one is rejected since signing could not normalise it later.
func TestConstruct_CreationTime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		creationTime string
		wantErr      bool
	}{
		{name: "UTC", creationTime: "2020-01-02T03:04:05Z"},
		// Kept as-is on construction; signing normalisation later relabels the
		// wall-clock time as Z (03:04:05Z)
		{name: "offset", creationTime: "2020-01-02T03:04:05+02:00"},
		{name: "microseconds", creationTime: "2020-01-02T03:04:05.678901Z"},
		{name: "invalid", creationTime: "some-time", wantErr: true},
		// time.Parse(time.RFC3339) rejects malformed syntax and out-of-range fields
		{name: "month out of range", creationTime: "2020-13-02T03:04:05Z", wantErr: true},
		{name: "missing zone", creationTime: "2020-01-02T03:04:05", wantErr: true},
		{name: "space separator", creationTime: "2020-01-02 03:04:05Z", wantErr: true},
		{name: "date only", creationTime: "2020-01-02", wantErr: true},
	}

	construct := func(t *testing.T, creationTime string) (*mockTargetRepository, error) {
		t.Helper()
		converted := constructorruntime.ConvertToRuntimeConstructor(&constructorv1.ComponentConstructor{
			Components: []constructorv1.Component{{
				ComponentMeta: constructorv1.ComponentMeta{
					ObjectMeta:   constructorv1.ObjectMeta{Name: "ocm.software/creation-time", Version: "v1.0.0"},
					CreationTime: creationTime,
				},
				Provider: constructorv1.Provider{Name: "test-provider"},
			}},
		})
		repo := newMockTargetRepository()
		opts := Options{TargetRepositoryProvider: &mockTargetRepositoryProvider{repo: repo}}
		return repo, NewDefaultConstructor(converted, opts).Construct(t.Context())
	}

	t.Run("defaults to construction time", func(t *testing.T) {
		t.Parallel()

		before := time.Now().UTC().Truncate(time.Second)
		repo, err := construct(t, "")
		require.NoError(t, err)
		after := time.Now().UTC()

		require.Len(t, repo.addedVersions, 1)
		got := repo.addedVersions[0].Component.CreationTime
		ts, err := time.Parse("2006-01-02T15:04:05Z", got)
		require.NoError(t, err, "creationTime must match %Y-%m-%dT%H:%M:%SZ")
		assert.False(t, ts.Before(before) || ts.After(after), "creationTime %s not within [%s, %s]", got, before, after)
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo, err := construct(t, tt.creationTime)
			if tt.wantErr {
				require.ErrorContains(t, err, "creationTime")
				assert.Empty(t, repo.addedVersions)
				return
			}
			require.NoError(t, err)
			require.Len(t, repo.addedVersions, 1)
			assert.Equal(t, tt.creationTime, repo.addedVersions[0].Component.CreationTime)
		})
	}
}
