//go:build !wasip1

package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// buildPortablePlugin compiles a portable guest package to a .wasm in a fresh
// portable-plugin directory and returns that directory. The plugin's file name
// (without extension) is its plugin ID. After compiling, it appends the guest's
// metadata.json as the ocm-plugin.metadata WebAssembly custom section -- the
// self-description the host reads at discovery. This mirrors what a plugin
// author does in CI with llvm-objcopy or portable.AppendCustomSection.
func buildPortablePlugin(t *testing.T, pkg, id string) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, id+".wasm")
	root := getRepoRootBasedOnGit(t)
	pkgDir := filepath.Join(root, "bindings/go/plugin/portable/internal", pkg)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=c-shared", "-o", out,
		"./plugin/portable/internal/"+pkg)
	cmd.Dir = filepath.Join(root, "bindings/go")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building portable plugin %s failed: %v\n%s", pkg, err, output)
	}

	module, err := os.ReadFile(out)
	require.NoError(t, err, "reading compiled portable plugin")
	metadata, err := os.ReadFile(filepath.Join(pkgDir, "metadata.json"))
	require.NoError(t, err, "reading portable plugin metadata.json")
	withSection := portable.AppendCustomSection(module, portable.MetadataSectionName, metadata)
	require.NoError(t, os.WriteFile(out, withSection, 0o600), "writing portable plugin with metadata section")

	return dir
}

const portableConstructor = `
components:
- name: ocm.software/portable-digest-test
  version: v1.0.0
  provider:
    name: ocm.software
  resources:
  - name: mycustomresource
    version: v1.0.0
    type: blob
    access:
      type: %s
      url: my.custom.domain.com/access
`

// Test_Integration_PortableDigestProcessor_GrantedSucceeds proves, THROUGH THE
// CLI, that a portable (WebAssembly) digest-processor plugin discovered from the
// portable-plugin directory is invoked by `ocm add component-version`: the
// resource with the plugin's custom access type is stored WITH the digest the
// plugin computed. No registry, no network -- a local CTF.
func Test_Integration_PortableDigestProcessor_GrantedSucceeds(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	portableDir := buildPortablePlugin(t, "digestcapsguest", "digestcapsguest")

	tempDir := t.TempDir()
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(portableConstructor, "portableTestAccess")), os.ModePerm))
	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"--portable-plugin-directory", portableDir,
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add cv with a portable digest processor should succeed")

	resource := readSingleResource(t, ctx, ctfDir, "ocm.software/portable-digest-test", "v1.0.0")
	r.Equal("mycustomresource", resource.Name)
	r.NotNil(resource.Digest, "the portable digest processor must have set a digest on the resource")
	r.NotEmpty(resource.Digest.Value)
	r.Contains(resource.Digest.Value, "sha256:")
}

// Test_Integration_PortableDigestProcessor_UngrantedDenied proves, THROUGH THE
// CLI, that a portable plugin declaring a REQUIRED privilege the user did not
// grant is refused by the startup gate: `ocm add component-version` fails with a
// missing-privilege error rather than silently running the plugin.
func Test_Integration_PortableDigestProcessor_UngrantedDenied(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	portableDir := buildPortablePlugin(t, "digestcapsneedsnet", "digestcapsneedsnet")

	tempDir := t.TempDir()
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(portableConstructor, "portableNeedsNetAccess")), os.ModePerm))
	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"--portable-plugin-directory", portableDir,
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	err := addCMD.ExecuteContext(ctx)
	r.Error(err, "a plugin missing its required privilege must be refused")
	r.Contains(err.Error(), "missing required privilege")
}

func readSingleResource(t *testing.T, ctx context.Context, ctfDir, name, version string) descriptor.Resource {
	t.Helper()
	fs, err := filesystem.NewFS(ctfDir, os.O_RDONLY)
	require.NoError(t, err)
	archive := ctf.NewFileSystemCTF(fs)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	require.NoError(t, err)
	desc, err := repo.GetComponentVersion(ctx, name, version)
	require.NoError(t, err)
	require.Len(t, desc.Component.Resources, 1)
	return desc.Component.Resources[0]
}
