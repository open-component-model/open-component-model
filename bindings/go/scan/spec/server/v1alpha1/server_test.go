package v1alpha1_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name     string
		server   *serverspec.Server
		complete bool
		wantErr  string
	}{
		{name: "no settings", complete: true},
		{name: "empty settings", server: &serverspec.Server{}, complete: true},
		{
			name: "every setting",
			server: &serverspec.Server{
				BindAddress:   "127.0.0.1:9443",
				TLS:           &serverspec.TLS{CertFile: "tls.crt", KeyFile: "tls.key"},
				ShutdownGrace: typesv1.NewDuration(time.Minute),
			},
			complete: true,
		},
		{name: "an empty key pair", server: &serverspec.Server{TLS: &serverspec.TLS{}}, complete: true},
		{name: "a bind address without port", server: &serverspec.Server{BindAddress: "localhost"}, wantErr: `invalid server.bindAddress "localhost"`},
		{
			name:     "half a key pair",
			server:   &serverspec.Server{TLS: &serverspec.TLS{KeyFile: "tls.key"}},
			complete: true,
			wantErr:  "invalid server.tls: certFile and keyFile must be set together",
		},
		{name: "half a key pair in settings that are merged later", server: &serverspec.Server{TLS: &serverspec.TLS{KeyFile: "tls.key"}}},
		{
			name:    "a shutdown grace of zero",
			server:  &serverspec.Server{ShutdownGrace: typesv1.NewDuration(0)},
			wantErr: "invalid value for server.shutdownGrace: 0s, must be positive",
		},
		{
			name:    "every error is reported",
			server:  &serverspec.Server{BindAddress: "8080", ShutdownGrace: typesv1.NewDuration(-time.Second)},
			wantErr: "invalid value for server.shutdownGrace: -1s",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.server.Validate(tc.complete)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMerge(t *testing.T) {
	require.Nil(t, serverspec.Merge(), "without a server section there is none to merge")
	require.Nil(t, serverspec.Merge(nil, nil))
	require.Equal(t, &serverspec.Server{}, serverspec.Merge(nil, &serverspec.Server{}), "no defaults are applied")

	first := &serverspec.Server{
		BindAddress:   ":9000",
		TLS:           &serverspec.TLS{CertFile: "first.crt"},
		ShutdownGrace: typesv1.NewDuration(time.Minute),
	}
	second := &serverspec.Server{TLS: &serverspec.TLS{KeyFile: "second.key"}}
	third := &serverspec.Server{BindAddress: ":9001", TLS: &serverspec.TLS{}}
	require.Equal(t, &serverspec.Server{
		BindAddress:   ":9001",
		TLS:           &serverspec.TLS{CertFile: "first.crt", KeyFile: "second.key"},
		ShutdownGrace: typesv1.NewDuration(time.Minute),
	}, serverspec.Merge(first, nil, second, third), "the last configured value wins, setting by setting")
	require.Equal(t, &serverspec.TLS{CertFile: "first.crt"}, first.TLS, "the entries are not changed")
}

func TestWithDefaults(t *testing.T) {
	defaults := &serverspec.Server{BindAddress: ":8080", ShutdownGrace: typesv1.NewDuration(25 * time.Second)}
	require.Equal(t, defaults, serverspec.WithDefaults(nil))
	require.Equal(t, defaults, serverspec.WithDefaults(&serverspec.Server{}))

	configured := &serverspec.Server{
		BindAddress:   "127.0.0.1:9443",
		TLS:           &serverspec.TLS{CertFile: "tls.crt", KeyFile: "tls.key"},
		ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
	}
	want := *configured
	require.Equal(t, &want, serverspec.WithDefaults(configured), "what is configured is kept")
}

func TestTLSEnabled(t *testing.T) {
	var none *serverspec.TLS
	require.False(t, none.Enabled())
	require.False(t, (&serverspec.TLS{}).Enabled())
	require.False(t, (&serverspec.TLS{CertFile: "tls.crt"}).Enabled())
	require.True(t, (&serverspec.TLS{CertFile: "tls.crt", KeyFile: "tls.key"}).Enabled())
}
