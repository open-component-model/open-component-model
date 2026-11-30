package v1alpha1_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	telemetryspec "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("telemetry.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*telemetryspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return telemetryspec.LookupConfig(&generic)
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the empty configuration", func(t *testing.T) {
		r := require.New(t)
		cfg, err := telemetryspec.LookupConfig(nil)
		r.NoError(err)
		r.Equal(&telemetryspec.Config{Type: configType}, cfg)
	})

	tests := []struct {
		name string
		yaml string
		want telemetryspec.Config
	}{
		{
			name: "no entry gives the empty configuration",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
		},
		{
			name: "an entry is read, versioned or not",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: telemetry.config.ocm.software
    serviceName: odg
    otlp:
      endpoint: http://otel-collector:4318
`,
			want: telemetryspec.Config{ServiceName: "odg", OTLP: telemetryspec.OTLP{Endpoint: "http://otel-collector:4318"}},
		},
		{
			name: "the last non-empty value wins, field by field",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: telemetry.config.ocm.software/v1alpha1
    serviceName: first
    otlp:
      endpoint: http://first:4318
  - type: telemetry.config.ocm.software/v1alpha1
    serviceName: second
  - type: telemetry.config.ocm.software/v1alpha1
    otlp:
      endpoint: https://third.example.org/otlp/
`,
			want: telemetryspec.Config{ServiceName: "second", OTLP: telemetryspec.OTLP{Endpoint: "https://third.example.org/otlp/"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			cfg, err := lookup(t, tc.yaml)
			r.NoError(err)
			tc.want.Type = configType
			r.Equal(&tc.want, cfg)
		})
	}

	t.Run("an invalid entry is rejected even when a later entry replaces its value", func(t *testing.T) {
		_, err := lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: telemetry.config.ocm.software/v1alpha1
    otlp:
      endpoint: collector:4318
  - type: telemetry.config.ocm.software/v1alpha1
    otlp:
      endpoint: http://collector:4318
`)
		require.ErrorContains(t, err, "invalid telemetry config")
		require.ErrorContains(t, err, `"collector:4318"`)
	})
}

func TestValidateEndpoint(t *testing.T) {
	tests := []struct {
		endpoint string
		wantErr  string
	}{
		{endpoint: ""},
		{endpoint: "http://otel-collector:4318"},
		{endpoint: "https://collector.example.org"},
		{endpoint: "https://collector.example.org/otlp/"},
		{endpoint: "http://[::1]:4318"},
		// Each of these makes an exporter post somewhere else without any error.
		{endpoint: "collector.invalid:4318", wantErr: "must be an http:// or https:// URL"},
		{endpoint: "otel-collector", wantErr: "must be an http:// or https:// URL"},
		{endpoint: "://bad", wantErr: "invalid otlp.endpoint"},
		{endpoint: "grpc://collector:4317", wantErr: "must be an http:// or https:// URL"},
		{endpoint: "http://", wantErr: "the URL has no host"},
		{endpoint: "http://:4318", wantErr: "the URL has no host"},
		{endpoint: "/v1/traces", wantErr: "must be an http:// or https:// URL"},
		{endpoint: "http://collector:4318?x=1", wantErr: "without user, query and fragment"},
		{endpoint: "http://user@collector:4318", wantErr: "without user, query and fragment"},
	}
	for _, tc := range tests {
		t.Run(tc.endpoint, func(t *testing.T) {
			cfg := telemetryspec.Config{OTLP: telemetryspec.OTLP{Endpoint: tc.endpoint}}
			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestBaseURL(t *testing.T) {
	tests := map[string]string{
		"":                             "",
		"http://collector:4318":        "http://collector:4318",
		"http://collector:4318/":       "http://collector:4318",
		"https://c.example.org/otlp//": "https://c.example.org/otlp",
	}
	for endpoint, want := range tests {
		otlp := telemetryspec.OTLP{Endpoint: endpoint}
		require.Equal(t, want, otlp.BaseURL())
	}
}
