package scannerapp

import (
	"context"

	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	fetchv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/fetch/v1alpha1"
)

// NewFetcher returns what a driver fetches the content of reference targets with, from
// the "fetch" section of its configuration, and nil when that section does not enable
// fetching: the driver then declares no target kind reference and is only ever handed
// content.
//
// The fetcher sends its requests with the HTTP client of the process, so that the TLS
// trust and the timeouts of http.config.ocm.software apply to the registries and
// servers content is fetched from, and reads a registry host without TLS exactly when
// that configuration says plainHTTP for it.
func NewFetcher(b BuildContext, cfg *fetchv1alpha1.Fetch) (*fetch.Fetcher, error) {
	if !cfg.IsEnabled() {
		return nil, nil
	}
	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(b.Config)
	if err != nil {
		return nil, err
	}
	return fetch.New(
		fetch.WithHTTPClient(b.HTTPClient),
		fetch.WithMaxBytes(cfg.Limit()),
		fetch.WithPlainHTTP(func(host string) bool {
			plain, err := httpclient.PlainHTTPFor(context.Background(), httpConfig, host, "", false)
			return err == nil && plain
		}),
	), nil
}
