package setup_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func TestLoadStartupConfig(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantPolicy ocicachev1alpha1.RemotePolicy
		wantErr    string
	}{
		{
			name: "oci cache config",
			content: `type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`,
			wantPolicy: ocicachev1alpha1.RemotePolicyAlways,
		},
		{
			name: "unversioned oci cache config",
			content: `type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software
    remotePolicy: IfNotPresent
`,
			wantPolicy: ocicachev1alpha1.RemotePolicyIfNotPresent,
		},
		{
			name: "unsupported type",
			content: `type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
  - type: http.config.ocm.software/v1alpha1
    timeout: 45s
  - type: credentials.config.ocm.software
`,
			wantErr: "types [http.config.ocm.software/v1alpha1 credentials.config.ocm.software] are not supported at startup",
		},
		{
			name:    "malformed",
			content: "configurations: [",
			wantErr: "failed to decode ocm config",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			path := filepath.Join(t.TempDir(), "config.yaml")
			r.NoError(os.WriteFile(path, []byte(tc.content), 0o600))

			cfg, err := setup.LoadStartupConfig(path)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			cacheCfg, err := ocicachev1alpha1.LookupConfig(cfg)
			r.NoError(err)
			r.Equal(tc.wantPolicy, cacheCfg.RemotePolicy)
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := setup.LoadStartupConfig(filepath.Join(t.TempDir(), "missing.yaml"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("several files are merged, later files win", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		first, second := filepath.Join(dir, "first.yaml"), filepath.Join(dir, "second.yaml")
		r.NoError(os.WriteFile(first, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`), 0o600))
		r.NoError(os.WriteFile(second, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: IfNotPresent
`), 0o600))

		cfg, err := setup.LoadStartupConfig(first, second)
		r.NoError(err)
		r.Len(cfg.Configurations, 2)
		cacheCfg, err := ocicachev1alpha1.LookupConfig(cfg)
		r.NoError(err)
		r.Equal(ocicachev1alpha1.RemotePolicyIfNotPresent, cacheCfg.RemotePolicy, "the later file wins")

		cfg, err = setup.LoadStartupConfig(second, first)
		r.NoError(err)
		cacheCfg, err = ocicachev1alpha1.LookupConfig(cfg)
		r.NoError(err)
		r.Equal(ocicachev1alpha1.RemotePolicyAlways, cacheCfg.RemotePolicy)
	})

	t.Run("several files still reject an unknown type", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		first, second := filepath.Join(dir, "first.yaml"), filepath.Join(dir, "second.yaml")
		r.NoError(os.WriteFile(first, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`), 0o600))
		r.NoError(os.WriteFile(second, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: 45s
`), 0o600))

		_, err := setup.LoadStartupConfig(first, second)
		r.ErrorContains(err, "types [http.config.ocm.software/v1alpha1] are not supported at startup")
	})

	t.Run("a missing file among several fails", func(t *testing.T) {
		r := require.New(t)
		dir := t.TempDir()
		first := filepath.Join(dir, "first.yaml")
		r.NoError(os.WriteFile(first, []byte("type: generic.config.ocm.software/v1\nconfigurations: []\n"), 0o600))

		_, err := setup.LoadStartupConfig(first, filepath.Join(dir, "missing.yaml"))
		r.ErrorIs(err, os.ErrNotExist)
	})

	t.Run("a nested generic config is rejected by name", func(t *testing.T) {
		r := require.New(t)
		path := filepath.Join(t.TempDir(), "config.yaml")
		r.NoError(os.WriteFile(path, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: generic.config.ocm.software/v1
    configurations: []
`), 0o600))

		_, err := setup.LoadStartupConfig(path)
		r.ErrorContains(err, "types [generic.config.ocm.software/v1] are not supported at startup")
	})
}

func TestLoadConfigFiles(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.yaml"), filepath.Join(dir, "second.yaml")
	r.NoError(os.WriteFile(first, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`), 0o600))
	r.NoError(os.WriteFile(second, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: 45s
`), 0o600))

	cfg, err := setup.LoadConfigFiles(first, second)
	r.NoError(err)
	r.Len(cfg.Configurations, 2, "loading does not filter")
	r.Equal("oci.cache.config.ocm.software/v1alpha1", cfg.Configurations[0].GetType().String())
	r.Equal("http.config.ocm.software/v1alpha1", cfg.Configurations[1].GetType().String())

	httpType := ocmruntime.NewVersionedType("http.config.ocm.software", "v1alpha1")
	filtered, err := setup.FilterConfig(cfg, []ocmruntime.Type{httpType})
	r.ErrorContains(err, "types [oci.cache.config.ocm.software/v1alpha1] are not supported at startup")
	r.Nil(filtered)

	cacheType := ocmruntime.NewVersionedType(ocicachev1alpha1.ConfigType, ocicachev1alpha1.Version)
	filtered, err = setup.FilterConfig(cfg, []ocmruntime.Type{httpType, cacheType})
	r.NoError(err)
	r.Len(filtered.Configurations, 2)

	empty, err := setup.LoadConfigFiles()
	r.NoError(err)
	r.Empty(empty.Configurations)
}
