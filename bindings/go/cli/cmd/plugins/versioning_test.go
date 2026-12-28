package plugins_test

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	"ocm.software/open-component-model/bindings/go/cli/cmd/plugins/list"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
)

// buildSchemeConfig orders "b<build>" versions numerically. Without it, such
// versions match no scheme and order lexically ("b9" after "b10").
const buildSchemeConfig = `type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - name: build
    pattern: '^b(?P<build>\d+)$'
    comparisonGroups: [build]
`

// Test_PluginRegistry_Uses_Versioning_Config covers that plugin registry
// references are checked against the configured versioning schemes, warn only
// on a mismatch, and that the latest registry version is chosen by those schemes.
func Test_PluginRegistry_Uses_Versioning_Config(t *testing.T) {
	r := require.New(t)

	archivePath := t.TempDir()
	fs, err := filesystem.NewFS(archivePath, os.O_RDWR)
	r.NoError(err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))
	r.NoError(err)
	for _, v := range []struct{ registry, plugin string }{{"b9", "0.9.0"}, {"b10", "1.0.0"}} {
		r.NoError(repo.AddComponentVersion(t.Context(), newRegistryDescriptor(registryComponent, v.registry, []descriptor.Reference{{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{
				Name: "my-plugin", Version: v.plugin,
				Labels: []descriptor.Label{pluginInfoLabel(t, "A test plugin", []string{"linux/amd64"})},
			}},
			Component: "ocm.software/plugins/my-plugin",
		}})))
	}

	cfg := filepath.Join(t.TempDir(), "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfg, []byte(buildSchemeConfig), 0o600))

	pinned := registryRef(archivePath, registryComponent, "b10")
	unpinned := registryRefNoVersion(archivePath, registryComponent)

	run := func(t *testing.T, args ...string) ([]list.PluginInfo, []string) {
		t.Helper()
		out := new(bytes.Buffer)
		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs(append(args, "-o", "json")...), test.WithOutput(out), test.WithErrorOutput(logs))
		require.NoError(t, err)
		var plugins []list.PluginInfo
		require.NoError(t, json.Unmarshal(out.Bytes(), &plugins))
		entries, err := logs.List()
		require.NoError(t, err)
		var warnings []string
		for _, e := range entries {
			if strings.EqualFold(e.Level, "warn") && strings.Contains(e.Msg, "versioning schemes") {
				warnings = append(warnings, e.Msg)
			}
		}
		return plugins, warnings
	}

	cases := []struct {
		name        string
		args        []string
		wantVersion string
		wantWarning bool
	}{
		{name: "list pinned with config", args: []string{"plugin", "registry", "list", "--registry", pinned, "--config", cfg}, wantVersion: "1.0.0"},
		{name: "get pinned with config", args: []string{"plugin", "registry", "get", "my-plugin", "--registry", pinned, "--config", cfg}, wantVersion: "1.0.0"},
		{name: "list latest with config", args: []string{"plugin", "registry", "list", "--registry", unpinned, "--config", cfg}, wantVersion: "1.0.0"},
		{name: "get latest with config", args: []string{"plugin", "registry", "get", "my-plugin", "--registry", unpinned, "--config", cfg}, wantVersion: "1.0.0"},
		{name: "list pinned without config", args: []string{"plugin", "registry", "list", "--registry", pinned}, wantVersion: "1.0.0", wantWarning: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugins, warnings := run(t, tc.args...)
			require.Len(t, plugins, 1)
			assert.Equal(t, tc.wantVersion, plugins[0].Version)
			if tc.wantWarning {
				assert.Len(t, warnings, 1)
			} else {
				assert.Empty(t, warnings)
			}
		})
	}
}
