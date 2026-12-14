package bootstrap

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
)

// OCM configuration file and directory constants.
const (
	ConfigDirectoryName  = ".ocm"
	ConfigFileName       = ConfigDirectoryName + "/config"
	XDGConfigFileName    = "ocm/config"
	NestedConfigFileName = ".ocmconfig"
	ConfigEnvironmentKey = "OCM_CONFIG"
)

// ErrConfigNotFound is returned by [DiscoverConfigPaths] when no OCM
// configuration file exists in any of the well-known locations.
var ErrConfigNotFound = errors.New("ocm config not found in any known locations")

// DiscoveryOptions overrides the OS lookups used during configuration file
// discovery. Any nil field defaults to the corresponding function in the os
// package.
type DiscoveryOptions struct {
	Stat        func(string) (os.FileInfo, error)
	Getenv      func(string) string
	UserHomeDir func() (string, error)
	Getwd       func() (string, error)
	Executable  func() (string, error)
}

func (o DiscoveryOptions) withDefaults() DiscoveryOptions {
	if o.Stat == nil {
		o.Stat = os.Stat
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.UserHomeDir == nil {
		o.UserHomeDir = os.UserHomeDir
	}
	if o.Getwd == nil {
		o.Getwd = os.Getwd
	}
	if o.Executable == nil {
		o.Executable = os.Executable
	}
	return o
}

// DiscoverConfigPaths searches for OCM configuration files in the following
// locations, in order (later entries have higher priority when merged):
//  1. The path specified in the OCM_CONFIG environment variable
//  2. The XDG_CONFIG_HOME directory (if set), the default XDG home ($HOME/.config),
//     and the user's home directory:
//     - $XDG_CONFIG_HOME/ocm/config
//     - $XDG_CONFIG_HOME/.ocmconfig
//     - $HOME/.config/ocm/config
//     - $HOME/.config/.ocmconfig
//     - $HOME/.ocm/config
//     - $HOME/.ocmconfig
//  3. The current working directory:
//     - $PWD/.ocm/config
//     - $PWD/.ocmconfig
//  4. The directory of the current executable:
//     - $EXE_DIR/.ocm/config
//     - $EXE_DIR/.ocmconfig
//
// Returns [ErrConfigNotFound] if no configuration file is found.
func DiscoverConfigPaths(options DiscoveryOptions) ([]string, error) {
	opts := options.withDefaults()

	var paths []string
	if path := getFromEnvironment(opts); path != "" {
		paths = appendIfNew(paths, path)
	}
	if subPaths := getFromXDGOrHomeDir(opts); len(subPaths) > 0 {
		paths = appendIfNew(paths, subPaths...)
	}
	if subPaths := getFromWorkingDir(opts); len(subPaths) > 0 {
		paths = appendIfNew(paths, subPaths...)
	}
	if subPaths := getFromExecutableDir(opts); len(subPaths) > 0 {
		paths = appendIfNew(paths, subPaths...)
	}

	if len(paths) > 0 {
		return paths, nil
	}

	return nil, ErrConfigNotFound
}

// LoadConfig discovers OCM configuration files using [DiscoverConfigPaths],
// appends any additional paths, and merges them in order (later entries win).
// Discovered paths that fail to load are skipped with a log entry.
func LoadConfig(options DiscoveryOptions, additional ...string) (*genericv1.Config, error) {
	paths, err := DiscoverConfigPaths(options)
	paths = append(paths, additional...)
	if err != nil && len(additional) == 0 {
		return nil, err
	}
	return LoadConfigFiles(paths, false)
}

// LoadConfigFiles loads and merges OCM configuration files in order, with later
// entries taking precedence. When strict is true, any unreadable or invalid
// file returns an error; when false, failing files are skipped and logged.
func LoadConfigFiles(paths []string, strict bool) (*genericv1.Config, error) {
	return loadConfigFilesWithLogger(paths, strict, slog.Default())
}

func loadConfigFilesWithLogger(paths []string, strict bool, logger *slog.Logger) (*genericv1.Config, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cfgs := make([]*genericv1.Config, 0, len(paths))
	for _, path := range paths {
		cfg, err := LoadConfigFromPath(path)
		if err != nil {
			if strict {
				return nil, err
			}
			logger.Error("ocm config path was skipped due to an error loading it",
				slog.String("path", path),
				slog.String("error", err.Error()),
			)
			continue
		}
		logger.Debug("ocm config was loaded successfully", slog.String("path", path))
		cfgs = append(cfgs, cfg)
	}
	return genericv1.MergeConfigs(logger.Warn, cfgs...), nil
}

// LoadConfigFromPath reads and decodes a YAML/JSON OCM configuration file.
func LoadConfigFromPath(path string) (_ *genericv1.Config, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	return DecodeConfig(file)
}

// DecodeConfig decodes a generic OCM configuration from r.
func DecodeConfig(r io.Reader) (*genericv1.Config, error) {
	var instance genericv1.Config
	if err := genericv1.Scheme.Decode(r, &instance); err != nil {
		return nil, err
	}
	return &instance, nil
}

func appendIfNew(given []string, toAdd ...string) []string {
	for _, entry := range toAdd {
		entry = filepath.Clean(entry)
		if !slices.Contains(given, entry) {
			given = append(given, entry)
		}
	}
	return given
}

func getFromEnvironment(options DiscoveryOptions) string {
	if env := options.Getenv(ConfigEnvironmentKey); env != "" {
		if _, err := options.Stat(filepath.Clean(env)); err == nil {
			return env
		}
	}
	return ""
}

func getFromXDGOrHomeDir(o DiscoveryOptions) []string {
	var paths []string
	if xdg := o.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		if subPaths := checkXDGConfigPaths(o, xdg); len(subPaths) > 0 {
			paths = append(paths, subPaths...)
		}
	}

	if home, err := o.UserHomeDir(); err == nil {
		if subPaths := checkXDGConfigPaths(o, filepath.Join(home, ".config")); len(subPaths) > 0 {
			paths = append(paths, subPaths...)
		}
		if subPaths := checkConfigPaths(o, home); len(subPaths) > 0 {
			paths = append(paths, subPaths...)
		}
	}

	return paths
}

func getFromWorkingDir(o DiscoveryOptions) []string {
	if wd, err := o.Getwd(); err == nil {
		return checkConfigPaths(o, wd)
	}
	return nil
}

func getFromExecutableDir(o DiscoveryOptions) []string {
	if ex, err := o.Executable(); err == nil {
		base := filepath.Dir(ex)
		return checkConfigPaths(o, base)
	}
	return nil
}

func checkConfigPaths(o DiscoveryOptions, base string) []string {
	return checkPaths(o, base, []string{ConfigFileName, NestedConfigFileName})
}

func checkXDGConfigPaths(o DiscoveryOptions, base string) []string {
	return checkPaths(o, base, []string{XDGConfigFileName, NestedConfigFileName})
}

func checkPaths(o DiscoveryOptions, base string, names []string) []string {
	var paths []string
	for _, name := range names {
		path := filepath.Clean(filepath.Join(base, name))
		if _, err := o.Stat(path); err == nil {
			paths = append(paths, path)
		}
	}
	return paths
}
