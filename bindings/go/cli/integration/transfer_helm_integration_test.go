package integration

import (
	"context"
	"crypto/x509"
	"encoding/json/v2"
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

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	"ocm.software/open-component-model/bindings/go/cli/integration/internal"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	helmaccessv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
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

		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, provFile)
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

		var ociAccess ociaccessv1.OCIImage
		r.NoError(ociaccess.Scheme.Convert(desc.Component.Resources[0].Access, &ociAccess),
			"resource access should be an OCI artifact")
		r.Contains(ociAccess.ImageReference, targetRef,
			"image reference should point to the target registry")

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

		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, provFile)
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

		var ociAccess ociaccessv1.OCIImage
		r.NoError(ociaccess.Scheme.Convert(desc.Component.Resources[0].Access, &ociAccess),
			"resource access should be an OCI artifact")
		r.Contains(ociAccess.ImageReference, targetRef,
			"image reference should point to the target registry")

		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, provFile)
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

		// Verify final registry has OCI artifact access
		finalRepo, err := createRepo(ctx, repoProvider, credentialResolver, &ociv1.Repository{BaseUrl: finalRef})
		r.NoError(err, "should be able to create final repository")

		finalDesc, err := finalRepo.GetComponentVersion(ctx, componentName, componentVersion)
		r.NoError(err, "should be able to retrieve component from final registry")
		r.Equal(componentName, finalDesc.Component.Name)
		r.Equal(componentVersion, finalDesc.Component.Version)
		r.Len(finalDesc.Component.Resources, 1)
		r.Equal("mychart", finalDesc.Component.Resources[0].Name)

		var ociAccess ociaccessv1.OCIImage
		r.NoError(ociaccess.Scheme.Convert(finalDesc.Component.Resources[0].Access, &ociAccess),
			"resource access should be an OCI artifact after second hop")
		r.Equal(fmt.Sprintf("%s/%s@sha256:%s", finalRef, "mychart:0.1.0", finalDesc.Component.Resources[0].Digest.Value), ociAccess.ImageReference,
			"image reference should point to the final registry, pinned to the uploaded digest")

		downloadAndVerifyResource(t, ctx, finalRef, componentName, componentVersion, cfgPath, chartFile, provFile)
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
		r.NotEmpty(localBlobAccess.ReferenceName, "image reference should not be empty")

		// No provenance file — pass empty string for originalProvPath
		downloadAndVerifyResource(t, ctx, targetRef, componentName, componentVersion, cfgPath, chartFile, "")
	})
}

// Test_Integration_Transfer_SignedHelmChart_CopyResources reproduces issue 1368: a signed
// component version with a chart from an HTTP chart repository is copied with
// --copy-resources into a CTF and still verifies, because `add cv` recorded the digest the
// chart has as an OCI artifact. The copy is checked against that digest, then copied once
// more, CTF to CTF.
func Test_Integration_Transfer_SignedHelmChart_CopyResources(t *testing.T) {
	t.Parallel()
	root := getRepoRootBasedOnGit(t)
	cfgPath := writeHelmSigningConfig(t)

	for _, tc := range []struct {
		name     string
		chartDir string
		prov     string
	}{
		{name: "chart with provenance", chartDir: "bindings/go/helm/testdata/provenance", prov: "mychart-0.1.0.tgz.prov"},
		{name: "chart without provenance", chartDir: "bindings/go/helm/testdata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			ctx := t.Context()
			chartDir := filepath.Join(root, tc.chartDir)
			chartFile := filepath.Join(chartDir, "mychart-0.1.0.tgz")
			provFile := ""
			if tc.prov != "" {
				provFile = filepath.Join(chartDir, tc.prov)
			}
			srv := newIndexedHelmChartRepoServer(t, chartDir)

			const componentName, componentVersion = "ocm.software/signed-helm-copy", "1.0.0"
			sourceCTF := addHelmComponentVersion(t, cfgPath, componentName, componentVersion, srv.URL, "")
			source := helmChartResource(t, sourceCTF, componentName, componentVersion)
			r.Equal(descriptor.OCIArtifactDigestV1, source.Digest.NormalisationAlgorithm)
			r.Equal("SHA-256", source.Digest.HashAlgorithm)
			created := ociCreatedLabel(t, source)
			_, err := time.Parse(time.RFC3339, created)
			r.NoError(err, "the label holds an RFC 3339 date")

			ref := func(ctfPath string) string {
				return fmt.Sprintf("ctf::%s//%s:%s", ctfPath, componentName, componentVersion)
			}
			r.NoError(runOCM(t, nil, "sign", "cv", ref(sourceCTF), "--config", cfgPath))

			copyAndVerify := func(from string) string {
				t.Helper()
				to := filepath.Join(t.TempDir(), "target-ctf")
				r.NoError(runOCM(t, nil, "transfer", "cv", ref(from), "ctf::"+to, "--copy-resources", "--config", cfgPath))
				r.NoError(runOCM(t, nil, "verify", "cv", ref(to), "--config", cfgPath), "the signature stays valid after the copy")

				target := helmChartResource(t, to, componentName, componentVersion)
				r.Equal(source.Digest, target.Digest, "the recorded digest is kept")
				r.Equal(created, ociCreatedLabel(t, target), "the creation date label is kept")
				assertStoredChartDigest(t, to, componentName, componentVersion, target)
				downloadAndVerifyResource(t, ctx, "ctf::"+to, componentName, componentVersion, cfgPath, chartFile, provFile)
				return to
			}
			first := copyAndVerify(sourceCTF)
			copyAndVerify(first)
		})
	}
}

// Test_Integration_Transfer_HelmChart_GenericDigest covers a component version whose chart
// digest is the hash of the .tgz (genericBlobDigest/v1), as OCM v1 and older OCM versions
// record it. A copy into an OCI artifact cannot keep that digest. Unsigned, the copy records
// the digest of the new OCI artifact. Signed, the conversion of the chart refuses to replace
// the digest, so the transfer with --copy-resources fails and writes no component version;
// without the flag the component version is transferred by reference and still verifies.
func Test_Integration_Transfer_HelmChart_GenericDigest(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	chartDir := filepath.Join(getRepoRootBasedOnGit(t), "bindings/go/helm/testdata/provenance")
	chart, err := os.ReadFile(filepath.Join(chartDir, "mychart-0.1.0.tgz"))
	r.NoError(err)
	srv := newIndexedHelmChartRepoServer(t, chartDir)
	cfgPath := writeHelmSigningConfig(t)

	const componentName, componentVersion = "ocm.software/helm-generic-digest", "1.0.0"
	pinned := fmt.Sprintf(`
    digest:
      hashAlgorithm: SHA-256
      normalisationAlgorithm: genericBlobDigest/v1
      value: %s`, godigest.FromBytes(chart).Encoded())
	sourceCTF := addHelmComponentVersion(t, cfgPath, componentName, componentVersion, srv.URL, pinned)
	source := helmChartResource(t, sourceCTF, componentName, componentVersion)
	r.Equal(&descriptor.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
		Value:                  godigest.FromBytes(chart).Encoded(),
	}, source.Digest, "a pinned digest is kept")
	for _, l := range source.Labels {
		r.NotEqual(helmaccessv1.LabelOCICreated, l.Name, "a genericBlobDigest/v1 digest gets no creation date label")
	}

	sourceRef := fmt.Sprintf("ctf::%s//%s:%s", sourceCTF, componentName, componentVersion)

	// Not a subtest: it must finish before the component version is signed.
	unsignedTarget := filepath.Join(t.TempDir(), "target-ctf")
	r.NoError(runOCM(t, nil, "transfer", "cv", sourceRef, "ctf::"+unsignedTarget, "--copy-resources", "--config", cfgPath),
		"an unsigned component version is copied")
	copied := helmChartResource(t, unsignedTarget, componentName, componentVersion)
	r.NotNil(copied.Digest)
	r.Equal(descriptor.OCIArtifactDigestV1, copied.Digest.NormalisationAlgorithm, "the copy records the digest of the new OCI artifact")

	r.NoError(runOCM(t, nil, "sign", "cv", sourceRef, "--config", cfgPath))

	t.Run("signed copy fails and writes no component version", func(t *testing.T) {
		r := require.New(t)
		target := filepath.Join(t.TempDir(), "target-ctf")
		targetRef := fmt.Sprintf("ctf::%s//%s:%s", target, componentName, componentVersion)
		err := runOCM(t, nil, "transfer", "cv", sourceRef, "ctf::"+target, "--copy-resources", "--config", cfgPath)
		r.ErrorContains(err, "covered by a signature")
		r.ErrorContains(err, "cannot keep")
		r.ErrorContains(err, "--copy-resources")
		r.Error(runOCM(t, nil, "get", "cv", targetRef, "--config", cfgPath), "the failed transfer writes no component version")
	})

	t.Run("transfer by reference verifies", func(t *testing.T) {
		r := require.New(t)
		target := filepath.Join(t.TempDir(), "target-ctf")
		targetRef := fmt.Sprintf("ctf::%s//%s:%s", target, componentName, componentVersion)
		r.NoError(runOCM(t, nil, "transfer", "cv", sourceRef, "ctf::"+target, "--config", cfgPath))
		r.NoError(runOCM(t, nil, "verify", "cv", targetRef, "--config", cfgPath))

		got := helmChartResource(t, target, componentName, componentVersion)
		r.Equal(source.Digest, got.Digest)
		var access helmaccessv1.Helm
		r.NoError(helmaccess.Scheme.Convert(got.Access, &access), "the resource keeps its helm access")
		r.Equal(srv.URL, access.HelmRepository)
	})
}

// newIndexedHelmChartRepoServer serves dir as a Helm chart repository: the files in dir and an
// index.yaml that lists mychart 0.1.0 with the digest of dir/mychart-0.1.0.tgz.
func newIndexedHelmChartRepoServer(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	chart, err := os.ReadFile(filepath.Join(dir, "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	index := fmt.Sprintf(`apiVersion: v1
entries:
  mychart:
  - apiVersion: v2
    name: mychart
    version: 0.1.0
    urls:
    - mychart-0.1.0.tgz
    digest: %s
`, godigest.FromBytes(chart).Encoded())
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/index.yaml" {
			_, _ = w.Write([]byte(index))
			return
		}
		files.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeHelmSigningConfig writes an OCM configuration with plain HTTP and a new RSA key pair for
// the default signature.
func writeHelmSigningConfig(t *testing.T) string {
	t.Helper()
	k := mustRSAKey(t)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&k.PublicKey)})
	cfg := fmt.Sprintf(`type: generic.config.ocm.software/v1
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
        public_key_pem: %q
        private_key_pem: %q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`, pubPEM, privPEM)
	cfgPath := filepath.Join(t.TempDir(), "ocmconfig.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	return cfgPath
}

// addHelmComponentVersion runs `ocm add cv` into a new CTF for a component version with one
// resource "mychart" that references mychart:0.1.0 in repoURL, and returns the CTF path. The
// digest processor runs; extra is appended to the resource in the constructor.
func addHelmComponentVersion(t *testing.T, cfgPath, componentName, componentVersion, repoURL, extra string) string {
	t.Helper()
	r := require.New(t)
	constructor := fmt.Sprintf(`components:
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
      helmChart: mychart:0.1.0%s
`, componentName, componentVersion, repoURL, extra)
	dir := t.TempDir()
	constructorPath := filepath.Join(dir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), 0o600))
	ctfPath := filepath.Join(dir, "source-ctf")
	r.NoError(runOCM(t, nil, "add", "cv", "--repository", "ctf::"+ctfPath, "--constructor", constructorPath, "--config", cfgPath))
	return ctfPath
}

// openCTFRepository opens the CTF at path read-only.
func openCTFRepository(t *testing.T, path string) *oci.Repository {
	t.Helper()
	r := require.New(t)
	fs, err := filesystem.NewFS(path, os.O_RDONLY)
	r.NoError(err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))), oci.WithTempDir(t.TempDir()))
	r.NoError(err)
	return repo
}

// helmChartResource returns the only resource of the component version in the CTF at path.
func helmChartResource(t *testing.T, path, componentName, componentVersion string) descriptor.Resource {
	t.Helper()
	r := require.New(t)
	desc, err := openCTFRepository(t, path).GetComponentVersion(t.Context(), componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	res := desc.Component.Resources[0]
	r.NotNil(res.Digest, "the resource has a digest")
	return res
}

// ociCreatedLabel returns the date of the helmaccessv1.LabelOCICreated label of res.
func ociCreatedLabel(t *testing.T, res descriptor.Resource) string {
	t.Helper()
	for _, l := range res.Labels {
		if l.Name == helmaccessv1.LabelOCICreated {
			var created string
			require.NoError(t, json.Unmarshal(l.Value, &created), "the label value is a JSON string")
			return created
		}
	}
	require.Failf(t, "label missing", "resource %q has no label %s", res.Name, helmaccessv1.LabelOCICreated)
	return ""
}

// assertStoredChartDigest checks that res is stored in the CTF at path as an OCI layout whose
// manifest has the digest res records.
func assertStoredChartDigest(t *testing.T, path, componentName, componentVersion string, res descriptor.Resource) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()
	stored, _, err := openCTFRepository(t, path).GetLocalResource(ctx, componentName, componentVersion, res.ToIdentity())
	r.NoError(err)
	store, err := ocitar.ReadOCILayout(ctx, stored)
	r.NoError(err)
	t.Cleanup(func() { _ = store.Close() })
	roots := store.MainArtifacts(ctx)
	r.Len(roots, 1)
	r.NoError(integrity.VerifyOCIArtifact(ctx, res.Digest, roots[0].Digest), "the copied artifact matches the recorded digest")
}
