package v1alpha1

import (
	"errors"
	"fmt"
	"net"
	"time"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
)

// Defaults WithDefaults applies to settings that are not configured.
const (
	// DefaultBindAddress is the default of Server.BindAddress.
	DefaultBindAddress = ":8080"
	// DefaultShutdownGrace is the default of Server.ShutdownGrace.
	DefaultShutdownGrace = 25 * time.Second
)

// Server configures the listener of a scanner service.
//
// +k8s:deepcopy-gen=true
// +ocm:jsonschema-gen=true
type Server struct {
	// BindAddress is the address the service listens on as "host:port" or ":port".
	// Default: ":8080".
	BindAddress string `json:"bindAddress,omitempty"`

	// TLS makes the service serve HTTPS. Without it the service serves HTTP/1.1 and
	// cleartext HTTP/2.
	TLS *TLS `json:"tls,omitzero"`

	// ShutdownGrace is how long the service waits for running scans to end when it is
	// told to stop, before it cuts them off. Default: 25s.
	ShutdownGrace *typesv1.Duration `json:"shutdownGrace,omitzero"`
}

// TLS names the key pair of a TLS listener.
//
// +k8s:deepcopy-gen=true
type TLS struct {
	// CertFile is the path of the PEM-encoded certificate chain.
	CertFile string `json:"certFile,omitempty"`
	// KeyFile is the path of the PEM-encoded private key.
	KeyFile string `json:"keyFile,omitempty"`
}

// Enabled reports whether a key pair is configured.
func (t *TLS) Enabled() bool {
	return t != nil && t.CertFile != "" && t.KeyFile != ""
}

// Validate checks the settings; nil is valid. Errors name a setting by its path in the
// scanner configuration, "server.bindAddress" for example.
//
// Settings that are going to be merged with others are not complete: they may name
// half of a key pair, which only the merged settings can be checked for.
func (s *Server) Validate(complete bool) error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.BindAddress != "" {
		if _, _, err := net.SplitHostPort(s.BindAddress); err != nil {
			errs = append(errs, fmt.Errorf("invalid server.bindAddress %q: %w", s.BindAddress, err))
		}
	}
	if tls := s.TLS; complete && tls != nil && (tls.CertFile == "") != (tls.KeyFile == "") {
		errs = append(errs, errors.New("invalid server.tls: certFile and keyFile must be set together"))
	}
	if grace := s.ShutdownGrace; grace != nil && time.Duration(*grace) <= 0 {
		errs = append(errs, fmt.Errorf("invalid value for server.shutdownGrace: %s, must be positive", time.Duration(*grace)))
	}
	return errors.Join(errs...)
}

// Merge merges the settings of several configuration entries: for every setting the
// last configured value wins. The certificate and the key of a key pair are settings of
// their own. No defaults are applied, and the result is nil when no entry has a server
// section.
func Merge(servers ...*Server) *Server {
	var merged *Server
	for _, server := range servers {
		if server == nil {
			continue
		}
		if merged == nil {
			merged = new(Server)
		}
		if server.BindAddress != "" {
			merged.BindAddress = server.BindAddress
		}
		if tls := server.TLS; tls != nil {
			if merged.TLS == nil {
				merged.TLS = new(TLS)
			}
			if tls.CertFile != "" {
				merged.TLS.CertFile = tls.CertFile
			}
			if tls.KeyFile != "" {
				merged.TLS.KeyFile = tls.KeyFile
			}
		}
		if server.ShutdownGrace != nil {
			merged.ShutdownGrace = server.ShutdownGrace
		}
	}
	return merged
}

// WithDefaults returns the settings with what is not configured set to its default: the
// result is never nil and has a bind address and a shutdown grace. TLS has no default.
// The settings passed in are changed and returned unless they are nil.
func WithDefaults(s *Server) *Server {
	if s == nil {
		s = new(Server)
	}
	if s.BindAddress == "" {
		s.BindAddress = DefaultBindAddress
	}
	if s.ShutdownGrace == nil {
		s.ShutdownGrace = typesv1.NewDuration(DefaultShutdownGrace)
	}
	return s
}
