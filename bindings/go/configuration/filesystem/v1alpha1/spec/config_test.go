package spec

import (
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestLookupConfig_AcceptsVersionedAndUnversionedType(t *testing.T) {
	for _, typ := range []runtime.Type{
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	} {
		t.Run(typ.String(), func(t *testing.T) {
			r := require.New(t)
			tempFolder, workingDirectory := "/tmp/custom", "/work/custom"
			raw := &runtime.Raw{}
			r.NoError(runtime.NewScheme(runtime.WithAllowUnknown()).Convert(&Config{
				Type:             typ,
				TempFolder:       &tempFolder,
				WorkingDirectory: &workingDirectory,
			}, raw))

			cfg, err := LookupConfig(&genericv1.Config{
				Type:           runtime.NewVersionedType(genericv1.ConfigType, genericv1.ConfigTypeV1),
				Configurations: []*runtime.Raw{raw},
			})
			r.NoError(err)
			r.NotNil(cfg.TempFolder)
			r.Equal(tempFolder, *cfg.TempFolder)
			r.NotNil(cfg.WorkingDirectory)
			r.Equal(workingDirectory, *cfg.WorkingDirectory)
		})
	}
}
