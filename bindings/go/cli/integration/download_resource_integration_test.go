package integration

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	orasoci "github.com/oras-project/oras-go/v3/content/oci"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/v2/loader"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/compression"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	resourceCMD "ocm.software/open-component-model/bindings/go/cli/cmd/download/resource"
	"ocm.software/open-component-model/bindings/go/cli/integration/internal"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	gitrepository "ocm.software/open-component-model/bindings/go/git/repository"
	gitaccessv1 "ocm.software/open-component-model/bindings/go/git/spec/access/v1"
	helmblob "ocm.software/open-component-model/bindings/go/helm/blob"
	testgit "ocm.software/open-component-model/bindings/go/internal/testutils/git"
	"ocm.software/open-component-model/bindings/go/oci"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Test_Integration_DownloadUploadedGitResource verifies the full lifecycle of a Git
// resource:
//
//  1. A local git INPUT (file:// URL, pinned to the first commit) is added to a CTF;
//     the archive must contain README.md == "first\n".
//  2. The Git/v1 ACCESS pointing at a remote HTTP server (NewServerFrom) produces the
//     same archive digest as the downloaded blob.
//  3. The downloaded blob is pushed back with UploadResource to a remote empty server
//     (NewEmptyServer); the uploaded digest and pinned commit must match the source;
//     the commit must land on refs/heads/main.
func Test_Integration_DownloadUploadedGitResource(t *testing.T) {
	r := require.New(t)

	const componentName = "ocm.software/uploaded-git-resource"
	const componentVersion = "v1.0.0"

	// Build a local git fixture (two commits on main). newGitFixture returns the
	// path and the hash of the FIRST commit; we pin the input to that commit so
	// the archive is deterministic and README.md == "first\n".
	gitPath, commit := newGitFixture(t)

	ctfPath := filepath.Join(t.TempDir(), "ctf")
	constructorPath := filepath.Join(t.TempDir(), "constructor.yaml")
	constructorContent := fmt.Sprintf(`components:
- name: %s
  version: %s
  provider:
    name: ocm.software
  resources:
  - name: git-repo
    version: v1.0.0
    type: directoryTree
    relation: local
    input:
      type: Git/v1
      repository: file://%s
      ref: refs/heads/main
      commit: %s
`, componentName, componentVersion, gitPath, commit)
	r.NoError(os.WriteFile(constructorPath, []byte(constructorContent), 0o600))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add", "component-version",
		"--repository", "ctf::" + ctfPath,
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(t.Context()), "add cv with a local git input must succeed")

	output := filepath.Join(t.TempDir(), "git-repo.tgz")
	downloadCommand := cmd.New()
	downloadCommand.SetArgs([]string{
		"download", "resource", "ctf::" + ctfPath + "//" + componentName + ":" + componentVersion,
		"--identity", "name=git-repo,version=v1.0.0",
		"--output", output,
		"--extraction-policy", "disable",
	})
	r.NoError(downloadCommand.ExecuteContext(t.Context()))
	archive, err := os.ReadFile(output)
	r.NoError(err)
	// The input is pinned to the first commit, so README.md must be "first\n".
	assertGitArchiveAtFirstCommit(t, archive)

	// A Git/v1 access rejects local paths, so the access reads the same fixture over HTTP.
	remoteURL := testgit.Serve(t, gitPath)
	tempFolder := t.TempDir()
	gitRepo := gitrepository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &tempFolder})
	source, err := gitRepo.ProcessResourceDigest(t.Context(), &descriptor.Resource{Access: &gitaccessv1.Git{
		Type:       runtime.NewVersionedType(gitaccessv1.Type, gitaccessv1.Version),
		Repository: remoteURL,
		Ref:        "refs/heads/main",
		Commit:     commit,
	}}, nil)
	r.NoError(err)
	r.Equal(source.Digest.Value, godigest.FromBytes(archive).Encoded(), "the git input and the access archive the same carrier bytes")

	// Push the downloaded archive to an empty repository and assert the commit lands.
	targetPath, targetURL := newBareGitRepository(t)
	localBlob, err := filesystem.GetBlobFromOSPath(output)
	r.NoError(err)
	uploadTarget := source.DeepCopy()
	uploadTarget.Access = &gitaccessv1.Git{
		Type:       runtime.NewVersionedType(gitaccessv1.Type, gitaccessv1.Version),
		Repository: targetURL,
		Ref:        "refs/heads/main",
	}
	uploaded, err := gitRepo.UploadResource(t.Context(), uploadTarget, localBlob, nil)
	r.NoError(err)
	r.Equal(source.Digest, uploaded.Digest, "uploaded digest must match the source digest")
	r.Equal(commit, uploaded.Access.(*gitaccessv1.Git).Commit, "uploaded access must carry the pinned commit")

	target, err := git.PlainOpen(targetPath)
	r.NoError(err)
	targetRef, err := target.Reference("refs/heads/main", false)
	r.NoError(err)
	r.Equal(commit, targetRef.Hash().String(), "the commit must land on refs/heads/main")
}

func Test_Integration_OCIRepository(t *testing.T) {
	r := require.New(t)
	t.Parallel()

	t.Logf("Starting OCI based integration test")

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

	client := internal.CreateAuthClient(registry.RegistryAddress, registry.User, registry.Password)

	resolver, err := urlresolver.New(
		urlresolver.WithBaseURL(registry.RegistryAddress),
		urlresolver.WithPlainHTTP(true),
		urlresolver.WithBaseClient(client),
	)
	r.NoError(err)

	repo, err := oci.NewRepository(oci.WithResolver(resolver), oci.WithTempDir(t.TempDir()))
	r.NoError(err)

	t.Run("download resource with arbitrary byte stream data", func(t *testing.T) {
		r := require.New(t)

		localResource := resource{
			Resource: &descriptor.Resource{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "raw-foobar",
						Version: "v1.0.0",
					},
				},
				Type:         "some-arbitrary-type-packed-in-image",
				Access:       &v2.LocalBlob{},
				CreationTime: descriptor.CreationTime(time.Now()),
			},
			ReadOnlyBlob: direct.NewFromBytes([]byte("foobar")),
		}

		name, version := "ocm.software/test-component", "v1.0.0"

		uploadComponentVersion(t, repo, name, version, localResource)

		downloadCMD := cmd.New()

		output := filepath.Join(t.TempDir(), "image-layout")

		downloadCMD.SetArgs([]string{
			"download",
			"resource",
			fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, name, version),
			"--identity",
			fmt.Sprintf("name=%s,version=%s", localResource.Name, localResource.Version),
			"--output",
			output,
			"--config",
			cfgPath,
		})
		r.NoError(downloadCMD.ExecuteContext(t.Context()))

		outputBlob, err := filesystem.GetBlobFromOSPath(output)
		r.NoError(err)

		dataStream, err := outputBlob.ReadCloser()
		r.NoError(err)
		t.Cleanup(func() {
			r.NoError(dataStream.Close())
		})

		data, err := io.ReadAll(dataStream)
		r.NoError(err)

		r.Equal("foobar", string(data), "Downloaded data should match the original data")
	})

	t.Run("download resource containing oci image layout", func(t *testing.T) {
		localResource := resource{
			Resource: &descriptor.Resource{
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "image-layout",
						Version: "v1.0.0",
					},
				},
				Type: "some-arbitrary-type-packed-in-image",
				Access: &v2.LocalBlob{
					MediaType: layout.MediaTypeOCIImageLayoutTarV1,
				},
				CreationTime: descriptor.CreationTime(time.Now()),
			},
			ReadOnlyBlob: direct.NewFromBuffer(
				internal.CreateSingleLayerOCIImageLayoutTar(t, []byte("foobar"), "myimage:v1.0.0"),
				true),
		}

		name, version := "ocm.software/test-component", "v1.0.0"

		uploadComponentVersion(t, repo, name, version, localResource)

		t.Run("download with disabled extract", func(t *testing.T) {
			r := require.New(t)
			output := filepath.Join(t.TempDir(), "image-layout")
			downloadCMD := cmd.New()
			downloadCMD.SetArgs([]string{
				"download",
				"resource",
				fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, name, version),
				"--identity",
				fmt.Sprintf("name=%s,version=%s", localResource.Name, localResource.Version),
				"--output",
				output,
				"--config",
				cfgPath,
				"--extraction-policy",
				resourceCMD.ExtractionPolicyDisable,
			})
			r.NoError(downloadCMD.ExecuteContext(t.Context()))

			fi, err := os.Stat(output)
			r.NoError(err)
			r.False(fi.IsDir(), "the output is a tar that was not automatically extracted by the command")
		})

		t.Run("download with auto extract and read TAR", func(t *testing.T) {
			r := require.New(t)
			output := filepath.Join(t.TempDir(), "image-layout")
			downloadCMD := cmd.New()
			downloadCMD.SetArgs([]string{
				"download",
				"resource",
				fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, name, version),
				"--identity",
				fmt.Sprintf("name=%s,version=%s", localResource.Name, localResource.Version),
				"--output",
				output,
				"--config",
				cfgPath,
			})
			r.NoError(downloadCMD.ExecuteContext(t.Context()))

			fi, err := os.Stat(output)
			r.NoError(err)
			r.True(fi.IsDir(), "the output is a tar^ that was automatically extracted by the command")

			idx := filepath.Join(output, "index.json")
			idxData, err := os.ReadFile(idx)
			r.NoError(err)
			var index ociImageSpecV1.Index
			r.NoError(json.Unmarshal(idxData, &index))
			r.Len(index.Manifests, 1)

			store, err := orasoci.NewFromFS(t.Context(), os.DirFS(output))
			r.NoError(err)

			_, data, err := oras.FetchBytes(t.Context(), store, index.Manifests[0].Digest.String(), oras.FetchBytesOptions{})
			r.NoError(err)
			var manifest ociImageSpecV1.Manifest
			r.NoError(json.Unmarshal(data, &manifest))
			r.Len(manifest.Layers, 1)

			_, layerData, err := oras.FetchBytes(t.Context(), store, manifest.Layers[0].Digest.String(), oras.FetchBytesOptions{})
			r.NoError(err)
			r.Equal("foobar", string(layerData))
		})
	})

	t.Run("download resource with extraction policy", func(t *testing.T) {
		originalData := []byte("hello-decompress-test")

		compressedBlob := compression.Compress(direct.NewFromBytes(originalData))

		tests := []struct {
			name               string
			resourceName       string
			component          string
			blob               blob.ReadOnlyBlob
			access             *v2.LocalBlob
			extractionPolicy   string
			expectUncompressed bool // true = output should match originalData
		}{
			{
				name:               "compressed resource with disable extraction policy stays compressed",
				resourceName:       "compressed-resource-disable",
				component:          "ocm.software/test-extract-disable",
				blob:               compressedBlob,
				access:             &v2.LocalBlob{},
				extractionPolicy:   resourceCMD.ExtractionPolicyDisable,
				expectUncompressed: false,
			},
			{
				name:               "uncompressed resource with disable extraction policy is unchanged",
				resourceName:       "uncompressed-resource-disable",
				component:          "ocm.software/test-extract-disable-noop",
				blob:               direct.NewFromBytes(originalData),
				access:             &v2.LocalBlob{},
				extractionPolicy:   resourceCMD.ExtractionPolicyDisable,
				expectUncompressed: true,
			},
			{
				name:               "uncompressed resource with auto extraction policy is unchanged",
				resourceName:       "uncompressed-resource-auto",
				component:          "ocm.software/test-extract-auto-noop",
				blob:               direct.NewFromBytes(originalData),
				access:             &v2.LocalBlob{},
				extractionPolicy:   resourceCMD.ExtractionPolicyAuto,
				expectUncompressed: true,
			},
			{
				name:               "compressed resource with auto extraction policy is decompressed",
				resourceName:       "compressed-resource-auto",
				component:          "ocm.software/test-extract-auto-decompress",
				blob:               compressedBlob,
				access:             &v2.LocalBlob{},
				extractionPolicy:   resourceCMD.ExtractionPolicyAuto,
				expectUncompressed: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				r := require.New(t)

				version := "v1.0.0"
				localResource := resource{
					Resource: &descriptor.Resource{
						ElementMeta: descriptor.ElementMeta{
							ObjectMeta: descriptor.ObjectMeta{
								Name:    tt.resourceName,
								Version: version,
							},
						},
						Type:         "some-arbitrary-type",
						Access:       tt.access,
						CreationTime: descriptor.CreationTime(time.Now()),
					},
					ReadOnlyBlob: tt.blob,
				}

				uploadComponentVersion(t, repo, tt.component, version, localResource)

				output := filepath.Join(t.TempDir(), "output")

				args := []string{
					"download",
					"resource",
					fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, tt.component, version),
					"--identity",
					fmt.Sprintf("name=%s,version=%s", tt.resourceName, version),
					"--output",
					output,
					"--config",
					cfgPath,
					"--extraction-policy",
					tt.extractionPolicy,
				}

				downloadCMD := cmd.New()
				downloadCMD.SetArgs(args)
				r.NoError(downloadCMD.ExecuteContext(t.Context()))

				outputBlob, err := filesystem.GetBlobFromOSPath(output)
				r.NoError(err)

				dataStream, err := outputBlob.ReadCloser()
				r.NoError(err)
				t.Cleanup(func() {
					r.NoError(dataStream.Close())
				})

				data, err := io.ReadAll(dataStream)
				r.NoError(err)

				if tt.expectUncompressed {
					r.Equal(string(originalData), string(data))
				} else {
					r.NotEqual(string(originalData), string(data),
						"data should not equal the original uncompressed data")
					// ensure data is the same as compressed
					compressedDataRC, err := tt.blob.ReadCloser()
					r.NoError(err)
					defer func() {
						r.NoError(compressedDataRC.Close())
					}()
					compressedData, err := io.ReadAll(compressedDataRC)
					r.NoError(err)
					r.Equal(compressedData, data, "data should match the original compressed data")
				}
			})
		}
	})

	t.Run("download resource sourced from wget input", func(t *testing.T) {
		r := require.New(t)

		content := []byte("hello from wget download")
		fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(content)
		}))
		t.Cleanup(fileSrv.Close)

		name, version := "ocm.software/wget-download-component", "v1.0.0"

		// The wget input downloads the resource from the HTTP server at add time and stores
		// it as a local blob, which `download resource` then retrieves.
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
`, name, version, fileSrv.URL)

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
		r.NoError(addCMD.ExecuteContext(t.Context()), "add component-version with wget input should succeed")

		output := filepath.Join(t.TempDir(), "downloaded-blob")
		downloadCMD := cmd.New()
		downloadCMD.SetArgs([]string{
			"download",
			"resource",
			fmt.Sprintf("http://%s//%s:%s", registry.RegistryAddress, name, version),
			"--identity", "name=remote-blob,version=v1.0.0",
			"--output", output,
			"--config", cfgPath,
		})
		r.NoError(downloadCMD.ExecuteContext(t.Context()), "download resource sourced from wget input should succeed")

		outputBlob, err := filesystem.GetBlobFromOSPath(output)
		r.NoError(err)
		dataStream, err := outputBlob.ReadCloser()
		r.NoError(err)
		t.Cleanup(func() { r.NoError(dataStream.Close()) })
		data, err := io.ReadAll(dataStream)
		r.NoError(err)
		r.Equal(content, data, "downloaded resource should match the wget-sourced content")
	})
}

func Test_Integration_HelmTransformer(t *testing.T) {
	t.Run("upload and download helm chart", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping test in short mode")
		}
		r := require.New(t)

		root := getRepoRootBasedOnGit(t)

		name, version := "ocm.software/helm-chart", "v1.0.0"
		resourceName, resourceVersion := "mychart", "0.1.0"
		constructorDir := t.TempDir()
		constructorPath := filepath.Join(constructorDir, "constructor.yaml")
		transportArchivePath := filepath.Join(t.TempDir(), "transport-archive")

		// Reuse the testing Helm chart, copied next to the constructor so it is inside the working directory
		r.NoError(os.CopyFS(constructorDir, os.DirFS(filepath.Join(root, "bindings/go/helm/testdata/provenance"))))
		chartPath := "mychart-0.1.0.tgz"

		constructor := fmt.Sprintf(`components:
- name: %[1]s
  version: %[2]s
  provider:
    name: acme.org
  resources:
    - name: %[3]s
      version: %[4]s
      type: helmChart
      input:
        type: helm/v1
        path: %[5]s
`, name, version, resourceName, resourceVersion, chartPath)
		r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm), "constructor file must be written without error")

		addCMD := cmd.New()
		addCMD.SetArgs([]string{
			"add",
			"component-version",
			"--repository", transportArchivePath,
			"--constructor", constructorPath,
		})
		r.NoError(addCMD.ExecuteContext(t.Context()), "adding the component-version to the repository must succeed")

		output := filepath.Join(t.TempDir(), "downloaded-transformed-chart")
		downloadCMD := cmd.New()
		downloadCMD.SetArgs([]string{
			"download",
			"resource",
			fmt.Sprintf("%s//%s:%s", transportArchivePath, name, version),
			"--identity",
			fmt.Sprintf("name=%s,version=%s", resourceName, resourceVersion),
			"--output",
			output,
			"--transformer",
			"helm",
		})
		r.NoError(downloadCMD.ExecuteContext(t.Context()), "downloading and transforming the resource must succeed")

		downloaded, err := os.Stat(output)
		r.NoError(err, "the output directory must exist")
		r.True(downloaded.IsDir(), "the output is a directory that was automatically extracted by the command and transformed")

		entries, err := os.ReadDir(output)
		r.NoError(err, "reading output directory must succeed")
		r.Len(entries, 2, "the output directory should contain exactly two files for the chart and the provenance file")

		chartFile, _ := mustFindChartAndProv(t, output)

		chart, err := loader.LoadFile(chartFile)
		r.NoError(err, "chart should load successfully")
		r.Equal("mychart", chart.Name(), "the chart name should match the resource name")
		r.Equal("0.1.0", chart.Metadata.Version, "the chart version should match the resource version")
	})
}

// Test_Integration_DownloadResource_HelmAccess verifies that a resource with helm access
// can be downloaded from a CTF. The download triggers the Helm ResourceRepository to
// fetch the chart from the remote helm repository and return it as a blob. The download
// checks the chart against the digest the resource records: none, the digest of the chart as
// an OCI artifact that `add cv` records today, or the hash of the .tgz of an old component
// version.
func Test_Integration_DownloadResource_HelmAccess(t *testing.T) {
	t.Parallel()

	root := getRepoRootBasedOnGit(t)
	chartDir := filepath.Join(root, "bindings/go/helm/testdata/provenance")
	chartPath := filepath.Join(chartDir, "mychart-0.1.0.tgz")
	provPath := filepath.Join(chartDir, "mychart-0.1.0.tgz.prov")
	chart, err := os.ReadFile(chartPath)
	require.NoError(t, err)

	srv := newIndexedHelmChartRepoServer(t, chartDir)

	for _, tc := range []struct {
		name      string
		helmChart string
		extra     string
		addArgs   []string
	}{
		{
			name:      "without digest",
			helmChart: "mychart-0.1.0.tgz",
			addArgs:   []string{"--skip-reference-digest-processing"},
		},
		{
			name:      "with OCI artifact digest and label",
			helmChart: "mychart:0.1.0",
		},
		{
			name:      "with .tgz digest of an old component version",
			helmChart: "mychart:0.1.0",
			extra: fmt.Sprintf(`
    digest:
      hashAlgorithm: SHA-256
      normalisationAlgorithm: genericBlobDigest/v1
      value: %s`, godigest.FromBytes(chart).Encoded()),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			ctx := t.Context()

			componentName := "ocm.software/helm-access-download"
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
      helmChart: %s%s
`, componentName, componentVersion, srv.URL, tc.helmChart, tc.extra)

			tempDir := t.TempDir()
			constructorPath := filepath.Join(tempDir, "constructor.yaml")
			r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

			// The chart server runs without TLS, and an http:// URL alone no longer selects plain HTTP.
			cfgPath := filepath.Join(tempDir, "ocmconfig.yaml")
			r.NoError(os.WriteFile(cfgPath, []byte(`type: generic.config.ocm.software/v1
configurations:
- type: http.config.ocm.software/v1alpha1
  plainHTTP: true
`), os.ModePerm))

			ctfDir := filepath.Join(tempDir, "ctf")

			addCMD := cmd.New()
			addCMD.SetArgs(append([]string{
				"add",
				"component-version",
				"--repository", fmt.Sprintf("ctf::%s", ctfDir),
				"--constructor", constructorPath,
				"--config", cfgPath,
			}, tc.addArgs...))
			r.NoError(addCMD.ExecuteContext(ctx), "add component-version should succeed")

			output := filepath.Join(t.TempDir(), "downloaded-chart")
			downloadCMD := cmd.New()
			downloadCMD.SetArgs([]string{
				"download",
				"resource",
				fmt.Sprintf("ctf::%s//%s:%s", ctfDir, componentName, componentVersion),
				"--identity", "name=mychart,version=0.1.0",
				"--output", output,
				"--extraction-policy", "disable",
				"--config", cfgPath,
			})
			r.NoError(downloadCMD.ExecuteContext(ctx), "download resource with helm access should succeed")

			// The ResourceRepository returns a tar archive containing the chart .tgz and .prov files.
			assertHelmChartTar(t, output, chartPath, provPath)
		})
	}
}

// assertHelmChartTar verifies that a tar file contains the expected chart and
// optional provenance file by comparing their contents byte-for-byte against
// the originals. This is useful for verifying raw downloads from the Helm
// ResourceRepository, which returns a tar archive (not an OCI layout).
func assertHelmChartTar(t *testing.T, tarPath, originalChartPath, originalProvPath string) {
	t.Helper()
	r := require.New(t)

	expectedChart, err := os.ReadFile(originalChartPath)
	r.NoError(err, "should read original chart")

	tarBlob, err := filesystem.GetBlobFromOSPath(tarPath)
	r.NoError(err, "should open downloaded tar")

	chartBlob := helmblob.NewChartBlob(tarBlob)

	chartArchive, err := chartBlob.ChartArchive()
	r.NoError(err, "tar should contain the chart .tgz")
	r.Equal(expectedChart, readAllFromBlob(t, chartArchive), "downloaded chart should match the original")

	provFile, err := chartBlob.ProvFile()
	r.NoError(err, "reading prov file from chart blob should succeed")
	if originalProvPath != "" {
		r.NotNil(provFile, "tar should contain the .prov file")
		expectedProv, err := os.ReadFile(originalProvPath)
		r.NoError(err, "should read original prov file")
		r.Equal(expectedProv, readAllFromBlob(t, provFile), "downloaded prov file should match the original")
	}
}

// readAllFromBlob reads the full content of a read-only blob, failing the test on error.
func readAllFromBlob(t *testing.T, b blob.ReadOnlyBlob) []byte {
	t.Helper()
	r := require.New(t)
	rc, err := b.ReadCloser()
	r.NoError(err, "should open blob reader")
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	r.NoError(err, "should read blob content")
	return data
}

func Test_Integration_ConstructorCompress(t *testing.T) {
	originalContent := "This is the original file content for compress test."
	name, version := "ocm.software/compress-test", "v1.0.0"
	resourceName, resourceVersion := "myfile", "v1.0.0"

	tests := []struct {
		name             string
		compress         bool
		extractionPolicy string // "" means don't pass the flag (defaults to auto)
		assertOutput     func(t *testing.T, data []byte)
	}{
		{
			name:             "compressed resource with disable extraction stays compressed",
			compress:         true,
			extractionPolicy: "disable",
			assertOutput: func(t *testing.T, data []byte) {
				t.Helper()
				r := require.New(t)
				r.NotEqual(originalContent, string(data),
					"with disable extraction, output should be compressed (not match original)")

				decomp, err := compression.Decompress(
					direct.New(bytes.NewReader(data), direct.WithMediaType(compression.MediaTypeGzip)),
				)
				r.NoError(err)
				rc, err := decomp.ReadCloser()
				r.NoError(err)
				defer func() { r.NoError(rc.Close()) }()
				got, err := io.ReadAll(rc)
				r.NoError(err)
				r.Equal(originalContent, string(got), "decompressed data should match original content")
			},
		},
		{
			name:             "uncompressed resource with disable extraction is unchanged",
			compress:         false,
			extractionPolicy: "disable",
			assertOutput: func(t *testing.T, data []byte) {
				t.Helper()
				require.Equal(t, originalContent, string(data),
					"uncompressed resource should match original content")
			},
		},
		{
			name:     "compressed resource with auto extraction is decompressed",
			compress: true,
			assertOutput: func(t *testing.T, data []byte) {
				t.Helper()
				require.Equal(t, originalContent, string(data),
					"auto extraction should decompress and match original content")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tempDir := t.TempDir()

			filePath := filepath.Join(tempDir, "testfile.txt")
			r.NoError(os.WriteFile(filePath, []byte(originalContent), os.ModePerm))

			constructorPath := filepath.Join(tempDir, "constructor.yaml")
			transportArchivePath := filepath.Join(tempDir, "transport-archive")

			constructor := buildConstructorYAML(name, version, resourceName, resourceVersion, filePath, tt.compress)
			r.NoError(os.WriteFile(constructorPath, []byte(constructor), os.ModePerm))

			addCMD := cmd.New()
			addCMD.SetArgs([]string{
				"add", "component-version",
				"--repository", transportArchivePath,
				"--constructor", constructorPath,
			})
			r.NoError(addCMD.ExecuteContext(t.Context()), "adding the component-version must succeed")

			output := filepath.Join(tempDir, "downloaded-resource")
			downloadArgs := []string{
				"download", "resource",
				fmt.Sprintf("%s//%s:%s", transportArchivePath, name, version),
				"--identity", fmt.Sprintf("name=%s,version=%s", resourceName, resourceVersion),
				"--output", output,
			}
			if tt.extractionPolicy != "" {
				downloadArgs = append(downloadArgs, "--extraction-policy", tt.extractionPolicy)
			}
			downloadCMD := cmd.New()
			downloadCMD.SetArgs(downloadArgs)
			r.NoError(downloadCMD.ExecuteContext(t.Context()), "downloading resource must succeed")

			data, err := os.ReadFile(output)
			r.NoError(err)
			tt.assertOutput(t, data)
		})
	}
}

func buildConstructorYAML(name, version, resourceName, resourceVersion, filePath string, compress bool) string {
	compressLine := ""
	if compress {
		compressLine = "\n        compress: true"
	}
	return fmt.Sprintf(`components:
- name: %[1]s
  version: %[2]s
  provider:
    name: acme.org
  resources:
    - name: %[3]s
      version: %[4]s
      type: blob
      input:
        type: file
        path: %[5]s%[6]s
`, name, version, resourceName, resourceVersion, filePath, compressLine)
}

type resource struct {
	*descriptor.Resource
	blob.ReadOnlyBlob
}

func uploadComponentVersion(t *testing.T, repo repository.ComponentVersionRepository, name, version string,
	resources ...resource,
) {
	t.Helper()
	ctx := t.Context()
	r := require.New(t)

	desc := descriptor.Descriptor{}
	desc.Component.Name = name
	desc.Component.Version = version
	desc.Component.Labels = append(desc.Component.Labels, descriptor.Label{Name: "foo", Value: []byte(`"bar"`)})
	desc.Component.Provider.Name = "ocm.software"

	for _, resource := range resources {
		var err error
		switch resource.GetAccess().(type) {
		case *v2.LocalBlob:
			resource.Resource, err = repo.AddLocalResource(ctx, name, version, resource.Resource, resource.ReadOnlyBlob)
		default:
			repo, ok := repo.(repository.ResourceRepository)
			r.True(ok, "repository must implement ResourceRepository to upload global accesses")
			resource.Resource, err = repo.UploadResource(ctx, resource.Resource, resource.ReadOnlyBlob, nil)
		}
		r.NoError(err)
		desc.Component.Resources = append(desc.Component.Resources, *resource.Resource)
	}

	r.NoError(repo.AddComponentVersion(ctx, &desc))
}

func mustFindChartAndProv(t *testing.T, dir string) (chartFile, provFile string) {
	t.Helper()
	r := require.New(t)
	ents, err := os.ReadDir(dir)
	r.NoError(err)
	r.Len(ents, 2, "expected chart and .prov only")

	for _, e := range ents {
		switch name := e.Name(); {
		case strings.HasSuffix(name, ".tgz"):
			chartFile = filepath.Join(dir, name)
		case strings.HasSuffix(name, ".prov"):
			provFile = filepath.Join(dir, name)
		}
	}
	r.NotEmpty(chartFile, "chart .tgz missing")
	r.NotEmpty(provFile, ".prov missing")
	return
}

func getRepoRootBasedOnGit(t *testing.T) string {
	t.Helper()
	r := require.New(t)
	git, err := exec.LookPath("git")
	r.NoError(err, "git binary should be available in PATH to build helm input")
	rootRaw, err := exec.CommandContext(t.Context(), git, "rev-parse", "--show-toplevel").Output()
	r.NoError(err, "git rev-parse --show-toplevel must succeed to get repository root")
	return strings.TrimSpace(string(rootRaw))
}
