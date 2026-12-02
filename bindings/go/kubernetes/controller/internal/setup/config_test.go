package setup_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	credentialsruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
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
  - type: resolvers.config.ocm.software/v1alpha1
  - type: filesystem.config.ocm.software
`,
			wantErr: "types [resolvers.config.ocm.software/v1alpha1 filesystem.config.ocm.software] are not supported at startup",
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
  - type: resolvers.config.ocm.software/v1alpha1
`), 0o600))

		_, err := setup.LoadStartupConfig(first, second)
		r.ErrorContains(err, "types [resolvers.config.ocm.software/v1alpha1] are not supported at startup")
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

	// The client of the Open Delivery Gear service is configured at startup: where the service is, the
	// token to present and the trust in its certificate.
	t.Run("the configuration of the Open Delivery Gear client is accepted", func(t *testing.T) {
		for name, suffix := range map[string]string{"versioned": "/v1alpha1", "unversioned": ""} {
			r := require.New(t)
			credentialsType := "credentials.config.ocm.software"
			if suffix != "" {
				credentialsType += "/v1"
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			r.NoError(os.WriteFile(path, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software`+suffix+`
    endpoint: http://ocm-k8s-toolkit-odg:80
    clusterID: prod-eu-1
  - type: `+credentialsType+`
    consumers:
      - identity:
          type: ODG/v1
          hostname: ocm-k8s-toolkit-odg
          port: "80"
        credentials:
          - type: Credentials/v1
            properties:
              bearerTokenFile: /var/run/secrets/tokens/odg
  - type: http.config.ocm.software`+suffix+`
    timeout: 45s
`), 0o600))

			cfg, err := setup.LoadStartupConfig(path)
			r.NoError(err, name)
			r.Len(cfg.Configurations, 3, name)

			client, err := clientv1alpha1.LookupConfig(cfg)
			r.NoError(err, name)
			r.Equal("http://ocm-k8s-toolkit-odg:80", client.Endpoint)
			r.Equal("prod-eu-1", client.ClusterID)

			creds, err := credentialsruntime.LookupCredentialConfig(cfg)
			r.NoError(err, name)
			r.Len(creds.Consumers, 1, name)

			httpConfig, err := httpv1alpha1.ResolveHTTPConfig(cfg)
			r.NoError(err, name)
			r.NotNil(httpConfig.Timeout, name)
			r.Equal(45*time.Second, time.Duration(*httpConfig.Timeout), name)
		}
	})

	t.Run("without an entry for it there is no Open Delivery Gear client", func(t *testing.T) {
		r := require.New(t)
		path := filepath.Join(t.TempDir(), "config.yaml")
		r.NoError(os.WriteFile(path, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`), 0o600))

		cfg, err := setup.LoadStartupConfig(path)
		r.NoError(err)
		_, err = clientv1alpha1.LookupConfig(cfg)
		r.ErrorIs(err, clientv1alpha1.ErrNotConfigured)
	})
}
