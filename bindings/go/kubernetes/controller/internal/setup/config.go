package setup

import (
	"errors"
	"fmt"
	"os"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// startupConfigTypes are the configuration types accepted at startup. They configure state shared by
// every namespace, so they MUST NOT come from the per-object spec.ocmConfig.
var startupConfigTypes = []ocmruntime.Type{
	ocmruntime.NewVersionedType(ocicachev1alpha1.ConfigType, ocicachev1alpha1.Version),
	ocmruntime.NewUnversionedType(ocicachev1alpha1.ConfigType),
}

// LoadStartupConfig reads the OCM configuration files passed to the controller with --ocm-config.
// Any type outside [startupConfigTypes] is an error. Anything not allowed will result in a controller startup failure.
func LoadStartupConfig(paths ...string) (*genericv1.Config, error) {
	cfg, err := LoadConfigFiles(paths...)
	if err != nil {
		return nil, err
	}
	return FilterConfig(cfg, startupConfigTypes)
}

// LoadConfigFiles reads OCM configuration files and combines them into one configuration. The entries keep
// the order of paths, so for configuration types that merge their entries, later files win.
//
// Every entry is kept, also a nested generic configuration: whether it is acceptable is up to FilterConfig,
// which rejects it by name instead of dropping it.
func LoadConfigFiles(paths ...string) (*genericv1.Config, error) {
	merged := &genericv1.Config{}
	for i, path := range paths {
		cfg, err := loadConfigFile(path)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			merged.Type = cfg.Type
		}
		merged.Configurations = append(merged.Configurations, cfg.Configurations...)
	}
	return merged, nil
}

func loadConfigFile(path string) (_ *genericv1.Config, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open ocm config: %w", err)
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()

	var cfg genericv1.Config
	if err := genericv1.Scheme.Decode(file, &cfg); err != nil {
		return nil, fmt.Errorf("failed to decode ocm config: %w", err)
	}
	return &cfg, nil
}

// FilterConfig returns the entries of cfg whose type is in allowed. Any other type is an error naming it.
func FilterConfig(cfg *genericv1.Config, allowed []ocmruntime.Type) (*genericv1.Config, error) {
	supported, unsupported, err := genericv1.FilterWithRemainder(cfg, &genericv1.FilterOptions{ConfigTypes: allowed})
	if err != nil {
		return nil, fmt.Errorf("failed to filter ocm config: %w", err)
	}
	if len(unsupported.Configurations) > 0 {
		types := make([]string, 0, len(unsupported.Configurations))
		for _, entry := range unsupported.Configurations {
			types = append(types, entry.GetType().String())
		}
		return nil, fmt.Errorf("types %v are not supported at startup, supported: %v", types, allowed)
	}
	return supported, nil
}
