package vex

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	// Context is the "@context" of an OpenVEX document of the version this package
	// reads and writes, 0.2.0.
	Context = "https://openvex.dev/ns/v0.2.0"
	// contextPrefix starts the "@context" of an OpenVEX document of any version.
	contextPrefix = "https://openvex.dev/ns"
)

// Status is what a VEX statement says about a vulnerability in a product.
type Status string

const (
	// StatusNotAffected: no remediation is required regarding the vulnerability.
	StatusNotAffected Status = "not_affected"
	// StatusAffected: actions are recommended to remediate or address it.
	StatusAffected Status = "affected"
	// StatusFixed: the product contains a fix for it.
	StatusFixed Status = "fixed"
	// StatusUnderInvestigation: it is not yet known whether the product is affected.
	StatusUnderInvestigation Status = "under_investigation"
)

// Valid reports whether s is one of the defined statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusNotAffected, StatusAffected, StatusFixed, StatusUnderInvestigation:
		return true
	default:
		return false
	}
}

// Identifier types of a component (keys of Component.Identifiers) and hash names (keys
// of Component.Hashes) this package uses.
const (
	IdentifierPURL = "purl"
	HashSHA256     = "sha-256"
	HashSHA512     = "sha-512"
)

// Document is an OpenVEX 0.2.0 document. Its JSON form is the one of the specification.
type Document struct {
	// Context is Context.
	Context string `json:"@context"`
	// ID is the IRI that identifies the document.
	ID string `json:"@id"`
	// Author names who makes the statements: a person or an organisation.
	Author string `json:"author"`
	// Role is the role of the author.
	Role string `json:"role,omitempty"`
	// Timestamp is when the document was issued.
	Timestamp time.Time `json:"timestamp"`
	// LastUpdated is when it was last changed.
	LastUpdated time.Time `json:"last_updated,omitzero"`
	// Version is the version of the document, counted from 1.
	Version int `json:"version"`
	// Tooling says what generated the document.
	Tooling string `json:"tooling,omitempty"`
	// Statements are the statements.
	Statements []Statement `json:"statements"`
}

// Statement says what impact a vulnerability has on products.
type Statement struct {
	// ID is an IRI that identifies the statement.
	ID string `json:"@id,omitempty"`
	// Version is the version of the statement, counted from 1; 0 leaves it out.
	Version int `json:"version,omitzero"`
	// Vulnerability is the vulnerability the statement is about.
	Vulnerability Vulnerability `json:"vulnerability"`
	// Timestamp is when what the statement says was known to be true. Zero means the
	// timestamp of the document.
	Timestamp time.Time `json:"timestamp,omitzero"`
	// LastUpdated is when the statement was last changed.
	LastUpdated time.Time `json:"last_updated,omitzero"`
	// Products are the products the statement is about.
	Products []Product `json:"products,omitempty"`
	// Status is the impact.
	Status Status `json:"status"`
	// Supplier names the supplier of the product.
	Supplier string `json:"supplier,omitempty"`
	// StatusNotes says how the status was determined.
	StatusNotes string `json:"status_notes,omitempty"`
	// Justification is why the products are not affected. It belongs to
	// StatusNotAffected.
	Justification triage.Justification `json:"justification,omitempty"`
	// ImpactStatement explains in words why the products are not affected.
	ImpactStatement string `json:"impact_statement,omitempty"`
	// ActionStatement says what to do about an affected product.
	ActionStatement string `json:"action_statement,omitempty"`
	// ActionStatementTimestamp is when the action statement was issued.
	ActionStatementTimestamp time.Time `json:"action_statement_timestamp,omitzero"`
}

// Vulnerability names a vulnerability.
type Vulnerability struct {
	// ID is an IRI for the vulnerability.
	ID string `json:"@id,omitempty"`
	// Name is the main id of the vulnerability, for example "CVE-2024-0001".
	Name string `json:"name"`
	// Description describes it.
	Description string `json:"description,omitempty"`
	// Aliases are other ids it goes by.
	Aliases []string `json:"aliases,omitempty"`
}

// Component identifies a piece of software: a product, or a part of one.
type Component struct {
	// ID is an IRI for the component. A package URL is one.
	ID string `json:"@id,omitempty"`
	// Identifiers are software identifiers by their type: IdentifierPURL, "cpe22",
	// "cpe23".
	Identifiers map[string]string `json:"identifiers,omitempty"`
	// Hashes are hashes of the component in hexadecimal, by the name of the algorithm:
	// HashSHA256, HashSHA512 and others.
	Hashes map[string]string `json:"hashes,omitempty"`
}

// Product is a product a statement is about, optionally narrowed to parts of it.
type Product struct {
	Component
	// Subcomponents are the parts of the product the statement is about. Empty means
	// the product as a whole.
	Subcomponents []Component `json:"subcomponents,omitempty"`
}

// ErrNotVEX is matched by the error of Read for a document that is neither an OpenVEX
// nor a CycloneDX document.
var ErrNotVEX = errors.New("neither an OpenVEX nor a CycloneDX document")

// Read reads a VEX document: an OpenVEX 0.2.0 document, or a CycloneDX JSON document
// whose vulnerabilities carry an analysis (see FromCycloneDX), told apart by their
// content. The error matches ErrNotVEX for anything else, so that a caller can go on to
// read the input as something else.
//
// An OpenVEX document is checked for what reading its statements relies on: its version,
// that every statement names a vulnerability, and that statuses and justifications are
// ones VEX defines.
func Read(r io.Reader) (*Document, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read the VEX document: %w", err)
	}
	data = bytes.TrimSpace(data)
	if jsontext.Value(data).Kind() != jsontext.KindBeginObject {
		return nil, fmt.Errorf("%w: not a JSON object", ErrNotVEX)
	}
	if _, ok := cyclonedx.ReadHeader(data); ok {
		return FromCycloneDX(data)
	}

	var probe struct {
		Context jsontext.Value `json:"@context"`
	}
	var context string
	if err := json.Unmarshal(data, &probe); err != nil || json.Unmarshal(probe.Context, &context) != nil || !strings.HasPrefix(context, contextPrefix) {
		return nil, ErrNotVEX
	}
	if context != Context {
		return nil, fmt.Errorf("unsupported OpenVEX document: its @context is %q, supported is %q", context, Context)
	}
	var doc Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to decode the OpenVEX document: %w", err)
	}
	for i := range doc.Statements {
		if err := doc.Statements[i].validate(false); err != nil {
			return nil, fmt.Errorf("invalid OpenVEX document: statements[%d]: %w", i, err)
		}
	}
	return &doc, nil
}

// validate checks a statement: what a reader relies on and, with strict, everything the
// specification demands of a statement.
func (s *Statement) validate(strict bool) error {
	switch {
	case s.Vulnerability.Name == "":
		return errors.New("the statement names no vulnerability")
	case !s.Status.Valid():
		return fmt.Errorf("unknown status %q, must be one of %q, %q, %q, %q",
			s.Status, StatusNotAffected, StatusAffected, StatusFixed, StatusUnderInvestigation)
	}
	if err := s.Justification.Validate(); err != nil {
		return err
	}
	if !strict {
		return nil
	}
	switch {
	case len(s.Products) == 0:
		return errors.New("the statement names no product")
	case s.Status == StatusNotAffected && s.Justification == "" && s.ImpactStatement == "":
		return errors.New("a statement that says not_affected needs a justification or an impact statement")
	case s.Status == StatusAffected && s.ActionStatement == "":
		return errors.New("a statement that says affected needs an action statement")
	case s.Status != StatusNotAffected && s.Justification != "":
		return fmt.Errorf("a justification belongs to a statement that says not_affected, this one says %s", s.Status)
	}
	for i := range s.Products {
		product := &s.Products[i]
		if product.ID == "" && len(product.Identifiers) == 0 && len(product.Hashes) == 0 {
			return fmt.Errorf("products[%d] is identified by nothing", i)
		}
	}
	return nil
}

// Validate checks that the document is one the OpenVEX specification accepts, as far as
// it can be told without a schema: the members that are required are there, and every
// statement is complete. A document without statements passes, although the JSON schema
// of OpenVEX asks for one: there may be nothing to say.
func (d *Document) Validate() error {
	switch {
	case d.Context != Context:
		return fmt.Errorf("the @context is %q, must be %q", d.Context, Context)
	case d.ID == "":
		return errors.New("the document has no @id")
	case d.Author == "":
		return errors.New("the document has no author")
	case d.Timestamp.IsZero():
		return errors.New("the document has no timestamp")
	case d.Version < 1:
		return fmt.Errorf("the version is %d, must be at least 1", d.Version)
	}
	for i := range d.Statements {
		if err := d.Statements[i].validate(true); err != nil {
			return fmt.Errorf("statements[%d]: %w", i, err)
		}
	}
	return nil
}

// Write writes the document as JSON, indented and with a trailing newline. The output is
// the same for the same document. It fails for a document that is not valid (Validate).
func (d *Document) Write(w io.Writer) error {
	if d == nil {
		return errors.New("no OpenVEX document to write")
	}
	if err := d.Validate(); err != nil {
		return fmt.Errorf("invalid OpenVEX document: %w", err)
	}
	written := *d
	if written.Statements == nil {
		written.Statements = []Statement{}
	}
	data, err := json.Marshal(written, runtime.JSONOptions, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("failed to encode the OpenVEX document: %w", err)
	}
	_, err = w.Write(append(data, '\n'))
	return err
}
