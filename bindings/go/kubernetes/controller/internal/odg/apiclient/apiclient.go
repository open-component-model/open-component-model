// Package apiclient builds the client of the /api/v2 contract of the Open Delivery Gear
// service. It is the one place that does: the controller that mirrors ScanPolicy objects
// calls [New], and so does whatever else in a cluster is a client of the service, so
// that all of them find the service, trust its certificate and present their token in
// the same way.
//
// The package knows the contract and the configuration of a client, and nothing else of
// the service: a binary that imports it links neither the database driver nor the
// telemetry of the service.
package apiclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
)

// headerAuthorization is the header the token is presented in.
const headerAuthorization = "Authorization"

type options struct {
	wrapTransport func(http.RoundTripper) http.RoundTripper
}

// Option configures [New].
type Option func(*options)

// WithTransportWrapper wraps the transport of the HTTP client the API client sends its
// requests with, for example to trace them. The wrapper sees every request as it leaves
// the client: with its User-Agent, and with its token.
func WithTransportWrapper(wrap func(http.RoundTripper) http.RoundTripper) Option {
	return func(o *options) {
		o.wrapTransport = wrap
	}
}

// New returns a client of the service at the endpoint of cfg.
//
//   - TLS trust, timeouts and retries of the connection come from the
//     http.config.ocm.software entries of generic, as for every other outbound connection.
//   - userAgent is the User-Agent of every request.
//   - The token is the one creds resolves for the ODG consumer identity of the endpoint:
//     the property bearerToken, or the content of the file bearerTokenFile names, which is
//     read again for every request (a projected service account token is rotated in
//     place). Without creds, and without a credential for that identity, requests carry
//     no token, which is what a service with authentication turned off expects. The
//     credential is resolved once, here.
func New(ctx context.Context, cfg *clientv1alpha1.Config, generic *genericv1.Config, creds credentials.Resolver, userAgent string, opts ...Option) (odgv2.ClientWithResponsesInterface, error) {
	if cfg == nil {
		return nil, errors.New("the configuration of the Open Delivery Gear client is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration of the Open Delivery Gear client: %w", err)
	}
	o := &options{}
	for _, opt := range opts {
		opt(o)
	}

	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(generic)
	if err != nil {
		return nil, err
	}
	httpClient := httpclient.New(httpclient.WithConfig(httpConfig), httpclient.WithUserAgent(userAgent))
	if o.wrapTransport != nil {
		httpClient.Transport = o.wrapTransport(httpClient.Transport)
	}

	token, err := tokenSource(ctx, cfg.Endpoint, creds)
	if err != nil {
		return nil, err
	}
	clientOptions := []odgv2.ClientOption{odgv2.WithHTTPClient(httpClient)}
	if token != nil {
		clientOptions = append(clientOptions, odgv2.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			value, err := token()
			if err != nil {
				return err
			}
			req.Header.Set(headerAuthorization, "Bearer "+value)
			return nil
		}))
	}

	client, err := odgv2.NewClientWithResponses(cfg.URL(), clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create the Open Delivery Gear client for %s: %w", cfg.Endpoint, err)
	}
	return client, nil
}

// tokenSource returns the function that gives the token of a request, and nil when no
// token is configured for the endpoint.
func tokenSource(ctx context.Context, endpoint string, creds credentials.Resolver) (func() (string, error), error) {
	if creds == nil {
		return nil, nil
	}
	identity, err := identityv1.ODG(endpoint)
	if err != nil {
		return nil, err
	}
	resolved, err := creds.Resolve(ctx, identity)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the credentials for the Open Delivery Gear service at %s: %w", endpoint, err)
	}
	properties, err := identityv1.CredentialProperties(resolved)
	if err != nil {
		return nil, fmt.Errorf("credentials for the Open Delivery Gear service at %s: %w", endpoint, err)
	}

	token, file := properties[identityv1.CredentialBearerToken], properties[identityv1.CredentialBearerTokenFile]
	switch {
	case token != "" && file != "":
		return nil, fmt.Errorf("credentials for the Open Delivery Gear service at %s: set one of the properties %s and %s, not both",
			endpoint, identityv1.CredentialBearerToken, identityv1.CredentialBearerTokenFile)
	case token != "":
		return func() (string, error) { return token, nil }, nil
	case file != "":
		return func() (string, error) { return readToken(file) }, nil
	default:
		return nil, fmt.Errorf("credentials for the Open Delivery Gear service at %s: one of the properties %s and %s is required",
			endpoint, identityv1.CredentialBearerToken, identityv1.CredentialBearerTokenFile)
	}
}

// readToken reads the token a file holds. A file that cannot be read, or that is empty,
// fails the request: sending it without a token would be answered with a misleading 401.
func readToken(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read the token of the Open Delivery Gear service: %w", err)
	}
	token := strings.TrimSpace(string(content))
	if token == "" {
		return "", fmt.Errorf("the token file %s of the Open Delivery Gear service is empty", path)
	}
	return token, nil
}
