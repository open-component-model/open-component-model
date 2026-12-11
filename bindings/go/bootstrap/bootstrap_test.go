package bootstrap_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestNewFilesystemConfigInCentralConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		config             string
		wantConfigurations int
		wantTempFolder     string
	}{
		{
			name:               "nil config",
			wantConfigurations: 1,
		},
		{
			name:               "empty config",
			config:             `type: generic.config.ocm.software/v1`,
			wantConfigurations: 1,
		},
		{
			name: "versioned filesystem config",
			config: `
type: generic.config.ocm.software/v1
configurations:
  - type: filesystem.config.ocm.software/v1alpha1
    tempFolder: /tmp/versioned
`,
			wantConfigurations: 1,
			wantTempFolder:     "/tmp/versioned",
		},
		{
			name: "unversioned filesystem config",
			config: `
type: generic.config.ocm.software/v1
configurations:
  - type: filesystem.config.ocm.software
    tempFolder: /tmp/unversioned
`,
			wantConfigurations: 1,
			wantTempFolder:     "/tmp/unversioned",
		},
		{
			name: "other types only",
			config: `
type: generic.config.ocm.software/v1
configurations:
  - type: other.type/v1
`,
			wantConfigurations: 2,
		},
		{
			name: "other types and filesystem config",
			config: `
type: generic.config.ocm.software/v1
configurations:
  - type: other.type/v1
  - type: filesystem.config.ocm.software/v1alpha1
    tempFolder: /tmp/mixed
`,
			wantConfigurations: 2,
			wantTempFolder:     "/tmp/mixed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			ctx := t.Context()

			var cfg *genericv1.Config
			if tt.config != "" {
				cfg = &genericv1.Config{}
				r.NoError(genericv1.Scheme.Decode(strings.NewReader(tt.config), cfg))
			}

			inst, err := bootstrap.New(ctx,
				bootstrap.WithConfig(cfg),
				bootstrap.WithBuiltinsOnly(true),
				bootstrap.WithLogger(slog.New(slog.DiscardHandler)),
			)
			r.NoError(err)
			defer func() { r.NoError(inst.Close(ctx)) }()

			r.Len(inst.Config().Configurations, tt.wantConfigurations)
			filesystemConfigs, err := genericv1.Filter(inst.Config(), &genericv1.FilterOptions{
				ConfigTypes: []runtime.Type{
					runtime.NewVersionedType(filesystemv1alpha1.ConfigType, filesystemv1alpha1.Version),
					runtime.NewUnversionedType(filesystemv1alpha1.ConfigType),
				},
			})
			r.NoError(err)
			r.Len(filesystemConfigs.Configurations, 1)

			if tt.wantTempFolder != "" {
				r.NotNil(inst.FilesystemConfig().TempFolder)
				r.Equal(tt.wantTempFolder, *inst.FilesystemConfig().TempFolder)
			}
		})
	}
}

func TestNew(t *testing.T) {
	t.Parallel()

	t.Run("builtins only with empty config", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		inst, err := bootstrap.New(ctx,
			bootstrap.WithConfig(&genericv1.Config{}),
			bootstrap.WithBuiltinsOnly(true),
			bootstrap.WithLogger(slog.New(slog.DiscardHandler)),
			bootstrap.WithUserAgent("bootstrap-test/1.0"),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, inst.Close(ctx)) }()

		assert.NotNil(t, inst.Config())
		assert.NotNil(t, inst.FilesystemConfig())
		assert.NotNil(t, inst.PluginManager())
		assert.NotNil(t, inst.Credentials())
	})

	t.Run("filesystem overrides win over config file", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "ocm.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
type: generic.config.ocm.software/v1
configurations:
  - type: filesystem.config.ocm.software/v1alpha1
    tempFolder: /tmp/from-file
    workingDirectory: /work/from-file
`), 0o600))

		inst, err := bootstrap.New(ctx,
			bootstrap.WithConfigFiles(cfgPath),
			bootstrap.WithTempFolder("/tmp/override"),
			bootstrap.WithWorkingDirectory("/work/override"),
			bootstrap.WithBuiltinsOnly(true),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, inst.Close(ctx)) }()

		require.NotNil(t, inst.FilesystemConfig().TempFolder)
		assert.Equal(t, "/tmp/override", *inst.FilesystemConfig().TempFolder)
		require.NotNil(t, inst.FilesystemConfig().WorkingDirectory)
		assert.Equal(t, "/work/override", *inst.FilesystemConfig().WorkingDirectory)
	})

	t.Run("explicit missing config file returns error", func(t *testing.T) {
		t.Parallel()

		_, err := bootstrap.New(t.Context(),
			bootstrap.WithConfigFiles(filepath.Join(t.TempDir(), "does-not-exist.yaml")),
			bootstrap.WithBuiltinsOnly(true),
		)
		require.Error(t, err)
	})

	t.Run("invalid http config returns error", func(t *testing.T) {
		t.Parallel()

		var cfg genericv1.Config
		require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(`
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: -10s
`), &cfg))

		_, err := bootstrap.New(t.Context(),
			bootstrap.WithConfig(&cfg),
			bootstrap.WithBuiltinsOnly(true),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid http configuration")
	})

	t.Run("non-existent plugin location is tolerated", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		inst, err := bootstrap.New(ctx,
			bootstrap.WithConfig(&genericv1.Config{}),
			bootstrap.WithPluginLocations(filepath.Join(t.TempDir(), "no-plugins-here")),
		)
		require.NoError(t, err)
		require.NoError(t, inst.Close(ctx))
	})

	t.Run("component version repository resolver honors ref and config", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		var cfg genericv1.Config
		require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(`
type: generic.config.ocm.software/v1
configurations:
  - type: resolvers.config.ocm.software/v1alpha1
    resolvers:
      - repository:
          type: OCIRepository/v1
          baseUrl: https://registry.example.com/org
        componentNamePattern: "example.com/*"
`), &cfg))

		inst, err := bootstrap.New(ctx,
			bootstrap.WithConfig(&cfg),
			bootstrap.WithBuiltinsOnly(true),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, inst.Close(ctx)) }()

		resolver, err := inst.ComponentVersionRepositoryResolver(ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, resolver)

		ref, err := compref.Parse("ghcr.io/org/repo//example.com/app:1.0.0")
		require.NoError(t, err)
		refResolver, err := inst.ComponentVersionRepositoryResolver(ctx, ref)
		require.NoError(t, err)
		require.NotNil(t, refResolver)
	})
}
