package configuration

import (
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	extractv1 "ocm.software/open-component-model/bindings/go/configuration/extract/v1/spec"
	filesystemv1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1/spec"
	genericspecv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	ocmv1 "ocm.software/open-component-model/bindings/go/configuration/ocm/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var Scheme = runtime.NewScheme()

func init() {
	if err := Register(Scheme); err != nil {
		panic(err)
	}
}

func Register(scheme *runtime.Scheme) error {
	return scheme.RegisterSchemes(
		genericspecv1.Scheme,
		filesystemv1.Scheme,
		extractv1.Scheme,
		ocmv1.Scheme,
		checksumhttpv1alpha1.Scheme,
	)
}
