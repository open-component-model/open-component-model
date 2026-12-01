package v1alpha1

import (
	"errors"
	"fmt"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

const (
	// ConfigType defines the type identifier for licence scanner configurations.
	ConfigType = "license.scanner.config.ocm.software"
)

// DefaultMaxConcurrentScans is the default of Config.MaxConcurrentScans. The defaults
// of the server settings are those of the server package.
const DefaultMaxConcurrentScans = 8

var Scheme = runtime.NewScheme()

func init() {
	Scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Config configures the licence scanner service. The scanner itself has no settings:
// it reports the licences the SBOMs it is given declare.
//
// Example:
//
//	type: license.scanner.config.ocm.software/v1alpha1
//	server:
//	  bindAddress: ":8080"
//	maxConcurrentScans: 8
//
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
// +ocm:jsonschema-gen=true
type Config struct {
	// +ocm:jsonschema-gen:enum=license.scanner.config.ocm.software/v1alpha1
	// +ocm:jsonschema-gen:enum:deprecated=license.scanner.config.ocm.software
	Type runtime.Type `json:"type"`

	// Server configures the listener of the scanner service.
	Server *serverv1alpha1.Server `json:"server,omitzero"`

	// MaxConcurrentScans is the number of scans the service runs at once; a further
	// request is answered 429. A scan reads the SBOMs of one artifact into memory.
	// Default: 8.
	// +ocm:jsonschema-gen:minimum=0
	MaxConcurrentScans int `json:"maxConcurrentScans,omitempty"`
}

// Validate checks the configuration as a whole. A value of zero stands for "not
// configured" wherever a default exists.
func (c *Config) Validate() error {
	return c.validate(true)
}

// validate checks the configuration. An entry that is going to be merged with others
// is not complete: it may name half of a key pair.
func (c *Config) validate(complete bool) error {
	errs := []error{c.Server.Validate(complete)}
	if c.MaxConcurrentScans < 0 {
		errs = append(errs, fmt.Errorf("invalid value for maxConcurrentScans: %d, must not be negative (0 means the default of %d)", c.MaxConcurrentScans, DefaultMaxConcurrentScans))
	}
	return errors.Join(errs...)
}

// LookupConfig validates every licence scanner configuration in cfg, merges them and
// applies the defaults.
//
// It never returns nil without an error: without an entry, and for a nil cfg, the result
// is the default configuration. In the result the server is set.
func LookupConfig(cfg *genericv1.Config) (*Config, error) {
	var cfgs []*Config
	if cfg != nil {
		filtered, err := genericv1.Filter(cfg, &genericv1.FilterOptions{
			ConfigTypes: []runtime.Type{
				runtime.NewVersionedType(ConfigType, Version),
				runtime.NewUnversionedType(ConfigType),
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to filter config: %w", err)
		}
		cfgs = make([]*Config, 0, len(filtered.Configurations))
		for _, entry := range filtered.Configurations {
			var config Config
			if err := Scheme.Convert(entry, &config); err != nil {
				return nil, fmt.Errorf("failed to decode license scanner config: %w", err)
			}
			if err := config.validate(false); err != nil {
				return nil, fmt.Errorf("invalid license scanner config: %w", err)
			}
			cfgs = append(cfgs, &config)
		}
	}

	merged := Merge(cfgs...)
	// A key pair may come from two entries: only the merged configuration can be checked.
	if err := merged.Validate(); err != nil {
		return nil, fmt.Errorf("invalid license scanner config: %w", err)
	}
	merged.Server = serverv1alpha1.WithDefaults(merged.Server)
	if merged.MaxConcurrentScans == 0 {
		merged.MaxConcurrentScans = DefaultMaxConcurrentScans
	}
	return merged, nil
}

// Merge merges the provided configs into a single config. For every setting the last
// configured value wins. No defaults are applied.
func Merge(configs ...*Config) *Config {
	merged := new(Config)
	_, _ = Scheme.DefaultType(merged)

	for _, c := range configs {
		if c == nil {
			continue
		}
		merged.Server = serverv1alpha1.Merge(merged.Server, c.Server)
		if c.MaxConcurrentScans != 0 {
			merged.MaxConcurrentScans = c.MaxConcurrentScans
		}
	}

	return merged
}
