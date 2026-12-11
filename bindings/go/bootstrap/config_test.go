package bootstrap_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
)

func TestDiscoverConfigPaths(t *testing.T) {
	t.Parallel()

	t.Run("returns ErrConfigNotFound when no config exists", func(t *testing.T) {
		t.Parallel()

		opts := bootstrap.DiscoveryOptions{
			Stat:        func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			Getenv:      func(string) string { return "" },
			UserHomeDir: func() (string, error) { return "/nonexistent-home", nil },
			Getwd:       func() (string, error) { return "/nonexistent-wd", nil },
			Executable:  func() (string, error) { return "/nonexistent-bin/ocm", nil },
		}

		paths, err := bootstrap.DiscoverConfigPaths(opts)
		require.ErrorIs(t, err, bootstrap.ErrConfigNotFound)
		assert.Empty(t, paths)
	})

	t.Run("discovers paths in priority order and deduplicates", func(t *testing.T) {
		t.Parallel()

		tmp := t.TempDir()
		envFile := filepath.Join(tmp, "env.yaml")
		xdgDir := filepath.Join(tmp, "xdg")
		homeDir := filepath.Join(tmp, "home")
		wdDir := filepath.Join(tmp, "wd")
		exeDir := filepath.Join(tmp, "bin")

		xdgCfg := filepath.Join(xdgDir, "ocm", "config")
		homeCfg := filepath.Join(homeDir, ".ocm", "config")
		wdCfg := filepath.Join(wdDir, ".ocmconfig")
		exeCfg := filepath.Join(exeDir, ".ocmconfig")

		for _, f := range []string{envFile, xdgCfg, homeCfg, wdCfg, exeCfg} {
			require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
			require.NoError(t, os.WriteFile(f, []byte("type: generic.config.ocm.software/v1\n"), 0o600))
		}

		opts := bootstrap.DiscoveryOptions{
			Stat: os.Stat,
			Getenv: func(k string) string {
				switch k {
				case bootstrap.ConfigEnvironmentKey:
					return envFile
				case "XDG_CONFIG_HOME":
					return xdgDir
				default:
					return ""
				}
			},
			UserHomeDir: func() (string, error) { return homeDir, nil },
			Getwd:       func() (string, error) { return wdDir, nil },
			Executable:  func() (string, error) { return filepath.Join(exeDir, "tool"), nil },
		}

		paths, err := bootstrap.DiscoverConfigPaths(opts)
		require.NoError(t, err)
		assert.Equal(t, []string{envFile, xdgCfg, homeCfg, wdCfg, exeCfg}, paths)
	})
}

func TestLoadConfigFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	first := filepath.Join(dir, "first.yaml")
	second := filepath.Join(dir, "second.yaml")
	invalid := filepath.Join(dir, "invalid.yaml")

	require.NoError(t, os.WriteFile(first, []byte(`
type: generic.config.ocm.software/v1
configurations:
  - type: filesystem.config.ocm.software/v1alpha1
    tempFolder: /tmp/first
`), 0o600))
	require.NoError(t, os.WriteFile(second, []byte(`
type: generic.config.ocm.software/v1
configurations:
  - type: filesystem.config.ocm.software/v1alpha1
    tempFolder: /tmp/second
`), 0o600))
	require.NoError(t, os.WriteFile(invalid, []byte("not: [valid: yaml"), 0o600))

	t.Run("merges in order with later entries winning", func(t *testing.T) {
		t.Parallel()

		cfg, err := bootstrap.LoadConfigFiles([]string{first, second}, true)
		require.NoError(t, err)

		fsCfg, err := filesystemv1alpha1.LookupConfig(cfg)
		require.NoError(t, err)
		require.NotNil(t, fsCfg.TempFolder)
		assert.Equal(t, "/tmp/second", *fsCfg.TempFolder)
	})

	t.Run("strict mode fails on missing or invalid file", func(t *testing.T) {
		t.Parallel()

		_, err := bootstrap.LoadConfigFiles([]string{first, filepath.Join(dir, "missing.yaml")}, true)
		require.Error(t, err)
		assert.True(t, errors.Is(err, os.ErrNotExist))

		_, err = bootstrap.LoadConfigFiles([]string{first, invalid}, true)
		require.Error(t, err)
	})

	t.Run("non-strict mode skips invalid files", func(t *testing.T) {
		t.Parallel()

		cfg, err := bootstrap.LoadConfigFiles([]string{first, invalid, second}, false)
		require.NoError(t, err)

		fsCfg, err := filesystemv1alpha1.LookupConfig(cfg)
		require.NoError(t, err)
		require.NotNil(t, fsCfg.TempFolder)
		assert.Equal(t, "/tmp/second", *fsCfg.TempFolder)
	})
}
