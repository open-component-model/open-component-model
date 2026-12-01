package transformation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	godigest "github.com/opencontainers/go-digest"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/oci"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociv2 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type ConvertHelmChartToOCI struct {
	Scheme *runtime.Scheme
	// TempDir is the directory content is buffered in when the spec sets no output path.
	// Empty means the default temporary directory of the operating system.
	TempDir string

	// now gives the manifest creation date for a resource without the
	// v1.LabelOCICreated label. Nil means time.Now.
	now func() time.Time
}

func (t *ConvertHelmChartToOCI) Transform(ctx context.Context, step runtime.Typed) (_ runtime.Typed, err error) {
	var transformation v1alpha1.ConvertHelmToOCI
	if err := t.Scheme.Convert(step, &transformation); err != nil {
		return nil, fmt.Errorf("failed converting generic transformation to convert helm transformation: %w", err)
	}
	if transformation.Spec == nil {
		return nil, fmt.Errorf("spec is required for convert helm transformation")
	}
	if transformation.Spec.Resource == nil || transformation.Spec.Resource.Access == nil {
		return nil, fmt.Errorf("spec.resource and spec.resource.access are required for convert helm transformation")
	}

	if transformation.Output == nil {
		transformation.Output = &v1alpha1.ConvertHelmToOCIOutput{}
	}

	var helmAccess v1.Helm
	if err := access.Scheme.Convert(transformation.Spec.Resource.Access, &helmAccess); err != nil {
		return nil, fmt.Errorf("failed converting resource spec to v1.Helm: %w", err)
	}

	if transformation.Spec.ChartFile.URI == "" {
		return nil, fmt.Errorf("spec.chartFile.uri is required for convert helm transformation")
	}

	recorded := keptManifestDigest(transformation.Spec.Resource)
	if recorded == nil {
		if err := replaceDigest(ctx, transformation.Spec); err != nil {
			return nil, err
		}
	}
	created, hasLabel, err := manifestCreated(transformation.Spec.Resource.Labels)
	if err != nil {
		return nil, err
	}
	if recorded != nil && !hasLabel {
		return nil, fmt.Errorf("resource %q has an %s digest but no label %s with the creation date of its manifest",
			transformation.Spec.Resource.Name, ociArtifactDigestV1, v1.LabelOCICreated)
	}
	if !hasLabel {
		created = t.currentTime()
	}

	var (
		chartSpec *filesystem.Blob
		provSpec  *filesystem.Blob
	)

	chartPath, err := filesystem.FilePathFromURI(transformation.Spec.ChartFile.URI)
	if err != nil {
		return nil, fmt.Errorf("invalid chart file URI: %w", err)
	}
	if chartSpec, err = filesystem.GetBlobFromOSPath(chartPath); err != nil {
		return nil, fmt.Errorf("failed creating blob from chart file spec: %w", err)
	}
	slog.DebugContext(ctx, "Created blob for chart file", "uri", transformation.Spec.ChartFile.URI)

	// The manifest config takes name and version from Chart.yaml, as the digest processor
	// does: the access may spell the version differently (v0.1.0 for 0.1.0).
	chartName, chartVersion, err := readChartMetadata(ctx, chartSpec)
	if err != nil {
		return nil, err
	}

	if transformation.Spec.ProvFile != nil && transformation.Spec.ProvFile.URI != "" {
		provPath, err := filesystem.FilePathFromURI(transformation.Spec.ProvFile.URI)
		if err != nil {
			return nil, fmt.Errorf("invalid prov file URI: %w", err)
		}
		if provSpec, err = filesystem.GetBlobFromOSPath(provPath); err != nil {
			return nil, fmt.Errorf("failed creating blob from prov file spec: %w", err)
		}
		slog.DebugContext(ctx, "Created blob for prov file", "uri", transformation.Spec.ProvFile.URI)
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
	slog.DebugContext(ctx, "Going to use oci output path", "path", outputPath)

	result, err := oci.CopyChartToOCILayout(ctx, &internal.ChartData{
		Name:      chartName,
		Version:   chartVersion,
		ChartBlob: chartSpec,
		ProvBlob:  provSpec,
	}, outputPath, created)
	if err != nil {
		return nil, fmt.Errorf("failed to create OCI layout from helm chart: %w", err)
	}
	if result.Blob == nil {
		return nil, fmt.Errorf("OCI layout blob is required but was not returned from OCI layout creation")
	}
	if result.Desc == nil {
		return nil, fmt.Errorf("OCI layout descriptor is required but was not returned from OCI layout creation")
	}

	built, err := manifestDigest(result.Desc.Digest)
	if err != nil {
		return nil, err
	}
	if recorded != nil && (recorded.HashAlgorithm != built.HashAlgorithm || recorded.Value != built.Value) {
		return nil, fmt.Errorf("converted chart does not match the recorded digest of resource %s: expected %s, got %s",
			transformation.Spec.Resource.Name, formatDigest(recorded), formatDigest(built))
	}

	spec, err := filesystem.FileToSpec(result.Blob, outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed converting OCI layout blob to file spec: %w", err)
	}

	slog.InfoContext(ctx, "Got OCI manifest descriptor")

	transformation.Output.File = *spec
	transformation.Output.Resource = transformation.Spec.Resource
	transformation.Output.Resource.Type = access.HelmRepositoryType

	// A recorded digest stays as it is, with its label: both may be signed. A new digest
	// marks the label as signed, because the digest is only valid with this date.
	if recorded == nil {
		transformation.Output.Resource.Digest = built
		if !hasLabel {
			transformation.Output.Resource.Labels = append(transformation.Output.Resource.Labels, descv2.Label{
				Name:  v1.LabelOCICreated,
				Value: internal.FormatOCICreated(created),
			})
		}
		labels := slices.Clone(transformation.Output.Resource.Labels)
		for i := range labels {
			if labels[i].Name == v1.LabelOCICreated {
				labels[i].Signing = true
			}
		}
		transformation.Output.Resource.Labels = labels
	}
	slog.DebugContext(ctx, "Set OCI image imageReference digest in output resource", "value", transformation.Output.Resource.Digest.Value)

	if transformation.Output.Resource.Access, err = ociImageAccess(helmAccess); err != nil {
		return nil, err
	}

	return &transformation, nil
}

// ociImageAccess returns the OCI image access of a chart stored as an OCI artifact. Its image
// reference is the repository path and tag of the chart reference, without the registry.
func ociImageAccess(helmAccess v1.Helm) (*runtime.Raw, error) {
	imageReference, err := imageReferenceFromHelmAccess(helmAccess)
	if err != nil {
		return nil, fmt.Errorf("failed constructing OCI image imageReference from Helm access: %w", err)
	}

	ociAccess := ociv2.OCIImage{
		Type: runtime.Type{
			Version: ociv2.LegacyTypeVersion,
			Name:    ociv2.LegacyType,
		},
		ImageReference: imageReference,
	}
	updatedAccess := runtime.Raw{}
	if err = ociaccess.Scheme.Convert(&ociAccess, &updatedAccess); err != nil {
		return nil, fmt.Errorf("failed converting OCIImage access back to resource access format: %w", err)
	}
	return &updatedAccess, nil
}

const ociArtifactDigestV1 = "ociArtifactDigest/v1"

func (t *ConvertHelmChartToOCI) currentTime() time.Time {
	now := time.Now
	if t.now != nil {
		now = t.now
	}
	return now().UTC().Truncate(time.Second)
}

// recordedManifestDigest returns the digest recorded on the resource, or nil if it has none.
// The converted chart can keep only an ociArtifactDigest/v1 digest: any other digest is the
// hash of the chart .tgz, which the OCI artifact cannot match. Such a digest is not replaced,
// because a new digest would break the signature over the old one.
func recordedManifestDigest(resource *descv2.Resource) (*descv2.Digest, error) {
	d := resource.Digest
	if d == nil || (d.NormalisationAlgorithm == "" && d.Value == "") {
		return nil, nil
	}
	if d.NormalisationAlgorithm != ociArtifactDigestV1 {
		return nil, fmt.Errorf("resource %q has a %s digest that a chart converted to OCI cannot keep, only %s",
			resource.Name, d.NormalisationAlgorithm, ociArtifactDigestV1)
	}
	return d, nil
}

// keptManifestDigest returns the recorded digest the converted chart must match, or nil
// if the conversion records a new one.
// Only an ociArtifactDigest/v1 digest names the manifest built here. Any other digest is the
// hash of the chart .tgz, which the download has verified; it is replaced by the digest of
// the converted chart (see replaceDigest).
func keptManifestDigest(resource *descv2.Resource) *descv2.Digest {
	d := resource.Digest
	if d == nil || d.NormalisationAlgorithm != ociArtifactDigestV1 {
		return nil
	}
	return d
}

// replaceDigest decides whether the conversion may record a new digest on a resource whose
// digest it cannot keep. A signature covers the resource digests, so under one a new digest
// would go unnoticed here and fail the verification later: the conversion fails instead.
// Without a signature it goes on, and a warning says that a recorded digest is replaced.
func replaceDigest(ctx context.Context, spec *v1alpha1.ConvertHelmToOCISpec) error {
	resource := spec.Resource
	hasDigest := resource.Digest != nil && (resource.Digest.NormalisationAlgorithm != "" || resource.Digest.Value != "")
	switch {
	case spec.DigestCoveredBySignature:
		recorded := "no digest"
		if hasDigest {
			recorded = fmt.Sprintf("a %s digest", resource.Digest.NormalisationAlgorithm)
		}
		return fmt.Errorf("helm chart resource %q carries %s and is covered by a signature, its own or that of a component version that references it, "+
			"and a copy to OCI cannot keep it, only %s: "+
			"transfer without --copy-resources, or create the component version again with a current ocm",
			resource.Name, recorded, ociArtifactDigestV1)
	case hasDigest:
		slog.WarnContext(ctx, "the copy of the helm chart to OCI cannot keep the recorded digest and replaces it",
			"resource", resource.Name, "normalisationAlgorithm", resource.Digest.NormalisationAlgorithm)
	}
	return nil
}

// manifestCreated returns the manifest creation date of the v1.LabelOCICreated label, and
// whether the labels carry it.
func manifestCreated(labels []descv2.Label) (time.Time, bool, error) {
	for _, l := range labels {
		if l.Name != v1.LabelOCICreated {
			continue
		}
		created, err := v1.ParseOCICreated(l.Value)
		if err != nil {
			return time.Time{}, false, err
		}
		return created, true, nil
	}
	return time.Time{}, false, nil
}

// manifestDigest returns the resource digest of a chart manifest with the given digest.
func manifestDigest(d godigest.Digest) (*descv2.Digest, error) {
	var hashAlgorithm string
	switch d.Algorithm() {
	case godigest.SHA256:
		hashAlgorithm = "SHA-256"
	case godigest.SHA512:
		hashAlgorithm = "SHA-512"
	default:
		return nil, fmt.Errorf("unsupported OCI manifest digest algorithm: %s", d.Algorithm())
	}
	return &descv2.Digest{
		HashAlgorithm:          hashAlgorithm,
		NormalisationAlgorithm: ociArtifactDigestV1,
		Value:                  d.Encoded(),
	}, nil
}

func formatDigest(d *descv2.Digest) string {
	return d.HashAlgorithm + ":" + d.Value
}

func imageReferenceFromHelmAccess(helmAccess v1.Helm) (string, error) {
	reference, err := helmAccess.ChartReference()
	if err != nil {
		return "", fmt.Errorf("failed getting chart reference from Helm access: %w", err)
	}
	lref, err := looseref.ParseReference(reference)
	if err != nil {
		return "", fmt.Errorf("failed parsing reference from Helm access: %w", err)
	}

	if lref.Repository == "" {
		return "", fmt.Errorf("repository is required in Helm access to construct OCI image reference")
	}

	// Use only the repository path (without registry/domain) as the OCI image reference.
	ref := lref.Repository
	if lref.Tag != "" {
		ref = ref + ":" + lref.Tag
	}

	return ref, nil
}
