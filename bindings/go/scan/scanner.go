package scan

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
)

// Mode selects what of a resource is handed to a scanner. The zero value means DefaultMode.
type Mode string

const (
	// ModeBinary scans the content of the resource. Attached SBOMs are not looked at.
	ModeBinary Mode = "binary"
	// ModeSBOM scans the SBOMs attached to the resource and never its content. It fails
	// with ErrSBOMNotAvailable unless an SBOM exists for every platform of the resource.
	ModeSBOM Mode = "sbom"
	// ModeSBOMWithBinaryFallback scans the SBOMs attached to the resource when they cover
	// every platform of it, and its content otherwise.
	ModeSBOMWithBinaryFallback Mode = "sbom_with_binary_fallback"

	// DefaultMode is the mode used when none is chosen. SBOMs are not portable between
	// scanners: an attached SBOM gives a scanner noticeably fewer findings than the
	// content, so scanning SBOMs is an explicit choice.
	DefaultMode = ModeBinary
)

// ParseMode returns the Mode named s. An empty s is DefaultMode.
func ParseMode(s string) (Mode, error) {
	switch mode := Mode(s); mode {
	case "":
		return DefaultMode, nil
	case ModeBinary, ModeSBOM, ModeSBOMWithBinaryFallback:
		return mode, nil
	default:
		return "", fmt.Errorf("unknown scan mode %q, must be one of %q, %q, %q",
			s, ModeBinary, ModeSBOM, ModeSBOMWithBinaryFallback)
	}
}

// TargetKind names the form in which a resource is handed to a scanner.
type TargetKind string

const (
	// TargetKindSBOM is a set of SBOM documents, one per platform.
	TargetKindSBOM TargetKind = "sbom"
	// TargetKindOCILayout is an OCI image layout holding every platform of the artifact.
	TargetKindOCILayout TargetKind = "oci_layout"
	// TargetKindArchive is a tar archive, compressed or not.
	TargetKindArchive TargetKind = "archive"
	// TargetKindFile is a single file of any other content.
	TargetKindFile TargetKind = "file"
	// TargetKindReference is content the scanner fetches itself: the one part of the
	// target has no content and says where it is fetched from (Part.Reference). Only a
	// scanner that lists the kind among its Capabilities.TargetKinds is given one.
	TargetKindReference TargetKind = "reference"
)

// Valid reports whether k is one of the defined target kinds.
func (k TargetKind) Valid() bool {
	switch k {
	case TargetKindSBOM, TargetKindOCILayout, TargetKindArchive, TargetKindFile, TargetKindReference:
		return true
	default:
		return false
	}
}

// Part is one piece of content of a Target.
type Part struct {
	// Platform is the platform an SBOM document describes, as "os/arch[/variant]". It is ""
	// when the part is not specific to a platform: an OCI layout part holds every platform.
	Platform string
	// MediaType is the media type of Content, "" when unknown. For a part of a reference
	// target that names a URL it is the media type of what the URL returns.
	MediaType string
	// Content is the part itself. It is nil for a part of a reference target.
	Content blob.ReadOnlyBlob
	// Reference says where the scanner fetches the content of the part from. It is set
	// for the part of a reference target and for no other.
	Reference *Reference
}

// Target is what a scanner scans: a resource reduced to content, or, for a scanner
// that fetches content itself, to the place its content is fetched from. A scanner never
// sees a component, a repository or a credential that outlives the scan.
type Target struct {
	// Kind is the form of the content.
	Kind TargetKind
	// Parts holds the content. An sbom target has one part per platform, ordered by
	// platform; every other kind has exactly one part.
	Parts []Part
}

// Request asks a scanner to scan one target.
type Request struct {
	// Resource names a usage of the content. It is context for the scanner, not something
	// it can resolve.
	Resource Resource
	// Target is the content to scan.
	Target Target
}

// Capabilities is what a scanner declares about itself.
type Capabilities struct {
	// Name is the scanner's name. It becomes the datasource of its findings.
	Name string
	// Version is the version of the scanner.
	Version string
	// DBUpdatedAt is when the scanner's vulnerability database was last updated. Zero when
	// the scanner has no such database.
	DBUpdatedAt time.Time
	// FindingTypes are the types of finding the scanner reports.
	FindingTypes []FindingType
	// ResourceTypes are the resource types the scanner scans. Empty means any.
	ResourceTypes []string
	// TargetKinds are the target kinds the scanner accepts. Empty means any kind that is
	// handed over as content; a scanner that only matches SBOMs lists TargetKindSBOM.
	// TargetKindReference is accepted only by a scanner that lists it: fetching content
	// needs a network the scanner may not have.
	TargetKinds []TargetKind
	// ChangeFeed reports that the scanner implements ChangeFeed.
	ChangeFeed bool
	// Writeback reports that the scanner implements AssessmentWriter.
	Writeback bool
}

// AcceptsTarget reports whether the scanner accepts targets of the given kind. A
// scanner that lists no kinds accepts every kind but TargetKindReference.
func (c Capabilities) AcceptsTarget(kind TargetKind) bool {
	if len(c.TargetKinds) == 0 {
		return kind != TargetKindReference
	}
	return slices.Contains(c.TargetKinds, kind)
}

// AcceptsResourceType reports whether the scanner scans resources of the given type.
func (c Capabilities) AcceptsResourceType(resourceType string) bool {
	return len(c.ResourceTypes) == 0 || slices.Contains(c.ResourceTypes, resourceType)
}

// ContentResourceTypes returns the types of the resources a scanner declares that scans
// content of any form, images, archives and files, as well as SBOMs: the ResourceTypes
// of its Capabilities. The caller owns the slice.
func ContentResourceTypes() []string {
	return []string{"blob", "directoryTree", "executable", "ociArtifact", "ociImage", "sbom"}
}

// SBOMOnly reports whether the scanner accepts nothing but SBOMs, so that it is never
// given content.
func (c Capabilities) SBOMOnly() bool {
	return len(c.TargetKinds) == 1 && c.TargetKinds[0] == TargetKindSBOM
}

const (
	// SBOMFormatCycloneDX is the SBOM.Format of a CycloneDX JSON document.
	SBOMFormatCycloneDX = "cyclonedx"
	// SBOMFormatSPDX is the SBOM.Format of an SPDX JSON document.
	SBOMFormatSPDX = "spdx"
)

// SBOM is the inventory a scanner took of scanned content.
type SBOM struct {
	// Format is SBOMFormatCycloneDX or SBOMFormatSPDX.
	Format string
	// Document is the SBOM as JSON.
	Document []byte
}

// MediaType returns the media type of Document, the one a Part carries when the SBOM is
// scanned again. It is "" for a format that is not known.
func (s SBOM) MediaType() string {
	switch s.Format {
	case SBOMFormatCycloneDX:
		return repository.MediaTypeCycloneDXJSON
	case SBOMFormatSPDX:
		return repository.MediaTypeSPDXJSON
	default:
		return ""
	}
}

// NewSBOMPart returns the part of an sbom target that holds the SBOM of one platform,
// "" for an SBOM that is not specific to one: the document as content, with the media
// type of its format. It is how an SBOM a scanner returned, or one that is stored, is
// scanned again. It fails for an SBOM of an unknown format or without a document.
func NewSBOMPart(platform string, sbom SBOM) (Part, error) {
	mediaType := sbom.MediaType()
	switch {
	case mediaType == "":
		return Part{}, fmt.Errorf("unknown sbom format %q%s", sbom.Format, platformSuffix(platform))
	case len(sbom.Document) == 0:
		return Part{}, fmt.Errorf("sbom%s has no document", platformSuffix(platform))
	}
	return Part{
		Platform:  platform,
		MediaType: mediaType,
		Content:   direct.NewFromBytes(sbom.Document, direct.WithMediaType(mediaType)),
	}, nil
}

// SBOMTarget returns the sbom target that holds the SBOMs of the results of a content
// scan: one part per result (NewSBOMPart), ordered by platform. Scanning it is how
// another scanner, or the same scanner later, is given what the content scan saw
// without the content.
//
// The error matches ErrSBOMNotAvailable when there are no results or one of them has
// no SBOM: the scanner takes no inventory, or not of everything.
func SBOMTarget(results []PlatformResult) (Target, error) {
	if len(results) == 0 {
		return Target{}, fmt.Errorf("%w: the scan has no results", ErrSBOMNotAvailable)
	}
	parts := make([]Part, 0, len(results))
	for i := range results {
		result := &results[i]
		if result.SBOM == nil {
			return Target{}, fmt.Errorf("%w: the scan returned none%s", ErrSBOMNotAvailable, platformSuffix(result.Platform))
		}
		part, err := NewSBOMPart(result.Platform, *result.SBOM)
		if err != nil {
			return Target{}, err
		}
		parts = append(parts, part)
	}
	slices.SortStableFunc(parts, func(a, b Part) int { return cmp.Compare(a.Platform, b.Platform) })
	return Target{Kind: TargetKindSBOM, Parts: parts}, nil
}

func platformSuffix(platform string) string {
	if platform == "" {
		return ""
	}
	return " for " + platform
}

// PlatformResult is what a scan found for one platform of the target, or for the target
// as a whole when the scanner cannot tell platforms apart.
type PlatformResult struct {
	// Platform is the platform as "os/arch[/variant]". It is "" when the artifact has no
	// platforms or the scanner cannot attribute findings to one; a report with such a
	// result for a target of several platforms has no other result.
	Platform string
	// Digest is the manifest digest of the platform's image, "" when unknown.
	Digest string
	// Vulnerabilities are the findings of type FindingTypeVulnerability.
	Vulnerabilities []VulnerabilityFinding
	// Other are the findings of every other type.
	Other []Finding
	// SBOM is the inventory a content scan produced. It is nil for sbom targets and for
	// scanners that take none.
	SBOM *SBOM
}

// DetailUnratedVulnerabilities is the key of Report.Details under which a scanner says
// how many vulnerabilities its source listed without anything to rate them by, neither a
// score nor a severity. They are in no result. The value is the sum over the results of
// the scan as a decimal number; the key is absent when the sum is zero.
const DetailUnratedVulnerabilities = "unrated_vulnerabilities"

// Report is the result of a successful scan.
//
// The results of a report follow the target:
//
//   - OCI layout: one result per image manifest (attestation manifests excluded), each
//     with the platform of its image.
//   - sbom: one result per part, in part order, each with the platform of its part. A
//     scanner that cannot attribute findings to platforms, for example one whose source
//     keeps a single inventory per artifact, returns exactly one result with an empty
//     Platform instead; it covers every part.
//   - archive, file: exactly one result.
//
// There is no third shape: one result with a platform for a target of several parts, or
// any other number of results, breaks the contract. A failure on any platform fails the
// whole scan.
type Report struct {
	// Target is the kind of target that was scanned.
	Target TargetKind
	// Results holds one result per platform. It is never empty.
	Results []PlatformResult
	// ScannerVersion is the version of the scanner that ran the scan, as its
	// Capabilities had it then. Empty when the scanner does not say.
	ScannerVersion string
	// DBUpdatedAt is the state of the scanner's vulnerability database the scan ran with.
	// Zero when the scanner has none.
	DBUpdatedAt time.Time
	// Details are scanner-specific facts about the scan.
	Details map[string]string
	// StartedAt is when the scan started.
	StartedAt time.Time
	// FinishedAt is when the scan finished.
	FinishedAt time.Time
}

// Scanner scans targets for findings.
//
// Implementations are safe for concurrent use.
type Scanner interface {
	// Capabilities returns what the scanner declares about itself. It fails while the
	// scanner is not ready to scan; the drivers of this library then return an error
	// matching ErrNotReady.
	Capabilities(ctx context.Context) (Capabilities, error)
	// Scan scans the target of req. It returns an error matching ErrUnsupported for a
	// target or resource the scanner does not scan, one matching ErrBusy when it cannot
	// take the scan right now, and one matching ErrNotReady when it has stopped being
	// ready to scan.
	Scan(ctx context.Context, req Request) (*Report, error)
}

// ChangeFeed is implemented by scanners whose findings change without a scan request,
// because their source is not controlled by the caller.
type ChangeFeed interface {
	// Changes returns the artifact digests whose state may have changed since cursor and
	// the cursor to use next. An empty cursor returns no digests and a cursor meaning "now".
	Changes(ctx context.Context, cursor string) (digests []string, next string, err error)
}
