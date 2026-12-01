package digest

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/repo/v1"

	"ocm.software/open-component-model/bindings/go/descriptor/runtime"
	helminternal "ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/download"
	"ocm.software/open-component-model/bindings/go/helm/internal/oci"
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
//
// For OCI repositories it resolves the OCI manifest digest.
//
// For HTTP/S repositories it records the digest the chart has as an OCI artifact
// (ociArtifactDigest/v1), so the digest stays valid when a transfer copies the chart into
// an OCI artifact. The manifest depends on its creation date, which is kept in the
// resource label helmv1.LabelOCICreated. A recorded genericBlobDigest/v1 is still verified
// against the chart .tgz the repository index selects.
type DigestProcessor struct {
	tempFolder string
	httpConfig *httpv1alpha1.Config
	// now gives the creation date of a new chart manifest. Tests replace it.
	now func() time.Time
	// verifyOnly keeps a chart without a recorded digest off the manifest digest. See WithVerifyOnly.
	verifyOnly bool
}

// Option configures a [DigestProcessor].
type Option func(*DigestProcessor)

// WithHTTPConfig sets the HTTP client configuration for every request the processor
// makes: OCI manifest resolution, repository index and chart downloads.
func WithHTTPConfig(cfg *httpv1alpha1.Config) Option {
	return func(p *DigestProcessor) { p.httpConfig = cfg }
}

// WithVerifyOnly is for callers that verify resources of existing component versions, such as
// the controller, and do not create them. A chart from an HTTP/S repository without a recorded
// digest then gets the genericBlobDigest/v1 digest of its .tgz, not a new ociArtifactDigest/v1:
// that digest depends on the current time, so each call would return another one.
// A recorded ociArtifactDigest/v1 is still verified.
func WithVerifyOnly() Option {
	return func(p *DigestProcessor) { p.verifyOnly = true }
}

// NewDigestProcessor creates a new Helm digest processor.
// tempFolder specifies a base directory for temporary files; if empty, os.TempDir() is used.
func NewDigestProcessor(tempFolder string, opts ...Option) *DigestProcessor {
	p := &DigestProcessor{tempFolder: tempFolder, now: time.Now}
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
	} else {
		var helmCreds *helmcredsv1.HelmHTTPCredentials
		if credentials != nil {
			if helmCreds, err = helmcredsv1.ConvertToHelmHTTPCredentials(credentials); err != nil {
				return nil, fmt.Errorf("error converting credentials: %w", err)
			}
		}
		if p.usesManifestDigest(resource.Digest) {
			return p.processHTTPChartManifest(ctx, resource, helm, helmCreds)
		}
		resolvedDigest, resolvedVersion, err = p.resolveHTTPDigest(ctx, helm, helmCreds)
	}
	if err != nil {
		return nil, err
	}

	resource = resource.DeepCopy()
	pinVersion(ctx, resource, helm, resolvedVersion)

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

// pinVersion pins the chart version of an access that carries none to resolvedVersion.
// A chart reference without a version floats: the index picks its newest version, so a later
// download would resolve a different chart than the one digested here.
func pinVersion(ctx context.Context, resource *runtime.Resource, helm helmv1.Helm, resolvedVersion string) {
	if helm.GetVersion() != "" || resolvedVersion == "" {
		return
	}
	pinned := helm.DeepCopy()
	pinned.Version = resolvedVersion
	slog.InfoContext(ctx, "helm access carries no chart version; pinning the version resolved from the repository index",
		"chart", helm.GetChartName(), "version", resolvedVersion)
	resource.Access = pinned
}

// usesManifestDigest reports whether the digest of a chart from an HTTP/S repository is its
// OCI manifest digest: a new digest, unless the processor only verifies, or a recorded
// ociArtifactDigest/v1. Any other recorded digest keeps the meaning it had when it was
// recorded: the hash of the chart .tgz.
func (p *DigestProcessor) usesManifestDigest(d *runtime.Digest) bool {
	if d != nil && d.NormalisationAlgorithm == ociArtifactDigestV1 {
		return true
	}
	return !p.verifyOnly && (d == nil || (d.NormalisationAlgorithm == "" && d.Value == ""))
}

// processHTTPChartManifest downloads the chart from an HTTP/S repository with its .prov and
// builds its OCI manifest. A recorded ociArtifactDigest/v1 must match that manifest, rebuilt
// with the date of the helmv1.LabelOCICreated label. Otherwise the manifest digest is recorded,
// built with the date of the label if the resource has one, else with the current time, which
// is then stored in the label. A newly recorded digest marks the label as signed.
func (p *DigestProcessor) processHTTPChartManifest(
	ctx context.Context, resource *runtime.Resource, helm helmv1.Helm, credentials *helmcredsv1.HelmHTTPCredentials,
) (*runtime.Resource, error) {
	created, hasLabel, err := createdFromLabel(resource.Labels)
	if err != nil {
		return nil, err
	}
	verify := resource.Digest != nil && resource.Digest.Value != ""
	if verify && !hasLabel {
		return nil, fmt.Errorf("resource %q has an %s digest but no label %s with the creation date of its manifest",
			resource.Name, ociArtifactDigestV1, helmv1.LabelOCICreated)
	}
	if !hasLabel {
		created = p.now().UTC().Truncate(time.Second)
	}

	version := helm.GetVersion()
	if version == "" {
		cv, _, err := p.lookupHTTPChart(ctx, helm, credentials)
		if err != nil {
			return nil, err
		}
		version = cv.Version
	}

	dir, err := os.MkdirTemp(p.tempFolder, "helm-digest-chart-*")
	if err != nil {
		return nil, fmt.Errorf("error creating temporary directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.WarnContext(ctx, "failed to remove temporary helm digest directory", "path", dir, "err", err)
		}
	}()

	chart, err := p.downloadChart(ctx, helm, version, credentials, dir)
	if err != nil {
		return nil, err
	}

	resource = resource.DeepCopy()
	pinVersion(ctx, resource, helm, version)

	if verify {
		if err := oci.VerifyChartDigest(ctx, chart, created, dir, resource.Digest); err != nil {
			return nil, fmt.Errorf("failed to verify digest of resource: %w", err)
		}
		return resource, nil
	}

	desc, err := oci.ManifestDescriptor(ctx, chart, created, dir)
	if err != nil {
		return nil, fmt.Errorf("failed to build helm chart OCI manifest: %w", err)
	}
	if resource.Digest == nil {
		resource.Digest = &runtime.Digest{}
	}
	if err := verifyDigest(resource.Digest, desc.Digest, ociArtifactDigestV1); err != nil {
		return nil, fmt.Errorf("failed to apply digest to resource: %w", err)
	}
	// The label is signed with the digest it belongs to: the digest is only valid with this date.
	if !hasLabel {
		resource.Labels = append(resource.Labels, runtime.Label{
			Name:  helmv1.LabelOCICreated,
			Value: helminternal.FormatOCICreated(created),
		})
	}
	for i := range resource.Labels {
		if resource.Labels[i].Name == helmv1.LabelOCICreated {
			resource.Labels[i].Signing = true
		}
	}
	return resource, nil
}

// createdFromLabel returns the date of the helmv1.LabelOCICreated label, and whether
// the labels carry it.
func createdFromLabel(labels []runtime.Label) (time.Time, bool, error) {
	for _, l := range labels {
		if l.Name != helmv1.LabelOCICreated {
			continue
		}
		created, err := helmv1.ParseOCICreated(l.Value)
		if err != nil {
			return time.Time{}, false, err
		}
		return created, true, nil
	}
	return time.Time{}, false, nil
}

// downloadChart downloads version of the chart helm names, with its .prov, into dir. A .prov
// that exists but cannot be fetched is an error: without it the manifest would lack a layer.
func (p *DigestProcessor) downloadChart(
	ctx context.Context, helm helmv1.Helm, version string, credentials *helmcredsv1.HelmHTTPCredentials, dir string,
) (*helminternal.ChartData, error) {
	pinned := helm.DeepCopy()
	pinned.Version = version
	ref, err := pinned.ChartReference()
	if err != nil {
		return nil, fmt.Errorf("error constructing chart reference: %w", err)
	}
	opts := []download.Option{download.WithAlwaysDownloadProv(true), download.WithStrictProv(true)}
	if credentials != nil {
		opts = append(opts, download.WithCredentials(credentials))
	}
	if p.httpConfig != nil {
		opts = append(opts, download.WithHTTPConfig(p.httpConfig))
	}
	chart, err := download.NewReadOnlyChartFromRemote(ctx, ref, dir, opts...)
	if err != nil {
		return nil, fmt.Errorf("error downloading helm chart %q: %w", ref, err)
	}
	return chart, nil
}

// resolveHTTPDigest resolves the digest of the chart the repository index selects, together with
// the chart version it selected. A requested version must be present in the index verbatim.
func (p *DigestProcessor) resolveHTTPDigest(ctx context.Context, helm helmv1.Helm, credentials *helmcredsv1.HelmHTTPCredentials) (godigest.Digest, string, error) {
	cv, providers, err := p.lookupHTTPChart(ctx, helm, credentials)
	if err != nil {
		return "", "", err
	}

	if cv.Digest == "" {
		// The index does not vouch for the chart, so the chart it selected is downloaded
		// and hashed, from the URL the index lists for it.
		slog.InfoContext(ctx, "helm repository index lists no digest for the chart; downloading it to compute one",
			"chart", cv.Name, "version", cv.Version)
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

// lookupHTTPChart returns the entry of the repository index for the chart helm names, and the
// getters the index was fetched with. A requested version must be present in the index verbatim.
func (p *DigestProcessor) lookupHTTPChart(ctx context.Context, helm helmv1.Helm, credentials *helmcredsv1.HelmHTTPCredentials) (*repo.ChartVersion, getter.Providers, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("context cancelled before resolving HTTP digest: %w", err)
	}

	tempDir := p.tempFolder
	if tempDir == "" {
		tempDir = os.TempDir()
	}

	cacheDir, err := os.MkdirTemp(tempDir, "helm-digest-cache-*")
	if err != nil {
		return nil, nil, fmt.Errorf("error creating temporary directory: %w", err)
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
		return nil, nil, fmt.Errorf("error creating helm repository client: %w", err)
	}
	chartRepo, err := repo.NewChartRepository(entry, providers)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating chart repository: %w", err)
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
		return nil, nil, fmt.Errorf("context cancelled while downloading repository index: %w", ctx.Err())
	case res := <-ch:
		if res.err != nil {
			return nil, nil, fmt.Errorf("error downloading repository index: %w", res.err)
		}
		idxPath = res.path
	}

	indexFile, err := repo.LoadIndexFile(idxPath)
	if err != nil {
		return nil, nil, fmt.Errorf("error loading repository index: %w", err)
	}

	chartName := helm.GetChartName()
	version := helm.GetVersion()

	cv, err := download.ChartVersionFromIndex(indexFile, chartName, version)
	if err != nil {
		return nil, nil, err
	}
	return cv, providers, nil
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
