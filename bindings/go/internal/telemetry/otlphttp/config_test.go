package otlphttp

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clearEnv unsets every variable the package reads, so the developer's own
// environment cannot change a test.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"ENDPOINT", "HEADERS", "CERTIFICATE", "CLIENT_CERTIFICATE", "CLIENT_KEY", "TIMEOUT", "COMPRESSION", "PROTOCOL",
	} {
		t.Setenv(envPrefix+key, "")
		t.Setenv(envTracesPrefix+key, "")
	}
}

func TestConfigFromEnv_Endpoint(t *testing.T) {
	tests := []struct {
		name, endpoint, tracesEndpoint string
		want                           string
		wantErr                        bool
	}{
		{name: "base URL gets the traces path", endpoint: "http://c:4318", want: "http://c:4318/v1/traces"},
		{name: "base URL with a slash", endpoint: "http://c:4318/", want: "http://c:4318/v1/traces"},
		{name: "base URL with a path", endpoint: "https://c/otlp", want: "https://c/otlp/v1/traces"},
		{name: "traces URL is used as it is", tracesEndpoint: "https://c/custom", want: "https://c/custom"},
		{name: "traces URL without a path", tracesEndpoint: "https://c", want: "https://c/"},
		{name: "traces URL wins", endpoint: "http://a", tracesEndpoint: "http://b/x", want: "http://b/x"},
		{name: "credentials are dropped", tracesEndpoint: "https://u:s3cret@c/x?key=s3cret#s3cret", want: "https://c/x"},
		{name: "no scheme", endpoint: "s3cret:4318", wantErr: true},
		{name: "other scheme", endpoint: "grpc://s3cret:4317", wantErr: true},
		{name: "not a URL", endpoint: "http://u:s3cret@c:port", wantErr: true},
		{name: "unset", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			clearEnv(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tt.endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tt.tracesEndpoint)

			cfg, err := ConfigFromEnv(t.Context())
			if tt.wantErr {
				r.ErrorContains(err, "OTEL_EXPORTER_OTLP_ENDPOINT")
				r.NotContains(err.Error(), "s3cret")
				return
			}
			r.NoError(err)
			r.Equal(tt.want, cfg.Endpoint.String())
		})
	}
}

func TestConfigFromEnv_Values(t *testing.T) {
	r := require.New(t)
	clearEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://c")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "ignored=1")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "Authorization=Bearer%20a=b, api-key = k ,")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "ca.pem")
	t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "cert.pem")
	t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_KEY", "key.pem")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "1500")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "gzip")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")

	cfg, err := ConfigFromEnv(t.Context())
	r.NoError(err)
	assert.Equal(t, http.Header{"Authorization": {"Bearer a=b"}, "Api-Key": {"k"}}, cfg.Headers)
	assert.Equal(t, "ca.pem", cfg.CAFile)
	assert.Equal(t, "cert.pem", cfg.ClientCertFile)
	assert.Equal(t, "key.pem", cfg.ClientKeyFile)
	assert.Equal(t, 1500*time.Millisecond, cfg.Timeout)
	assert.True(t, cfg.Gzip)
}

func TestConfigFromEnv_Defaults(t *testing.T) {
	r := require.New(t)
	clearEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://c")

	cfg, err := ConfigFromEnv(t.Context())
	r.NoError(err)
	assert.Empty(t, cfg.Headers)
	assert.Equal(t, 10*time.Second, cfg.Timeout)
	assert.False(t, cfg.Gzip)
}

func TestConfigFromEnv_ErrorsNameTheVariableNotTheValue(t *testing.T) {
	tests := []struct{ name, key, value string }{
		{name: "header without a value", key: "HEADERS", value: "s3cret"},
		{name: "header with a bad name", key: "HEADERS", value: "s3 cret=x"},
		{name: "header with a bad escape", key: "HEADERS", value: "api-key=s3cret%zz"},
		{name: "header with a line break", key: "HEADERS", value: "api-key=s3cret%0Ax"},
		{name: "timeout", key: "TIMEOUT", value: "s3cret"},
		{name: "negative timeout", key: "TIMEOUT", value: "-1"},
		{name: "compression", key: "COMPRESSION", value: "s3cret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			clearEnv(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://c")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_"+tt.key, tt.value)

			_, err := ConfigFromEnv(t.Context())
			r.ErrorContains(err, "OTEL_EXPORTER_OTLP_TRACES_"+tt.key)
			r.NotContains(err.Error(), "s3")
		})
	}
}
