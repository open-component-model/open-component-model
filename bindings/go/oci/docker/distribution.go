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
	// already does). Without either, ORAS uses its default client.
	switch {
	case opts.AuthClient != nil:
		reg.Client = opts.AuthClient
	case opts.HTTPClient != nil:
		reg.Client = &auth.Client{Client: opts.HTTPClient, Cache: auth.NewCache()}
	}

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

// catalogPath is the URL path of the Distribution catalog endpoint.
const catalogPath = "/v2/_catalog"

// isCatalogEndpoint reports whether errResp was answered by the catalog
// endpoint. The ORAS auth client returns the same ErrorResponse type for a
// failed token request, so a 404 or 400 from the token service must not be read
// as an answer from the catalog.
func isCatalogEndpoint(errResp *errcode.ErrorResponse) bool {
	return errResp.URL != nil && errResp.URL.Path == catalogPath
}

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
	if !errors.As(err, &errResp) || !isCatalogEndpoint(errResp) || errResp.StatusCode != http.StatusBadRequest {
		return "", false, false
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
		// a bare errcode.Error, which must not reclassify an off-endpoint error.
		if !isCatalogEndpoint(errResp) {
			return false
		}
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
