//go:build !wasip1

package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sigsyaml "sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/cmd"
	privilegesv1 "ocm.software/open-component-model/bindings/go/cli/internal/plugin/privileges/spec/config/v1"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// decodeGrantConfig parses an emitted grant configuration the way the CLI's
// --config loader treats it: YAML turned into JSON and decoded with the
// runtime's JSON options, so runtime.Raw entries keep their data.
func decodeGrantConfig(t *testing.T, doc []byte) *genericv1.Config {
	t.Helper()
	r := require.New(t)

	jsonData, err := sigsyaml.YAMLToJSON(doc)
	r.NoError(err)
	var cfg genericv1.Config
	r.NoError(json.Unmarshal(jsonData, &cfg, runtime.JSONOptions))
	return &cfg
}

// Test_Integration_PluginGrant_EmitsDeclaredRequiredPrivileges proves, THROUGH
// THE CLI, that `ocm plugin grant` inspects an installed portable plugin that
// has NOT been granted anything yet -- the startup gate must not interfere,
// since discovering what to grant is this command's purpose -- and emits a
// plugin-privileges configuration granting exactly the broad
// OutboundConnection privilege the plugin declares it requires.
func Test_Integration_PluginGrant_EmitsDeclaredRequiredPrivileges(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	portableDir := buildPortablePlugin(t, "digestcapsneedsnet", "digestcapsneedsnet")

	out := new(bytes.Buffer)
	grantCMD := cmd.New()
	grantCMD.SetOut(out)
	grantCMD.SetArgs([]string{
		"--portable-plugin-directory", portableDir,
		"plugin", "grant", "digestcapsneedsnet.wasm",
	})
	r.NoError(grantCMD.ExecuteContext(ctx), "grant must succeed for a plugin whose required privilege is not granted yet")

	privCfg, err := privilegesv1.LookupConfig(decodeGrantConfig(t, out.Bytes()))
	r.NoError(err)
	grants := privCfg.GrantsFor("digestcapsneedsnet")
	r.Len(grants, 1)
	r.Equal("OutboundConnection", grants[0].Type)
	r.Empty(grants[0].Identity, "the plugin declares a broad privilege, so the grant must be broad")
}

// Test_Integration_PluginGrant_EmittedGrantsSatisfyStartupGate closes the loop
// with Test_Integration_PortableDigestProcessor_UngrantedDenied: the same
// plugin that is refused without grants runs once the configuration emitted
// by `ocm plugin grant` is supplied via --config, and the digest it computes is
// stored on the resource.
func Test_Integration_PluginGrant_EmittedGrantsSatisfyStartupGate(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	portableDir := buildPortablePlugin(t, "digestcapsneedsnet", "digestcapsneedsnet")

	grantsPath := filepath.Join(t.TempDir(), "grants.yaml")
	grantCMD := cmd.New()
	grantCMD.SetArgs([]string{
		"--portable-plugin-directory", portableDir,
		"plugin", "grant", "digestcapsneedsnet.wasm",
		"--output", grantsPath,
	})
	r.NoError(grantCMD.ExecuteContext(ctx))

	tempDir := t.TempDir()
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(portableConstructor, "portableNeedsNetAccess")), os.ModePerm))
	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"--config", grantsPath,
		"--portable-plugin-directory", portableDir,
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "the emitted grant configuration must satisfy the startup gate")

	resource := readSingleResource(t, ctx, ctfDir, "ocm.software/portable-digest-test", "v1.0.0")
	r.Equal("mycustomresource", resource.Name)
	r.NotNil(resource.Digest, "the granted portable digest processor must have set a digest")
	r.Contains(resource.Digest.Value, "sha256:")
}
