package transformation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	godigest "github.com/opencontainers/go-digest"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/credentials"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/download"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// GetHelmChartOCIArtifact copies a Helm chart from an oci:// Helm repository into an OCI
// layout without repacking it. A repack cannot rebuild the manifest `helm push` wrote, so
// the recorded ociArtifactDigest/v1 of the chart would no longer match the copy.
//
// It asks CredentialProvider for the credentials of the Helm repository, as the download of
// a helm resource does, so that entries scoped by repository path keep matching.
type GetHelmChartOCIArtifact struct {
	Scheme             *runtime.Scheme
	CredentialProvider credentials.Resolver
	// HTTPConfig configures the registry client. Nil means the default configuration.
	HTTPConfig *httpv1alpha1.Config
	// TempDir is the directory content is buffered in when the spec sets no output path.
	// Empty means the default temporary directory of the operating system.
	TempDir string
}

func (t *GetHelmChartOCIArtifact) Transform(ctx context.Context, step runtime.Typed) (_ runtime.Typed, err error) {
	var transformation v1alpha1.GetHelmChartOCIArtifact
	if err := t.Scheme.Convert(step, &transformation); err != nil {
		return nil, fmt.Errorf("failed converting generic transformation to get helm OCI artifact transformation: %w", err)
	}
	if transformation.Spec == nil || transformation.Spec.Resource == nil || transformation.Spec.Resource.Access == nil {
		return nil, fmt.Errorf("spec.resource and spec.resource.access are required for get helm OCI artifact transformation")
	}
	if transformation.Output == nil {
		transformation.Output = &v1alpha1.GetHelmChartOCIArtifactOutput{}
	}
	resource := transformation.Spec.Resource

	var helmAccess v1.Helm
	if err := access.Scheme.Convert(resource.Access, &helmAccess); err != nil {
		return nil, fmt.Errorf("failed converting resource spec to v1.Helm: %w", err)
	}
	if !strings.HasPrefix(helmAccess.HelmRepository, "oci://") {
		return nil, fmt.Errorf("resource %q: helm repository %q is not an oci:// repository", resource.Name, helmAccess.HelmRepository)
	}
	chartReference, err := helmAccess.ChartReference()
	if err != nil {
		return nil, fmt.Errorf("failed constructing chart reference of resource %q: %w", resource.Name, err)
	}

	pin, err := recordedManifestPin(resource)
	if err != nil {
		return nil, err
	}

	creds, err := t.resolveCredentials(ctx, helmAccess.HelmRepository)
	if err != nil {
		return nil, err
	}

	outputPath, err := filesystem.BufferFile(transformation.Spec.OutputPath, t.TempDir, "oci")
	if err != nil {
		return nil, fmt.Errorf("error getting OCI output path: %w", err)
	}
	// BufferFile creates the file; retain it on success for Output.File, remove it on failure.
	// Failed graph nodes never pass their output to the consuming cleanup node.
	defer func() {
		if err != nil {
			if removeErr := os.Remove(outputPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				slog.WarnContext(ctx, "failed to clean up OCI layout file after error", "path", outputPath, "err", removeErr)
			}
		}
	}()

	slog.InfoContext(ctx, "Copying helm chart from OCI registry", "chartReference", chartReference, "pin", pin)
	chart, err := download.CopyOCIChart(ctx, chartReference, pin, creds, t.HTTPConfig, outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to copy helm chart of resource %q: %w", resource.Name, err)
	}

	blob, err := filesystem.GetBlobFromOSPath(outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create blob from OCI layout file: %w", err)
	}
	blob.SetMediaType(layout.MediaTypeOCIImageLayoutTarGzipV1)
	spec, err := filesystem.FileToSpec(blob, outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed converting OCI layout blob to file spec: %w", err)
	}

	output := resource.DeepCopy()
	output.Type = access.HelmRepositoryType
	// A recorded digest stays as it is: it may be signed, and the copy was fetched by it.
	if pin == "" {
		if output.Digest, err = manifestDigest(chart.Manifest.Digest); err != nil {
			return nil, err
		}
	}

	// The image reference is named as for a converted chart: from Chart.yaml.
	helmAccess.HelmChart = chart.Name
	helmAccess.Version = chart.Version
	if output.Access, err = ociImageAccess(helmAccess); err != nil {
		return nil, err
	}

	transformation.Output.File = *spec
	transformation.Output.Resource = output
	return &transformation, nil
}

// recordedManifestPin returns the manifest digest a recorded resource digest names, or ""
// if the resource has none. Only an ociArtifactDigest/v1 names the manifest; any other
// digest is the hash of the chart .tgz, which the copy cannot keep. Such a digest is not
// replaced, because a new digest would break the signature over the old one.
func recordedManifestPin(resource *descv2.Resource) (godigest.Digest, error) {
	d, err := recordedManifestDigest(resource)
	if err != nil || d == nil {
		return "", err
	}
	algorithm, err := integrity.HashAlgorithm(d.HashAlgorithm)
	if err != nil {
		return "", fmt.Errorf("resource %q: %w", resource.Name, err)
	}
	pin := godigest.NewDigestFromEncoded(algorithm, strings.ToLower(d.Value))
	if err := pin.Validate(); err != nil {
		return "", fmt.Errorf("resource %q has an invalid %s digest: %w", resource.Name, ociArtifactDigestV1, err)
	}
	return pin, nil
}

// resolveCredentials returns the OCI credentials for helmRepository, or nil if no
// credential provider is configured or it has none. The consumer identity is the one the
// helm resource repository gives, so it carries the repository path.
func (t *GetHelmChartOCIArtifact) resolveCredentials(ctx context.Context, helmRepository string) (*ocicredsv1.OCICredentials, error) {
	if t.CredentialProvider == nil {
		return nil, nil
	}
	identity, err := internal.CredentialConsumerIdentity(helmRepository)
	if err != nil {
		return nil, fmt.Errorf("failed getting credential consumer identity: %w", err)
	}
	typed, err := t.CredentialProvider.Resolve(ctx, identity)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed resolving credentials for helm repository %q: %w", helmRepository, err)
	}
	creds, err := helmcredsv1.ConvertToOCICredentials(typed)
	if err != nil {
		return nil, fmt.Errorf("error converting credentials: %w", err)
	}
	return creds, nil
}
