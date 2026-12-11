package configuration

import (
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
)

// OCM Configuration file and directory constants.
const (
	OCMConfigDirectoryName   = bootstrap.ConfigDirectoryName
	OCMConfigFileName        = bootstrap.ConfigFileName
	XDGOCMConfigFileName     = bootstrap.XDGConfigFileName
	NestedOCMConfigFileName  = bootstrap.NestedConfigFileName
	OCMConfigEnvironmentKey  = bootstrap.ConfigEnvironmentKey
	OCMConfigCommandArgument = "config"
)

// OCMConfigOptions aliases [bootstrap.DiscoveryOptions] for CLI callers.
type OCMConfigOptions = bootstrap.DiscoveryOptions

func RegisterConfigFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringArray(OCMConfigCommandArgument, nil, `supply configuration by a given configuration file.
By default (without specifying custom locations with this flag), the file will be read from one of the well known locations:
1. The path specified in the OCM_CONFIG environment variable
2. The XDG_CONFIG_HOME directory (if set), or the default XDG home ($HOME/.config), or the user's home directory
- $XDG_CONFIG_HOME/ocm/config
- $XDG_CONFIG_HOME/.ocmconfig
- $HOME/.config/ocm/config
- $HOME/.config/.ocmconfig
- $HOME/.ocm/config
- $HOME/.ocmconfig
3. The current working directory:
- $PWD/.ocm/config
- $PWD/.ocmconfig
4. The directory of the current executable:
- $EXE_DIR/.ocm/config
- $EXE_DIR/.ocmconfig
If multiple configuration files are found, they will be merged in the order they are discovered.
Later entries have higher priority.
Using the option, the specified configuration file(s) will be used instead of the lookup above.
Use "-" to read configuration documents from stdin. It is an entry like any other: on its own it
replaces the lookup above, so add --config <file> to keep a file, and a repeated "-" is ignored.
Other documents on stdin stay there for commands that read it, such as transfer with --transfer-spec -.`)
}

func GetOCMConfigForCommand(cmd *cobra.Command) (*genericv1.Config, error) {
	flag := cmd.Flag(OCMConfigCommandArgument)
	if flag != nil && flag.Changed {
		paths := flag.Value.(pflag.SliceValue).GetSlice()
		return loadAndMergeConfigs(cmd, paths, true)
	}
	syscalls := ocmctx.FromContext(cmd.Context()).Syscalls()
	options := OCMConfigOptions{
		Stat:        syscalls.Stat,
		Getenv:      syscalls.Getenv,
		UserHomeDir: syscalls.UserHomeDir,
		Getwd:       syscalls.Getwd,
		Executable:  syscalls.Executable,
	}
	return GetOCMConfig(options)
}

// GetOCMConfig loads the OCM configuration file from multiple locations and returns the parsed configuration.
func GetOCMConfig(options OCMConfigOptions, additional ...string) (*genericv1.Config, error) {
	paths, err := GetOCMConfigPaths(options)
	paths = append(paths, additional...)
	if err != nil && len(additional) == 0 {
		return nil, err
	}
	return loadAndMergeConfigs(nil, paths, false)
}

// loadAndMergeConfigs loads the configuration behind each path in order and merges
// them, later entries winning. With strict, a path that cannot be loaded fails: the user
// named it with --config, so it must be used. Without strict, the path was discovered and
// is skipped with a log line, so a broken file in a well known location does not block
// the command. The entry "-" stands for stdin, which only --config can name, so it needs
// the command; discovery passes nil. Stdin can be read only once, so a repeated "-" is
// ignored.
func loadAndMergeConfigs(cmd *cobra.Command, paths []string, strict bool) (*genericv1.Config, error) {
	cfgs := make([]*genericv1.Config, 0, len(paths))
	stdinRead := false
	for _, path := range paths {
		var loaded []*genericv1.Config
		var err error
		if path == StdinConfigPath && cmd != nil {
			if stdinRead {
				continue
			}
			stdinRead = true
			loaded, err = readStdinConfigs(cmd)
		} else if cfg, fileErr := GetConfigFromPath(path); fileErr != nil {
			err = fileErr
		} else {
			loaded = []*genericv1.Config{cfg}
		}
		if err != nil {
			if strict {
				return nil, err
			}
			slog.Error("ocm config path was skipped due to an error loading it",
				slog.String("path", path),
				slog.String("error", err.Error()),
			)
			continue
		}
		slog.Debug("ocm config was loaded successfully", slog.String("path", path))
		cfgs = append(cfgs, loaded...)
	}
	return genericv1.MergeConfigs(slog.Warn, cfgs...), nil
}

// GetConfigFromPath reads and decodes the YAML configuration file from the specified path.
func GetConfigFromPath(path string) (*genericv1.Config, error) {
	return bootstrap.LoadConfigFromPath(path)
}

func decodeConfig(r io.Reader) (*genericv1.Config, error) {
	return bootstrap.DecodeConfig(r)
}

// GetOCMConfigPaths searches for the OCM configuration file in the well-known locations.
func GetOCMConfigPaths(options OCMConfigOptions) ([]string, error) {
	paths, err := bootstrap.DiscoverConfigPaths(options)
	if errors.Is(err, bootstrap.ErrConfigNotFound) {
		return nil, fmt.Errorf("%w, see --help for details on how to supply configuration files", err)
	}
	return paths, err
}
