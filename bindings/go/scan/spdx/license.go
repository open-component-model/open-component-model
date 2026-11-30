package spdx

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// The values SPDX uses in place of a licence: no statement is made, and there is none.
const (
	noAssertion = "NOASSERTION"
	none        = "NONE"
)

// ErrNotSPDX is matched by the error of ParseLicenses for a JSON object that is no SPDX 2
// document: it has no "spdxVersion".
var ErrNotSPDX = errors.New("not an spdx document")

// pkg is what is read of an SPDX package.
type pkg struct {
	Name             string `json:"name"`
	VersionInfo      string `json:"versionInfo"`
	LicenseConcluded string `json:"licenseConcluded"`
	LicenseDeclared  string `json:"licenseDeclared"`
}

// ParseLicenses reads an SPDX 2 JSON document and returns the licence statements of its
// packages, in the order of the document: for every package that has a name its
// concluded licence, else its declared licence. A licence that is absent, NOASSERTION or
// NONE says nothing, and a package with neither is left out.
//
// The expression of a statement is the SPDX licence expression as the document writes
// it. Licences the document defines itself appear in it by their reference
// ("LicenseRef-…").
//
// The error matches [ErrNotSPDX] for a JSON object that is no SPDX 2 document.
func ParseLicenses(r io.Reader) ([]cyclonedx.PackageLicense, error) {
	var (
		statements []cyclonedx.PackageLicense
		version    string
	)

	dec := jsontext.NewDecoder(r)
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return nil, fmt.Errorf("failed to read spdx document: %w", err)
		}
		return nil, errors.New("failed to read spdx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read spdx document: %w", err)
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("failed to read spdx document: %w", err)
		}
		// The token is gone with the next read.
		member := name.String()
		switch member {
		case "spdxVersion":
			err = json.UnmarshalDecode(dec, &version)
		case "packages":
			err = readPackages(dec, &statements)
		default:
			err = dec.SkipValue()
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read spdx %s: %w", member, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read spdx document: %w", err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, errors.New("failed to read spdx document: unexpected data after the document")
	}
	if version == "" {
		return nil, fmt.Errorf("%w: it has no spdxVersion", ErrNotSPDX)
	}
	return statements, nil
}

// readPackages reads the array of packages dec is positioned at and appends their
// licence statements. A JSON null is an empty array.
func readPackages(dec *jsontext.Decoder, statements *[]cyclonedx.PackageLicense) error {
	switch kind := dec.PeekKind(); kind {
	case 'n':
		return dec.SkipValue()
	case '[':
	default:
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return fmt.Errorf("expected an array, got %s", kind)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != ']' {
		// A new package every time: members absent from the JSON keep their value.
		var p pkg
		if err := json.UnmarshalDecode(dec, &p); err != nil {
			return err
		}
		expression := p.LicenseConcluded
		if !states(expression) {
			expression = p.LicenseDeclared
		}
		if p.Name == "" || !states(expression) {
			continue
		}
		*statements = append(*statements, cyclonedx.PackageLicense{Name: p.Name, Version: p.VersionInfo, Expression: expression})
	}
	_, err := dec.ReadToken()
	return err
}

// states reports whether a licence field of a package states a licence.
func states(license string) bool {
	return license != "" && license != noAssertion && license != none
}
