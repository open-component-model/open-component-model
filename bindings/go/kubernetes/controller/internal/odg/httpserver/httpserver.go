// Package httpserver serves HTTP for the processes of Open Delivery Gear: HTTP/1.1 and
// HTTP/2 from one listener, with or without TLS, and a shutdown that lets running
// requests end.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// TLS names the key pair of a TLS listener: two files in PEM format.
type TLS struct {
	CertFile, KeyFile string
}

// New returns a server for handler h on addr ("host:port" or ":port") that speaks
// HTTP/1.1 and HTTP/2.
//
// Served with TLS, HTTP/2 is negotiated by ALPN. Served without, HTTP/2 is spoken with
// clients that start with it ("prior knowledge"); every other client gets HTTP/1.1. The
// TLS configuration is left to the defaults of Go: TLS 1.2 is the oldest version
// accepted.
func New(addr string, h http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		Protocols:         protocols,
	}
}

// Listen opens the TCP listener for addr ("host:port" or ":port").
func Listen(ctx context.Context, addr string) (net.Listener, error) {
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %q: %w", addr, err)
	}
	return listener, nil
}

// Serve listens on the address of srv and serves until ctx is done, see [ServeListener].
func Serve(ctx context.Context, srv *http.Server, tls *TLS, shutdownGrace time.Duration) error {
	listener, err := Listen(ctx, srv.Addr)
	if err != nil {
		return err
	}
	return ServeListener(ctx, srv, listener, tls, shutdownGrace)
}

// ServeListener serves srv on listener, with TLS when tls is set, until ctx is done.
// It then stops accepting connections and waits up to shutdownGrace for the running
// requests to end.
//
// The result is nil after a shutdown in which every request ended. Requests that are
// still running when the grace is over are cut off: their connections are closed, which
// cancels their contexts, and the result is an error matching
// [context.DeadlineExceeded]. A server that stops for any other reason, for example
// because the key pair cannot be read, is an error as well. The listener is closed in
// every case.
func ServeListener(ctx context.Context, srv *http.Server, listener net.Listener, tls *TLS, shutdownGrace time.Duration) error {
	// A server that fails before it serves, on its key pair, leaves the listener open.
	defer func() { _ = listener.Close() }()

	served := make(chan error, 1)
	go func() {
		if tls != nil {
			served <- srv.ServeTLS(listener, tls.CertFile, tls.KeyFile)
			return
		}
		served <- srv.Serve(listener)
	}()

	select {
	case err := <-served:
		return ignoreClosed(err)
	case <-ctx.Done():
	}

	// The grace starts now, whatever ended ctx.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		err = errors.Join(fmt.Errorf("requests still running after %s were cut off: %w", shutdownGrace, err), srv.Close())
	}
	return errors.Join(err, ignoreClosed(<-served))
}

// ignoreClosed returns err unless it only says that the server was shut down.
func ignoreClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
