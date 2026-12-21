package integration

import (
	"encoding/json/v2"
	"log/slog"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Test_Integration_CredentialPluginCanonicalization verifies end-to-end that an external
// CredentialPlugin process matches canonicalized versioned or aliased consumer entries
// through the CLI credential graph setup while still receiving the original lookup identity.
func Test_Integration_CredentialPluginCanonicalization(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	pluginDir := t.TempDir()
	pluginBin := filepath.Join(pluginDir, "test-echo-credential-plugin")
	if goruntime.GOOS == "windows" {
		pluginBin += ".exe"
	}

	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", pluginBin, "./testdata/credentialplugin")
	buildOut, err := buildCmd.CombinedOutput()
	r.NoError(err, "failed to build test credential plugin: %s", string(buildOut))

	pm := manager.NewPluginManager(ctx)
	t.Cleanup(func() {
		r.NoError(pm.Shutdown(t.Context()))
	})

	r.NoError(builtin.Register(pm, &filesystemv1alpha1.Config{}, &httpv1alpha1.Config{}, nil, nil, slog.Default()))
	r.NoError(pm.RegisterPlugins(ctx, pluginDir))

	cfg := &genericv1.Config{
		Type: runtime.NewVersionedType(genericv1.ConfigType, genericv1.ConfigTypeV1),
		Configurations: []*runtime.Raw{{
			Type: runtime.NewUnversionedType("credentials.config.ocm.software"),
			Data: []byte(`{"type":"credentials.config.ocm.software","consumers":[` +
				`{"identity":{"type":"HelmChartRepository/v1","hostname":"charts.example.com","path":"stable"},` +
				`"credentials":[{"type":"EchoCredentialPlugin/v1","instance":"helm"}]},` +
				`{"identity":{"type":"GPG","signature":"default"},` +
				`"credentials":[{"type":"EchoCredentialPlugin/v1","instance":"gpg"}]},` +
				`{"identity":{"type":"HTTP/v1","hostname":"downloads.example.com"},` +
				`"credentials":[{"type":"EchoCredentialPlugin/v1","instance":"http"}]}` +
				`]}`),
		}},
	}

	credCfg, err := credentialsRuntime.LookupCredentialConfig(cfg)
	r.NoError(err)

	graph, err := credentials.ToGraph(ctx, credCfg, credentials.Options{
		RepositoryPluginProvider:       pm.CredentialRepositoryRegistry,
		CredentialPluginProvider:       pm.CredentialPluginRegistry,
		CredentialRepositoryTypeScheme: pm.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   pm.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	})
	r.NoError(err)

	tests := []struct {
		name                 string
		lookup               runtime.Identity
		expectedReceivedType string
	}{
		{
			name: "HelmChartRepository/v1 consumer with HelmChartRepository lookup",
			lookup: runtime.Identity{
				runtime.IdentityAttributeType:     "HelmChartRepository",
				runtime.IdentityAttributeHostname: "charts.example.com",
				runtime.IdentityAttributePath:     "stable",
			},
			expectedReceivedType: "HelmChartRepository",
		},
		{
			name: "GPG consumer with GPG/v1alpha1 lookup",
			lookup: runtime.Identity{
				runtime.IdentityAttributeType: "GPG/v1alpha1",
				"signature":                   "default",
			},
			expectedReceivedType: "GPG/v1alpha1",
		},
		{
			name: "HTTP/v1 consumer with Wget/v1 lookup",
			lookup: runtime.Identity{
				runtime.IdentityAttributeType:     "Wget/v1",
				runtime.IdentityAttributeHostname: "downloads.example.com",
			},
			expectedReceivedType: "Wget/v1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			resolved, err := graph.Resolve(ctx, tc.lookup)
			r.NoError(err)

			raw, ok := resolved.(*runtime.Raw)
			r.True(ok, "expected *runtime.Raw from external credential plugin, got %T", resolved)

			var payload struct {
				Properties map[string]string `json:"properties"`
			}
			r.NoError(json.Unmarshal(raw.Data, &payload))
			r.Equal(tc.expectedReceivedType, payload.Properties[runtime.IdentityAttributeType])
		})
	}
}
