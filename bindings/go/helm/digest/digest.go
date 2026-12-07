package digest

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	godigest "github.com/opencontainers/go-digest"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/repo/v1"

	"ocm.software/open-component-model/bindings/go/descriptor/runtime"
	helminternal "ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/download"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmcreds "ocm.software/open-component-model/bindings/go/helm/spec/credentials"
	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/digestprocessor"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	hashAlgorithmSHA256 = "SHA-256"
	genericBlobDigestV1 = "genericBlobDigest/v1"
	ociArtifactDigestV1 = "ociArtifactDigest/v1"
)

var _ digestprocessor.BuiltinDigestProcessorPlugin = (*DigestProcessor)(nil)

// DigestProcessor resolves digests for Helm chart access types.
// For HTTP/S repositories it fetches the repository index.yaml and extracts the chart digest.
// For OCI repositories it resolves the OCI manifest digest. An existing genericBlobDigest/v1 that
// is not the manifest digest is checked against the digest of the chart .tgz, as OCM v1 records it.
type DigestProcessor struct {
	tempFolder string
	httpConfig *httpv1alpha1.Config
}

// Option configures a [DigestProcessor].
type Option func(*DigestProcessor)

// WithHTTPConfig sets the HTTP client configuration for every request the processor
// makes: OCI manifest resolution, repository index and chart downloads.
func WithHTTPConfig(cfg *httpv1alpha1.Config) Option {
	return func(p *DigestProcessor) { p.httpConfig = cfg }
}

// NewDigestProcessor creates a new Helm digest processor.
// tempFolder specifies a base directory for temporary files; if empty, os.TempDir() is used.
func NewDigestProcessor(tempFolder string, opts ...Option) *DigestProcessor {
	p := &DigestProcessor{tempFolder: tempFolder}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

func (p *DigestProcessor) GetResourceRepositoryScheme() *ocmruntime.Scheme {
	return access.Scheme
}

// GetCredentialTypeScheme returns the credential payload types this digest processor consumes
// (currently HelmHTTPCredentials/v1). oci:// helm repositories are authenticated with
// OCICredentials/v1, which is declared by the OCI binding.
func (p *DigestProcessor) GetCredentialTypeScheme() *ocmruntime.Scheme {
	return helmcreds.Scheme
}

// GetResourceDigestProcessorCredentialConsumerIdentity resolves the credential consumer identity for digest processing.
func (p *DigestProcessor) GetResourceDigestProcessorCredentialConsumerIdentity(
	ctx context.Context, resource *runtime.Resource,
) (ocmruntime.Identity, error) {
	helm := helmv1.Helm{}
	if err := access.Scheme.Convert(resource.Access, &helm); err != nil {
		return nil, fmt.Errorf("error converting resource access spec: %w", err)
	}

	if helm.HelmRepository == "" {
		slog.DebugContext(ctx, "local helm inputs do not require credentials")
		return nil, nil
	}

	return helminternal.CredentialConsumerIdentity(helm.HelmRepository)
}

// ProcessResourceDigest resolves the digest of a Helm chart resource.
func (p *DigestProcessor) ProcessResourceDigest(
	ctx context.Context, resource *runtime.Resource, credentials ocmruntime.Typed,
) (*runtime.Resource, error) {
	helm := helmv1.Helm{}
	if err := access.Scheme.Convert(resource.Access, &helm); err != nil {
		return nil, fmt.Errorf("error converting resource access spec: %w", err)
	}

	if helm.HelmRepository == "" {
		return nil, fmt.Errorf("helm repository URL is required for digest processing")
	}

	var resolvedDigest godigest.Digest
	// resolvedVersion is the chart version the repository index actually selected. It differs
	// from the requested one only when the access carries no version at all.
	var resolvedVersion string
	normalisation := genericBlobDigestV1

	var err error
	if strings.HasPrefix(helm.HelmRepository, "oci://") {
		normalisation = ociArtifactDigestV1
		var ociCreds *ocicredsv1.OCICredentials
		if credentials != nil {
			if ociCreds, err = helmcredsv1.ConvertToOCICredentials(credentials); err != nil {
				return nil, fmt.Errorf("error converting credentials: %w", err)
			}
		}
		var ref string
		if ref, err = helm.ChartReference(); err != nil {
			return nil, fmt.Errorf("error constructing chart reference: %w", err)
		}
		resolvedDigest, err = download.ResolveOCIManifestDigest(ctx, ref, ociCreds, p.httpConfig)
		if err == nil && mayRecordChartArchive(resource.Digest, resolvedDigest) {
			// OCM v1 records genericBlobDigest/v1 of the chart .tgz for an oci:// chart, OCM v2
			// historically the manifest digest under the same label. Only the value tells them apart.
			var layerDigest godigest.Digest
			if layerDigest, err = download.ResolveOCIChartLayerDigest(ctx, ref, ociCreds, p.httpConfig); err != nil {
				return nil, err
			}
			if layerDigest.Encoded() != resource.Digest.Value {
				// Both digests were compared, so name both: either may be the one the recorder meant.
				return nil, fmt.Errorf("failed to verify digest of resource: digest value mismatch: expected %s, got manifest %s and chart layer %s",
					resource.Digest.Value, resolvedDigest.Encoded(), layerDigest.Encoded())
			}
			resolvedDigest, normalisation = layerDigest, genericBlobDigestV1
		}
	} else {
		var helmCreds *helmcredsv1.HelmHTTPCredentials
		if credentials != nil {
			if helmCreds, err = helmcredsv1.ConvertToHelmHTTPCredentials(credentials); err != nil {
				return nil, fmt.Errorf("error converting credentials: %w", err)
			}
		}
		resolvedDigest, resolvedVersion, err = p.resolveHTTPDigest(ctx, helm, helmCreds)
	}
	if err != nil {
		return nil, err
	}

	resource = resource.DeepCopy()

	// A chart reference without a version floats: the index picks its newest version, so a later
	// download would resolve a different chart than the one digested here. Pin what was digested.
	if helm.GetVersion() == "" && resolvedVersion != "" {
		pinned := helm.DeepCopy()
		pinned.Version = resolvedVersion
		slog.InfoContext(ctx, "helm access carries no chart version; pinning the version resolved from the repository index",
			"chart", helm.GetChartName(), "version", resolvedVersion)
		resource.Access = pinned
	}

	if resource.Digest == nil {
		resource.Digest = &runtime.Digest{}
		if err := applyDigest(resource.Digest, resolvedDigest, normalisation); err != nil {
			return nil, fmt.Errorf("failed to apply digest to resource: %w", err)
		}
	} else if err := verifyDigest(resource.Digest, resolvedDigest, normalisation); err != nil {
		return nil, fmt.Errorf("failed to verify digest of resource: %w", err)
	}

	return resource, nil
}

// resolveHTTPDigest resolves the digest of the chart the repository index selects, together with
// the chart version it selected. A requested version must be present in the index verbatim.
func (p *DigestProcessor) resolveHTTPDigest(ctx context.Context, helm helmv1.Helm, credentials *helmcredsv1.HelmHTTPCredentials) (godigest.Digest, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("context cancelled before resolving HTTP digest: %w", err)
	}

	tempDir := p.tempFolder
	if tempDir == "" {
		tempDir = os.TempDir()
	}

	cacheDir, err := os.MkdirTemp(tempDir, "helm-digest-cache-*")
	if err != nil {
		return "", "", fmt.Errorf("error creating temporary directory: %w", err)
	}
	defer func(path string) {
		if err := os.RemoveAll(path); err != nil {
			slog.WarnContext(ctx, "failed to remove temporary helm digest cache directory", "path", path, "err", err)
		}
	}(cacheDir)

	entry := &repo.Entry{
		Name: "digest-resolver",
		URL:  helm.HelmRepository,
	}

	if credentials != nil {
		entry.Username = credentials.Username
		entry.Password = credentials.Password
		entry.CertFile = credentials.CertFile
		entry.KeyFile = credentials.KeyFile
	}

	providers, err := download.IndexGetterProviders(ctx, helm.HelmRepository, credentials, p.httpConfig)
	if err != nil {
		return "", "", fmt.Errorf("error creating helm repository client: %w", err)
	}
	chartRepo, err := repo.NewChartRepository(entry, providers)
	if err != nil {
		return "", "", fmt.Errorf("error creating chart repository: %w", err)
	}
	chartRepo.CachePath = cacheDir

	// Helm's DownloadIndexFile does not accept a context, so we run it in a
	// goroutine and select on the context to allow cancellation.
	type indexResult struct {
		path string
		err  error
	}
	ch := make(chan indexResult, 1)
	go func() {
		idxPath, dlErr := chartRepo.DownloadIndexFile()
		ch <- indexResult{path: idxPath, err: dlErr}
	}()

	var idxPath string
	select {
	case <-ctx.Done():
		return "", "", fmt.Errorf("context cancelled while downloading repository index: %w", ctx.Err())
	case res := <-ch:
		if res.err != nil {
			return "", "", fmt.Errorf("error downloading repository index: %w", res.err)
		}
		idxPath = res.path
	}

	indexFile, err := repo.LoadIndexFile(idxPath)
	if err != nil {
		return "", "", fmt.Errorf("error loading repository index: %w", err)
	}

	chartName := helm.GetChartName()
	version := helm.GetVersion()

	cv, err := download.ChartVersionFromIndex(indexFile, chartName, version)
	if err != nil {
		return "", "", err
	}

	if cv.Digest == "" {
		// The index does not vouch for the chart, so the chart it selected is downloaded
		// and hashed, from the URL the index lists for it.
		slog.InfoContext(ctx, "helm repository index lists no digest for the chart; downloading it to compute one",
			"chart", chartName, "version", cv.Version)
		d, err := downloadChartDigest(ctx, providers, helm.HelmRepository, cv, credentials)
		if err != nil {
			return "", "", err
		}
		return d, cv.Version, nil
	}

	d, err := parseDigest(cv.Digest)
	if err != nil {
		return "", "", fmt.Errorf("error parsing chart digest %q: %w", cv.Digest, err)
	}

	return d, cv.Version, nil
}

// downloadChartDigest downloads the chart cv names with the getters the index was fetched
// with and returns its digest. Credentials are sent only to the host of repoURL, also if
// the index points the chart elsewhere.
func downloadChartDigest(ctx context.Context, providers getter.Providers, repoURL string, cv *repo.ChartVersion, credentials *helmcredsv1.HelmHTTPCredentials) (godigest.Digest, error) {
	if len(cv.URLs) == 0 {
		return "", fmt.Errorf("chart %q version %q in repository index has no download URL", cv.Name, cv.Version)
	}
	chartURL, err := repo.ResolveReferenceURL(repoURL, cv.URLs[0])
	if err != nil {
		return "", fmt.Errorf("error resolving download URL of chart %q version %q: %w", cv.Name, cv.Version, err)
	}
	u, err := url.Parse(chartURL)
	if err != nil {
		return "", fmt.Errorf("error parsing download URL %q: %w", chartURL, err)
	}
	g, err := providers.ByScheme(u.Scheme)
	if err != nil {
		return "", fmt.Errorf("error downloading helm chart %q: %w", chartURL, err)
	}
	// Helm's getter sends basic auth only to the host of the URL it is given.
	opts := []getter.Option{getter.WithURL(repoURL)}
	if credentials != nil {
		if base, err := url.Parse(repoURL); err == nil && base.Scheme == u.Scheme && base.Host == u.Host {
			opts = append(opts, getter.WithBasicAuth(credentials.Username, credentials.Password))
		}
		if credentials.CertFile != "" || credentials.KeyFile != "" {
			opts = append(opts, getter.WithTLSClientConfig(credentials.CertFile, credentials.KeyFile, ""))
		}
	}

	// Helm's getters do not accept a context: the configured getter ends its request with
	// ctx (see download.IndexGetterProviders); the context is also selected on so the
	// default getter, bounded by its own timeout, does not hold up cancellation.
	type chartResult struct {
		digest godigest.Digest
		err    error
	}
	ch := make(chan chartResult, 1)
	go func() {
		buf, err := g.Get(chartURL, opts...)
		if err != nil {
			ch <- chartResult{err: err}
			return
		}
		ch <- chartResult{digest: godigest.SHA256.FromBytes(buf.Bytes())}
	}()
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("context cancelled while downloading helm chart %q: %w", chartURL, ctx.Err())
	case res := <-ch:
		if res.err != nil {
			return "", fmt.Errorf("error downloading helm chart %q: %w", chartURL, res.err)
		}
		return res.digest, nil
	}
}

// parseDigest parses a digest string that may be either in the standard
// algorithm:hex format (e.g. "sha256:abc123...") or a bare hex string
// (common in Helm repository index files). Bare hex strings are assumed
// to be SHA-256.
func parseDigest(raw string) (godigest.Digest, error) {
	if strings.Contains(raw, ":") {
		return godigest.Parse(raw)
	}
	// Bare hex string — assume SHA-256
	d := godigest.NewDigestFromEncoded(godigest.SHA256, raw)
	return d, d.Validate()
}

// mayRecordChartArchive reports whether the digest of an oci:// chart may be the digest of its
// chart .tgz: it is labelled genericBlobDigest/v1 and is not the manifest digest.
func mayRecordChartArchive(recorded *runtime.Digest, manifest godigest.Digest) bool {
	return recorded != nil && recorded.NormalisationAlgorithm == genericBlobDigestV1 &&
		recorded.Value != "" && recorded.Value != manifest.Encoded()
}

func applyDigest(target *runtime.Digest, d godigest.Digest, normalisation string) error {
	algo := algorithmName(d.Algorithm())
	if algo == "" {
		return fmt.Errorf("unknown digest algorithm: %s", d.Algorithm())
	}
	target.HashAlgorithm = algo
	target.NormalisationAlgorithm = normalisation
	target.Value = d.Encoded()
	return nil
}

func verifyDigest(target *runtime.Digest, d godigest.Digest, normalisation string) error {
	if target == nil {
		return fmt.Errorf("target digest is nil")
	}
	complete := target.HashAlgorithm != "" && target.NormalisationAlgorithm != "" && target.Value != ""
	if target.NormalisationAlgorithm != "" && target.NormalisationAlgorithm != normalisation &&
		(normalisation != ociArtifactDigestV1 || target.NormalisationAlgorithm != genericBlobDigestV1) {
		return fmt.Errorf("normalisation algorithm mismatch: expected %s, got %s", normalisation, target.NormalisationAlgorithm)
	}
	if target.Value != "" && target.Value != d.Encoded() {
		return fmt.Errorf("digest value mismatch: expected %s, got %s", target.Value, d.Encoded())
	}
	algo := algorithmName(d.Algorithm())
	if algo == "" {
		return fmt.Errorf("unknown digest algorithm: %s", d.Algorithm())
	}
	if target.HashAlgorithm != "" && target.HashAlgorithm != algo &&
		(complete || !strings.EqualFold(strings.ReplaceAll(target.HashAlgorithm, "-", ""), strings.ReplaceAll(algo, "-", ""))) {
		return fmt.Errorf("hash algorithm mismatch: expected %s, got %s", target.HashAlgorithm, algo)
	}
	if !complete {
		return applyDigest(target, d, normalisation)
	}
	return nil
}

func algorithmName(algo godigest.Algorithm) string {
	switch algo {
	case godigest.SHA256:
		return hashAlgorithmSHA256
	default:
		return ""
	}
}
