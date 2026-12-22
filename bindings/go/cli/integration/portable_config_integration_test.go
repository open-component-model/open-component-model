//go:build !wasip1

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/cmd"
)

// portableConfig is the user's OCM configuration for the config-guest tests:
// one entry of the config type the guest declares in its metadata, carrying a
// salt the guest folds into its digest.
const portableConfig = `type: generic.config.ocm.software/v1
configurations:
- type: portableTestConfig/v1alpha1
  salt: %s
`

// portableConfigWrongType carries a config entry of a type the guest does NOT
// declare, so registration must fail.
const portableConfigWrongType = `type: generic.config.ocm.software/v1
configurations:
- type: some.other.config/v1
  salt: irrelevant
`

// Test_Integration_PortablePluginConsumesConfig proves, THROUGH THE CLI, the
// full S3 express+consume path: the guest's metadata declares a consumed
// config type; the CLI's OCM configuration contains a matching entry; the
// manager filters it at registration and the runner delivers it into the
// sandbox at instantiation; the guest folds it into the digest it computes.
// The stored digest is a deterministic function of the configured salt, which
// makes the delivery observable end to end.
func Test_Integration_PortablePluginConsumesConfig(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	const salt = "super-salt"
	portableDir := buildPortablePlugin(t, "configcapsguest", "configcapsguest")

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "ocm-config.yaml")
	r.NoError(os.WriteFile(configPath, []byte(fmt.Sprintf(portableConfig, salt)), 0o600))
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(portableConstructor, "portableConfigAccess")), os.ModePerm))
	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"--config", configPath,
		"--portable-plugin-directory", portableDir,
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	r.NoError(addCMD.ExecuteContext(ctx), "add cv with a config-consuming portable plugin should succeed")

	resource := readSingleResource(t, ctx, ctfDir, "ocm.software/portable-digest-test", "v1.0.0")
	r.NotNil(resource.Digest, "the portable digest processor must have set a digest on the resource")
	sum := sha256.Sum256([]byte("mycustomresource@v1.0.0@" + salt))
	r.Equal("sha256:"+hex.EncodeToString(sum[:]), resource.Digest.Value,
		"the digest must be computed over the resource identity AND the configured salt, proving the configuration reached the guest")
}

// Test_Integration_PortablePluginConfigDeclaredButAbsentFails proves the
// registration gate: a plugin that declares a consumed config type for which
// the user's configuration has no entry fails registration with the same error
// the native path produces -- the CLI command fails before anything runs.
func Test_Integration_PortablePluginConfigDeclaredButAbsentFails(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	portableDir := buildPortablePlugin(t, "configcapsguest", "configcapsguest")

	tempDir := t.TempDir()
	// A configuration that does NOT contain the declared type.
	configPath := filepath.Join(tempDir, "ocm-config.yaml")
	r.NoError(os.WriteFile(configPath, []byte(portableConfigWrongType), 0o600))
	constructorPath := filepath.Join(tempDir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(fmt.Sprintf(portableConstructor, "portableConfigAccess")), os.ModePerm))
	ctfDir := filepath.Join(tempDir, "ctf")

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"--config", configPath,
		"--portable-plugin-directory", portableDir,
		"add", "component-version",
		"--repository", fmt.Sprintf("ctf::%s", ctfDir),
		"--constructor", constructorPath,
	})
	err := addCMD.ExecuteContext(ctx)
	r.Error(err, "a plugin whose declared config type has no matching configuration entry must fail registration")
	r.Contains(err.Error(), "no configuration found for plugin configcapsguest")
}
