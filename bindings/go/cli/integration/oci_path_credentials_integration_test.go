package integration

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/cli/integration/internal"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocires "ocm.software/open-component-model/bindings/go/oci/repository/resource"
	v1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// Test_Integration_OCIResource_PathScopedCredentials verifies that OCIImage and
// OCIImageLayer resources preserve their repository path when resolving OCIRegistry
// credentials during add, download, and transfer.
func Test_Integration_OCIResource_PathScopedCredentials(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := t.Context()
	r := require.New(t)
	t.Parallel()

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err, "should be able to start registry container")

	const (
		componentName    = "ocm.software/test-oci-path-creds"
		componentVersion = "v1.0.0"
		imageRepoPath    = "org/team/app"
		imageTag         = "v1.0.0"
		layerRepoPath    = "org/team/layer-repo"
		layerMediaType   = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	)

	// Seed an OCIImage under org/team/app:v1.0.0.
	imagePayload := []byte("oci image payload for path-scoped credential test")
	imageRef := fmt.Sprintf("http://%s", registry.Reference(imageRepoPath+":"+imageTag))
	imageTar := internal.CreateSingleLayerOCIImageLayoutTar(t, imagePayload, imageTag)

	seedRepo := ocires.NewResourceRepository(
		&filesystemv1alpha1.Config{},
		ocires.WithHTTPConfig(&httpv1alpha1.Config{PlainHTTP: new(true)}),
	)
	seedCreds := &ocicredsv1.OCICredentials{
		Type:     ocmruntime.NewVersionedType(ocicredsv1.OCICredentialsType, ocicredsv1.Version),
		Username: registry.User,
		Password: registry.Password,
	}
	_, err = seedRepo.UploadResource(ctx, &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "test-image", Version: componentVersion},
		},
		Type: "ociArtifact",
		Access: &v1.OCIImage{
			Type:           ocmruntime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: imageRef,
		},
	}, inmemory.New(bytes.NewReader(imageTar.Bytes())), seedCreds)
	r.NoError(err, "seeding OCI image should succeed")

	// Seed an OCIImageLayer blob under org/team/layer-repo.
	layerPayload := []byte("oci layer payload for path-scoped credential test")
	layerDigest := digest.FromBytes(layerPayload)
	layerRemote, err := remote.NewRepository(registry.Reference(layerRepoPath))
	r.NoError(err)
	layerRemote.Registry.PlainHTTP = true
	layerRemote.Registry.Client = internal.CreateAuthClient(registry.RegistryAddress, registry.User, registry.Password)
	r.NoError(layerRemote.Blobs().Push(ctx, ociImageSpecV1.Descriptor{
		MediaType: layerMediaType,
		Digest:    layerDigest,
		Size:      int64(len(layerPayload)),
	}, bytes.NewReader(layerPayload)))

	dir := t.TempDir()

	// The path-scoped entry carries valid credentials; the host-wide fallback carries
	// invalid credentials. If the resource lookup identity drops the path, matching
	// falls through to the host-wide entry and the registry rejects it with 401.
	matchingCfgPath := filepath.Join(dir, "matching-ocmconfig.yaml")
	r.NoError(os.WriteFile(matchingCfgPath, []byte(fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
      path: "org/team/**"
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
    credentials:
    - type: Credentials/v1
      properties:
        username: wrong-user
        password: wrong-password
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`, registry.Host, registry.Port, registry.User, registry.Password)), 0o600))

	nonMatchingCfgPath := filepath.Join(dir, "nonmatching-ocmconfig.yaml")
	r.NoError(os.WriteFile(nonMatchingCfgPath, []byte(fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
      path: "other-org/**"
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`, registry.Host, registry.Port, registry.User, registry.Password)), 0o600))

	constructorPath := filepath.Join(dir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(`components:
- name: %[1]s
  version: %[2]s
  provider:
    name: ocm.software
  resources:
  - name: test-image
    version: %[2]s
    type: ociArtifact
    access:
      type: ociArtifact/v1
      imageReference: %[3]s
  - name: test-layer
    version: %[2]s
    type: helmChart
    access:
      type: OCIImageLayer/v1
      ref: http://%[4]s
      mediaType: %[5]s
      digest: %[6]s
`, componentName, componentVersion, imageRef, registry.Reference(layerRepoPath), layerMediaType, layerDigest)), 0o600))

	sourceCTF := filepath.Join(dir, "source-ctf")

	// 1. Digest processing during `ocm add component-version` must match the path-scoped credentials.
	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", sourceCTF),
		"--constructor", constructorPath,
		"--config", matchingCfgPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add component-version with path-scoped credentials should succeed")

	// 2. Downloading both OCIImage and OCIImageLayer must match the path-scoped credentials.
	imageOut := filepath.Join(dir, "downloaded-image.tar")
	downloadImageCMD := cmd.New()
	downloadImageCMD.SetArgs([]string{
		"download", "resource",
		fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion),
		"--identity", fmt.Sprintf("name=test-image,version=%s", componentVersion),
		"--extraction-policy", "disable",
		"--output", imageOut,
		"--config", matchingCfgPath,
	})
	r.NoError(downloadImageCMD.ExecuteContext(ctx), "download OCIImage resource with path-scoped credentials should succeed")

	layerOut := filepath.Join(dir, "downloaded-layer")
	downloadLayerCMD := cmd.New()
	downloadLayerCMD.SetArgs([]string{
		"download", "resource",
		fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion),
		"--identity", fmt.Sprintf("name=test-layer,version=%s", componentVersion),
		"--extraction-policy", "disable",
		"--output", layerOut,
		"--config", matchingCfgPath,
	})
	r.NoError(downloadLayerCMD.ExecuteContext(ctx), "download OCIImageLayer resource with path-scoped credentials should succeed")
	gotLayer, err := os.ReadFile(layerOut)
	r.NoError(err)
	r.Equal(layerPayload, gotLayer)

	// 3. Transferring with --copy-resources into a path under org/team/ must match on both source and target.
	targetRef := fmt.Sprintf("http://%s/org/team/target", registry.RegistryAddress)
	transferCMD := cmd.New()
	transferCMD.SetArgs([]string{
		"transfer", "component-version",
		fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion),
		targetRef,
		"--copy-resources",
		"--upload-as", "ociArtifact",
		"--config", matchingCfgPath,
	})
	r.NoError(transferCMD.ExecuteContext(ctx), "transfer with path-scoped credentials should succeed")

	// 4. A credential entry scoped to a non-matching path must not authenticate the download.
	failOut := filepath.Join(dir, "should-fail.tar")
	failDownloadCMD := cmd.New()
	failDownloadCMD.SetArgs([]string{
		"download", "resource",
		fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion),
		"--identity", fmt.Sprintf("name=test-image,version=%s", componentVersion),
		"--extraction-policy", "disable",
		"--output", failOut,
		"--config", nonMatchingCfgPath,
	})
	r.Error(failDownloadCMD.ExecuteContext(ctx), "download with non-matching path-scoped credentials must fail")
}
