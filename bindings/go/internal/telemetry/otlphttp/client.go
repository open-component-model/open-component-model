package otlphttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

// maxDrain limits how much of a response is read to reuse the connection.
const maxDrain = 64 << 10

// Client uploads spans over OTLP/HTTP. Create it with [New].
type Client struct {
	cfg  Config
	http *http.Client
}

var _ otlptrace.Client = (*Client)(nil)

// New returns a client for cfg. It loads the certificate files, so a wrong path
// fails here and not on the first upload.
func New(cfg Config) (*Client, error) {
	if cfg.Endpoint == nil {
		return nil, errors.New("no OTLP endpoint")
	}
	hasTLSFiles := cfg.CAFile != "" || cfg.ClientCertFile != "" || cfg.ClientKeyFile != ""
	if hasTLSFiles && cfg.Endpoint.Scheme != "https" {
		return nil, errors.New("OTLP certificates are set, but the endpoint does not use https")
	}

	httpClient, err := newHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{cfg: cfg, http: httpClient}, nil
}

func newHTTPClient(cfg Config) (*http.Client, error) {
	httpCfg := &httpv1alpha1.Config{
		TimeoutConfig: httpv1alpha1.TimeoutConfig{Timeout: typesv1.NewDuration(cfg.Timeout)},
		TLSConfig:     httpv1alpha1.TLSConfig{RootCAsPEMFile: cfg.CAFile},
	}
	// ocmhttp.New reports a bad CA file only on the first request.
	if _, err := ocmhttp.NewTransportWithTLS(nil, &httpCfg.TLSConfig); err != nil {
		return nil, fmt.Errorf("cannot load the OTLP CA certificate: %w", err)
	}
	client := ocmhttp.New(ocmhttp.WithConfig(httpCfg))

	if cfg.ClientCertFile != "" || cfg.ClientKeyFile != "" {
		if cfg.ClientCertFile == "" || cfg.ClientKeyFile == "" {
			return nil, errors.New("OTLP mTLS needs both a client certificate and a client key")
		}
		cert, err := tls.LoadX509KeyPair(cfg.ClientCertFile, cfg.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("cannot load the OTLP client certificate: %w", err)
		}
		client, err = ocmhttp.CloneTransports(client, func(tr *http.Transport) {
			tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
		})
		if err != nil {
			return nil, fmt.Errorf("cannot apply the OTLP client certificate: %w", err)
		}
	}

	// net/http drops Authorization on a redirect to another host, but forwards
	// custom headers such as an API key.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, nil
}

// Start does nothing: connections are opened on the first upload.
func (c *Client) Start(context.Context) error { return nil }

// Stop does nothing: an upload ends with its context or the timeout.
func (c *Client) Stop(context.Context) error { return nil }

// UploadTraces sends spans to the collector. The error holds the status but not
// the response body, because a collector may echo a rejected credential.
func (c *Client) UploadTraces(ctx context.Context, spans []*tracepb.ResourceSpans) error {
	// TracesData has the wire format of ExportTraceServiceRequest, whose
	// package links gRPC.
	body, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: spans})
	if err != nil {
		return fmt.Errorf("cannot encode spans: %w", err)
	}
	if c.cfg.Gzip {
		if body, err = compress(body); err != nil {
			return fmt.Errorf("cannot compress spans: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("cannot create OTLP request: %w", err)
	}
	req.Header = c.cfg.Headers.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	if c.cfg.Gzip {
		req.Header.Set("Content-Encoding", "gzip")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot send spans: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.CopyN(io.Discard, resp.Body, maxDrain)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("cannot send spans to %s: unexpected status %s", c.cfg.Endpoint, resp.Status)
	}
	return nil
}

func compress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
