package license

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/spdx"
)

// Name is the name of the scanner: the datasource of its findings.
const Name = "license"

// Scanner reports the licences SBOMs declare. It implements [scan.Scanner], has no
// state and is safe for concurrent use.
type Scanner struct{}

var _ scan.Scanner = (*Scanner)(nil)

// New returns a scanner. It is ready at once.
func New() *Scanner {
	return &Scanner{}
}

// Capabilities returns what the scanner scans: SBOMs of resources of any type. It has
// no database and no version, and never changes its answer.
func (*Scanner) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{
		Name:         Name,
		FindingTypes: []scan.FindingType{scan.FindingTypeLicense},
		TargetKinds:  []scan.TargetKind{scan.TargetKindSBOM},
	}, nil
}

// Scan reads the SBOM documents of the target and returns one result per document,
// under the platform of the document: one finding per package, package version and
// licence the document names.
//
// A document is read as its media type says ([repository.MediaTypeCycloneDXJSON],
// [repository.MediaTypeSPDXJSON]), and as what it is when the media type says neither.
// A licence expression counts as every licence it names, whatever the operators
// between them: "(Apache-2.0 OR GPL-2.0-only)" is two licences.
//
// The error matches [scan.ErrUnsupported] for a target that is no SBOM. A document that
// cannot be read fails the scan; there are no partial reports.
func (*Scanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	target := req.Target
	switch {
	case target.Kind != scan.TargetKindSBOM:
		return nil, fmt.Errorf("%w: target kind %q: licences are read from sboms only", scan.ErrUnsupported, target.Kind)
	case len(target.Parts) == 0:
		return nil, errors.New("license: sbom target has no parts")
	}

	report := &scan.Report{
		Target:    target.Kind,
		Results:   make([]scan.PlatformResult, 0, len(target.Parts)),
		StartedAt: time.Now(),
	}
	for i, part := range target.Parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		statements, err := parse(part)
		if err != nil {
			return nil, fmt.Errorf("license: sbom part %d%s: %w", i, onPlatform(part), err)
		}
		found, err := findings(statements)
		if err != nil {
			return nil, fmt.Errorf("license: sbom part %d%s: %w", i, onPlatform(part), err)
		}
		report.Results = append(report.Results, scan.PlatformResult{Platform: part.Platform, Other: found})
	}
	report.FinishedAt = time.Now()
	return report, nil
}

func onPlatform(part scan.Part) string {
	if part.Platform == "" {
		return ""
	}
	return " (" + part.Platform + ")"
}

// parser reads the licence statements out of an SBOM document of one format.
type parser func(io.Reader) ([]cyclonedx.PackageLicense, error)

// parse reads the licence statements of an SBOM document.
func parse(part scan.Part) ([]cyclonedx.PackageLicense, error) {
	if part.Content == nil {
		return nil, errors.New("no content")
	}
	// A media type may carry parameters, the CycloneDX one its version.
	mediaType, _, err := mime.ParseMediaType(part.MediaType)
	if err != nil {
		mediaType = ""
	}
	switch mediaType {
	case repository.MediaTypeCycloneDXJSON:
		return read(part.Content, cyclonedx.ParseLicenses)
	case repository.MediaTypeSPDXJSON:
		return read(part.Content, spdx.ParseLicenses)
	}

	// The media type does not say what the document is: the document does.
	statements, err := read(part.Content, cyclonedx.ParseLicenses)
	if !errors.Is(err, cyclonedx.ErrNotCycloneDX) {
		return statements, err
	}
	statements, err = read(part.Content, spdx.ParseLicenses)
	if errors.Is(err, spdx.ErrNotSPDX) {
		return nil, fmt.Errorf("media type %q: the document is neither CycloneDX nor SPDX JSON", part.MediaType)
	}
	return statements, err
}

func read(content blob.ReadOnlyBlob, parse parser) (statements []cyclonedx.PackageLicense, err error) {
	reader, err := content.ReadCloser()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	return parse(reader)
}

// data is the data of a licence finding.
type data struct {
	PackageName string `json:"package_name"`
	// PackageVersion is null when the SBOM gives the package no version.
	PackageVersion *string     `json:"package_version"`
	License        licenseName `json:"license"`
}

type licenseName struct {
	Name string `json:"name"`
}

// findings returns one finding per package, package version and licence of the
// statements, in the order they are first named.
func findings(statements []cyclonedx.PackageLicense) ([]scan.Finding, error) {
	type identity struct{ name, version, license string }
	seen := make(map[identity]struct{}, len(statements))
	found := make([]scan.Finding, 0, len(statements))
	for i := range statements {
		statement := &statements[i]
		for license := range licenses(statement.Expression) {
			id := identity{name: statement.Name, version: statement.Version, license: license}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}

			finding := data{PackageName: statement.Name, License: licenseName{Name: license}}
			if statement.Version != "" {
				finding.PackageVersion = &statement.Version
			}
			encoded, err := json.Marshal(finding, runtime.JSONOptions)
			if err != nil {
				return nil, fmt.Errorf("package %q: %w", statement.Name, err)
			}
			found = append(found, scan.Finding{Type: scan.FindingTypeLicense, Data: encoded})
		}
	}
	return found, nil
}
