package bootstrap

import (
	"log/slog"
	"path/filepath"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
)

// DefaultPluginDirectory is the fallback directory searched for external OCM
// plugins when neither [WithPluginLocations] nor a plugin configuration in
// .ocmconfig specifies any locations.
var DefaultPluginDirectory = filepath.Join("$HOME", ".config", "ocm", "plugins")

// DefaultPluginIdleTimeout is used when no idleTimeout is configured.
const DefaultPluginIdleTimeout = time.Hour

type options struct {
	logger        *slog.Logger
	userAgent     string
	config        *genericv1.Config
	configSet     bool
	configFiles   []string
	discoveryOpts DiscoveryOptions

	tempFolder          string
	tempFolderSet       bool
	workingDirectory    string
	workingDirectorySet bool

	pluginLocations    []string
	pluginLocationsSet bool
	pluginIdleTimeout  time.Duration
	builtinsOnly       bool
}

// Option configures [New].
type Option func(*options)

// WithLogger sets the logger used by bootstrap and builtin plugins.
// If not set, [slog.Default] is used.
func WithLogger(logger *slog.Logger) Option {
	return func(o *options) {
		o.logger = logger
	}
}

// WithUserAgent sets the User-Agent header used by builtin OCI repository and
// resource plugins. When empty, the builtin default is used.
func WithUserAgent(userAgent string) Option {
	return func(o *options) {
		o.userAgent = userAgent
	}
}

// WithConfig supplies an already-loaded central OCM configuration, skipping
// file discovery. A nil config is treated as an empty configuration.
func WithConfig(cfg *genericv1.Config) Option {
	return func(o *options) {
		o.config = cfg
		o.configSet = true
	}
}

// WithConfigFiles loads and merges the given configuration files in strict mode
// instead of discovering configuration files from well-known locations.
// Ignored if [WithConfig] is also provided.
func WithConfigFiles(paths ...string) Option {
	return func(o *options) {
		o.configFiles = append([]string(nil), paths...)
	}
}

// WithDiscoveryOptions overrides the OS lookups used when discovering OCM
// configuration files.
func WithDiscoveryOptions(opts DiscoveryOptions) Option {
	return func(o *options) {
		o.discoveryOpts = opts
	}
}

// WithTempFolder overrides the temporary folder in the effective filesystem
// configuration.
func WithTempFolder(path string) Option {
	return func(o *options) {
		if path != "" {
			o.tempFolder = path
			o.tempFolderSet = true
		}
	}
}

// WithWorkingDirectory overrides the working directory in the effective
// filesystem configuration.
func WithWorkingDirectory(path string) Option {
	return func(o *options) {
		if path != "" {
			o.workingDirectory = path
			o.workingDirectorySet = true
		}
	}
}

// WithPluginLocations overrides the directories searched for external plugins.
// Environment variables in each path (such as $HOME) are expanded.
func WithPluginLocations(locations ...string) Option {
	return func(o *options) {
		o.pluginLocations = append([]string(nil), locations...)
		o.pluginLocationsSet = true
	}
}

// WithPluginIdleTimeout overrides the idle timeout passed to external plugins
// when no idleTimeout is configured in the OCM configuration.
func WithPluginIdleTimeout(timeout time.Duration) Option {
	return func(o *options) {
		o.pluginIdleTimeout = timeout
	}
}

// WithBuiltinsOnly skips external plugin discovery and registers only the
// builtin plugins.
func WithBuiltinsOnly(builtinsOnly bool) Option {
	return func(o *options) {
		o.builtinsOnly = builtinsOnly
	}
}
