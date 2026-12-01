package cyclonedx

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
)

// bomFormat is the value of the top-level member "bomFormat" of every CycloneDX
// document.
const bomFormat = "CycloneDX"

// ErrNotCycloneDX is matched by the error of ParseLicenses and Merge for a JSON object
// that is no CycloneDX document: it does not say so in its "bomFormat".
var ErrNotCycloneDX = errors.New("not a cyclonedx document")

// PackageLicense is one licence statement an SBOM makes about a package.
type PackageLicense struct {
	// Name is the name of the package.
	Name string
	// Version is the version of the package, "" when the SBOM gives none.
	Version string
	// Expression is what the SBOM says the package is licensed under: the id or the
	// name of one licence, or an SPDX licence expression such as "MIT OR Apache-2.0".
	Expression string
}

// licensed is what is read of a CycloneDX component to learn its licences.
type licensed struct {
	Name       string          `json:"name"`
	Version    string          `json:"version"`
	Licenses   []licenseChoice `json:"licenses"`
	Components []licensed      `json:"components"`
}

// licenseChoice is an entry of the licenses of a component: a licence or an expression.
type licenseChoice struct {
	License struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"license"`
	Expression string `json:"expression"`
}

// ParseLicenses reads a CycloneDX JSON document and returns the licence statements of
// its components, in the order of the document: one per entry of the licenses of every
// component that has a name, at any depth, and of metadata.component. The expression of
// a statement is the id of the licence, else its name, else the expression of the
// entry; an entry with none of them is left out.
//
// The error matches [ErrNotCycloneDX] for a JSON object that is no CycloneDX document.
func ParseLicenses(r io.Reader) ([]PackageLicense, error) {
	var (
		statements []PackageLicense
		format     string
	)

	dec := jsontext.NewDecoder(r)
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		return nil, errors.New("failed to read cyclonedx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		// The token is gone with the next read.
		member := name.String()
		switch member {
		case "bomFormat":
			err = json.UnmarshalDecode(dec, &format)
		case "components":
			err = readArray(dec, func() error {
				var c licensed
				if err := json.UnmarshalDecode(dec, &c); err != nil {
					return err
				}
				statements = appendLicenses(statements, &c)
				return nil
			})
		case "metadata":
			var metadata struct {
				Component licensed `json:"component"`
			}
			if err = json.UnmarshalDecode(dec, &metadata); err == nil {
				statements = appendLicenses(statements, &metadata.Component)
			}
		default:
			err = dec.SkipValue()
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx %s: %w", member, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, errors.New("failed to read cyclonedx document: unexpected data after the document")
	}
	if format != bomFormat {
		return nil, fmt.Errorf("%w: bomFormat is %q", ErrNotCycloneDX, format)
	}
	return statements, nil
}

// appendLicenses appends the licence statements of c and of the components nested in it.
func appendLicenses(statements []PackageLicense, c *licensed) []PackageLicense {
	if c.Name != "" {
		for i := range c.Licenses {
			choice := &c.Licenses[i]
			expression := choice.License.ID
			if expression == "" {
				expression = choice.License.Name
			}
			if expression == "" {
				expression = choice.Expression
			}
			if expression == "" {
				continue
			}
			statements = append(statements, PackageLicense{Name: c.Name, Version: c.Version, Expression: expression})
		}
	}
	for i := range c.Components {
		statements = appendLicenses(statements, &c.Components[i])
	}
	return statements
}
