package internal

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	celparser "ocm.software/open-component-model/bindings/go/cel/expression/parser"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	ociv1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/transform/graph/env"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
	wgetv1alpha1 "ocm.software/open-component-model/bindings/go/wget/transformation/spec/v1alpha1"
)

// specImageReference returns the target image reference a TransferOCIArtifact or
// Transfer{OCI,CTF}LocalBlobToOCIArtifact (targetResource) or AddOCIArtifact (resource) transformation pushes to.
func specImageReference(t *testing.T, tr transformv1alpha1.GenericTransformation) string {
	t.Helper()
	data, err := json.Marshal(tr.Spec.Data, runtime.JSONOptions)
	require.NoError(t, err)
	var spec struct {
		Resource struct {
			Access struct {
				ImageReference string `json:"imageReference"`
			} `json:"access"`
		} `json:"resource"`
		TargetResource struct {
			Access struct {
				ImageReference string `json:"imageReference"`
			} `json:"access"`
		} `json:"targetResource"`
	}
	require.NoError(t, json.Unmarshal(data, &spec))
	switch tr.Type {
	case ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.TransferCTFLocalBlobToOCIArtifactV1alpha1:
		return spec.TargetResource.Access.ImageReference
	}
	return spec.Resource.Access.ImageReference
}

// evaluateTemplate evaluates every ${...} expression of value against the graph's
// environment, with the same CEL functions the transfer builder registers, and returns
// the resulting string. Compiling here also proves the template type-checks.
func evaluateTemplate(t *testing.T, tgd *transformv1alpha1.TransformationGraphDefinition, value string) string {
	t.Helper()
	r := require.New(t)
	fields, err := celparser.ParseSchemaless(map[string]any{"value": value})
	r.NoError(err)
	builder, err := env.NewEnvBuilder(tgd.GetEnvironmentData())
	r.NoError(err)
	builder.RegisterEnvOption(EnvOptions()...)
	celEnv, _, err := builder.CurrentEnv()
	r.NoError(err)

	out := value
	for _, field := range fields {
		for _, expr := range field.Expressions {
			ast, issues := celEnv.Compile(expr.Value)
			r.NoError(issues.Err(), "expression %q must compile", expr.Value)
			prg, err := celEnv.Program(ast)
			r.NoError(err)
			val, _, err := prg.Eval(map[string]any{})
			r.NoError(err, "expression %q must evaluate", expr.Value)
			out = strings.ReplaceAll(out, "${"+expr.Value+"}", fmt.Sprint(val.Value()))
		}
	}
	return out
}

func transformationTypes(tgd *transformv1alpha1.TransformationGraphDefinition) []runtime.Type {
	types := make([]runtime.Type, 0, len(tgd.Transformations))
	for _, tr := range tgd.Transformations {
		types = append(types, tr.Type)
	}
	return types
}

func TestBuildGraphDefinition_OCIUploader(t *testing.T) {
	manifestBlobWithoutReferenceName := dockerManifestLocalBlobResource("my-image", "1.0.0")
	manifestBlobWithoutReferenceName.Access.(*descriptorv2.LocalBlob).ReferenceName = ""

	manifestBlobWithRegistrylessName := dockerManifestLocalBlobResource("my-image", "1.0.0")
	manifestBlobWithRegistrylessName.Access.(*descriptorv2.LocalBlob).ReferenceName = "stefanprodan/podinfo:6.5.0"

	manifestBlobWithHostPortName := dockerManifestLocalBlobResource("my-image", "1.0.0")
	manifestBlobWithHostPortName.Access.(*descriptorv2.LocalBlob).ReferenceName = "127.0.0.1:5000/org/image:v1"

	helmChartWithPathAndInlineVersion := helmResource("my-chart", "2.0.0", "oci://charts.example.com/charts/sub/", "my-chart:2.0.0")
	helmChartWithPathAndInlineVersion.Access.(*helmv1.Helm).Version = ""

	manifestBlobWithDottedName := dockerManifestLocalBlobResource("my-image", "1.0.0")
	manifestBlobWithDottedName.Access.(*descriptorv2.LocalBlob).ReferenceName = "ocm.software/podinfo@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

	tests := []struct {
		name      string
		target    runtime.Typed
		resource  descriptor.Resource
		uploaders []transferv1alpha1.UploaderConfig
		wantTypes []runtime.Type
		// wantImageRef is the evaluated image reference of the node at wantImageRefAt.
		wantImageRef   string
		wantImageRefAt int
		wantCleanup    int
		wantErr        string
	}{
		{
			name:           "OCI image streams to the target repository",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "target sub path is part of the default reference",
			target:         &oci.Repository{Type: runtime.Type{Name: oci.Type, Version: "v1"}, BaseUrl: "ghcr.io/target", SubPath: "sub"},
			resource:       ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/sub/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "target sub path with a trailing slash does not double the separator",
			target:         &oci.Repository{Type: runtime.Type{Name: oci.Type, Version: "v1"}, BaseUrl: "ghcr.io/target", SubPath: "sub/"},
			resource:       ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/sub/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "target sub path with surrounding slashes does not double the separator",
			target:         &oci.Repository{Type: runtime.Type{Name: oci.Type, Version: "v1"}, BaseUrl: "ghcr.io/target", SubPath: "/sub/"},
			resource:       ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/sub/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "untagged digest reference keeps only the repository",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       ociImageResource("my-image", "1.0.0", "ghcr.io/org/image@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/org/image",
			wantImageRefAt: 0,
		},
		{
			name:           "oci:// Helm chart streams unchanged to the target repository",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       helmResource("my-chart", "1.0.0", "oci://ghcr.io/charts", "my-chart"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/charts/my-chart:1.0.0",
			wantImageRefAt: 0,
		},
		{
			name:           "reference name is relative to the target: a host-like first component stays in the repository",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       dockerManifestLocalBlobResource("my-image", "1.0.0"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/ghcr.io/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "reference name without host-like component keeps its full repository",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       manifestBlobWithRegistrylessName,
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/stefanprodan/podinfo:6.5.0",
			wantImageRefAt: 0,
		},
		{
			name:           "reference name is used verbatim, including a digest",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       manifestBlobWithDottedName,
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/ocm.software/podinfo@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
			wantImageRefAt: 0,
		},
		{
			name:           "relative OCI reference uploads as an OCI image under the target",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       relativeOCIReferenceResource("my-relative", "1.0.0", "ocm/value:v2.0"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/ocm/value:v2.0",
			wantImageRefAt: 0,
		},
		{
			name:           "relative OCI reference honors the target sub path",
			target:         &oci.Repository{Type: runtime.Type{Name: oci.Type, Version: "v1"}, BaseUrl: "ghcr.io/target", SubPath: "sub"},
			resource:       relativeOCIReferenceResource("my-relative", "1.0.0", "ocm/value:v2.0"),
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/sub/ocm/value:v2.0",
			wantImageRefAt: 0,
		},
		{
			name:     "relative OCI reference with a custom template",
			target:   testOCIRepo("ghcr.io/target"),
			resource: relativeOCIReferenceResource("my-relative", "1.0.0", "ocm/value:v2.0"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match:          `resource.access.isType("relativeOciReference")`,
				ImageReference: `${"ghcr.io/mirror/" + resource.access.reference}`,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/mirror/ocm/value:v2.0",
			wantImageRefAt: 0,
		},
		{
			name:           "reference name with a registry host and port is used verbatim",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       manifestBlobWithHostPortName,
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/127.0.0.1:5000/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:           "Helm chart name carries the version and the repository path is normalized",
			target:         testOCIRepo("ghcr.io/target"),
			resource:       helmChartWithPathAndInlineVersion,
			uploaders:      ociUploaders(),
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/charts/sub/my-chart:2.0.0",
			wantImageRefAt: 0,
		},
		{
			name:      "non-manifest local blob is not selected by the default when",
			target:    testOCIRepo("ghcr.io/target"),
			resource:  localBlobResource("my-resource", "1.0.0"),
			uploaders: ociUploaders(),
			wantTypes: []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCILocalBlobV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
		},
		{
			name:      "manifest local blob without reference name is not selected",
			target:    testOCIRepo("ghcr.io/target"),
			resource:  manifestBlobWithoutReferenceName,
			uploaders: ociUploaders(),
			wantTypes: []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCILocalBlobV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
		},
		{
			name:      "CTF target is not selected by the default match",
			target:    testCTFRepo("/tmp/target"),
			resource:  ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: withLocalBlobUploader(ociUploaders()...),
			wantTypes: []runtime.Type{ociv1alpha1.TransferOCIArtifactToCTFLocalBlobV1alpha1, ociv1alpha1.CTFAddComponentVersionV1alpha1},
		},
		{
			name:     "CTF target with an absolute template streams to the templated reference",
			target:   testCTFRepo("/tmp/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match:          `resource.access.isType("OCIImage")`,
				ImageReference: `${"ghcr.io/mirror/" + resource.access.toOCI().repository + ":" + resource.access.toOCI().tag}`,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.CTFAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/mirror/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:     "embedded template over resource and target",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				ImageReference: `${target.baseUrl + "/images/" + resource.name}:${resource.version}`,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/images/my-image:1.0.0",
			wantImageRefAt: 0,
		},
		{
			name:     "explicit default template equals the omitted default",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				ImageReference: transferv1alpha1.DefaultOCIImageReferenceOCIImage,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:     "a local blob without reference name is not selected even with a toOCI() template",
			target:   testOCIRepo("ghcr.io/target"),
			resource: manifestBlobWithoutReferenceName,
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				ImageReference: `${"ghcr.io/mirror/" + resource.access.toOCI().repository}`,
			}},
			wantTypes: []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCILocalBlobV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
		},
		{
			name:     "a template built from resource metadata uploads a selected local blob without reference name",
			target:   testOCIRepo("ghcr.io/target"),
			resource: manifestBlobWithoutReferenceName,
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match:          `resource.access.isType("LocalBlob") && has(resource.access.mediaType) && isOCIManifest(resource.access.mediaType)`,
				ImageReference: `${target.baseUrl + (target.subPath == "" ? "" : "/" + target.subPath) + "/" + resource.name + ":" + resource.version}`,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/my-image:1.0.0",
			wantImageRefAt: 0,
		},
		{
			name:      "an image reference toOCI() cannot parse fails the build",
			target:    testOCIRepo("ghcr.io/target"),
			resource:  ociImageResource("my-image", "1.0.0", "oci://"),
			uploaders: ociUploaders(),
			wantErr:   "imageReference does not evaluate",
		},
		{
			name:     "an invalid template fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				ImageReference: `${target.baseUrl +}`,
			}},
			wantErr: "invalid imageReference",
		},
		{
			name:     "the default match does not select wget; the next uploader handles it",
			target:   testOCIRepo("ghcr.io/target"),
			resource: wgetResource("blob", "1.0.0", "https://source.example/blob.tar"),
			uploaders: []transferv1alpha1.UploaderConfig{
				&transferv1alpha1.OCIUploaderConfig{},
				wgetUploader(t, `${"https://target.example" + url(resource.access.url).path}`),
			},
			wantTypes: []runtime.Type{wgetv1alpha1.HTTPStreamingV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
		},
		{
			name:     "OCI uploader scoped by match leaves other resources to the default handling",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.name == "other"`,
			}},
			wantTypes: []runtime.Type{ociv1alpha1.OCIAddComponentVersionV1alpha1},
		},
		{
			name:     "a selected access type the OCI uploader cannot upload fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: wgetResource("blob", "1.0.0", "https://source.example/blob.tar"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.access.isType("Wget")`,
			}},
			wantErr: "oci uploader cannot upload access type",
		},
		{
			name:     "a selected HTTP Helm chart fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: helmResource("my-chart", "1.0.0", "https://charts.example.com", "my-chart"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.access.isType("Helm")`,
			}},
			wantErr: "only oci:// charts are uploaded (adjust match)",
		},
		{
			name:      "an oci:// Helm chart without a chart name fails the build",
			target:    testOCIRepo("ghcr.io/target"),
			resource:  helmResource("my-chart", "1.0.0", "oci://ghcr.io/charts", ""),
			uploaders: ociUploaders(),
			wantErr:   "cannot process Helm Chart resource: cannot build chart reference: chart name is required",
		},
		{
			name:     "a selected local blob without an OCI manifest fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: localBlobResource("my-resource", "1.0.0"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.access.isType("LocalBlob")`,
			}},
			wantErr: "not an OCI manifest or artifact set",
		},
		{
			name:     "a match that does not compile fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.name ==`,
			}},
			wantErr: "invalid match",
		},
		{
			name:     "a match that is not a bool fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `"x"`,
			}},
			wantErr: "must evaluate to a bool",
		},
		{
			name:     "explicit default match equals the omitted default",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: transferv1alpha1.DefaultOCIUploaderMatch,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:     "isType resolves the legacy ociArtifact type to OCIImage",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				Match: `resource.access.isType("OCIImage")`,
			}},
			wantTypes:      []runtime.Type{ociv1alpha1.TransferOCIArtifactV1alpha1, ociv1alpha1.OCIAddComponentVersionV1alpha1},
			wantImageRef:   "ghcr.io/target/org/image:v1",
			wantImageRefAt: 0,
		},
		{
			name:     "a template reading a field the OCI target does not have fails the build",
			target:   testOCIRepo("ghcr.io/target"),
			resource: ociImageResource("my-image", "1.0.0", "oci://ghcr.io/org/image:v1"),
			uploaders: []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
				ImageReference: `${target.filePath + "/x"}`,
			}},
			wantErr: "imageReference does not evaluate",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			desc := testDescriptor("ocm.software/test", "1.0.0", []descriptor.Resource{tc.resource}, nil)
			resolver := testResolverFor("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/source"), desc)
			roots := testTransferRoots("ocm.software/test", "1.0.0", tc.target, resolver)
			tgd, err := BuildGraphDefinition(t.Context(), roots, transferv1alpha1.Config{}, tc.uploaders)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantTypes, transformationTypes(tgd))
			if tc.wantImageRef != "" {
				r.Equal(tc.wantImageRef, evaluateTemplate(t, tgd, specImageReference(t, tgd.Transformations[tc.wantImageRefAt])))
			}
			if tc.wantCleanup > 0 {
				r.Len(cleanupFileExpressions(t, findCleanupTransformation(tgd)), tc.wantCleanup)
			}
		})
	}
}

// TestBuildGraphDefinition_OCIUploader_ReferenceNameAsIs covers uploading a local blob to
// its referenceName verbatim, scoped by match so other resources are unaffected, in
// descriptors that mix access types in either order: reading a field only some access
// types carry must compile regardless of which resource comes first.
func TestBuildGraphDefinition_OCIUploader_ReferenceNameAsIs(t *testing.T) {
	blob := dockerManifestLocalBlobResource("my-blob", "1.0.0")
	blob.Access.(*descriptorv2.LocalBlob).ReferenceName = "ghcr.io/org/image:v1@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	image := ociImageResource("my-image", "1.0.0", "oci://ghcr.io/other/image:v2")
	asIs := []transferv1alpha1.UploaderConfig{&transferv1alpha1.OCIUploaderConfig{
		Match:          `resource.name == "my-blob"`,
		ImageReference: `${resource.access.referenceName}`,
	}}

	for _, tc := range []struct {
		name      string
		resources []descriptor.Resource
	}{
		{"local blob listed first", []descriptor.Resource{blob, image}},
		{"local blob listed after a resource without referenceName", []descriptor.Resource{image, blob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			desc := testDescriptor("ocm.software/test", "1.0.0", tc.resources, nil)
			resolver := testResolverFor("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/source"), desc)
			roots := testTransferRoots("ocm.software/test", "1.0.0", testOCIRepo("ghcr.io/target"), resolver)

			tgd, err := BuildGraphDefinition(t.Context(), roots, transferv1alpha1.Config{}, asIs)
			r.NoError(err)

			var got []string
			for _, tr := range tgd.Transformations {
				if tr.Type == ociv1alpha1.TransferOCILocalBlobToOCIArtifactV1alpha1 {
					got = append(got, evaluateTemplate(t, tgd, specImageReference(t, tr)))
				}
			}
			r.Equal([]string{"ghcr.io/org/image:v1@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}, got,
				"only the matched local blob is uploaded, to its referenceName as-is")
		})
	}
}

func TestProcessOCIUploader_HTTPHelmErrorRedactsTheRepository(t *testing.T) {
	const secret = "S3CR3T-canary"
	_, err := processOCIUploader(t.Context(), descriptorv2.Resource{},
		&helmv1.Helm{HelmRepository: "https://user:" + secret + "@charts.example.com/?token=" + secret},
		nil, nil, nil, "", nil, nil, nil, nil, 0)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.Contains(t, err.Error(), "https://charts.example.com/?token=REDACTED")
}
