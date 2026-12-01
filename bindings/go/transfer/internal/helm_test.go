package internal

import (
	"bytes"
	"crypto"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	v4alpha1 "ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmv1alpha1 "ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	ociv1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
)

const genericBlobDigestV1 = "genericBlobDigest/v1"

// TestProcessHelm_FailsUpFront checks that a chart whose recorded digest the copy to OCI
// cannot keep fails before any transformation is planned when a signature or a parent's
// reference digest covers it, and is converted with a new digest otherwise, both for a
// local blob target and for the OCI uploader.
func TestProcessHelm_FailsUpFront(t *testing.T) {
	genericDigest := &descriptorv2.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: genericBlobDigestV1,
		Value:                  "0000000000000000000000000000000000000000000000000000000000000000",
	}
	ociDigest := &descriptorv2.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "ociArtifactDigest/v1",
		Value:                  "1111111111111111111111111111111111111111111111111111111111111111",
	}
	unknownDigest := &descriptorv2.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "unknownDigest/v1",
		Value:                  "2222222222222222222222222222222222222222222222222222222222222222",
	}
	signature := []descriptor.Signature{{Name: "sig"}}
	created := []descriptorv2.Label{{Name: helmv1.LabelOCICreated, Value: []byte(`"2026-11-30T22:15:04Z"`)}}

	tests := []struct {
		name         string
		repository   string
		digest       *descriptorv2.Digest
		labels       []descriptorv2.Label
		signatures   []descriptor.Signature
		referenced   bool
		wantErrParts []string
		// wantLen is the number of planned transformations; 0 means 3 (get, convert, add).
		wantLen int
		// wantWarning says that the copy goes on and warns that the digest is replaced.
		wantWarning bool
	}{
		{
			name:       "generic blob digest and a signature",
			repository: "https://charts.example.com",
			digest:     genericDigest,
			signatures: signature,
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", genericBlobDigestV1, "--copy-resources",
			},
		},
		{
			name:       "generic blob digest and a parent reference digest",
			repository: "https://charts.example.com",
			digest:     genericDigest,
			referenced: true,
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", genericBlobDigestV1, "--copy-resources",
			},
		},
		{
			name:        "generic blob digest, unsigned and unreferenced",
			repository:  "https://charts.example.com",
			digest:      genericDigest,
			wantWarning: true,
		},
		{
			name:       "unknown digest algorithm and a signature",
			repository: "https://charts.example.com",
			digest:     unknownDigest,
			signatures: signature,
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", "unknownDigest/v1", "--copy-resources",
			},
		},
		{
			name:        "unknown digest algorithm, unsigned and unreferenced",
			repository:  "https://charts.example.com",
			digest:      unknownDigest,
			wantWarning: true,
		},
		{
			name:         "no digest and a signature",
			repository:   "https://charts.example.com",
			signatures:   signature,
			wantErrParts: []string{`"my-chart"`, "ocm.software/comp:1.0.0", "carries no digest", "--copy-resources"},
		},
		{
			name:         "no digest and a parent reference digest",
			repository:   "https://charts.example.com",
			referenced:   true,
			wantErrParts: []string{`"my-chart"`, "ocm.software/comp:1.0.0", "carries no digest", "--copy-resources"},
		},
		{
			name:       "no digest, unsigned and unreferenced",
			repository: "https://charts.example.com",
		},
		{
			name:       "oci artifact digest with its date label and a signature",
			repository: "https://charts.example.com",
			digest:     ociDigest,
			labels:     created,
			signatures: signature,
		},
		{
			name:       "oci artifact digest without its date label",
			repository: "https://charts.example.com",
			digest:     ociDigest,
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", helmv1.LabelOCICreated, "--copy-resources",
			},
		},
		{
			name:       "oci artifact digest with an invalid date label",
			repository: "https://charts.example.com",
			digest:     ociDigest,
			labels:     []descriptorv2.Label{{Name: helmv1.LabelOCICreated, Value: []byte(`"yesterday"`)}},
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", helmv1.LabelOCICreated, "yesterday", "--copy-resources",
			},
		},
		{
			name:       "oci repository with a generic blob digest and a signature",
			repository: "oci://ghcr.io/acme/charts",
			digest:     genericDigest,
			signatures: signature,
			wantErrParts: []string{
				`"my-chart"`, "ocm.software/comp:1.0.0", genericBlobDigestV1, "--copy-resources",
			},
		},
		{
			// Downloaded and converted like an HTTP(S) chart: the unchanged copy cannot
			// verify the hash of the .tgz.
			name:        "oci repository with a generic blob digest, unsigned and unreferenced",
			repository:  "oci://ghcr.io/acme/charts",
			digest:      genericDigest,
			wantWarning: true,
		},
		{
			name:       "oci repository with an oci artifact digest",
			repository: "oci://ghcr.io/acme/charts",
			digest:     ociDigest,
			signatures: signature,
			wantLen:    2,
		},
		{
			name:       "oci repository without a digest and a signature",
			repository: "oci://ghcr.io/acme/charts",
			signatures: signature,
			wantLen:    2,
		},
		{
			name:       "oci repository with an empty digest and a signature",
			repository: "oci://ghcr.io/acme/charts",
			digest:     &descriptorv2.Digest{},
			signatures: signature,
			wantLen:    2,
		},
	}

	entryPoints := map[string]string{
		"local blob target": "",
		"oci uploader":      "ghcr.io/target/my-chart:1.0.0",
	}

	for _, tt := range tests {
		for entry, imageReference := range entryPoints {
			t.Run(tt.name+"/"+entry, func(t *testing.T) {
				r := require.New(t)
				access := &helmv1.Helm{
					Type:           runtime.NewVersionedType(helmv1.LegacyType, helmv1.LegacyTypeVersion),
					HelmRepository: tt.repository,
					HelmChart:      "my-chart:1.0.0",
				}
				var rawAccess runtime.Raw
				r.NoError(runtime.NewScheme(runtime.WithAllowUnknown()).Convert(access, &rawAccess))
				resource := descriptorv2.Resource{
					ElementMeta: descriptorv2.ElementMeta{
						ObjectMeta: descriptorv2.ObjectMeta{Name: "my-chart", Version: "1.0.0", Labels: tt.labels},
					},
					Type:     "helmChart",
					Relation: descriptorv2.ExternalRelation,
					Access:   &rawAccess,
					Digest:   tt.digest,
				}
				val := &discoveryValue{
					Descriptor: &descriptor.Descriptor{
						Component: descriptor.Component{
							ComponentMeta: descriptor.ComponentMeta{
								ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/comp", Version: "1.0.0"},
							},
						},
						Signatures: tt.signatures,
					},
					ReferencedWithDigest: tt.referenced,
				}
				tgd := &transformv1alpha1.TransformationGraphDefinition{}
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
				t.Cleanup(func() { slog.SetDefault(previous) })

				err := processHelm(t.Context(), resource, access, "comp1", val, tgd, testOCIRepo("ghcr.io/target"), map[int]string{}, 0, imageReference)

				const warning = "cannot keep the recorded digest and replaces it"
				if tt.wantWarning {
					r.Contains(logs.String(), warning)
					r.Contains(logs.String(), "resource=my-chart")
				} else {
					r.NotContains(logs.String(), warning)
				}
				if len(tt.wantErrParts) > 0 {
					r.Error(err)
					for _, part := range tt.wantErrParts {
						r.ErrorContains(err, part)
					}
					r.Empty(tgd.Transformations, "no transformation may be planned before the check fails")
					return
				}
				r.NoError(err)
				wantLen := tt.wantLen
				if wantLen == 0 {
					wantLen = 3
				}
				r.Len(tgd.Transformations, wantLen)
			})
		}
	}
}

// TestBuildGraphDefinition_HelmGenericDigestFailsUpFront checks that both call sites of
// processHelm stop graph building for a chart of a signed component version whose digest
// the copy cannot keep, and build the graph when the component version is not signed.
func TestBuildGraphDefinition_HelmGenericDigestFailsUpFront(t *testing.T) {
	uploaders := map[string][]transferv1alpha1.UploaderConfig{
		"local blob target": withLocalBlobUploader(),
		"oci uploader":      withLocalBlobUploader(ociUploaders()...),
	}
	for name, config := range uploaders {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			chart := helmResource("my-chart", "1.0.0", "https://charts.example.com", "my-chart")
			chart.Digest = &descriptor.Digest{
				HashAlgorithm:          "SHA-256",
				NormalisationAlgorithm: genericBlobDigestV1,
				Value:                  "0000000000000000000000000000000000000000000000000000000000000000",
			}
			desc := testDescriptor("ocm.software/test", "1.0.0", []descriptor.Resource{chart}, nil)
			resolver := testResolverFor("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/source"), desc)
			roots := testTransferRoots("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/target"), resolver)

			tgd, err := BuildGraphDefinition(t.Context(), roots, transferv1alpha1.Config{}, config)
			r.NoError(err, "an unsigned component version is copied with a new digest")
			r.NotEmpty(tgd.Transformations)

			desc.Signatures = []descriptor.Signature{{Name: "sig"}}
			_, err = BuildGraphDefinition(t.Context(), roots, transferv1alpha1.Config{}, config)
			r.ErrorContains(err, genericBlobDigestV1)
			r.ErrorContains(err, "--copy-resources")
		})
	}
}

// TestResolver_ReferencedWithDigest checks that a descriptor a parent reference pins by
// digest is marked, so the Helm check can refuse to change its resource digests.
func TestResolver_ReferencedWithDigest(t *testing.T) {
	desc := testDescriptor("ocm.software/test", "1.0.0", nil, nil)
	expected, err := signing.GenerateDigest(t.Context(), desc, slog.Default(), v4alpha1.Algorithm, crypto.SHA256.String())
	require.NoError(t, err)

	tests := []struct {
		name     string
		expected []descriptor.Digest
		want     bool
	}{
		{name: "pinned by a parent reference", expected: []descriptor.Digest{*expected}, want: true},
		{name: "not pinned", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			resolver := &multiResolver{
				mu: &sync.Mutex{},
				resolverMap: map[string]resolvers.ComponentVersionRepositoryResolver{
					"ocm.software/test:1.0.0": testResolverFor("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/source"), desc),
				},
				expectedDigests: func(runtime.Identity) []descriptor.Digest { return tt.expected },
				rootPin:         func(string) *descriptor.Digest { return nil },
			}

			val, err := resolver.Resolve(t.Context(), "ocm.software/test:1.0.0")
			r.NoError(err)
			r.Equal(tt.want, val.ReferencedWithDigest)
		})
	}
}

// TestProcessHelm_OCIRepositoryIsCopiedAsArtifact checks that a chart from an oci://
// repository is copied as it is stored, without the download and conversion of a chart
// from an HTTP repository, for both a local blob target and the OCI uploader.
func TestProcessHelm_OCIRepositoryIsCopiedAsArtifact(t *testing.T) {
	tests := []struct {
		name       string
		repository string
		chart      string
		wantTypes  []runtime.Type
		wantErr    []string
	}{
		{
			name:       "oci repository",
			repository: "oci://ghcr.io/acme/charts",
			chart:      "mychart:0.1.0",
			wantTypes:  []runtime.Type{helmv1alpha1.GetHelmChartOCIArtifactV1alpha1},
		},
		{
			name:       "oci repository without a version",
			repository: "oci://ghcr.io/acme/charts",
			chart:      "mychart",
			wantErr:    []string{`"my-chart"`, "ocm.software/comp:1.0.0", "oci://ghcr.io/acme/charts", "has no chart version"},
		},
		{
			name:       "http repository",
			repository: "https://charts.example.com",
			chart:      "mychart:0.1.0",
			wantTypes:  []runtime.Type{helmv1alpha1.GetHelmChartV1alpha1, helmv1alpha1.ConvertHelmToOCIV1alpha1},
		},
	}
	entryPoints := map[string]struct {
		imageReference string
		addType        runtime.Type
	}{
		"local blob target": {addType: ociv1alpha1.OCIAddLocalResourceV1alpha1},
		"oci uploader":      {imageReference: "ghcr.io/target/mychart:0.1.0", addType: runtime.NewVersionedType(ociv1alpha1.AddOCIArtifactType, ociv1alpha1.Version)},
	}

	for _, tt := range tests {
		for entry, ep := range entryPoints {
			t.Run(tt.name+"/"+entry, func(t *testing.T) {
				r := require.New(t)
				access := &helmv1.Helm{
					Type:           runtime.NewVersionedType(helmv1.LegacyType, helmv1.LegacyTypeVersion),
					HelmRepository: tt.repository,
					HelmChart:      tt.chart,
				}
				var rawAccess runtime.Raw
				r.NoError(runtime.NewScheme(runtime.WithAllowUnknown()).Convert(access, &rawAccess))
				resource := descriptorv2.Resource{
					ElementMeta: descriptorv2.ElementMeta{
						ObjectMeta: descriptorv2.ObjectMeta{Name: "my-chart", Version: "1.0.0"},
					},
					Type:     "helmChart",
					Relation: descriptorv2.ExternalRelation,
					Access:   &rawAccess,
				}
				val := &discoveryValue{Descriptor: &descriptor.Descriptor{Component: descriptor.Component{
					ComponentMeta: descriptor.ComponentMeta{
						ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/comp", Version: "1.0.0"},
					},
				}}}
				tgd := &transformv1alpha1.TransformationGraphDefinition{}

				err := processHelm(t.Context(), resource, access, "comp1", val, tgd, testOCIRepo("ghcr.io/target"), map[int]string{}, 0, ep.imageReference)

				if len(tt.wantErr) > 0 {
					for _, part := range tt.wantErr {
						r.ErrorContains(err, part)
					}
					r.Empty(tgd.Transformations)
					return
				}
				r.NoError(err)
				var gotTypes []runtime.Type
				for _, tr := range tgd.Transformations {
					gotTypes = append(gotTypes, tr.Type)
				}
				r.Equal(append(tt.wantTypes, ep.addType), gotTypes)

				// The add step takes the layout and the resource of the step before it.
				producer := tgd.Transformations[len(tgd.Transformations)-2].ID
				addSpec := tgd.Transformations[len(tgd.Transformations)-1].Spec.Data
				r.Equal("${"+producer+".output.file}", addSpec["file"])
			})
		}
	}
}

// TestBuildGraphDefinition_HelmOCIRepository checks that the graph of an oci:// chart copy
// builds with the default transformers, so its node type is registered and the cleanup
// node references only nodes that exist.
func TestBuildGraphDefinition_HelmOCIRepository(t *testing.T) {
	uploaders := map[string][]transferv1alpha1.UploaderConfig{
		"local blob target": withLocalBlobUploader(),
		"oci uploader":      withLocalBlobUploader(ociUploaders()...),
	}
	for name, config := range uploaders {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			chart := helmResource("my-chart", "0.1.0", "oci://ghcr.io/acme/charts", "mychart")
			desc := testDescriptor("ocm.software/test", "1.0.0", []descriptor.Resource{chart}, nil)
			resolver := testResolverFor("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/source"), desc)
			roots := testTransferRoots("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/target"), resolver)

			tgd, err := BuildGraphDefinition(t.Context(), roots, transferv1alpha1.Config{}, config)
			r.NoError(err)
			for _, tr := range tgd.Transformations {
				r.NotEqual(helmv1alpha1.GetHelmChartV1alpha1, tr.Type)
				r.NotEqual(helmv1alpha1.ConvertHelmToOCIV1alpha1, tr.Type)
			}
			r.Equal(helmv1alpha1.GetHelmChartOCIArtifactV1alpha1, tgd.Transformations[0].Type)
			cleanup := findCleanupTransformation(tgd)
			r.NotNil(cleanup)

			_, err = NewDefaultBuilder(nil, nil, nil, nil, "").BuildAndCheck(tgd)
			r.NoError(err)
		})
	}
}
