package access

import (
	filev1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var Scheme = runtime.NewScheme()

func init() {
	MustAddToScheme(Scheme)
}

func MustAddToScheme(scheme *runtime.Scheme) {
	file := &filev1.File{}
	scheme.MustRegisterWithAlias(file,
		runtime.NewVersionedType(filev1.FileType, filev1.Version),
		runtime.NewUnversionedType(filev1.FileType),
		runtime.NewVersionedType(filev1.LegacyFileType, filev1.Version),
		runtime.NewUnversionedType(filev1.LegacyFileType),
		runtime.NewVersionedType(filev1.FileType, filev1.LegacyVersion),
		runtime.NewVersionedType(filev1.LegacyFileType, filev1.LegacyVersion),
	)
}
