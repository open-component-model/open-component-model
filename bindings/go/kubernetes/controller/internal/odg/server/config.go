package server

import (
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	resolversv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/resolvers/v1alpha1/spec"
	versioningv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	triagev1alpha1 "ocm.software/open-component-model/bindings/go/triage/spec/config/v1alpha1"
)

// ConfigTypes returns the configuration types the service reads, each with and without
// its version. A configuration file with an entry of any other type is refused.
func ConfigTypes() []ocmruntime.Type {
	var types []ocmruntime.Type
	for _, t := range []struct{ name, version string }{
		{odgv1alpha1.ConfigType, odgv1alpha1.Version},
		{scanv1alpha1.ConfigType, scanv1alpha1.Version},
		{triagev1alpha1.ConfigType, triagev1alpha1.Version},
		{telemetryv1alpha1.ConfigType, telemetryv1alpha1.Version},
		{credentialsv1.ConfigType, credentialsv1.Version},
		{httpv1alpha1.ConfigType, httpv1alpha1.Version},
		{resolversv1alpha1.ConfigType, resolversv1alpha1.Version},
		{versioningv1alpha1.ConfigType, versioningv1alpha1.Version},
		{filesystemv1alpha1.ConfigType, filesystemv1alpha1.Version},
		{ocicachev1alpha1.ConfigType, ocicachev1alpha1.Version},
	} {
		types = append(types, ocmruntime.NewVersionedType(t.name, t.version), ocmruntime.NewUnversionedType(t.name))
	}
	return types
}

// LoadConfig reads the OCM configuration files of the service, the only input it has.
// The entries keep the order of the paths, so entries of later files win. An entry of a
// type the service does not read is an error.
func LoadConfig(paths ...string) (*genericv1.Config, error) {
	cfg, err := ocmconfig.LoadConfigFiles(paths...)
	if err != nil {
		return nil, err
	}
	return ocmconfig.FilterConfig(cfg, ConfigTypes())
}
