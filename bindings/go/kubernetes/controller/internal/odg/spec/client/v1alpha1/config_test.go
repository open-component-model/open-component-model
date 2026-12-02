package v1alpha1_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	clientspec "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("odg.client.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*clientspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return clientspec.LookupConfig(&generic)
}

// defaults is the controller section of a configuration that sets none of it.
func defaults() *clientspec.Controller {
	return &clientspec.Controller{
		Concurrency:  4,
		RateLimit:    &clientspec.RateLimit{QPS: 10, Burst: 100},
		PollInterval: typesv1.NewDuration(30 * time.Second),
	}
}

// serverDefaults is the apiserver section of a configuration that sets none of it.
func serverDefaults() *clientspec.APIServer {
	return &clientspec.APIServer{BindAddress: ":8443", HealthBindAddress: ":8082"}
}

func TestLookupConfig(t *testing.T) {
	t.Run("without an entry there is no client", func(t *testing.T) {
		_, err := clientspec.LookupConfig(nil)
		require.ErrorIs(t, err, clientspec.ErrNotConfigured)

		_, err = lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`)
		require.ErrorIs(t, err, clientspec.ErrNotConfigured)
	})

	tests := []struct {
		name string
		yaml string
		want clientspec.Config
	}{
		{
			name: "the required settings alone, with every default",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://ocm-k8s-toolkit-odg:80
    clusterID: prod-eu-1
`,
			want: clientspec.Config{Endpoint: "http://ocm-k8s-toolkit-odg:80", ClusterID: "prod-eu-1", Controller: defaults(), APIServer: serverDefaults()},
		},
		{
			name: "everything set, with the unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software
    endpoint: https://odg.example.org/
    clusterID: a
    controller:
      concurrency: 8
      rateLimit:
        qps: 0.5
        burst: 3
      pollInterval: 5s
`,
			want: clientspec.Config{
				Endpoint: "https://odg.example.org/", ClusterID: "a",
				Controller: &clientspec.Controller{
					Concurrency:  8,
					RateLimit:    &clientspec.RateLimit{QPS: 0.5, Burst: 3},
					PollInterval: typesv1.NewDuration(5 * time.Second),
				},
				APIServer: serverDefaults(),
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://first:80
    controller:
      concurrency: 2
      rateLimit:
        qps: 1
        burst: 2
  - type: odg.client.config.ocm.software/v1alpha1
    clusterID: kind
    controller:
      rateLimit:
        burst: 7
      pollInterval: 1m
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://last:8082
`,
			want: clientspec.Config{
				Endpoint: "http://last:8082", ClusterID: "kind",
				Controller: &clientspec.Controller{
					Concurrency:  2,
					RateLimit:    &clientspec.RateLimit{QPS: 1, Burst: 7},
					PollInterval: typesv1.NewDuration(time.Minute),
				},
				APIServer: serverDefaults(),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			cfg, err := lookup(t, tc.yaml)
			r.NoError(err)
			tc.want.Type = configType
			r.Equal(&tc.want, cfg)
			r.NoError(cfg.Validate(), "what LookupConfig returns is valid")
		})
	}
}

func TestLookupConfigRejects(t *testing.T) {
	entry := func(body string) string {
		return "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: odg.client.config.ocm.software/v1alpha1\n" + body
	}
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "no endpoint", yaml: entry("    clusterID: kind\n"), wantErr: "endpoint is required"},
		{name: "no cluster id", yaml: entry("    endpoint: http://odg:80\n"), wantErr: "clusterID is required"},
		{name: "endpoint without scheme", yaml: entry("    endpoint: odg:80\n    clusterID: kind\n"), wantErr: `invalid endpoint "odg:80": must be an http:// or https:// URL`},
		{name: "endpoint without host", yaml: entry("    endpoint: http:///api\n    clusterID: kind\n"), wantErr: "the URL has no host"},
		{name: "endpoint with a query", yaml: entry("    endpoint: http://odg:80?x=1\n    clusterID: kind\n"), wantErr: "must not have a user, a query or a fragment"},
		{name: "cluster id with a dot", yaml: entry("    endpoint: http://odg:80\n    clusterID: prod.eu\n"), wantErr: `invalid clusterID "prod.eu"`},
		{name: "cluster id in upper case", yaml: entry("    endpoint: http://odg:80\n    clusterID: Prod\n"), wantErr: `invalid clusterID "Prod"`},
		{name: "cluster id too long", yaml: entry("    endpoint: http://odg:80\n    clusterID: " + strings.Repeat("a", 64) + "\n"), wantErr: "invalid clusterID"},
		{name: "negative concurrency", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      concurrency: -1\n"), wantErr: "controller.concurrency"},
		{name: "negative qps", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      rateLimit:\n        qps: -0.1\n"), wantErr: "controller.rateLimit.qps"},
		{name: "negative burst", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      rateLimit:\n        burst: -5\n"), wantErr: "controller.rateLimit.burst"},
		{name: "poll interval of zero", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      pollInterval: 0s\n"), wantErr: "controller.pollInterval"},
		{name: "negative poll interval", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      pollInterval: -1s\n"), wantErr: "controller.pollInterval"},
		{
			name:    "an invalid entry is rejected although a later one would replace its value",
			yaml:    entry("    endpoint: ftp://odg\n") + "  - type: odg.client.config.ocm.software/v1alpha1\n    endpoint: http://odg:80\n    clusterID: kind\n",
			wantErr: `invalid endpoint "ftp://odg"`,
		},
	}
	tests = append(tests, []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "api server address without port", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    apiserver:\n      bindAddress: localhost\n"), wantErr: `invalid apiserver.bindAddress "localhost"`},
		{name: "health address without port", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    apiserver:\n      healthBindAddress: \"8082\"\n"), wantErr: `invalid apiserver.healthBindAddress "8082"`},
		{name: "one address for the API and the probes", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    apiserver:\n      bindAddress: \":8082\"\n"), wantErr: `invalid apiserver.healthBindAddress ":8082": it is the address the API is served on`},
		{name: "half a key pair", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    apiserver:\n      tls:\n        keyFile: tls.key\n"), wantErr: "invalid apiserver.tls: certFile and keyFile must be set together"},
	}...)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, tc.yaml)
			require.ErrorContains(t, err, tc.wantErr)
			require.NotErrorIs(t, err, clientspec.ErrNotConfigured)
		})
	}
}

func TestValidateReportsEverything(t *testing.T) {
	err := (&clientspec.Config{Controller: &clientspec.Controller{Concurrency: -1}}).Validate()
	require.ErrorContains(t, err, "endpoint is required")
	require.ErrorContains(t, err, "clusterID is required")
	require.ErrorContains(t, err, "controller.concurrency")
}

func TestMerge(t *testing.T) {
	r := require.New(t)

	r.Equal(&clientspec.Config{Type: configType}, clientspec.Merge(), "nothing merged is the empty configuration")
	r.Equal(&clientspec.Config{Type: configType}, clientspec.Merge(nil, nil))

	first := &clientspec.Config{
		Endpoint: "http://odg:80", ClusterID: "kind",
		Controller: &clientspec.Controller{PollInterval: typesv1.NewDuration(time.Second)},
		APIServer:  &clientspec.APIServer{BindAddress: ":8443", TLS: &clientspec.TLS{CertFile: "first.crt", KeyFile: "first.key"}},
	}
	merged := clientspec.Merge(first, &clientspec.Config{
		Controller: &clientspec.Controller{Concurrency: 3},
		APIServer:  &clientspec.APIServer{HealthBindAddress: ":9082", TLS: &clientspec.TLS{CertFile: "second.crt"}},
	})
	r.Equal(&clientspec.Config{
		Type: configType, Endpoint: "http://odg:80", ClusterID: "kind",
		Controller: &clientspec.Controller{Concurrency: 3, PollInterval: typesv1.NewDuration(time.Second)},
		APIServer: &clientspec.APIServer{
			BindAddress: ":8443", HealthBindAddress: ":9082",
			TLS: &clientspec.TLS{CertFile: "second.crt", KeyFile: "first.key"},
		},
	}, merged)
	merged.APIServer.TLS.KeyFile = "changed.key"
	r.Equal("first.key", first.APIServer.TLS.KeyFile)

	// The result shares nothing with what was merged.
	*merged.Controller.PollInterval = typesv1.Duration(time.Hour)
	r.Equal(typesv1.Duration(time.Second), *first.Controller.PollInterval)
}

func TestURL(t *testing.T) {
	require.Equal(t, "https://odg.example.org/base", (&clientspec.Config{Endpoint: "https://odg.example.org/base//"}).URL())
	require.Equal(t, "http://odg:80", (&clientspec.Config{Endpoint: "http://odg:80"}).URL())
}

// TestSections pins what lets one file configure every client of the service that runs
// in a cluster: each client reads the section it knows, the controller the section
// controller and the aggregated API server the section apiserver, and neither needs the
// section of the other.
func TestSections(t *testing.T) {
	r := require.New(t)
	cfg, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://odg:80
    clusterID: kind
    apiserver:
      bindAddress: "127.0.0.1:9443"
      tls:
        certFile: /etc/odg-apiserver/tls/tls.crt
  - type: odg.client.config.ocm.software/v1alpha1
    apiserver:
      healthBindAddress: ":9082"
      tls:
        keyFile: /etc/odg-apiserver/tls/tls.key
`)
	r.NoError(err)
	r.Equal(&clientspec.Config{
		Type: configType, Endpoint: "http://odg:80", ClusterID: "kind", Controller: defaults(),
		APIServer: &clientspec.APIServer{
			BindAddress:       "127.0.0.1:9443",
			HealthBindAddress: ":9082",
			TLS:               &clientspec.TLS{CertFile: "/etc/odg-apiserver/tls/tls.crt", KeyFile: "/etc/odg-apiserver/tls/tls.key"},
		},
	}, cfg)
	r.True(cfg.APIServer.TLS.Enabled())
	r.NoError(cfg.Validate())

	// A configuration without a section is complete: every section has its defaults.
	r.NoError((&clientspec.Config{Endpoint: "http://odg:80", ClusterID: "kind"}).Validate())
	r.False((*clientspec.TLS)(nil).Enabled())
	r.False((&clientspec.TLS{CertFile: "tls.crt"}).Enabled())
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	return out
}

func TestSchema(t *testing.T) {
	var schema map[string]any
	require.NoError(t, json.Unmarshal(clientspec.Config{}.JSONSchema(), &schema))
	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	require.ElementsMatch(t, []string{"type", "endpoint", "clusterID", "controller", "apiserver"}, keys(properties))
}
