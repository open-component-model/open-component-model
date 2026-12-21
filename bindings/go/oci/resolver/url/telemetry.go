package url

import (
	"net/http"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

// instrument returns client with its transport wrapped for spans. It works on
// a copy, so the caller's client and its transport stay as they were, and the
// copy keeps the concrete type, which remotestore switches on for chunked
// pushes. For a client type whose transport is out of reach, client is
// returned as passed.
func instrument(client remote.Client) remote.Client {
	switch c := client.(type) {
	case *auth.Client:
		if c == nil || c.Client == nil {
			return client
		}
		copyClient := c.Clone()
		copyClient.Client = instrumentHTTP(c.Client)
		return copyClient
	case *http.Client:
		if c == nil {
			return client
		}
		return instrumentHTTP(c)
	default:
		return client
	}
}

// instrumentHTTP returns a copy of base whose transport is otelhttp around the
// original transport. It uses the global tracer provider, which delegates to
// a provider the program sets later, so wrapping before that is fine. The
// provider is wrapped to redact URLs, because otelhttp writes the full URL of
// each hop to url.full, and a redirect to a pre-signed storage URL carries its
// credential in the query.
func instrumentHTTP(base *http.Client) *http.Client {
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	copyClient := *base
	copyClient.Transport = otelhttp.NewTransport(
		inner,
		otelhttp.WithTracerProvider(telemetry.RedactingTracerProvider(otel.GetTracerProvider())),
	)
	return &copyClient
}
