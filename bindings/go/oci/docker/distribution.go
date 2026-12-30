package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	slogcontext "github.com/veqryn/slog-context"
)

// ErrCatalogUnsupported reports that a registry does not implement the
// standard Distribution catalog endpoint (/v2/_catalog). Callers receive this
// typed error instead of an empty list when the registry answers with HTTP
// 404 or the Distribution error code UNSUPPORTED.
var ErrCatalogUnsupported = errors.New("registry does not support the distribution catalog endpoint")

// DistributionCatalog lists repository names through the standard
// Distribution catalog endpoint (GET /v2/_catalog). It paginates with the last
// cursor and the Link header and lets the registry select the page size. It is
// the only catalog this package provides.
//
// Catalog API: https://distribution.github.io/distribution/spec/api/#catalog
type DistributionCatalog struct {
	registry *remote.Registry
	host     string
}

var _ RepositoryCatalog = (*DistributionCatalog)(nil)

// NewDistributionCatalog builds a DistributionCatalog from the given
// options.
func NewDistributionCatalog(opts CatalogOptions) (RepositoryCatalog, error) {
	reg, err := remote.NewRegistry(opts.Host)
	if err != nil {
		return nil, fmt.Errorf("failed to create registry client for host %q: %w", opts.Host, err)
	}
	reg.PlainHTTP = opts.PlainHTTP
	// Leave RepositoryListPageSize at 0 so ORAS does not send an "n" query
	// parameter. A registry with catalog.maxentries below any fixed page size
	// answers 400 PAGINATION_NUMBER_INVALID when "n" exceeds it; without "n" the
	// registry picks its own page size (the Distribution default is 100).
	// Pick the client in this order: an explicit auth client (so the token flow
	// and credentials apply), then the shared OCM HTTP client (so its TLS, proxy
	// and timeout settings apply). A provided auth client is used as is and is
	// not modified; the caller sets its base HTTP client (oci/credentials.AuthClient
	// already does). Without either, use the ORAS default client.
	var client remote.Client = auth.DefaultClient
	switch {
	case opts.AuthClient != nil:
		client = opts.AuthClient
	case opts.HTTPClient != nil:
		client = &auth.Client{Client: opts.HTTPClient, Cache: auth.NewCache()}
	}
	reg.Client = &markingClient{client: client}

	return &DistributionCatalog{
		registry: reg,
		host:     opts.Host,
	}, nil
}

// Repositories lists repository names through the Distribution catalog
// endpoint. It delegates to ORAS remote.Registry.Repositories and maps a
// catalog-unsupported outcome (HTTP 404 or Distribution error code
// UNSUPPORTED) to ErrCatalogUnsupported. Errors returned by fn are passed
// through unchanged, so a callback failure is never reported as a catalog
// problem.
func (c *DistributionCatalog) Repositories(ctx context.Context, last string, fn func(repos []string) error) error {
	c.loggerFor(ctx).DebugContext(ctx, "listing repositories via distribution catalog", "last", last)

	var callbackErr error
	err := c.registry.Repositories(ctx, last, func(repos []string) error {
		if e := fn(repos); e != nil {
			callbackErr = e
			return e
		}
		return nil
	})
	// A callback error is the caller's own error, not a registry error, so
	// return it unwrapped and do not classify it as catalog-unsupported.
	if callbackErr != nil {
		return callbackErr
	}
	if err == nil {
		return nil
	}
	// An error from the HTTP client is never a catalog answer, even when it
	// carries an ErrorResponse (for example from a failed token request).
	if clientErr, ok := errors.AsType[*clientError](err); ok {
		return fmt.Errorf("failed to list repositories: %w", clientErr.err)
	}
	if isCatalogUnsupported(err) {
		return fmt.Errorf("%w: %w", ErrCatalogUnsupported, err)
	}
	if cursor, hasLast, badRequest := badRequestCursor(err); badRequest {
		if hasLast {
			return fmt.Errorf("the registry rejected the catalog cursor %q: %w", cursor, err)
		}
		return fmt.Errorf("the registry rejected the catalog request (HTTP 400): %w", err)
	}
	return fmt.Errorf("failed to list repositories: %w", err)
}

// markingClient wraps the selected client and marks every error its Do
// returns as a clientError. ORAS turns a non-200 catalog response into an
// ErrorResponse itself, but the auth client returns the same type for a failed
// token request, and a catalog page or a token service can use any URL path.
// Marking the errors from Do is the only reliable way to tell them apart.
type markingClient struct {
	client remote.Client
}

func (c *markingClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, &clientError{err: err}
	}
	return resp, nil
}

// clientError marks an error returned by the HTTP client, such as a transport,
// context or token error. It keeps the message of the wrapped error.
type clientError struct {
	err error
}

func (e *clientError) Error() string { return e.err.Error() }

func (e *clientError) Unwrap() error { return e.err }

// badRequestCursor reports whether err is an HTTP 400 rejection from the catalog
// endpoint. When the failing request carried a "last" cursor, it returns that
// cursor with hasLast true, so the caller can name the cursor the registry
// rejected (some registries, such as ghcr.io, reject certain last values). The
// ORAS client paginates internally, so the failing page is identified by the
// "last" query parameter on the error response URL, not by the cursor this call
// started with. A 400 without a "last" cursor is a different rejection and must
// not be reported as a cursor problem.
func badRequestCursor(err error) (cursor string, hasLast bool, badRequest bool) {
	var errResp *errcode.ErrorResponse
	if !errors.As(err, &errResp) || errResp.StatusCode != http.StatusBadRequest {
		return "", false, false
	}
	if errResp.URL == nil {
		return "", false, true
	}
	q := errResp.URL.Query()
	if !q.Has("last") {
		return "", false, true
	}
	return q.Get("last"), true, true
}

// isCatalogUnsupported reports whether err indicates that the registry does
// not implement the catalog endpoint. It matches an HTTP 404 response and the
// Distribution error code UNSUPPORTED from the catalog endpoint.
func isCatalogUnsupported(err error) bool {
	var errResp *errcode.ErrorResponse
	if errors.As(err, &errResp) {
		// Decide on the response alone. Its UNSUPPORTED code is also reachable as
		// a bare errcode.Error, which must not override the response.
		if errResp.StatusCode == http.StatusNotFound {
			return true
		}
		for _, e := range errResp.Errors {
			if e.Code == errcode.ErrorCodeUnsupported {
				return true
			}
		}
		return false
	}

	var errCode errcode.Error
	if errors.As(err, &errCode) && errCode.Code == errcode.ErrorCodeUnsupported {
		return true
	}

	return false
}

// loggerFor returns the logger from the context with the registry host.
func (c *DistributionCatalog) loggerFor(ctx context.Context) *slog.Logger {
	return slogcontext.FromCtx(ctx).With(slog.String("host", c.host))
}
