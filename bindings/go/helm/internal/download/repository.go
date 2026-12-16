package download

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	godigest "github.com/opencontainers/go-digest"

	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/http/redact"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

// Repository reads a classic HTTP/S Helm chart repository: its index.yaml and the charts
// the index lists.
type Repository struct {
	url           redact.SecretURL
	charts, index *httpGetter
}

// NewRepository returns the repository at repoURL, accessed with httpConfig and credentials
// as chart downloads are. An http:// repository is refused unless plainHTTP is enabled for
// its host, so credentials do not go out in cleartext by accident.
func NewRepository(ctx context.Context, repoURL redact.SecretURL, credentials *helmcredsv1.HelmHTTPCredentials, httpConfig *httpv1alpha1.Config) (*Repository, error) {
	if _, err := chartPlainHTTP(ctx, repoURL, httpConfig); err != nil {
		return nil, err
	}
	if credentials == nil {
		credentials = &helmcredsv1.HelmHTTPCredentials{}
	}
	client, indexClient, err := newClients(httpConfig, "", credentials.CertFile, credentials.KeyFile)
	if err != nil {
		return nil, err
	}
	return &Repository{
		url:    repoURL,
		charts: &httpGetter{client: client, username: credentials.Username, password: credentials.Password, baseURL: repoURL},
		index:  &httpGetter{client: indexClient, username: credentials.Username, password: credentials.Password, baseURL: repoURL},
	}, nil
}

// Index downloads and parses the index.yaml of the repository.
func (r *Repository) Index(ctx context.Context) (*Index, error) {
	return fetchIndex(ctx, r.index, r.url)
}

// ChartDigest downloads the chart cv names from the first URL the index lists for it and
// returns its digest. It is for charts the index states no digest for.
func (r *Repository) ChartDigest(ctx context.Context, cv *ChartVersion) (godigest.Digest, error) {
	if len(cv.URLs) == 0 {
		return "", fmt.Errorf("chart %q version %q in repository index has no download URL", cv.Name, cv.Version)
	}
	chartURL, err := resolveReferenceURL(r.url, cv.URLs[0])
	if err != nil {
		return "", fmt.Errorf("error resolving download URL of chart %q version %q: %w", cv.Name, cv.Version, err)
	}
	digester := godigest.SHA256.Digester()
	if err := r.charts.get(ctx, chartURL, digester.Hash()); err != nil {
		return "", fmt.Errorf("error downloading helm chart %q: %w", chartURL, err)
	}
	return digester.Digest(), nil
}

// fetchIndex downloads and parses the index.yaml of the repository at repoURL.
func fetchIndex(ctx context.Context, g *httpGetter, repoURL redact.SecretURL) (*Index, error) {
	indexURL, err := resolveReferenceURL(repoURL, "index.yaml")
	if err != nil {
		return nil, fmt.Errorf("error resolving the index.yaml of %q: %w", repoURL, err)
	}
	slog.DebugContext(ctx, "fetching Helm repository index", "url", indexURL)

	var data bytes.Buffer
	if err := g.get(ctx, indexURL, &data); err != nil {
		return nil, fmt.Errorf("error fetching index.yaml from %q: %w", repoURL, err)
	}
	index, err := ParseIndex(data.Bytes())
	if err != nil {
		return nil, fmt.Errorf("error parsing index.yaml from %q: %w", repoURL, err)
	}
	return index, nil
}

// resolveReferenceURL resolves ref, as found in a repository index, against the repository
// at baseURL. A relative ref is relative to the repository, whether or not baseURL ends in
// a slash, and keeps the query of baseURL.
func resolveReferenceURL(baseURL redact.SecretURL, ref string) (redact.SecretURL, error) {
	refURL, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("failed to parse %q as URL: %w", redact.URL(ref), redact.Error(err))
	}
	if refURL.IsAbs() {
		return redact.SecretURL(ref), nil
	}
	base, err := url.Parse(string(baseURL))
	if err != nil {
		return "", fmt.Errorf("failed to parse %q as URL: %w", baseURL, redact.Error(err))
	}
	base.RawPath = strings.TrimSuffix(base.RawPath, "/") + "/"
	base.Path = strings.TrimSuffix(base.Path, "/") + "/"
	resolved := base.ResolveReference(refURL)
	resolved.RawQuery = base.RawQuery
	return redact.SecretURL(resolved.String()), nil
}
