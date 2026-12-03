package scan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository"
)

// TracerName is the name of the OpenTelemetry tracer of this library.
const TracerName = "ocm.software/open-component-model/bindings/go/scan"

const (
	// LabelBinaryScanPolicy is the resource label that controls whether a resource is
	// scanned. Its value is an object {"policy": "<policy>"}.
	LabelBinaryScanPolicy = "odg.ocm.software/binary-scan-policy"
	// BinaryScanPolicyScan is the policy of a resource that is scanned (the default).
	BinaryScanPolicyScan = "scan"
	// BinaryScanPolicySkip is the policy of a resource that is not scanned.
	BinaryScanPolicySkip = "skip"
)

// resourceTypeSBOM is the resource type of an SBOM published as a resource of its own.
const resourceTypeSBOM = "sbom"

// Source gives Prepare access to one resolved resource. Implementations hold the
// component version, the repository and the credentials.
type Source interface {
	// Download returns the content of the resource. For an artifact with several
	// platforms the blob holds all of them.
	Download(ctx context.Context, res *descriptor.Resource) (blob.ReadOnlyBlob, error)
	// SBOMs returns the SBOM documents describing the resource; empty when none exist.
	//
	// What is returned must cover every platform of the resource: implementations
	// discover with repository.WithAllSBOMPlatforms, repository.WithCompleteSBOMCoverage
	// and the CycloneDX and SPDX predicate types, and return the resulting error matching
	// repository.ErrIncompleteSBOMCoverage when only some platforms have an SBOM.
	SBOMs(ctx context.Context, res *descriptor.Resource) ([]repository.SBOM, error)
}

// ReferenceSource is a Source that can say where the content of a resource is fetched
// from, for a scanner that fetches content itself. Prepare asks it where it would
// otherwise download the content.
type ReferenceSource interface {
	Source
	// Reference returns the part of a reference target for the content of the
	// resource: where it is fetched from (Part.Reference) and, for a URL, its media
	// type. It returns false when the content has to be handed over instead, for
	// whatever reason; that is not an error, and the content is downloaded then.
	Reference(ctx context.Context, res *descriptor.Resource) (Part, bool, error)
}

// Prepare turns a resolved resource into a scan target.
//
//   - A resource labelled LabelBinaryScanPolicy with the policy BinaryScanPolicySkip is
//     not scanned: the error matches ErrSkipped. A label whose value cannot be read or
//     names another policy than BinaryScanPolicyScan and BinaryScanPolicySkip is an
//     error matching ErrInvalidScanPolicy.
//   - A resource of type "sbom" is its own target of kind TargetKindSBOM.
//   - In ModeSBOM and ModeSBOMWithBinaryFallback the SBOMs of the source become a target
//     of kind TargetKindSBOM with one part per platform, ordered by platform, preferring
//     CycloneDX over SPDX. Without an SBOM for every platform ModeSBOM fails with an error
//     matching ErrSBOMNotAvailable (and repository.ErrIncompleteSBOMCoverage when some
//     platforms have one), and ModeSBOMWithBinaryFallback continues with the content.
//   - Otherwise, and always in ModeBinary, the content is scanned. A ReferenceSource is
//     asked for the place the content is fetched from, and when it names one, that is the
//     single part of a target of kind TargetKindReference: nothing is downloaded. In
//     every other case the content is downloaded once and becomes a single part:
//     TargetKindOCILayout for an OCI layout media type, TargetKindArchive for any other
//     media type naming tar, TargetKindFile for everything else. Nothing is narrowed to
//     a platform.
//
// An empty mode is DefaultMode.
func Prepare(ctx context.Context, src Source, res *descriptor.Resource, mode Mode) (Target, error) {
	if res == nil {
		return Target{}, errors.New("cannot prepare a scan target without a resource")
	}
	mode, err := ParseMode(string(mode))
	if err != nil {
		return Target{}, err
	}

	ctx, span := otel.Tracer(TracerName).Start(ctx, "scan.prepare")
	defer span.End()
	span.SetAttributes(
		attribute.String("ocm.resource.name", res.Name),
		attribute.String("ocm.resource.version", res.Version),
		attribute.String("scan.mode", string(mode)),
	)

	target, err := prepareTarget(ctx, src, res, mode)
	switch {
	case err == nil:
		span.SetAttributes(attribute.String("scan.target", string(target.Kind)))
	case !errors.Is(err, ErrSkipped):
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return target, err
}

func prepareTarget(ctx context.Context, src Source, res *descriptor.Resource, mode Mode) (Target, error) {
	skip, err := isLabelledToSkip(res)
	if err != nil {
		return Target{}, err
	}
	if skip {
		return Target{}, fmt.Errorf("%w: resource %q is labelled %s with policy %q",
			ErrSkipped, res.Name, LabelBinaryScanPolicy, BinaryScanPolicySkip)
	}

	if res.Type == resourceTypeSBOM {
		part, err := downloadContentPart(ctx, src, res)
		if err != nil {
			return Target{}, err
		}
		part.Platform = repository.Platform{
			OS:           res.ExtraIdentity["os"],
			Architecture: res.ExtraIdentity["architecture"],
			Variant:      res.ExtraIdentity["variant"],
		}.String()
		return Target{Kind: TargetKindSBOM, Parts: []Part{part}}, nil
	}

	if mode != ModeBinary {
		parts, err := discoverSBOMParts(ctx, src, res)
		if err == nil {
			return Target{Kind: TargetKindSBOM, Parts: parts}, nil
		}
		if mode == ModeSBOM || !errors.Is(err, ErrSBOMNotAvailable) {
			return Target{}, err
		}
		// ModeSBOMWithBinaryFallback: the content of every platform is scanned instead.
	}

	if referring, ok := src.(ReferenceSource); ok {
		part, found, err := referring.Reference(ctx, res)
		switch {
		case err != nil:
			return Target{}, fmt.Errorf("failed to name where resource %q is fetched from: %w", res.Name, err)
		case found && part.Reference == nil:
			return Target{}, fmt.Errorf("the source named no reference for resource %q", res.Name)
		case found:
			if err := part.Reference.Validate(); err != nil {
				return Target{}, fmt.Errorf("resource %q: %w", res.Name, err)
			}
			part.Content = nil
			return Target{Kind: TargetKindReference, Parts: []Part{part}}, nil
		}
	}

	part, err := downloadContentPart(ctx, src, res)
	if err != nil {
		return Target{}, err
	}
	kind := TargetKindFile
	switch {
	case layout.IsOCILayoutMediaType(part.MediaType):
		kind = TargetKindOCILayout
	case strings.Contains(part.MediaType, "tar"):
		kind = TargetKindArchive
	}
	return Target{Kind: kind, Parts: []Part{part}}, nil
}

// isLabelledToSkip reports whether the resource is labelled not to be scanned.
func isLabelledToSkip(res *descriptor.Resource) (bool, error) {
	for i := range res.Labels {
		label := &res.Labels[i]
		if label.Name != LabelBinaryScanPolicy {
			continue
		}
		var value struct {
			Policy string `json:"policy"`
		}
		if err := label.GetValue(&value); err != nil {
			return false, fmt.Errorf("%w: resource %q: value of label %s: %w", ErrInvalidScanPolicy, res.Name, LabelBinaryScanPolicy, err)
		}
		switch value.Policy {
		case BinaryScanPolicySkip:
			return true, nil
		case BinaryScanPolicyScan:
			return false, nil
		default:
			return false, fmt.Errorf("%w: resource %q: label %s has unknown policy %q, must be %q or %q",
				ErrInvalidScanPolicy, res.Name, LabelBinaryScanPolicy, value.Policy, BinaryScanPolicyScan, BinaryScanPolicySkip)
		}
	}
	return false, nil
}

// downloadContentPart returns the content of the resource as a part that is not specific to a
// platform. Its media type is "" when the content does not know it.
func downloadContentPart(ctx context.Context, src Source, res *descriptor.Resource) (Part, error) {
	content, err := src.Download(ctx, res)
	if err != nil {
		return Part{}, fmt.Errorf("failed to download resource %q: %w", res.Name, err)
	}
	if content == nil {
		return Part{}, fmt.Errorf("download of resource %q returned no content", res.Name)
	}
	part := Part{Content: content}
	if aware, ok := content.(blob.MediaTypeAware); ok {
		if mediaType, known := aware.MediaType(); known {
			part.MediaType = mediaType
		}
	}
	return part, nil
}

// discoverSBOMParts returns one part per platform from the SBOMs of the source, ordered by
// platform. Every error that means "there is no SBOM for every platform" matches
// ErrSBOMNotAvailable.
func discoverSBOMParts(ctx context.Context, src Source, res *descriptor.Resource) ([]Part, error) {
	sboms, err := src.SBOMs(ctx, res)
	switch {
	case errors.Is(err, repository.ErrIncompleteSBOMCoverage):
		return nil, fmt.Errorf("%w: resource %q: %w", ErrSBOMNotAvailable, res.Name, err)
	case err != nil:
		return nil, fmt.Errorf("failed to discover sboms of resource %q: %w", res.Name, err)
	case len(sboms) == 0:
		return nil, fmt.Errorf("%w: resource %q has none", ErrSBOMNotAvailable, res.Name)
	}

	// Per platform the first CycloneDX document, else the first SPDX document.
	type choice struct {
		platform        string
		cyclonedx, spdx *repository.SBOM
	}
	var choices []choice
	for i := range sboms {
		sbom := &sboms[i]
		platform := sbom.Platform.String()
		at := slices.IndexFunc(choices, func(c choice) bool { return c.platform == platform })
		if at < 0 {
			at = len(choices)
			choices = append(choices, choice{platform: platform})
		}
		switch c := &choices[at]; {
		case sbom.PredicateType == repository.PredicateTypeCycloneDX && c.cyclonedx == nil:
			c.cyclonedx = sbom
		case sbom.PredicateType == repository.PredicateTypeSPDX && c.spdx == nil:
			c.spdx = sbom
		}
	}
	slices.SortFunc(choices, func(a, b choice) int { return cmp.Compare(a.platform, b.platform) })

	parts := make([]Part, 0, len(choices))
	var unusable []string
	for _, c := range choices {
		sbom := SBOM{Format: SBOMFormatCycloneDX}
		switch {
		case c.cyclonedx != nil:
			sbom.Document = c.cyclonedx.Data
		case c.spdx != nil:
			sbom.Format, sbom.Document = SBOMFormatSPDX, c.spdx.Data
		default:
			// A platform whose documents are of no known format is not covered.
			unusable = append(unusable, cmp.Or(c.platform, "unknown"))
			continue
		}
		part, err := NewSBOMPart(c.platform, sbom)
		if err != nil {
			return nil, fmt.Errorf("resource %q: %w", res.Name, err)
		}
		parts = append(parts, part)
	}
	if len(unusable) > 0 {
		return nil, fmt.Errorf("%w: resource %q has neither a CycloneDX nor an SPDX document for %s",
			ErrSBOMNotAvailable, res.Name, strings.Join(unusable, ", "))
	}
	return parts, nil
}
