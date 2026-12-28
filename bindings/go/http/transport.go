package http

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	nethttp "net/http"
	"os"
	"slices"
	"time"

	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

// Dialer defaults mirroring http.DefaultTransport's net.Dialer (see
// net/http.DefaultTransport in the Go source). They are used only when
// the caller sets TCPDialTimeout or TCPKeepAlive — see NewTransport.
const (
	defaultDialTimeout = 30 * time.Second
	defaultKeepAlive   = 30 * time.Second
)

// HTTP/2 connection health checks. HTTP/2 multiplexes every request to a host
// over one connection; without pings a connection that silently stops
// delivering frames (NAT/LB idle drop, black-holed route) stalls all of them
// until the kernel gives up retransmitting. Variables so tests can shorten them.
var (
	http2SendPingTimeout = 30 * time.Second
	http2PingTimeout     = 15 * time.Second
)

// NewTransport returns an *http.Transport that starts as a clone of
// http.DefaultTransport and selectively overrides timeouts from cfg.
// A nil or empty cfg returns a clone of http.DefaultTransport with
// compression disabled and HTTP/2 health-check pings enabled.
//
// Responses are returned as the server sent them: the transport adds no
// Accept-Encoding header and never decodes gzip transparently, because OCM
// hashes and forwards response bodies. Use WithCompression on New for
// metadata fetches whose bytes are only parsed.
//
// Setting TCPDialTimeout or TCPKeepAlive replaces the transport's DialContext
// with a fresh net.Dialer; http.Transport.Clone() does not expose the dialer
// behind http.DefaultTransport's DialContext, so it cannot be partially
// overridden. The replacement dialer starts from the same Timeout/KeepAlive
// defaults http.DefaultTransport uses (30s each, see defaultDialTimeout /
// defaultKeepAlive), and only the cfg fields that are non-nil overwrite them.
// Setting one TCP field without the other therefore leaves the other at that
// documented 30s default rather than at any value http.DefaultTransport's
// dialer happens to use today.
func NewTransport(cfg *httpv1alpha1.TimeoutConfig) *nethttp.Transport {
	dt, ok := nethttp.DefaultTransport.(*nethttp.Transport)
	if !ok {
		dt = &nethttp.Transport{}
	}
	transport := dt.Clone()
	transport.DisableCompression = true
	transport.HTTP2 = &nethttp.HTTP2Config{
		SendPingTimeout: http2SendPingTimeout,
		PingTimeout:     http2PingTimeout,
	}

	if cfg == nil {
		return transport
	}

	if cfg.TCPDialTimeout != nil || cfg.TCPKeepAlive != nil {
		transport.DialContext = newDialer(cfg).DialContext
	}

	if cfg.TLSHandshakeTimeout != nil {
		transport.TLSHandshakeTimeout = time.Duration(*cfg.TLSHandshakeTimeout)
	}

	if cfg.ResponseHeaderTimeout != nil {
		transport.ResponseHeaderTimeout = time.Duration(*cfg.ResponseHeaderTimeout)
	}

	if cfg.IdleConnTimeout != nil {
		transport.IdleConnTimeout = time.Duration(*cfg.IdleConnTimeout)
	}

	return transport
}

// NewTransportWithTLS returns NewTransport(cfg) with tlsCfg applied. Custom root
// CAs are added to a copy of the system pool so public servers keep verifying; a
// load failure is returned rather than silently ignored. InsecureSkipVerify wins
// over root CAs. http.DefaultTransport is never mutated.
func NewTransportWithTLS(cfg *httpv1alpha1.TimeoutConfig, tlsCfg *httpv1alpha1.TLSConfig) (*nethttp.Transport, error) {
	transport := NewTransport(cfg)
	if tlsCfg == nil {
		return transport, nil
	}

	insecure := tlsCfg.InsecureSkipVerify != nil && *tlsCfg.InsecureSkipVerify

	var rootCAs *x509.CertPool
	if !insecure {
		var err error
		if rootCAs, err = rootCAPoolFromTLSConfig(tlsCfg); err != nil {
			return nil, err
		}
		if rootCAs == nil {
			return transport, nil
		}
	}

	var tlsConf *tls.Config
	if transport.TLSClientConfig != nil {
		tlsConf = transport.TLSClientConfig.Clone()
	} else {
		tlsConf = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if insecure {
		tlsConf.InsecureSkipVerify = true //nolint:gosec // G402: explicit user opt-in via TLSConfig.InsecureSkipVerify, warned about below
		slog.Warn("HTTP transport built with InsecureSkipVerify=true; TLS certificate verification is disabled — connections are vulnerable to MITM attacks")
	} else {
		tlsConf.RootCAs = rootCAs
	}
	transport.TLSClientConfig = tlsConf

	return transport, nil
}

// newHostTransport builds the *http.Transport for one resolved host
// configuration (global or per-host): timeouts, TLS and protocol selection.
// A nil hc yields the defaults.
func newHostTransport(hc *httpv1alpha1.HostConfig) (*nethttp.Transport, error) {
	if hc == nil {
		return NewTransport(nil), nil
	}
	transport, err := NewTransportWithTLS(&hc.TimeoutConfig, &hc.TLSConfig)
	if err != nil {
		return nil, err
	}
	applyProtocolConfig(transport, &hc.ProtocolConfig)
	return transport, nil
}

// applyProtocolConfig restricts transport to HTTP/1.1 when DisableHTTP2 is set.
// Restricting Transport.Protocols alone is not enough: the TLS config cloned
// from http.DefaultTransport already advertises "h2" via ALPN, and a server
// selecting it would then answer in a protocol the transport no longer speaks.
func applyProtocolConfig(transport *nethttp.Transport, pc *httpv1alpha1.ProtocolConfig) {
	if pc == nil || pc.DisableHTTP2 == nil || !*pc.DisableHTTP2 {
		return
	}
	var protocols nethttp.Protocols
	protocols.SetHTTP1(true)
	transport.Protocols = &protocols
	if transport.TLSClientConfig != nil {
		tlsConf := transport.TLSClientConfig.Clone()
		tlsConf.NextProtos = slices.DeleteFunc(slices.Clone(tlsConf.NextProtos), func(p string) bool { return p == "h2" })
		transport.TLSClientConfig = tlsConf
	}
}

// rootCAPoolFromTLSConfig builds an x509 pool for the transport from the custom
// root CA material on tlsCfg, appended to a clone of the system trust pool so
// public CAs keep working. It returns nil, nil when no custom roots are set.
// RootCAsPEM (inline) takes precedence over RootCAsPEMFile (path).
func rootCAPoolFromTLSConfig(tlsCfg *httpv1alpha1.TLSConfig) (*x509.CertPool, error) {
	var pem []byte
	var source string
	switch {
	case tlsCfg.RootCAsPEM != "":
		pem, source = []byte(tlsCfg.RootCAsPEM), "rootCAsPEM"
	case tlsCfg.RootCAsPEMFile != "":
		data, err := os.ReadFile(tlsCfg.RootCAsPEMFile)
		if err != nil {
			return nil, fmt.Errorf("http: reading TLS root CA file %q: %w", tlsCfg.RootCAsPEMFile, err)
		}
		pem, source = data, "rootCAsPEMFile"
	default:
		return nil, nil
	}

	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("http: no valid certificates found in %s", source)
	}
	return pool, nil
}

// newDialer builds the net.Dialer used to replace DialContext when the
// caller sets either TCP-level timeout. The dialer starts from the same
// defaults http.DefaultTransport uses (defaultDialTimeout / defaultKeepAlive)
// and the non-nil fields on cfg override them. It is unexported and tested
// via dialer_internal_test.go (an internal test in package http).
func newDialer(cfg *httpv1alpha1.TimeoutConfig) *net.Dialer {
	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultKeepAlive,
	}
	if cfg.TCPDialTimeout != nil {
		dialer.Timeout = time.Duration(*cfg.TCPDialTimeout)
	}
	if cfg.TCPKeepAlive != nil {
		dialer.KeepAlive = time.Duration(*cfg.TCPKeepAlive)
	}
	return dialer
}

// NewClient returns an *http.Client whose Transport is produced by
// NewTransportWithTLS and whose Timeout reflects cfg.Timeout. A nil
// cfg.Timeout leaves the client with no overall deadline (Go's http.Client
// default). A nil cfg returns an *http.Client with a default Transport and no
// Timeout.
//
// NewClient produces a plain client with no retry behaviour. For the
// retry-enabled client used for OCI registry traffic, use New. Seekable request
// bodies are still made replayable so the transport can resend them after an
// HTTP/2 GOAWAY (see replayableBodyTransport).
func NewClient(cfg *httpv1alpha1.Config) *nethttp.Client {
	build := func(hc *httpv1alpha1.HostConfig) nethttp.RoundTripper {
		base, err := newHostTransport(hc)
		if err != nil {
			return errorRoundTripper{err: err}
		}
		rt := nethttp.RoundTripper(&replayableBodyTransport{base: base})
		if insecureSkipVerify(hc) {
			rt = &insecureWarnTransport{base: rt}
		}
		return rt
	}
	return &nethttp.Client{
		Transport: buildRoutingTransport(cfg, build),
		Timeout:   clientLevelTimeout(cfg),
	}
}

func insecureSkipVerify(hc *httpv1alpha1.HostConfig) bool {
	return hc != nil && hc.InsecureSkipVerify != nil && *hc.InsecureSkipVerify
}
