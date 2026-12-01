package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/cli/integration/internal"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	testgit "ocm.software/open-component-model/bindings/go/internal/testutils/git"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func Test_Integration_AddComponentVersion_OCIRepository(t *testing.T) {
	r := require.New(t)
	t.Parallel()

	t.Logf("Starting OCI repository add component-version integration test")

	cases := []struct {
		name     string
		cfg      string
		external bool
	}{
		{
			name: "targeting defaults",
			cfg: `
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
  plainHTTP: true`,
		},
		{
			name: "targeting fallback resolvers",
			cfg: `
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
- type: ocm.config.ocm.software
  resolvers:
  - repository:
      type: OCIRepository
      hostname: %[1]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`,
			external: true,
		},
		{
			name: "targeting resolvers",
			cfg: `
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
- type: resolvers.config.ocm.software
  resolvers:
  - repository:
      type: OCIRepository/v1
      baseUrl: http://%[1]s:%[2]s
    componentNamePattern: "*"
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`,
			external: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup credentials and htpasswd
			registry, err := internal.CreateOCIRegistry(t)
			r.NoError(err)

			cfg := fmt.Sprintf(tc.cfg, registry.Host, registry.Port, registry.User, registry.Password)
			cfgPath := filepath.Join(t.TempDir(), "ocmconfig.yaml")
			r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))

			t.Logf("Generated config:\n%s", cfg)

			client := internal.CreateAuthClient(registry.RegistryAddress, registry.User, registry.Password)

			resolver, err := urlresolver.New(
				urlresolver.WithBaseURL(registry.RegistryAddress),
				urlresolver.WithPlainHTTP(true),
				urlresolver.WithBaseClient(client),
			)
			r.NoError(err)

			repo, err := oci.NewRepository(oci.WithResolver(resolver), oci.WithTempDir(t.TempDir()))
			r.NoError(err)

			t.Run("add component-version with plain OCI registry reference", func(t *testing.T) {
				r := require.New(t)

				componentName := "ocm.software/test-component"
				componentVersion := "v1.0.0"

				// Create constructor file
				var constructorContent string

				if tc.external {
					constructorContent = fmt.Sprintf(`
components:
- name: %[1]s
  version: %[2]s
  labels:
    - name: hello
      value: world
  provider:
    name: ocm.software
  componentReferences:
    - name: external
      version: %[2]s
      componentName: %[1]s-external
  resources:
  - name: test-resource
    version: v1.0.0
    type: plainText
    labels:
      - name: hello
        value: world
    input:
      type: utf8
      text: "Hello, World from OCI registry!"
- name: %[1]s-external
  version: %[2]s
  provider:
    name: ocm.software
  resources:
  - name: test-resource-2
    version: v1.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello, World from external registry!"
`, componentName, componentVersion)
				} else {
					constructorContent = fmt.Sprintf(`
components:
- name: %s
  version: %s
  labels:
    - name: hello
      value: world
  provider:
    name: ocm.software
  resources:
  - name: test-resource
    version: v1.0.0
    type: plainText
    labels:
      - name: hello
        value: world
    input:
      type: utf8
      text: "Hello, World from OCI registry!"
`, componentName, componentVersion)
				}

				constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
				r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

				// Test the add component-version command with plain OCI registry reference
				addCMD := cmd.New()
				addCMD.SetArgs([]string{
					"add",
					"component-version",
					"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
					"--constructor", constructorPath,
					"--config", cfgPath,
				})

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				r.NoError(addCMD.ExecuteContext(ctx), "add component-version should succeed with OCI registry")

				// Verify the component version was added by attempting to retrieve it
				desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
				r.NoError(err, "should be able to retrieve the added component version")
				r.Equal(componentName, desc.Component.Name)
				r.Equal(componentVersion, desc.Component.Version)
				r.Equal("ocm.software", desc.Component.Provider.Name)
				r.Len(desc.Component.Labels, 1)
				r.Equal("hello", desc.Component.Labels[0].Name)
				r.JSONEq("\"world\"", string(desc.Component.Labels[0].Value))
				r.Len(desc.Component.Resources, 1)
				r.Equal("test-resource", desc.Component.Resources[0].Name)
				r.Equal("v1.0.0", desc.Component.Resources[0].Version)
				r.Len(desc.Component.Resources[0].Labels, 1)
				r.Equal("hello", desc.Component.Resources[0].Labels[0].Name)
				r.JSONEq("\"world\"", string(desc.Component.Resources[0].Labels[0].Value))

				if tc.external {
					componentNameExternal := fmt.Sprintf("%s-external", componentName)
					descExternal, err := repo.GetComponentVersion(ctx, componentNameExternal, componentVersion)
					r.NoError(err, "should be able to retrieve the added component version")
					r.Equal(componentNameExternal, descExternal.Component.Name)
					r.Equal(componentVersion, descExternal.Component.Version)
					r.Equal("ocm.software", descExternal.Component.Provider.Name)
					r.Len(descExternal.Component.Resources, 1)
					r.Equal("test-resource-2", descExternal.Component.Resources[0].Name)
					r.Equal("v1.0.0", descExternal.Component.Resources[0].Version)
				}
			})

			t.Run("add component-version with explicit OCI type prefix", func(t *testing.T) {
				r := require.New(t)

				componentName := "ocm.software/explicit-oci-component"
				componentVersion := "v2.0.0"

				// Create constructor file
				constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: explicit-resource
    version: v2.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello from explicit OCI type!"
`, componentName, componentVersion)

				constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
				r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

				// Test with explicit oci:: prefix
				addCMD := cmd.New()
				addCMD.SetArgs([]string{
					"add",
					"component-version",
					"--repository", fmt.Sprintf("oci::http://%s", registry.RegistryAddress),
					"--constructor", constructorPath,
					"--config", cfgPath,
				})

				r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version should succeed with explicit OCI type")

				// Verify the component version was added
				desc, err := repo.GetComponentVersion(t.Context(), componentName, componentVersion)
				r.NoError(err, "should be able to retrieve the component version added with explicit OCI type")
				r.Equal(componentName, desc.Component.Name)
				r.Equal(componentVersion, desc.Component.Version)
			})

			t.Run("add component-version with HTTPS URL format", func(t *testing.T) {
				r := require.New(t)

				componentName := "ocm.software/https-component"
				componentVersion := "v3.0.0"

				// Create constructor file
				constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: https-resource
    version: v3.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello from HTTPS URL format!"
`, componentName, componentVersion)

				constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
				r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

				// Test with HTTPS URL format (will be treated as HTTP due to plain HTTP resolver)
				addCMD := cmd.New()
				addCMD.SetArgs([]string{
					"add",
					"component-version",
					"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
					"--constructor", constructorPath,
					"--config", cfgPath,
				})

				r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version should succeed with HTTPS URL format")

				// Verify the component version was added
				desc, err := repo.GetComponentVersion(t.Context(), componentName, componentVersion)
				r.NoError(err, "should be able to retrieve the component version added with HTTPS URL")
				r.Equal(componentName, desc.Component.Name)
				r.Equal(componentVersion, desc.Component.Version)
			})

			t.Run("add and get component-version with wget input", func(t *testing.T) {
				r := require.New(t)

				content := []byte("hello from wget input")
				fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = w.Write(content)
				}))
				t.Cleanup(fileSrv.Close)

				wgetComponentName := "ocm.software/wget-input-component"
				wgetComponentVersion := "v1.0.0"

				constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: remote-blob
    version: v1.0.0
    type: blob
    input:
      type: wget
      url: %s/artifact.bin
      mediaType: application/octet-stream
`, wgetComponentName, wgetComponentVersion, fileSrv.URL)

				constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
				r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

				// add: the wget input downloads the resource and stores it as a local blob.
				addCMD := cmd.New()
				addCMD.SetArgs([]string{
					"add",
					"component-version",
					"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
					"--constructor", constructorPath,
					"--config", cfgPath,
				})
				r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version should succeed with wget input")

				// Verify the downloaded bytes were stored locally.
				desc, err := repo.GetComponentVersion(t.Context(), wgetComponentName, wgetComponentVersion)
				r.NoError(err)
				r.Len(desc.Component.Resources, 1)
				res := desc.Component.Resources[0]
				r.Equal("remote-blob", res.Name)

				blobData, _, err := repo.GetLocalResource(t.Context(), wgetComponentName, wgetComponentVersion, res.ToIdentity())
				r.NoError(err)
				rc, err := blobData.ReadCloser()
				r.NoError(err)
				defer func() { r.NoError(rc.Close()) }()
				got, err := io.ReadAll(rc)
				r.NoError(err)
				r.Equal(content, got)

				// get: read the wget-sourced component version back through the CLI.
				output := new(bytes.Buffer)
				getCMD := cmd.New()
				getCMD.SetOut(output)
				getCMD.SetArgs([]string{
					"get",
					"component-version",
					fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, wgetComponentName, wgetComponentVersion),
					"--config", cfgPath,
					"--output", "json",
				})
				r.NoError(getCMD.ExecuteContext(t.Context()), "get component-version should succeed for wget-sourced component")

				out := output.String()
				r.Contains(out, wgetComponentName, "output should contain the component name")
				r.Contains(out, wgetComponentVersion, "output should contain the component version")
				r.Contains(out, "remote-blob", "output should contain the wget-sourced resource")
			})
		})
	}
}

func Test_Integration_AddComponentVersion_CTFRepository(t *testing.T) {
	t.Parallel()

	t.Run("add component-version with CTF archive path", func(t *testing.T) {
		r := require.New(t)

		componentName := "ocm.software/ctf-component"
		componentVersion := "v1.0.0"

		// Create constructor file
		constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: ctf-resource
    version: v1.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello from CTF archive!"
`, componentName, componentVersion)

		constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
		r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

		// Test with CTF archive path
		ctfArchivePath := filepath.Join(t.TempDir(), "test-archive")
		addCMD := cmd.New()
		addCMD.SetArgs([]string{
			"add",
			"component-version",
			"--repository", ctfArchivePath,
			"--constructor", constructorPath,
		})

		r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version should succeed with CTF archive")

		// Verify the archive was created
		_, err := os.Stat(ctfArchivePath)
		r.NoError(err, "CTF archive should be created")
	})

	t.Run("add component-version with explicit CTF type prefix", func(t *testing.T) {
		r := require.New(t)

		componentName := "ocm.software/explicit-ctf-component"
		componentVersion := "v2.0.0"

		// Create constructor file
		constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: explicit-ctf-resource
    version: v2.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello from explicit CTF type!"
`, componentName, componentVersion)

		constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
		r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

		// Test with explicit ctf:: prefix
		ctfArchivePath := filepath.Join(t.TempDir(), "explicit-archive")
		addCMD := cmd.New()
		addCMD.SetArgs([]string{
			"add",
			"component-version",
			"--repository", fmt.Sprintf("ctf::%s", ctfArchivePath),
			"--constructor", constructorPath,
		})

		r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version should succeed with explicit CTF type")

		// Verify the archive was created
		_, err := os.Stat(ctfArchivePath)
		r.NoError(err, "CTF archive should be created with explicit type")
	})
}

func Test_Integration_AddComponentVersion_UnknownAccessType(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	componentName := "ocm.software/unknown-access-component"
	componentVersion := "v1.0.0"

	// The access type is not known to the CLI, so no digest processor can be resolved for it.
	// Adding the component version must still succeed and keep the access as specified.
	constructorContent := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: mycustomresource
    version: v1.0.0
    type: blob
    access:
      type: MyCustomAccessType/v1
      url: my.custom.domain.com/access
`, componentName, componentVersion)

	tempDir := t.TempDir()
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add cv with an access type unknown to ocm should succeed")

	fs, err := filesystem.NewFS(ctfDir, os.O_RDONLY)
	r.NoError(err)
	archive := ctf.NewFileSystemCTF(fs)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err)

	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)

	resource := desc.Component.Resources[0]
	r.Equal("mycustomresource", resource.Name)
	r.Equal(descriptor.ExternalRelation, resource.Relation)
	r.NotNil(resource.Access)
	r.Equal("MyCustomAccessType/v1", resource.Access.GetType().String())
	r.Nil(resource.Digest, "a resource without a digest processor must be stored without a digest")
}

func Test_Integration_HelmInput_LocalPath(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	root := getRepoRootBasedOnGit(t)
	chartPath := filepath.Join(root, "bindings/go/helm/testdata/mychart")

	componentName := "ocm.software/helm-input-local"
	componentVersion := "0.1.0"

	constructor := fmt.Sprintf(`components:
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
      path: mychart
`, componentName, componentVersion)

	tempDir := t.TempDir()
	r.NoError(os.CopyFS(filepath.Join(tempDir, "mychart"), os.DirFS(chartPath)))
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add cv with local helm input should succeed")

	// Download the resource from the CTF to verify it was stored correctly
	downloadDir := filepath.Join(tempDir, "downloaded")
	componentRef := fmt.Sprintf("ctf::%s//%s:%s", ctfDir, componentName, componentVersion)
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		componentRef,
		"--identity", "name=mychart,version=0.1.0",
		"--output", downloadDir,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource from CTF should succeed")

	layout := internal.ParseHelmOCILayout(t, downloadDir)
	layout.AssertHelmChartLayer(t)
}

// Test_Integration_HelmAccess_DigestProcessor checks the digest `add cv` records for a chart
// in an HTTP chart repository. A new component version gets the digest the chart has as an
// OCI artifact and the label with the creation date of that artifact. A digest pinned in the
// constructor as the hash of the .tgz, as an old component version records it, is verified
// and kept.
func Test_Integration_HelmAccess_DigestProcessor(t *testing.T) {
	t.Parallel()

	// Serve the test chart and an index.yaml from a local HTTP server.
	// The digest is the SHA-256 of mychart-0.1.0.tgz as recorded in the index.
	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata")
	chartDigest := "c68fb36429431f1bf40e539e52d93e49d41b7ab9a6eaceba43e103ca7043bfcb"

	indexYAML := fmt.Sprintf(`apiVersion: v1
entries:
  mychart:
    - urls:
        - mychart-0.1.0.tgz
      name: mychart
      version: 0.1.0
      digest: "sha256:%s"
      apiVersion: v2
generated: "2024-01-01T00:00:00.000000000Z"
`, chartDigest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = w.Write([]byte(indexYAML))
		default:
			http.FileServer(http.Dir(chartDir)).ServeHTTP(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	componentName := "ocm.software/helm-access-digest"
	componentVersion := "0.1.0"

	for _, tc := range []struct {
		name   string
		digest string
		assert func(r *require.Assertions, resource descriptor.Resource)
	}{
		{
			name: "new component version records the OCI artifact digest",
			assert: func(r *require.Assertions, resource descriptor.Resource) {
				r.Equal("SHA-256", resource.Digest.HashAlgorithm)
				r.Equal(descriptor.OCIArtifactDigestV1, resource.Digest.NormalisationAlgorithm)
				r.NotEqual(chartDigest, resource.Digest.Value, "the digest is not the hash of the .tgz")
				created := ociCreatedLabel(t, resource)
				_, err := time.Parse(time.RFC3339, created)
				r.NoError(err, "the label holds an RFC 3339 date")
			},
		},
		{
			name: "old component version keeps the pinned .tgz digest",
			digest: fmt.Sprintf(`
    digest:
      hashAlgorithm: SHA-256
      normalisationAlgorithm: genericBlobDigest/v1
      value: %s`, chartDigest),
			assert: func(r *require.Assertions, resource descriptor.Resource) {
				r.Equal(&descriptor.Digest{
					HashAlgorithm:          "SHA-256",
					NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
					Value:                  chartDigest,
				}, resource.Digest)
				r.Empty(resource.Labels, "a genericBlobDigest/v1 digest gets no creation date label")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			ctx := t.Context()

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
      helmChart: mychart:0.1.0%s
`, componentName, componentVersion, srv.URL, tc.digest)

			tempDir := t.TempDir()
			constructorPath := filepath.Join(tempDir, "constructor.yaml")
			r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

			ctfDir := filepath.Join(tempDir, "ctf")
			// The chart server runs without TLS, and an http:// URL alone no longer selects plain HTTP.
			cfgPath := filepath.Join(tempDir, "ocmconfig.yaml")
			r.NoError(os.WriteFile(cfgPath, []byte(`type: generic.config.ocm.software/v1
configurations:
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`), os.ModePerm))

			addCMD := cmd.New()
			addCMD.SetArgs([]string{
				"add",
				"component-version",
				"--repository", fmt.Sprintf("ctf::%s", ctfDir),
				"--constructor", constructorPath,
				"--config", cfgPath,
			})
			r.NoError(addCMD.ExecuteContext(ctx), "add cv with helm access should succeed and trigger digest processor")

			// Open the CTF and verify the resource has a digest set by the Helm digest processor.
			fs, err := filesystem.NewFS(ctfDir, os.O_RDONLY)
			r.NoError(err)
			archive := ctf.NewFileSystemCTF(fs)
			repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
			r.NoError(err)

			desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
			r.NoError(err)
			r.Len(desc.Component.Resources, 1)

			resource := desc.Component.Resources[0]
			r.Equal("mychart", resource.Name)
			r.NotNil(resource.Digest, "helm digest processor should have set a digest on the resource")
			tc.assert(r, resource)
		})
	}
}

func Test_Integration_HelmInput_RemoteRepository(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	// Serve the test chart from a local HTTP server
	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	srv := httptest.NewServer(http.FileServer(http.Dir(chartDir)))
	t.Cleanup(srv.Close)

	componentName := "ocm.software/helm-input-remote"
	componentVersion := "0.1.0"

	constructor := fmt.Sprintf(`components:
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
      helmRepository: %s/mychart-0.1.0.tgz
`, componentName, componentVersion, srv.URL)

	tempDir := t.TempDir()
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

	ctfDir := filepath.Join(tempDir, "ctf")
	// The chart server runs without TLS, and an http:// URL alone no longer selects plain HTTP.
	cfgPath := filepath.Join(tempDir, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(`type: generic.config.ocm.software/v1
configurations:
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`), os.ModePerm))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
		"--config", cfgPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add cv with remote helm input should succeed")

	// Download the resource from the CTF to verify it was stored correctly
	downloadDir := filepath.Join(tempDir, "downloaded")
	componentRef := fmt.Sprintf("ctf::%s//%s:%s", ctfDir, componentName, componentVersion)
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		componentRef,
		"--identity", "name=mychart,version=0.1.0",
		"--output", downloadDir,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource from CTF should succeed")

	layout := internal.ParseHelmOCILayout(t, downloadDir)
	layout.AssertHelmChartLayer(t)
}

// Test_Integration_AddComponentVersion_HelmAccess verifies that a component version
// with a helm access resource (remote chart reference) can be added to an OCI registry.
// This exercises the Helm ResourceRepository plugin for resolving helm access types.
func Test_Integration_AddComponentVersion_HelmAccess(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	_, err := os.Stat(filepath.Join(chartDir, "mychart-0.1.0.tgz"))
	r.NoError(err, "test helm chart should exist")

	srv := httptest.NewServer(http.FileServer(http.Dir(chartDir)))
	t.Cleanup(srv.Close)

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)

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
  plainHTTP: true`, registry.Host, registry.Port, registry.User, registry.Password)

	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))

	componentName := "ocm.software/helm-access-add-cv"
	componentVersion := "v1.0.0"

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
      helmChart: mychart-0.1.0.tgz
`, componentName, componentVersion, srv.URL)

	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
		"--constructor", constructorPath,
		"--config", cfgPath,
		"--skip-reference-digest-processing",
	})

	addCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r.NoError(addCMD.ExecuteContext(addCtx), "add cv with helm access to OCI registry should succeed")

	// Verify the component version was added by retrieving it
	client := internal.CreateAuthClient(registry.RegistryAddress, registry.User, registry.Password)
	resolver, err := urlresolver.New(
		urlresolver.WithBaseURL(registry.RegistryAddress),
		urlresolver.WithPlainHTTP(true),
		urlresolver.WithBaseClient(client),
	)
	r.NoError(err)

	repo, err := oci.NewRepository(oci.WithResolver(resolver), oci.WithTempDir(t.TempDir()))
	r.NoError(err)

	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err, "should be able to retrieve the added component version")
	r.Equal(componentName, desc.Component.Name)
	r.Equal(componentVersion, desc.Component.Version)
	r.Len(desc.Component.Resources, 1)
	r.Equal("mychart", desc.Component.Resources[0].Name)
	r.Equal("0.1.0", desc.Component.Resources[0].Version)
	r.Equal("helmChart", desc.Component.Resources[0].Type)
	r.Equal("helm/v1", desc.Component.Resources[0].Access.GetType().String())
}

// Test_Integration_AddComponentVersion_WgetAccess verifies that a resource declaring a wget
// access directly in the constructor (no input method) can be added to an OCI registry and
// that the access is then resolved and downloaded via the wget resource repository plugin.
func Test_Integration_AddComponentVersion_WgetAccess(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	content := []byte("hello from wget access")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(content)
	}))
	t.Cleanup(srv.Close)

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)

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
  plainHTTP: true`, registry.Host, registry.Port, registry.User, registry.Password)
	cfgPath := filepath.Join(t.TempDir(), "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))

	const componentName = "ocm.software/wget-access-component"
	const componentVersion = "v1.0.0"

	// The resource declares a wget access directly, not an input method.
	constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: remote-blob
    version: v1.0.0
    type: blob
    access:
      type: wget/v1
      url: %s/artifact.bin
      mediaType: application/octet-stream
`, componentName, componentVersion, srv.URL)
	constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
		"--constructor", constructorPath,
		"--config", cfgPath,
	})
	addCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r.NoError(addCMD.ExecuteContext(addCtx), "add cv with wget access should succeed")

	// The access is recorded as-is; the resource keeps its wget access spec.
	repo := registry.Connect(t)
	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	res := desc.Component.Resources[0]
	r.Equal("remote-blob", res.Name)
	r.NotNil(res.Access, "resource should carry a wget access spec")
	r.Equal("wget/v1", res.Access.GetType().String())

	// The wget digest processor fetched the content once at add time and set the digest.
	r.NotNil(res.Digest, "wget digest processor should have set a digest")
	r.Equal("SHA-256", res.Digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)
	r.Equal(godigest.FromBytes(content).Encoded(), res.Digest.Value,
		"digest value must be the SHA-256 of the served content")

	// download resource resolves the wget access via the registered wget resource repository.
	output := filepath.Join(t.TempDir(), "downloaded")
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, componentName, componentVersion),
		"--identity", "name=remote-blob,version=v1.0.0",
		"--output", output,
		"--config", cfgPath,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource should resolve the wget access")

	outputBlob, err := filesystem.GetBlobFromOSPath(output)
	r.NoError(err)
	dataStream, err := outputBlob.ReadCloser()
	r.NoError(err)
	t.Cleanup(func() { r.NoError(dataStream.Close()) })
	data, err := io.ReadAll(dataStream)
	r.NoError(err)
	r.Equal(content, data, "downloaded content should match what the wget access points at")

	// get component-version reads the wget-access component back through the CLI.
	getOutput := new(bytes.Buffer)
	getCMD := cmd.New()
	getCMD.SetOut(getOutput)
	getCMD.SetArgs([]string{
		"get",
		"component-version",
		fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, componentName, componentVersion),
		"--config", cfgPath,
		"--output", "json",
	})
	r.NoError(getCMD.ExecuteContext(ctx), "get component-version should succeed for the wget-access component")

	out := getOutput.String()
	r.Contains(out, componentName, "output should contain the component name")
	r.Contains(out, "remote-blob", "output should contain the resource")
	r.Contains(out, "wget/v1", "output should contain the wget access type")
}

// Test_Integration_AddComponentVersion_GitHubAccess verifies that a resource
// declaring a GitHub access directly in the constructor can be added to an
// OCI registry, and that the access is then resolved and downloaded via the
// github resource repository and digest processor the CLI registers.
//
// This test talks to live github.com — the same repository the binding-level
// integration test uses — so it needs network access and is subject to
// GitHub's rate limits. Set GITHUB_TOKEN to lift the anonymous 60/hour cap.
func Test_Integration_AddComponentVersion_GitHubAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	r := require.New(t)
	ctx := t.Context()

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)
	cfgPath := internal.CreateOCMConfigForGitHub(t, registry)

	// addResource adds a component version with one github resource, pinned by
	// the given access field — "commit" or "ref" — and returns it as stored.
	addResource := func(t *testing.T, componentName, pinField, pinValue string) descriptor.Resource {
		t.Helper()
		r := require.New(t)

		constructor := fmt.Sprintf(`
components:
- name: %s
  version: v1.0.0
  provider:
    name: ocm.software
  resources:
  - name: repo-archive
    version: v1.0.0
    type: blob
    access:
      type: GitHub/v1
      repoUrl: %s
      %s: %s
`, componentName, internal.GitHubRepoURL, pinField, pinValue)
		constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
		r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

		// Generous timeout: adding runs the digest processor, which downloads
		// the full repository archive purely to hash it.
		addCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		addCMD := cmd.New()
		addCMD.SetArgs([]string{
			"add", "component-version",
			"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
			"--constructor", constructorPath,
			"--config", cfgPath,
		})
		r.NoError(addCMD.ExecuteContext(addCtx), "add cv with github access should succeed")

		desc, err := registry.Connect(t).GetComponentVersion(ctx, componentName, "v1.0.0")
		r.NoError(err)
		r.Len(desc.Component.Resources, 1)

		res := desc.Component.Resources[0]
		r.NotNil(res.Access, "resource should carry a github access spec")
		r.Equal("GitHub/v1", res.Access.GetType().String())
		r.NotNil(res.Digest, "github digest processor should have set a digest")
		r.Equal("SHA-256", res.Digest.HashAlgorithm)
		r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)
		return res
	}

	t.Run("commit-pinned access", func(t *testing.T) {
		r := require.New(t)

		const componentName = "ocm.software/github-access-component"
		res := addResource(t, componentName, "commit", internal.GitHubCommit)

		dlCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		output := filepath.Join(t.TempDir(), "archive.tgz")
		downloadCMD := cmd.New()
		downloadCMD.SetArgs([]string{
			"download", "resource",
			fmt.Sprintf("http://%s//%s:v1.0.0", registry.RegistryAddress, componentName),
			"--identity", "name=repo-archive,version=v1.0.0",
			"--output", output,
			"--extraction-policy", "disable",
			"--config", cfgPath,
		})
		r.NoError(downloadCMD.ExecuteContext(dlCtx), "download resource should resolve the github access")

		internal.AssertGitHubArchiveAtCommit(t, output)

		// The recorded digest must be the digest of the exact bytes the download
		// serves. Computed, not hardcoded: GitHub generates the archive.
		archive, err := os.ReadFile(output)
		r.NoError(err)
		r.Equal(godigest.FromBytes(archive).Encoded(), res.Digest.Value,
			"recorded digest must be the generic blob digest of the downloaded archive")
	})

	t.Run("ref-only access is pinned to a commit by the digest processor", func(t *testing.T) {
		r := require.New(t)

		res := addResource(t, "ocm.software/github-ref-component", "ref", internal.GitHubRef)

		// Decode the stored access as plain fields rather than importing the
		// github binding, keeping this test black-box like its wget sibling.
		raw, err := json.Marshal(res.Access, runtime.JSONOptions)
		r.NoError(err)
		var stored map[string]string
		r.NoError(json.Unmarshal(raw, &stored))

		r.Equal(internal.GitHubCommit, stored["commit"],
			"the digest processor must resolve the ref and pin the commit it points at")
		r.Equal(internal.GitHubRef, stored["ref"],
			"the ref stays informational next to the pinned commit")
	})
}

// Test_Integration_AddComponentVersion_S3Access verifies that a resource declaring an S3
// access directly in the constructor is recorded as-is, that the s3 digest processor hashes
// the object, and that the access is then resolved and downloaded via the s3 resource
// repository with typed S3Credentials/v1 from the ocm config.
func Test_Integration_AddComponentVersion_S3Access(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	const bucket, objectKey = "access-bucket", "path/to/artifact.txt"
	content := []byte("hello from s3 access")

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)
	endpoint, cfgPath := startS3WithObject(t, registry, bucket, objectKey, content)

	const componentName = "ocm.software/s3-access-component"
	const componentVersion = "v1.0.0"

	// The resource declares an s3 access directly, not an input method.
	constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: remote-blob
    version: v1.0.0
    type: blob
    relation: external
    access:
      type: S3/v2
      endpoint: %s
      usePathStyle: true
      region: us-east-1
      bucketName: %s
      objectKey: %s
      mediaType: text/plain
`, componentName, componentVersion, endpoint, bucket, objectKey)
	constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
		"--constructor", constructorPath,
		"--config", cfgPath,
	})
	addCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	r.NoError(addCMD.ExecuteContext(addCtx), "add cv with s3 access should succeed")

	// The access is recorded as-is; the resource keeps its s3 access spec.
	repo := registry.Connect(t)
	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	res := desc.Component.Resources[0]
	r.Equal("remote-blob", res.Name)
	r.NotNil(res.Access, "resource should carry an s3 access spec")
	r.Equal("S3/v2", res.Access.GetType().String())

	// The s3 digest processor fetched the object once at add time and set the digest.
	r.NotNil(res.Digest, "s3 digest processor should have set a digest")
	r.Equal("SHA-256", res.Digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)
	r.Equal(godigest.FromBytes(content).Encoded(), res.Digest.Value,
		"digest value must be the SHA-256 of the object")

	// download resource resolves the s3 access via the registered s3 resource repository.
	output := filepath.Join(t.TempDir(), "downloaded")
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, componentName, componentVersion),
		"--identity", "name=remote-blob,version=v1.0.0",
		"--output", output,
		"--config", cfgPath,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource should resolve the s3 access")

	outputBlob, err := filesystem.GetBlobFromOSPath(output)
	r.NoError(err)
	r.Equal(content, readAllFromBlob(t, outputBlob), "downloaded content should match the object in the bucket")

	// get component-version reads the s3-access component back through the CLI.
	getOutput := new(bytes.Buffer)
	getCMD := cmd.New()
	getCMD.SetOut(getOutput)
	getCMD.SetArgs([]string{
		"get",
		"component-version",
		fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, componentName, componentVersion),
		"--config", cfgPath,
		"--output", "json",
	})
	r.NoError(getCMD.ExecuteContext(ctx), "get component-version should succeed for the s3-access component")

	out := getOutput.String()
	r.Contains(out, componentName, "output should contain the component name")
	r.Contains(out, "remote-blob", "output should contain the resource")
	r.Contains(out, "S3/v2", "output should contain the s3 access type")
}

// Test_Integration_S3Input verifies that an S3 input reads the object from the bucket with
// typed S3Credentials/v1 from the ocm config and stores it as a local blob.
func Test_Integration_S3Input(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	const bucket, objectKey = "input-bucket", "path/to/artifact.txt"
	content := []byte("hello from s3 input")

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)
	endpoint, cfgPath := startS3WithObject(t, registry, bucket, objectKey, content)

	const componentName = "ocm.software/s3-input-component"
	const componentVersion = "v1.0.0"

	constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: remote-blob
    version: v1.0.0
    type: blob
    input:
      type: S3/v2
      endpoint: %s
      usePathStyle: true
      region: us-east-1
      bucketName: %s
      objectKey: %s
      mediaType: text/plain
`, componentName, componentVersion, endpoint, bucket, objectKey)
	constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	// add: the s3 input reads the object and stores it as a local blob.
	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
		"--constructor", constructorPath,
		"--config", cfgPath,
	})
	addCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	r.NoError(addCMD.ExecuteContext(addCtx), "add cv with s3 input should succeed")

	repo := registry.Connect(t)
	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	res := desc.Component.Resources[0]
	r.Equal("remote-blob", res.Name)

	blobData, _, err := repo.GetLocalResource(ctx, componentName, componentVersion, res.ToIdentity())
	r.NoError(err)
	r.Equal(content, readAllFromBlob(t, blobData), "local blob should hold the object from the bucket")
}

// Test_Integration_AddComponentVersion_GitAccess verifies that a resource declaring a Git
// access with a ref directly in the constructor is pinned to a commit and hashed by the git
// digest processor, and that the access is then resolved and downloaded via the git resource
// repository as a gzip-compressed tar of that commit.
func Test_Integration_AddComponentVersion_GitAccess(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)
	cfgPath, err := internal.CreateOCMConfigForRegistry(t, []internal.ConfigOpts{{
		Host: registry.Host, Port: registry.Port, User: registry.User, Password: registry.Password,
	}})
	r.NoError(err)

	// Git/v1 accesses reject local paths, so the test serves a local repository over HTTP.
	repoDir, commit := createGitRepository(t)
	repoURL := testgit.Serve(t, repoDir)

	const componentName = "ocm.software/git-access-component"
	const componentVersion = "v1.0.0"

	constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: repo-archive
    version: v1.0.0
    type: blob
    relation: external
    access:
      type: Git/v1
      repository: %s
      ref: main
`, componentName, componentVersion, repoURL)
	constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add",
		"component-version",
		"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
		"--constructor", constructorPath,
		"--config", cfgPath,
	})
	addCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	r.NoError(addCMD.ExecuteContext(addCtx), "add cv with git access should succeed")

	repo := registry.Connect(t)
	desc, err := repo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	res := desc.Component.Resources[0]
	r.Equal("repo-archive", res.Name)
	r.NotNil(res.Access, "resource should carry a git access spec")
	r.Equal("Git/v1", res.Access.GetType().String())
	r.NotNil(res.Digest, "git digest processor should have set a digest")
	r.Equal("SHA-256", res.Digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)

	// Decode the stored access as plain fields rather than importing the git binding,
	// keeping this test black-box like its github sibling.
	raw, err := json.Marshal(res.Access, runtime.JSONOptions)
	r.NoError(err)
	var stored map[string]string
	r.NoError(json.Unmarshal(raw, &stored))
	r.Equal(commit, stored["commit"], "the digest processor must resolve the ref and pin the commit it points at")
	r.Equal("main", stored["ref"], "the digest processor leaves the ref as authored, it does not expand a short name")

	// download resource resolves the git access via the registered git resource repository.
	output := filepath.Join(t.TempDir(), "archive.tgz")
	downloadCMD := cmd.New()
	downloadCMD.SetArgs([]string{
		"download",
		"resource",
		fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, componentName, componentVersion),
		"--identity", "name=repo-archive,version=v1.0.0",
		"--output", output,
		"--extraction-policy", "disable",
		"--config", cfgPath,
	})
	r.NoError(downloadCMD.ExecuteContext(ctx), "download resource should resolve the git access")

	archive, err := os.ReadFile(output)
	r.NoError(err)
	r.Equal(godigest.FromBytes(archive).Encoded(), res.Digest.Value,
		"recorded digest must be the generic blob digest of the downloaded archive")

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	r.NoError(err)
	defer func() { r.NoError(gz.Close()) }()
	tr := tar.NewReader(gz)
	files := map[string]string{}
	var history []string
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		r.NoError(err)
		if header.Name == ".git" || strings.HasPrefix(header.Name, ".git/") {
			history = append(history, header.Name)
			continue
		}
		content, err := io.ReadAll(tr)
		r.NoError(err)
		files[header.Name] = string(content)
	}
	r.Equal(map[string]string{"README.md": "hello from git access\n"}, files)
	r.Contains(history, ".git/HEAD", "the archive carries the commit history")
}

// Test_Integration_AddComponentVersion_GitAccess_LocalRejected verifies that add cv
// rejects a Git access whose repository resolves to a local path (file:// or plain path).
// Consumption of existing component versions that carry a local git access is unaffected;
// see Test_Integration_Transfer_Git for end-to-end transfer/download coverage.
func Test_Integration_AddComponentVersion_GitAccess_LocalRejected(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	registry, err := internal.CreateOCIRegistry(t)
	r.NoError(err)
	cfgPath, err := internal.CreateOCMConfigForRegistry(t, []internal.ConfigOpts{{
		Host: registry.Host, Port: registry.Port, User: registry.User, Password: registry.Password,
	}})
	r.NoError(err)

	repoDir, _ := createGitRepository(t)

	const componentName = "ocm.software/git-access-component"
	const componentVersion = "v1.0.0"

	for _, tc := range []struct {
		name, repository string
	}{
		{name: "file:// URL", repository: "file://" + repoDir},
		{name: "plain path", repository: repoDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)

			constructorContent := fmt.Sprintf(`
components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: repo-archive
    version: v1.0.0
    type: blob
    relation: external
    access:
      type: Git/v1
      repository: %s
      ref: main
`, componentName, componentVersion, tc.repository)
			constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
			r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

			addCMD := cmd.New()
			addCMD.SetArgs([]string{
				"add",
				"component-version",
				"--repository", fmt.Sprintf("http://%s", registry.RegistryAddress),
				"--constructor", constructorPath,
				"--config", cfgPath,
			})
			addCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			err := addCMD.ExecuteContext(addCtx)
			r.Error(err, "add cv with a local git access must be rejected")
			r.ErrorContains(err, "local git repository",
				"error must explain that a local repository is not allowed at creation time")
		})
	}
}

// startS3WithObject starts RustFS holding content at bucket/key and writes an ocmconfig
// with typed S3Credentials/v1 for it next to the registry credentials. It returns the
// S3 endpoint and the config path.
func createGitRepository(t *testing.T) (dir, commit string) {
	t.Helper()
	r := require.New(t)
	git, err := exec.LookPath("git")
	r.NoError(err, "git binary should be available in PATH to create the git access repository")

	dir = t.TempDir()
	run := func(args ...string) string {
		args = append([]string{"-C", dir, "-c", "user.name=ocm", "-c", "user.email=ocm@example.invalid", "-c", "commit.gpgsign=false"}, args...)
		out, err := exec.CommandContext(t.Context(), git, args...).CombinedOutput()
		r.NoError(err, string(out))
		return strings.TrimSpace(string(out))
	}

	run("init", "-q", "-b", "main")
	r.NoError(os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello from git access\n"), 0o600))
	run("add", "README.md")
	run("commit", "-q", "-m", "initial")

	return dir, run("rev-parse", "HEAD")
}

func startS3WithObject(t *testing.T, registry *internal.OCIRegistry, bucket, key string, content []byte) (endpoint, cfgPath string) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()

	const s3AccessKey, s3SecretKey = "ocm-test", "ocm-test-secret"
	container, err := testcontainers.Run(ctx, "rustfs/rustfs:1.0.0-rc.6",
		testcontainers.WithExposedPorts("9000/tcp"),
		testcontainers.WithEnv(map[string]string{"RUSTFS_ACCESS_KEY": s3AccessKey, "RUSTFS_SECRET_KEY": s3SecretKey}),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/health/ready").WithPort("9000/tcp")),
	)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(testcontainers.TerminateContainer(container)) })
	hostPort, err := container.PortEndpoint(ctx, "9000/tcp", "")
	r.NoError(err)
	host, port, err := net.SplitHostPort(hostPort)
	r.NoError(err)
	endpoint = "http://" + hostPort

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(awscreds.NewStaticCredentialsProvider(s3AccessKey, s3SecretKey, "")),
	)
	r.NoError(err)
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	})
	_, err = client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: &bucket})
	r.NoError(err)
	_, err = client.PutObject(ctx, &awss3.PutObjectInput{Bucket: &bucket, Key: &key, Body: bytes.NewReader(content)})
	r.NoError(err)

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
  - identity:
      type: S3
      hostname: %[5]q
      port: %[6]q
      scheme: http
    credentials:
    - type: S3Credentials/v1
      accessKeyId: %[7]q
      secretAccessKey: %[8]q
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true`, registry.Host, registry.Port, registry.User, registry.Password, host, port, s3AccessKey, s3SecretKey)
	cfgPath = filepath.Join(t.TempDir(), "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfgPath, []byte(cfg), os.ModePerm))
	return endpoint, cfgPath
}

func Test_Integration_AddComponentVersion_SpecificationValidation(t *testing.T) {
	t.Parallel()

	componentName := "ocm.software/validation-component"
	componentVersion := "v1.0.0"

	// Every constructor declares a valid resource before the resource under test, so that a rejected
	// component version proves that the constructor refused all of it instead of writing the valid part.
	cases := []struct {
		name           string
		resource       string
		expectedErrors []string
	}{
		{
			name: "access of a known type without a required field",
			resource: `  - name: myimage
    version: v1.0.0
    type: ociImage
    access:
      type: ociArtifact/v1
`,
			expectedErrors: []string{
				`resource "name=myimage,version=v1.0.0"`,
				`access specification: type "ociArtifact/v1" is invalid: imageReference is required`,
			},
		},
		{
			name: "input of a known type without a required field",
			resource: `  - name: myfile
    version: v1.0.0
    type: blob
    input:
      type: file/v1
`,
			expectedErrors: []string{
				`input specification: type "file/v1" is invalid: path is required`,
			},
		},
		{
			name: "access of a known type with a malformed field",
			resource: `  - name: myarchive
    version: v1.0.0
    type: blob
    access:
      type: Wget/v1
      url: ftp://my.custom.domain.com/archive.tar.gz
`,
			expectedErrors: []string{
				`access specification: type "Wget/v1" is invalid: url must use the http or https scheme`,
			},
		},
		{
			name: "access of a known type with a field of the wrong type",
			resource: `  - name: myarchive
    version: v1.0.0
    type: blob
    access:
      type: Wget/v1
      url: https://my.custom.domain.com/archive.tar.gz
      noRedirect: maybe
`,
			expectedErrors: []string{
				`access specification: type "Wget/v1" cannot be decoded`,
			},
		},
		{
			name: "every violation is reported at once",
			resource: `  - name: myfirstimage
    version: v1.0.0
    type: ociImage
    access:
      type: ociArtifact/v1
  - name: mysecondimage
    version: v1.0.0
    type: ociImage
    access:
      type: OCIImage/v1
`,
			expectedErrors: []string{
				`resource "name=myfirstimage,version=v1.0.0"`,
				`resource "name=mysecondimage,version=v1.0.0"`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()

			constructorContent := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: myvalidresource
    version: v1.0.0
    type: plainText
    input:
      type: utf8
      text: "Hello, World!"
%s`, componentName, componentVersion, tc.resource)

			tempDir := t.TempDir()
			constructorPath := filepath.Join(tempDir, "constructor.yaml")
			r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), os.ModePerm))

			ctfDir := filepath.Join(tempDir, "ctf")

			addCMD := cmd.New()
			addCMD.SetArgs([]string{
				"add",
				"component-version",
				"--repository", fmt.Sprintf("ctf::%s", ctfDir),
				"--constructor", constructorPath,
			})

			err := addCMD.ExecuteContext(ctx)
			r.Error(err, "add cv with an invalid specification of a known type must fail")
			for _, expectedError := range tc.expectedErrors {
				r.ErrorContains(err, expectedError)
			}

			// The specifications are validated before the target repository is touched, so not even
			// the archive of the rejected component version is created.
			_, err = os.Stat(ctfDir)
			r.ErrorIs(err, os.ErrNotExist, "nothing may be written when a specification is rejected")
		})
	}
}
