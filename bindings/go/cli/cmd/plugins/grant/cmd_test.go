package grant_test

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	sigsyaml "sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	privilegesv1 "ocm.software/open-component-model/bindings/go/cli/internal/plugin/privileges/spec/config/v1"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// minimalModule is the smallest valid WebAssembly module (magic plus version):
// custom sections append cleanly after it, so it is enough to carry a plugin's
// metadata declaration without any executable guest code.
var minimalModule = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

// writePlugin writes a portable plugin with the given declared capabilities
// into dir as "<id>.wasm" and returns dir.
func writePlugin(t *testing.T, dir, id string, caps portable.PortableCapabilities) string {
	t.Helper()
	r := require.New(t)

	payload, err := json.Marshal(caps, runtime.JSONOptions)
	r.NoError(err)
	module := portable.AppendCustomSection(minimalModule, portable.MetadataSectionName, payload)
	r.NoError(os.WriteFile(filepath.Join(dir, id+".wasm"), module, 0o600))
	return dir
}

// writeRawPlugin writes a wasm file whose metadata custom section carries the
// raw payload verbatim (invalid JSON, for the error paths).
func writeRawPlugin(t *testing.T, dir, id string, metadata []byte) string {
	t.Helper()
	r := require.New(t)

	module := portable.AppendCustomSection(minimalModule, portable.MetadataSectionName, metadata)
	r.NoError(os.WriteFile(filepath.Join(dir, id+".wasm"), module, 0o600))
	return dir
}

// decodeEmittedConfig parses an emitted configuration document the way the
// CLI's --config loader treats it: YAML turned into JSON and decoded with the
// runtime's JSON options, so runtime.Raw entries keep their data.
func decodeEmittedConfig(t *testing.T, doc []byte) *genericv1.Config {
	t.Helper()
	r := require.New(t)

	jsonData, err := sigsyaml.YAMLToJSON(doc)
	r.NoError(err)
	var cfg genericv1.Config
	r.NoError(json.Unmarshal(jsonData, &cfg, runtime.JSONOptions))
	return &cfg
}

// grantsFor runs `ocm plugin grant` for the given plugin file and returns the
// grants the emitted configuration records for pluginID.
func grantsFor(t *testing.T, portableDir, pluginFile, pluginID string) []privilegesv1.Grant {
	t.Helper()
	r := require.New(t)

	out := new(bytes.Buffer)
	_, err := test.OCM(t,
		test.WithArgs("--portable-plugin-directory", portableDir, "plugin", "grant", pluginFile),
		test.WithOutput(out),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	privCfg, err := privilegesv1.LookupConfig(decodeEmittedConfig(t, out.Bytes()))
	r.NoError(err)
	return privCfg.GrantsFor(pluginID)
}

// TestGrant_EmitsDeclaredRequiredPrivileges proves the command's core contract:
// for a plugin whose REQUIRED privileges nobody has granted yet -- that
// discovery is the command's whole purpose -- it emits exactly one grant per
// non-optional declared privilege, broad unless the declaration scopes it.
func TestGrant_EmitsDeclaredRequiredPrivileges(t *testing.T) {
	identity := func(s string) runtime.Identity {
		t.Helper()
		id, err := runtime.ParseIdentity(s)
		require.NoError(t, err)
		return id
	}

	tests := []struct {
		name string
		caps portable.PortableCapabilities
		want []privilegesv1.Grant
	}{
		{
			name: "broad required privilege becomes a broad grant",
			caps: portable.PortableCapabilities{
				RequiredPrivileges: []portable.RequiredPrivilege{
					{Type: "OutboundConnection", Reason: "fetches remote bytes"},
				},
			},
			want: []privilegesv1.Grant{{Type: "OutboundConnection"}},
		},
		{
			name: "wildcard target becomes a broad grant",
			caps: portable.PortableCapabilities{
				RequiredPrivileges: []portable.RequiredPrivilege{
					{Type: "OutboundConnection", Target: "*"},
				},
			},
			want: []privilegesv1.Grant{{Type: "OutboundConnection"}},
		},
		{
			name: "identity target becomes a grant scoped to that identity",
			caps: portable.PortableCapabilities{
				RequiredPrivileges: []portable.RequiredPrivilege{
					{Type: "ocm:use-credential", Target: "type=OCIRegistry,hostname=ghcr.io"},
				},
			},
			want: []privilegesv1.Grant{{Type: "ocm:use-credential", Identity: identity("type=OCIRegistry,hostname=ghcr.io")}},
		},
		{
			name: "optional declarations are not granted",
			caps: portable.PortableCapabilities{
				RequiredPrivileges: []portable.RequiredPrivilege{
					{Type: "OutboundConnection", Optional: true},
				},
			},
			want: nil,
		},
		{
			name: "no declared privileges emit no grants",
			caps: portable.PortableCapabilities{},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			portableDir := writePlugin(t, t.TempDir(), "testplugin", tt.caps)
			grants := grantsFor(t, portableDir, "testplugin.wasm", "testplugin")
			r.Len(tt.want, len(grants))
			for i := range grants {
				r.Equal(tt.want[i], grants[i])
			}
		})
	}
}

// TestGrant_SucceedsBeforeAnythingIsGranted is the regression test for the
// startup-gate chicken-and-egg: `ocm plugin grant` itself must not register
// (let alone initialize) portable plugins, or it would fail for exactly the
// not-yet-granted plugins it exists to inspect. The plugin below declares a
// required privilege that no configuration grants.
func TestGrant_SucceedsBeforeAnythingIsGranted(t *testing.T) {
	r := require.New(t)

	portableDir := writePlugin(t, t.TempDir(), "needsnet", portable.PortableCapabilities{
		RequiredPrivileges: []portable.RequiredPrivilege{
			{Type: "OutboundConnection", Reason: "opens an outbound connection"},
		},
	})

	out := new(bytes.Buffer)
	_, err := test.OCM(t,
		test.WithArgs("--portable-plugin-directory", portableDir, "plugin", "grant", "needsnet.wasm"),
		test.WithOutput(out),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err, "grant must not fail the startup gate for the plugin it inspects")
	r.Contains(out.String(), "OutboundConnection")
	r.Contains(out.String(), "needsnet")
}

// TestGrant_Errors proves the command refuses bad input instead of emitting a
// misleading configuration.
func TestGrant_Errors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		args    func(dir string) []string
		wantErr string
	}{
		{
			name:    "no portable-plugin directory",
			args:    func(_ string) []string { return []string{"plugin", "grant", "p.wasm"} },
			wantErr: "--portable-plugin-directory must be set",
		},
		{
			name: "plugin file does not exist",
			args: func(dir string) []string {
				return []string{"--portable-plugin-directory", dir, "plugin", "grant", "missing.wasm"}
			},
			wantErr: "reading plugin",
		},
		{
			name: "plugin argument must be an unqualified file name",
			args: func(dir string) []string {
				return []string{"--portable-plugin-directory", dir, "plugin", "grant", filepath.Join("sub", "p.wasm")}
			},
			wantErr: "unqualified file name",
		},
		{
			name: "plugin without a metadata custom section",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				r := require.New(t)
				r.NoError(os.WriteFile(filepath.Join(dir, "nometa.wasm"), minimalModule, 0o600))
			},
			args: func(dir string) []string {
				return []string{"--portable-plugin-directory", dir, "plugin", "grant", "nometa.wasm"}
			},
			wantErr: `no "ocm-plugin.metadata" custom section`,
		},
		{
			name: "plugin with invalid metadata JSON",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				writeRawPlugin(t, dir, "badmeta", []byte("not json"))
			},
			args: func(dir string) []string {
				return []string{"--portable-plugin-directory", dir, "plugin", "grant", "badmeta.wasm"}
			},
			wantErr: "decoding capability declaration",
		},
		{
			name: "plugin declaring an invalid identity target",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				writePlugin(t, dir, "badtarget", portable.PortableCapabilities{
					RequiredPrivileges: []portable.RequiredPrivilege{
						{Type: "ocm:use-credential", Target: "not-an-identity"},
					},
				})
			},
			args: func(dir string) []string {
				return []string{"--portable-plugin-directory", dir, "plugin", "grant", "badtarget.wasm"}
			},
			wantErr: "invalid target identity",
		},
		{
			name: "plugin file argument is required",
			args: func(_ string) []string {
				return []string{"--portable-plugin-directory", "ignored", "plugin", "grant"}
			},
			wantErr: "accepts 1 arg(s)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			dir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, dir)
			}
			out := new(bytes.Buffer)
			_, err := test.OCM(t,
				test.WithArgs(tt.args(dir)...),
				test.WithOutput(out),
				test.WithErrorOutput(test.NewJSONLogReader()),
			)
			r.Error(err)
			r.Contains(err.Error(), tt.wantErr)
		})
	}
}

// TestGrant_OutputFlagWritesFile proves --output redirects the document to a
// file instead of stdout.
func TestGrant_OutputFlagWritesFile(t *testing.T) {
	r := require.New(t)

	portableDir := writePlugin(t, t.TempDir(), "needsnet", portable.PortableCapabilities{
		RequiredPrivileges: []portable.RequiredPrivilege{{Type: "OutboundConnection"}},
	})
	outPath := filepath.Join(t.TempDir(), "grants.yaml")

	out := new(bytes.Buffer)
	_, err := test.OCM(t,
		test.WithArgs("--portable-plugin-directory", portableDir, "plugin", "grant", "needsnet.wasm", "--output", outPath),
		test.WithOutput(out),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)
	r.Empty(out.String(), "with --output the document must not also go to stdout")

	data, err := os.ReadFile(outPath)
	r.NoError(err)
	r.Contains(string(data), "OutboundConnection")
}

// TestGrant_EmittedConfigIsLoadableAndGetConfigSurfacesIt closes the loop
// through the CLI's real config loader: the emitted document is accepted by
// --config and `ocm get config` shows the granted privilege.
func TestGrant_EmittedConfigIsLoadableAndGetConfigSurfacesIt(t *testing.T) {
	r := require.New(t)

	portableDir := writePlugin(t, t.TempDir(), "needsnet", portable.PortableCapabilities{
		RequiredPrivileges: []portable.RequiredPrivilege{{Type: "OutboundConnection"}},
	})
	grantsPath := filepath.Join(t.TempDir(), "grants.yaml")

	_, err := test.OCM(t,
		test.WithArgs("--portable-plugin-directory", portableDir, "plugin", "grant", "needsnet.wasm", "--output", grantsPath),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	out := new(bytes.Buffer)
	_, err = test.OCM(t,
		test.WithArgs("--config", grantsPath, "get", "config"),
		test.WithOutput(out),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)
	r.Contains(out.String(), "plugin.privileges.config.ocm.software")
	r.Contains(out.String(), "OutboundConnection")
}
