package scannerapp

import (
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	serverv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// NewServerConfig returns the listener configuration for the server section of a
// scanner configuration and the number of scans the driver allows at once.
//
// Settings the section leaves open get the defaults of the server package; a nil
// section is all defaults. TLS is served only with a complete key pair.
func NewServerConfig(server *serverv1alpha1.Server, maxConcurrentScans int) ServerConfig {
	var settings serverv1alpha1.Server
	if server != nil {
		settings = *server
	}
	serverv1alpha1.WithDefaults(&settings)

	config := ServerConfig{
		BindAddress:        settings.BindAddress,
		MaxConcurrentScans: maxConcurrentScans,
		ShutdownGrace:      time.Duration(*settings.ShutdownGrace),
	}
	if tls := settings.TLS; tls.Enabled() {
		config.TLS = &httpserver.TLS{CertFile: tls.CertFile, KeyFile: tls.KeyFile}
	}
	return config
}
