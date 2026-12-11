package digest

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	godigest "github.com/opencontainers/go-digest"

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
	"ocm.software/open-component-model/bindings/go/repository/integrity"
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
func NewDigestProcessor(opts ...Option) *DigestProcessor {
	p := &DigestProcessor{}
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
		var layer godigest.Digest
		if resolvedDigest, layer, err = download.ResolveOCIManifestDigest(ctx, ref, ociCreds, p.httpConfig); err != nil {
			return nil, fmt.Errorf("failed to resolve digest of resource: %w", err)
		}
		if resource.Digest != nil {
			if resolvedDigest, normalisation, err = integrity.MatchOCIChartDigest(resource.Digest, resolvedDigest, layer); err != nil {
				return nil, fmt.Errorf("failed to verify digest of resource: %w", err)
			}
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
	repo, err := download.NewRepository(ctx, helm.HelmRepository, credentials, p.httpConfig)
	if err != nil {
		return "", "", fmt.Errorf("error creating helm repository client: %w", err)
	}
	index, err := repo.Index(ctx)
	if err != nil {
		return "", "", fmt.Errorf("error downloading repository index: %w", err)
	}

	chartName := helm.GetChartName()
	version := helm.GetVersion()

	cv, err := download.ChartVersionFromIndex(index, chartName, version)
	if err != nil {
		return "", "", err
	}

	if cv.Digest == "" {
		// The index does not vouch for the chart, so the chart it selected is downloaded
		// and hashed, from the URL the index lists for it. Credentials are sent only to the
		// host of the repository, also if the index points the chart elsewhere.
		slog.InfoContext(ctx, "helm repository index lists no digest for the chart; downloading it to compute one",
			"chart", chartName, "version", cv.Version)
		d, err := repo.ChartDigest(ctx, cv)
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
