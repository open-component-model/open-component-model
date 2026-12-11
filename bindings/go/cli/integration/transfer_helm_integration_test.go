package integration

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	"ocm.software/open-component-model/bindings/go/cli/integration/internal"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	"ocm.software/open-component-model/bindings/go/ctf"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/algorithms"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// newHelmChartRepoServer starts an httptest server that serves files from the given directory.
func newHelmChartRepoServer(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	return srv
}

// downloadAndVerifyResource downloads a resource from the given target repository
// and verifies the downloaded blob matches the original helm chart.
// If originalProvPath is non-empty, it also verifies the provenance layer.
func downloadAndVerifyResource(t *testing.T, ctx context.Context, targetRef, componentName, componentVersion, cfgPath, originalChartPath, originalProvPath string) {
	t.Helper()
	r := require.New(t)

	downloadDir := filepath.Join(t.TempDir(), "downloaded")
	componentRef := fmt.Sprintf("%s//%s:%s", targetRef, componentName, componentVersion)
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		componentRef,
		"--identity", "name=mychart,version=0.1.0",
		"--output", downloadDir,
		"--config", cfgPath,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource should succeed")

	layout := internal.ParseHelmOCILayout(t, downloadDir)
	layout.AssertChartContentEquals(t, originalChartPath)

	if originalProvPath != "" {
		layout.AssertProvContentEquals(t, originalProvPath)
	}
}

// downloadAndVerifyChartTgz downloads the chart resource without extraction and
// asserts that its bytes equal the original chart archive. An HTTP chart is
// copied as its .tgz, so any change to the bytes would break its digest.
func downloadAndVerifyChartTgz(t *testing.T, ctx context.Context, targetRef, componentName, componentVersion, cfgPath, originalChartPath string) {
	t.Helper()
	r := require.New(t)

	output := filepath.Join(t.TempDir(), "mychart.tgz")
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		fmt.Sprintf("%s//%s:%s", targetRef, componentName, componentVersion),
		"--identity", "name=mychart,version=0.1.0",
		"--output", output,
		"--extraction-policy", "disable",
		"--config", cfgPath,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource should succeed")

	want, err := os.ReadFile(originalChartPath)
	r.NoError(err)
	got, err := os.ReadFile(output)
	r.NoError(err)
	r.Equal(want, got, "downloaded chart should equal the original chart archive byte for byte")
}

// requireChartTgzDigest asserts that the digest is the genericBlobDigest/v1 of the chart archive.
func requireChartTgzDigest(t *testing.T, digest *descriptor.Digest, chartPath string) {
	t.Helper()
	r := require.New(t)

	data, err := os.ReadFile(chartPath)
	r.NoError(err)
	r.NotNil(digest, "resource should carry a digest")
	r.Equal("SHA-256", digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", digest.NormalisationAlgorithm)
	r.Equal(godigest.FromBytes(data).Encoded(), digest.Value)
}

// pushOCIHelmChart pushes a chart with its provenance file to the registry the way
// `helm push` does, so the chart can be read through an oci:// helm access. It returns
// the digest of the pushed manifest.
func pushOCIHelmChart(t *testing.T, reg *internal.OCIRegistry, ref, chartPath, provPath string) godigest.Digest {
	t.Helper()
	r := require.New(t)

	chartData, err := os.ReadFile(chartPath)
	r.NoError(err)
	provData, err := os.ReadFile(provPath)
	r.NoError(err)

	client, err := registry.NewClient(registry.ClientOptBasicAuth(reg.User, reg.Password), registry.ClientOptPlainHTTP())
	r.NoError(err)
	res, err := client.Push(chartData, reg.Reference(ref), registry.PushOptProvData(provData))
	r.NoError(err, "pushing the chart to the registry should succeed")
	manifest, err := godigest.Parse(res.Manifest.Digest)
	r.NoError(err)
	return manifest
}

// openCTFRepository opens the CTF at ctfPath as an OCM repository.
func openCTFRepository(t *testing.T, ctfPath string, flag int) *oci.Repository {
	t.Helper()
	r := require.New(t)
	fs, err := filesystem.NewFS(ctfPath, flag)
	r.NoError(err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))
	r.NoError(err)
	return repo
}

// ctfChartResource returns the only resource of the component version in the CTF at ctfPath.
func ctfChartResource(t *testing.T, ctx context.Context, ctfPath, componentName, componentVersion string) descriptor.Resource {
	t.Helper()
	r := require.New(t)
	desc, err := openCTFRepository(t, ctfPath, os.O_RDONLY).GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	return desc.Component.Resources[0]
}

func Test_Integration_Transfer_HelmChart(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	t.Parallel()

	// 1. Locate the test helm chart and start an HTTP server to host it
	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	chartFile := filepath.Join(chartDir, "mychart-0.1.0.tgz")
	provFile := filepath.Join(chartDir, "mychart-0.1.0.tgz.prov")
	_, err := os.Stat(chartFile)
	r.NoError(err, "test helm chart should exist")

	srv := newHelmChartRepoServer(t, chartDir)
	t.Logf("Helm chart repo server at %s", srv.URL)

	// 2. Setup target OCI registry
	targetRegistry, err := internal.CreateOCIRegistry(t)
	r.NoError(err, "should be able to start target registry container")

	cfg := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
      scheme: http
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`, targetRegistry.Host, targetRegistry.Port, targetRegistry.User, targetRegistry.Password)

	tempdir := t.TempDir()
	cfgPath := filepath.Join(tempdir, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))

	// Set up repository provider and credential resolver to verify transfers
	repoProvider := provider.NewComponentVersionRepositoryProvider(provider.WithHTTPConfig(loadHTTPConfig(t, cfgPath)))
	ocmconf, err := configuration.GetConfigFromPath(cfgPath)
	r.NoError(err)
	credconf, err := runtime.LookupCredentialConfig(ocmconf)
	r.NoError(err)
	credentialResolver, err := credentials.ToGraph(ctx, credconf, credentials.Options{
		RepositoryPluginProvider: credentials.GetRepositoryPluginFn(func(ctx context.Context, typed ocmruntime.Typed) (credentials.RepositoryPlugin, error) {
			return nil, fmt.Errorf("no repository plugin configured for type %s", typed.GetType().String())
		}),
		CredentialPluginProvider: credentials.GetCredentialPluginFn(func(ctx context.Context, typed ocmruntime.Typed) (credentials.CredentialPlugin, error) {
			return nil, fmt.Errorf("no credential plugin configured for type %s", typed.GetType().String())
		}),
		CredentialRepositoryTypeScheme: ocmruntime.NewScheme(),
	})
	r.NoError(err)

	// 3. Create a constructor that references the helm chart via access
	componentName := "ocm.software/test-helm-component"
	componentVersion := "v1.0.0"

	constructorContent := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    access:
      type: helm/v1
      helmRepository: %s
      helmChart: mychart-0.1.0.tgz
`, componentName, componentVersion, srv.URL)

	constructorPath := filepath.Join(tempdir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	sourceCTF := filepath.Join(tempdir, "source-ctf")

	// 4. Create source CTF
	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("ctf::%s", sourceCTF),
		"--constructor", constructorPath,
		"--skip-reference-digest-processing",
	})
	r.NoError(addCMD.ExecuteContext(ctx), "creation of component version should succeed")

	sourceRef := fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion)

	t.Run("transfer with default (no uploader config)", func(t *testing.T) {
		r := require.New(t)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-transfer-default")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		// Check if component exists in target registry
		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"resource access should be a local blob by default")
		requireChartTgzDigest(t, desc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile)
	})

	t.Run("transfer helm chart with OCI uploader config", func(t *testing.T) {
		r := require.New(t)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-transfer-oci")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
			"--config", writeOCIUploaderConfig(t),
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"the OCI uploader skips an http chart, so the local blob uploader copies it")
		requireChartTgzDigest(t, desc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile)
	})

	// An oci:// chart is the only helm chart the OCI uploader copies as an OCI artifact. It
	// copies the original artifact unchanged, so the manifest digest stays the same.
	t.Run("transfer oci:// helm chart with OCI uploader config", func(t *testing.T) {
		r := require.New(t)

		manifest := pushOCIHelmChart(t, targetRegistry, "charts/mychart:0.1.0", chartFile, provFile)

		ociConstructor := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    access:
      type: helm/v1
      helmRepository: oci://%s/charts
      helmChart: mychart:0.1.0
`, componentName, componentVersion, targetRegistry.RegistryAddress)

		ociTempDir := t.TempDir()
		ociConstructorPath := filepath.Join(ociTempDir, "constructor.yaml")
		r.NoError(os.WriteFile(ociConstructorPath, []byte(ociConstructor), os.ModePerm))

		// The consumer identity of an oci:// helm access carries scheme oci, not http.
		ociCredsPath := filepath.Join(ociTempDir, "oci-helm-credentials.yaml")
		r.NoError(os.WriteFile(ociCredsPath, fmt.Appendf(nil, `
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
      scheme: oci
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q`, targetRegistry.Host, targetRegistry.Port, targetRegistry.User, targetRegistry.Password), os.ModePerm))

		ociCTF := filepath.Join(ociTempDir, "source-ctf")
		addCMD := cmd.New()
		addCMD.SetArgs([]string{
			"add",
			"component-version",
			"--repository", fmt.Sprintf("ctf::%s", ociCTF),
			"--constructor", ociConstructorPath,
			"--config", cfgPath,
			"--config", ociCredsPath,
		})
		r.NoError(addCMD.ExecuteContext(ctx), "creation of component version with an oci:// helm access should succeed")

		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-transfer-oci-chart")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			fmt.Sprintf("ctf::%s//%s:%s", ociCTF, componentName, componentVersion),
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
			"--config", ociCredsPath,
			"--config", writeOCIUploaderConfig(t),
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var ociImage ociaccessv1.OCIImage
		r.NoError(ociaccess.Scheme.Convert(desc.Component.Resources[0].Access, &ociImage),
			"an oci:// chart should be stored as an OCI artifact with an OCI uploader")
		digest := desc.Component.Resources[0].Digest
		r.NotNil(digest, "resource should carry a digest")
		r.Equal("ociArtifactDigest/v1", digest.NormalisationAlgorithm)
		r.Equal(manifest.Encoded(), digest.Value, "the digest should be the manifest digest of the pushed chart")
		r.Equal(fmt.Sprintf("%s/charts/mychart:0.1.0@%s", targetRef, manifest), ociImage.ImageReference,
			"the original chart artifact should be pushed into the target repository")

		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, provFile)
	})

	// TODO(legacy-flags): deprecated --copy-resources/--upload-as behavior, kept verbatim from
	// before the uploader migration; remove together with legacy_flags.go.
	t.Run("[deprecated] transfer helm chart with --upload-as localBlob", func(t *testing.T) {
		r := require.New(t)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-transfer-local")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
			"--upload-as", "localBlob",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"resource access should be a local blob after transfer with --upload-as localBlob")
		requireChartTgzDigest(t, desc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile)
	})

	t.Run("[deprecated] transfer helm chart with --upload-as ociArtifact", func(t *testing.T) {
		r := require.New(t)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-transfer-oci")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
			"--upload-as", "ociArtifact",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"the OCI uploader skips an http chart, so the local blob uploader copies it")
		requireChartTgzDigest(t, desc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile)
	})

	t.Run("two-hop transfer: CTF to registry (default) then registry to registry (ociArtifact)", func(t *testing.T) {
		r := require.New(t)

		// First hop: transfer from CTF to an intermediate OCI registry (default = localBlob)
		intermediateRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-twohop-intermediate")

		transferCMD1 := cmd.New()
		transferCMD1.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			intermediateRef,
			"--config", cfgPath,
			"--copy-resources",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD1.ExecuteContext(ctx), "first hop transfer should succeed")

		// Verify intermediate has localBlob access
		intermediateRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: intermediateRef})
		r.NoError(err, "should be able to create intermediate repository")

		intermediateDesc, err := intermediateRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve component from intermediate registry")
		r.Len(intermediateDesc.Component.Resources, 1)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(intermediateDesc.Component.Resources[0].Access, &localBlobAccess),
			"intermediate resource should have local blob access")

		// Second hop: transfer from intermediate registry to final registry with an OCI uploader config
		intermediateSourceRef := fmt.Sprintf("%s//%s:%s", intermediateRef, componentName, componentVersion)
		finalRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-twohop-final")

		transferCMD2 := cmd.New()
		transferCMD2.SetArgs([]string{
			"transfer",
			"component-version",
			intermediateSourceRef,
			finalRef,
			"--config", cfgPath,
			"--copy-resources",
			"--config", writeOCIUploaderConfig(t),
		})

		r.NoError(transferCMD2.ExecuteContext(ctx), "second hop transfer should succeed")

		// The copied .tgz stays a local blob on the second hop, so its digest is unchanged.
		finalRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: finalRef})
		r.NoError(err, "should be able to create final repository")

		finalDesc, err := finalRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve component from final registry")
		r.Equal(componentName, finalDesc.Component.Name)
		r.Equal(componentVersion, finalDesc.Component.Version)
		r.Len(finalDesc.Component.Resources, 1)
		r.Equal("mychart", finalDesc.Component.Resources[0].Name)

		var finalLocalBlob v2.LocalBlob
		r.NoError(v2.Scheme.Convert(finalDesc.Component.Resources[0].Access, &finalLocalBlob),
			"resource access should still be a local blob after the second hop")
		r.Equal(intermediateDesc.Component.Resources[0].Digest, finalDesc.Component.Resources[0].Digest,
			"the second hop should keep the digest of the first hop")
		requireChartTgzDigest(t, finalDesc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, finalRef, componentName, componentVersion, cfgPath, chartFile)
	})

	t.Run("transfer helm chart with local input to OCI registry", func(t *testing.T) {
		r := require.New(t)

		// Create a separate CTF using helm input (local path) instead of access
		localConstructor := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    input:
      type: helm/v1
      path: mychart-0.1.0.tgz
`, componentName, componentVersion)

		localTempDir := t.TempDir()
		r.NoError(os.CopyFS(localTempDir, os.DirFS(chartDir)))
		localConstructorPath := filepath.Join(localTempDir, "constructor.yaml")
		r.NoError(os.WriteFile(localConstructorPath, []byte(localConstructor), os.ModePerm))

		localCTF := filepath.Join(localTempDir, "source-ctf")
		localAddCMD := cmd.New()
		localAddCMD.SetArgs([]string{
			"add",
			"component-version",
			"--repository", fmt.Sprintf("ctf::%s", localCTF),
			"--constructor", localConstructorPath,
		})
		r.NoError(localAddCMD.ExecuteContext(ctx), "creation of component version with local helm input should succeed")

		localSourceRef := fmt.Sprintf("ctf::%s//%s:%s", localCTF, componentName, componentVersion)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-local-transfer")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			localSourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		// Verify the resource has a local blob access (default transfer behavior)
		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"resource should have local blob access after transfer")

		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, provFile)
	})
}

func Test_Integration_Transfer_HelmChart_WithoutProvenance(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	t.Parallel()

	// 1. Locate the test helm chart without provenance file
	// The root testdata directory has mychart-0.1.0.tgz but no .prov file
	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata")
	chartFile := filepath.Join(chartDir, "mychart-0.1.0.tgz")
	_, err := os.Stat(chartFile)
	r.NoError(err, "test helm chart should exist")

	srv := newHelmChartRepoServer(t, chartDir)
	t.Logf("Helm chart repo server at %s", srv.URL)

	// 2. Setup target OCI registry
	targetRegistry, err := internal.CreateOCIRegistry(t)
	r.NoError(err, "should be able to start target registry container")

	cfg := fmt.Sprintf(`
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
      scheme: http
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`, targetRegistry.Host, targetRegistry.Port, targetRegistry.User, targetRegistry.Password)

	tempdir := t.TempDir()
	cfgPath := filepath.Join(tempdir, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))

	// Set up repository provider and credential resolver to verify transfers
	repoProvider := provider.NewComponentVersionRepositoryProvider(provider.WithHTTPConfig(loadHTTPConfig(t, cfgPath)))
	ocmconf, err := configuration.GetConfigFromPath(cfgPath)
	r.NoError(err)
	credconf, err := runtime.LookupCredentialConfig(ocmconf)
	r.NoError(err)
	credentialResolver, err := credentials.ToGraph(ctx, credconf, credentials.Options{
		RepositoryPluginProvider: credentials.GetRepositoryPluginFn(func(ctx context.Context, typed ocmruntime.Typed) (credentials.RepositoryPlugin, error) {
			return nil, fmt.Errorf("no repository plugin configured for type %s", typed.GetType().String())
		}),
		CredentialPluginProvider: credentials.GetCredentialPluginFn(func(ctx context.Context, typed ocmruntime.Typed) (credentials.CredentialPlugin, error) {
			return nil, fmt.Errorf("no credential plugin configured for type %s", typed.GetType().String())
		}),
		CredentialRepositoryTypeScheme: ocmruntime.NewScheme(),
	})
	r.NoError(err)

	// 3. Create a constructor that references the helm chart via access
	componentName := "ocm.software/test-helm-noprov-component"
	componentVersion := "v1.0.0"

	constructorContent := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    access:
      type: helm/v1
      helmRepository: %s
      helmChart: mychart-0.1.0.tgz
`, componentName, componentVersion, srv.URL)

	constructorPath := filepath.Join(tempdir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	sourceCTF := filepath.Join(tempdir, "source-ctf")

	// 4. Create source CTF
	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("ctf::%s", sourceCTF),
		"--constructor", constructorPath,
		"--skip-reference-digest-processing",
	})
	r.NoError(addCMD.ExecuteContext(ctx), "creation of component version should succeed")

	sourceRef := fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion)

	t.Run("transfer helm chart without provenance to OCI registry", func(t *testing.T) {
		r := require.New(t)
		targetRef := fmt.Sprintf("http://%s/%s", targetRegistry.RegistryAddress, "helm-noprov-transfer")

		transferCMD := cmd.New()
		transferCMD.SetArgs([]string{
			"transfer",
			"component-version",
			sourceRef,
			targetRef,
			"--config", cfgPath,
			"--copy-resources",
		})

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		r.NoError(transferCMD.ExecuteContext(ctx), "transfer should succeed")

		// Check if component exists in target registry
		targetRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: targetRef})
		r.NoError(err, "should be able to create target repository")

		desc, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve transferred component")
		r.Equal(componentName, desc.Component.Name)
		r.Equal(componentVersion, desc.Component.Version)
		r.Len(desc.Component.Resources, 1)
		r.Equal("mychart", desc.Component.Resources[0].Name)

		var localBlobAccess v2.LocalBlob
		r.NoError(v2.Scheme.Convert(desc.Component.Resources[0].Access, &localBlobAccess),
			"resource access should be a local blob by default")
		requireChartTgzDigest(t, desc.Component.Resources[0].Digest, chartFile)

		downloadAndVerifyChartTgz(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile)
	})
}

// Test_Integration_Transfer_HelmChart_SignedCopyVerifies signs a component version with
// an HTTP chart, copies it with --copy-resources over two hops, and verifies the
// signature after each hop. The copy must keep the recorded genericBlobDigest/v1,
// or the signature over it no longer holds.
func Test_Integration_Transfer_HelmChart_SignedCopyVerifies(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)
	t.Parallel()

	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	chartFile := filepath.Join(chartDir, "mychart-0.1.0.tgz")
	chartData, err := os.ReadFile(chartFile)
	r.NoError(err, "test helm chart should exist")

	// The digest processor of `ocm add cv` reads the chart digest from the index.
	indexYAML := fmt.Sprintf(`apiVersion: v1
entries:
  mychart:
    - urls:
        - mychart-0.1.0.tgz
      name: mychart
      version: 0.1.0
      digest: %q
      apiVersion: v2
generated: "2024-01-01T00:00:00.000000000Z"
`, godigest.FromBytes(chartData).String())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/index.yaml" {
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = w.Write([]byte(indexYAML))
			return
		}
		http.FileServer(http.Dir(chartDir)).ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)

	k := mustRSAKey(t)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&k.PublicKey)})

	tempdir := t.TempDir()
	cfgPath := filepath.Join(tempdir, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, fmt.Appendf(nil, `
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: default
    credentials:
    - type: Credentials/v1
      properties:
        public_key_pem: %[1]q
        private_key_pem: %[2]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`, pubPEM, privPEM), os.ModePerm))

	componentName := "ocm.software/test-helm-signed-component"
	componentVersion := "v1.0.0"
	constructorPath := filepath.Join(tempdir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, fmt.Appendf(nil, `components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    access:
      type: helm/v1
      helmRepository: %s
      helmChart: mychart:0.1.0
`, componentName, componentVersion, srv.URL), os.ModePerm))

	run := func(args ...string) error {
		c := cmd.New()
		c.SetArgs(append(args, "--config", cfgPath))
		return c.ExecuteContext(ctx)
	}
	cvRef := func(ctfPath string) string {
		return fmt.Sprintf("ctf::%s//%s:%s", ctfPath, componentName, componentVersion)
	}

	sourceCTF := filepath.Join(tempdir, "source-ctf")
	r.NoError(run("add", "component-version", "--repository", "ctf::"+sourceCTF, "--constructor", constructorPath),
		"creation of component version should succeed")
	r.NoError(run("sign", "cv", cvRef(sourceCTF)), "signing the source should succeed")
	r.NoError(run("verify", "cv", cvRef(sourceCTF)), "verifying the source should succeed")

	sourceResource := ctfChartResource(t, ctx, sourceCTF, componentName, componentVersion)
	requireChartTgzDigest(t, sourceResource.Digest, chartFile)

	previous := sourceCTF
	for _, hop := range []string{"first-hop-ctf", "second-hop-ctf"} {
		t.Run(hop, func(t *testing.T) {
			r := require.New(t)
			target := filepath.Join(tempdir, hop)

			r.NoError(run("transfer", "component-version", cvRef(previous), "ctf::"+target, "--copy-resources"),
				"transfer should succeed")
			r.NoError(run("verify", "cv", cvRef(target)), "the signature should still verify after the copy")

			res := ctfChartResource(t, ctx, target, componentName, componentVersion)
			var localBlob v2.LocalBlob
			r.NoError(v2.Scheme.Convert(res.Access, &localBlob), "an http chart should be copied as a local blob")
			r.Equal(registry.ChartLayerMediaType, localBlob.MediaType, "the copied tgz should carry the helm chart media type")
			r.Equal(sourceResource.Digest, res.Digest, "the copy should keep the signed digest")

			downloadAndVerifyChartTgz(t, ctx, "ctf::"+target, componentName, componentVersion, cfgPath, chartFile)
		})
		previous = filepath.Join(tempdir, hop)
	}
}

// Test_Integration_Transfer_HelmChart_OCISignedCopy signs a component version with an oci://
// chart, copies it with --copy-resources over two hops, and verifies the signature after each
// hop. Every oci:// chart is copied as its original OCI artifact. It covers the digests a
// signed oci:// chart carries: the manifest digest that OCM v2 records stays valid, so the
// signature verifies; OCM v2 before v0.22.0 labels it genericBlobDigest/v1, and that label is
// kept. The chart layer digest that OCM v1 records is checked on the source read and replaced
// by the manifest digest, so the signature over it no longer verifies. A chart layer digest
// the chart does not match fails the copy.
func Test_Integration_Transfer_HelmChart_OCISignedCopy(t *testing.T) {
	r := require.New(t)
	t.Parallel()

	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	chartFile := filepath.Join(chartDir, "mychart-0.1.0.tgz")
	provFile := filepath.Join(chartDir, "mychart-0.1.0.tgz.prov")
	chartData, err := os.ReadFile(chartFile)
	r.NoError(err, "test helm chart should exist")

	chartRegistry, err := internal.CreateOCIRegistry(t)
	r.NoError(err, "should be able to start chart registry container")
	manifest := pushOCIHelmChart(t, chartRegistry, "charts/mychart:0.1.0", chartFile, provFile)

	k := mustRSAKey(t)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&k.PublicKey)})

	manifestDigest := &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: descriptor.OCIArtifactDigestV1,
		Value:                  manifest.Encoded(),
	}
	// genericManifestDigest is the manifest digest as OCM v2 before v0.22.0 labels it.
	genericManifestDigest := &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
		Value:                  manifest.Encoded(),
	}
	chartLayerDigest := &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
		Value:                  godigest.FromBytes(chartData).Encoded(),
	}
	// movedTagDigest is the chart layer digest of a chart the tag no longer points to.
	movedTagDigest := &descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
		Value:                  godigest.FromString("another chart").Encoded(),
	}

	componentName := "ocm.software/test-helm-oci-signed-component"
	componentVersion := "v1.0.0"

	tests := []struct {
		name string
		// digest is the digest the component version is signed with.
		digest *descriptor.Digest
		// verifies is true when the signature still holds on the copy. The copy replaces a
		// chart layer digest with the manifest digest, which breaks the signature over it.
		verifies bool
		// transferFails is true when the source read rejects the recorded digest.
		transferFails bool
		// wantDigest is the digest the copy records, the manifest digest when nil.
		wantDigest *descriptor.Digest
	}{
		{name: "v2 manifest digest verifies", digest: manifestDigest, verifies: true},
		{name: "v2 manifest digest labelled genericBlobDigest/v1 verifies", digest: genericManifestDigest, verifies: true, wantDigest: genericManifestDigest},
		{name: "v1 chart layer digest is replaced", digest: chartLayerDigest},
		{name: "v1 chart layer digest of a moved tag fails the copy", digest: movedTagDigest, transferFails: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r := require.New(t)
			tempdir := t.TempDir()

			cfgPath := filepath.Join(tempdir, "ocmconfig.yaml")
			r.NoError(os.WriteFile(cfgPath, fmt.Appendf(nil, `
type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: OCIRegistry
      hostname: %[1]q
      port: %[2]q
    credentials:
    - type: Credentials/v1
      properties:
        username: %[3]q
        password: %[4]q
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: default
    credentials:
    - type: Credentials/v1
      properties:
        public_key_pem: %[5]q
        private_key_pem: %[6]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`, chartRegistry.Host, chartRegistry.Port, chartRegistry.User, chartRegistry.Password, pubPEM, privPEM), os.ModePerm))

			constructorPath := filepath.Join(tempdir, "constructor.yaml")
			r.NoError(os.WriteFile(constructorPath, fmt.Appendf(nil, `components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mychart
    version: 0.1.0
    type: helmChart
    access:
      type: helm/v1
      helmRepository: oci://%s/charts
      helmChart: mychart:0.1.0
`, componentName, componentVersion, chartRegistry.RegistryAddress), os.ModePerm))

			run := func(args ...string) error {
				c := cmd.New()
				c.SetArgs(append(args, "--config", cfgPath))
				return c.ExecuteContext(ctx)
			}
			cvRef := func(ctfPath string) string {
				return fmt.Sprintf("ctf::%s//%s:%s", ctfPath, componentName, componentVersion)
			}

			// `ocm add cv` records the manifest digest, as OCM v2 does. The source component
			// version carries the digest form of the case, as if the matching OCM version wrote it.
			addedCTF := filepath.Join(tempdir, "added-ctf")
			r.NoError(run("add", "component-version", "--repository", "ctf::"+addedCTF, "--constructor", constructorPath),
				"creation of component version with an oci:// helm access should succeed")
			desc, err := openCTFRepository(t, addedCTF, os.O_RDONLY).GetComponentVersion(ctx, componentName, componentVersion)
			r.NoError(err)
			r.Len(desc.Component.Resources, 1)
			r.Equal(manifestDigest, desc.Component.Resources[0].Digest, "ocm add cv should record the manifest digest")
			desc.Component.Resources[0].Digest = tc.digest.DeepCopy()

			sourceCTF := filepath.Join(tempdir, "source-ctf")
			r.NoError(openCTFRepository(t, sourceCTF, os.O_RDWR|os.O_CREATE).AddComponentVersion(ctx, desc))
			r.NoError(run("sign", "cv", cvRef(sourceCTF)), "signing the source should succeed")
			r.NoError(run("verify", "cv", cvRef(sourceCTF)), "verifying the source should succeed")

			previous := sourceCTF
			for _, hop := range []string{"first-hop-ctf", "second-hop-ctf"} {
				target := filepath.Join(tempdir, hop)

				err := run("transfer", "component-version", cvRef(previous), "ctf::"+target, "--copy-resources")
				if tc.transferFails {
					r.ErrorContains(err, "digest value mismatch", "the source read should reject the recorded digest")
					return
				}
				r.NoError(err, "transfer to %s should succeed", hop)
				if err := run("verify", "cv", cvRef(target)); tc.verifies {
					r.NoError(err, "the signature should still verify after the copy to %s", hop)
				} else {
					r.ErrorIs(err, algorithms.ErrDigestMismatch, "the replaced digest should break the signature after the copy to %s", hop)
					r.ErrorContains(err, "SIGNATURE VERIFICATION FAILED")
				}

				wantDigest := tc.wantDigest
				if wantDigest == nil {
					wantDigest = manifestDigest
				}
				res := ctfChartResource(t, ctx, target, componentName, componentVersion)
				r.Equal(wantDigest, res.Digest, "the copy to %s should record the manifest digest of the source chart", hop)
				var localBlob v2.LocalBlob
				r.NoError(v2.Scheme.Convert(res.Access, &localBlob), "the chart should be copied as a local blob")
				r.NotEqual(registry.ChartLayerMediaType, localBlob.MediaType, "the copy should be the OCI artifact, not the chart tgz")

				downloadDir := filepath.Join(tempdir, hop+"-downloaded")
				r.NoError(run("download", "resource", cvRef(target),
					"--identity", "name=mychart,version=0.1.0", "--output", downloadDir),
					"download from %s should succeed", hop)
				layout := internal.ParseHelmOCILayout(t, downloadDir)
				r.Equal(manifest, layout.Index.Manifests[0].Digest, "the copy to %s should keep the source manifest digest", hop)
				layout.AssertChartContentEquals(t, chartFile)
				layout.AssertProvContentEquals(t, provFile)
				previous = target
			}
		})
	}
}
