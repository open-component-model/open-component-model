package setup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	ocmcmd "ocm.software/open-component-model/bindings/go/cli/cmd/internal/cmd"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
)

func TestBootstrap(t *testing.T) {
	t.Run("explicit config flag with non-existent file returns error", func(t *testing.T) {
		cmd := &cobra.Command{Use: "test"}
		cmd.SetContext(t.Context())
		Syscalls(cmd)
		configuration.RegisterConfigFlag(cmd)
		require.NoError(t, cmd.PersistentFlags().Set(configuration.OCMConfigCommandArgument, "/nonexistent/config.yaml"))

		err := Bootstrap(cmd, FilesystemConfigOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "/nonexistent/config.yaml")
	})

	t.Run("no config flag populates OCM context via bootstrap", func(t *testing.T) {
		cmd := &cobra.Command{Use: "test"}
		cmd.SetContext(t.Context())
		Syscalls(cmd)
		configuration.RegisterConfigFlag(cmd)
		cmd.PersistentFlags().String(ocmcmd.PluginDirectoryFlag, "", "plugins")
		require.NoError(t, cmd.PersistentFlags().Set(ocmcmd.PluginDirectoryFlag, filepath.Join(t.TempDir(), "empty-plugins")))

		err := Bootstrap(cmd, FilesystemConfigOptions{})
		require.NoError(t, err)

		ocmContext := ocmctx.FromContext(cmd.Context())
		require.NotNil(t, ocmContext)
		assert.NotNil(t, ocmContext.BootstrapInstance())
		assert.NotNil(t, ocmContext.Configuration())
		assert.NotNil(t, ocmContext.FilesystemConfig())
		assert.NotNil(t, ocmContext.PluginManager())
		assert.NotNil(t, ocmContext.CredentialGraph())
		assert.NotNil(t, ocmContext.SubsystemRegistry())
	})

	t.Run("CLI flags override filesystem config and subcommand defaults", func(t *testing.T) {
		r := require.New(t)

		tempDir := t.TempDir()
		workingDir := filepath.Join(tempDir, "working")
		customTempDir := filepath.Join(tempDir, "custom")
		r.NoError(os.MkdirAll(customTempDir, 0o755))

		cmd := &cobra.Command{
			Use: "test",
			PreRunE: func(cmd *cobra.Command, _ []string) error {
				Syscalls(cmd)
				return Bootstrap(cmd, FilesystemConfigOptions{
					WorkingDirectory: "/fallback/wd",
					TempFolder:       "/fallback/tmp",
				})
			},
			RunE: func(cmd *cobra.Command, _ []string) error {
				ocmContext := ocmctx.FromContext(cmd.Context())
				fsCfg := ocmContext.FilesystemConfig()

				r.NotNil(fsCfg, "filesystem config should be available in command")
				r.Equal(customTempDir, *fsCfg.TempFolder, "temp folder should be set from CLI flag")
				r.Equal(workingDir, *fsCfg.WorkingDirectory, "working directory should be set from CLI flag")
				return nil
			},
		}

		configuration.RegisterConfigFlag(cmd)
		cmd.PersistentFlags().String(ocmcmd.TempFolderFlag, "", "temp folder flag")
		cmd.PersistentFlags().String(ocmcmd.WorkingDirectoryFlag, "", "working directory flag")
		cmd.PersistentFlags().String(ocmcmd.PluginDirectoryFlag, "", "plugin directory flag")

		cmd.SetArgs([]string{
			"--temp-folder", customTempDir,
			"--working-directory", workingDir,
			"--plugin-directory", filepath.Join(tempDir, "empty-plugins"),
		})

		r.NoError(cmd.ExecuteContext(t.Context()))
	})

	t.Run("invalid HTTP config fails bootstrap", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "bad-http.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: -10s
`), 0o600))

		cmd := &cobra.Command{Use: "test"}
		cmd.SetContext(t.Context())
		Syscalls(cmd)
		configuration.RegisterConfigFlag(cmd)
		require.NoError(t, cmd.PersistentFlags().Set(configuration.OCMConfigCommandArgument, cfgPath))

		err := Bootstrap(cmd, FilesystemConfigOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid http configuration")
	})
}

func TestBootstrapPluginDirectory(t *testing.T) {
	tests := []struct {
		name            string
		inFlagDirectory bool
		wantErr         string
	}{
		{
			name: "plugin locations from the config are not searched",
		},
		{
			name:            "flag directory is searched at its default",
			inFlagDirectory: true,
			wantErr:         "failed to start plugin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			flagDir, configDir := t.TempDir(), t.TempDir()
			pluginDir := configDir
			if tt.inFlagDirectory {
				pluginDir = flagDir
			}
			// Discovery starts every plugin it finds, so a file that cannot run fails bootstrap once it is found.
			r.NoError(os.WriteFile(filepath.Join(pluginDir, types.ExecutableName("broken")), []byte("not an executable"), 0o755))

			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			r.NoError(os.WriteFile(cfgPath, []byte(`
type: generic.config.ocm.software/v1
configurations:
  - type: plugin.config.ocm.software/v2alpha1
    locations:
      - '`+configDir+`'
`), 0o600))

			cmd := &cobra.Command{
				Use:           "test",
				SilenceUsage:  true,
				SilenceErrors: true,
				PreRunE: func(cmd *cobra.Command, _ []string) error {
					Syscalls(cmd)
					return Bootstrap(cmd, FilesystemConfigOptions{})
				},
				RunE: func(*cobra.Command, []string) error { return nil },
			}
			configuration.RegisterConfigFlag(cmd)
			cmd.PersistentFlags().String(ocmcmd.PluginDirectoryFlag, flagDir, "plugin directory flag")
			cmd.SetArgs([]string{"--config", cfgPath})

			err := cmd.ExecuteContext(t.Context())
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}
