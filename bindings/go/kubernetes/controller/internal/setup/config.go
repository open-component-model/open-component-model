package setup

import (
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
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
	cfg, err := ocmconfig.LoadConfigFiles(paths...)
	if err != nil {
		return nil, err
	}
	return ocmconfig.FilterConfig(cfg, startupConfigTypes)
}
