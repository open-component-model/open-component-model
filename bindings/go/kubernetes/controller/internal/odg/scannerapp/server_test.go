package scannerapp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

func TestNewServerConfig(t *testing.T) {
	defaults := ServerConfig{BindAddress: ":8080", MaxConcurrentScans: 2, ShutdownGrace: 25 * time.Second}
	tests := []struct {
		name   string
		server *serverv1alpha1.Server
		want   ServerConfig
	}{
		{name: "no server section", want: defaults},
		{name: "an empty server section", server: &serverv1alpha1.Server{}, want: defaults},
		{name: "the defaults a configuration lookup applied", server: serverv1alpha1.WithDefaults(nil), want: defaults},
		{
			name: "every setting",
			server: &serverv1alpha1.Server{
				BindAddress:   "127.0.0.1:9443",
				TLS:           &serverv1alpha1.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
				ShutdownGrace: typesv1.NewDuration(10 * time.Minute),
			},
			want: ServerConfig{
				BindAddress:        "127.0.0.1:9443",
				TLS:                &httpserver.TLS{CertFile: "/etc/tls/tls.crt", KeyFile: "/etc/tls/tls.key"},
				MaxConcurrentScans: 2,
				ShutdownGrace:      10 * time.Minute,
			},
		},
		{
			name:   "an empty key pair serves without TLS",
			server: &serverv1alpha1.Server{TLS: &serverv1alpha1.TLS{}},
			want:   defaults,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, NewServerConfig(tc.server, 2))
		})
	}
}
