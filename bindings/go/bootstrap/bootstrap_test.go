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
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/oci/compref"
)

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
