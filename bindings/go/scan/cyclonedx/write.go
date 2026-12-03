package cyclonedx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// SpecVersion is the version of the CycloneDX specification a BOM is written in.
	SpecVersion = "1.6"
	// schemaURL names the JSON schema of the specification version.
	schemaURL = "http://cyclonedx.org/schema/bom-" + SpecVersion + ".schema.json"
)

// The types of component (CycloneDX "component.type") a BOM of this package uses.
const (
	// ComponentTypeApplication is a piece of software that is delivered as one.
	ComponentTypeApplication = "application"
	// ComponentTypeContainer is a container image.
	ComponentTypeContainer = "container"
	// ComponentTypeFile is a file of any other content.
	ComponentTypeFile = "file"
	// ComponentTypeLibrary is a package found in something else.
	ComponentTypeLibrary = "library"
)

// The severities of a rating (CycloneDX "severity").
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityInfo     = "info"
	SeverityNone     = "none"
	SeverityUnknown  = "unknown"
)

// MethodCVSSv31 is the method of a rating whose score and vector are CVSS v3.1.
const MethodCVSSv31 = "CVSSv31"

// The responses of an analysis (CycloneDX "response") this package names.
const (
	// ResponseUpdate says that the vulnerability is dealt with by an update.
	ResponseUpdate = "update"
)

// BOM is a CycloneDX document as this package writes it: an inventory of components and,
// optionally, the vulnerabilities that affect them with their analysis (VEX). It holds
// the part of the CycloneDX model that is needed for that and nothing else.
//
// The types of a BOM carry the member names of the CycloneDX JSON format where their Go
// shape is the one of the format.
type BOM struct {
	// SerialNumber identifies the document, in the form "urn:uuid:<uuid>". When empty,
	// one is derived from the content: the same content has the same serial number.
	SerialNumber string
	// Version is the version of the document under its serial number. Zero means 1.
	Version int
	// Timestamp is when the document was made. Zero leaves it out.
	Timestamp time.Time
	// Tools are the tools that made what the document says, for example the scanners.
	Tools []Component
	// Subject is the component the document is about (metadata.component).
	Subject *Component
	// Properties are properties of the document (metadata.properties).
	Properties []Property
	// Components are the components of the inventory. They can be nested.
	Components []Component
	// Vulnerabilities are the vulnerabilities that affect components of the document.
	Vulnerabilities []Vulnerability
}

// Property is a name and a value that have no member of their own in CycloneDX. Names
// are namespaced, as in "ocm.software:odg:due-date"; a name may occur more than once.
type Property struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Hash is a hash of the content of a component.
type Hash struct {
	// Algorithm is the CycloneDX name of the algorithm, for example "SHA-256".
	Algorithm string `json:"alg"`
	// Content is the hash in hexadecimal.
	Content string `json:"content"`
}

// License is a licence of a component, by the name its source gives it. The name is not
// claimed to be an SPDX identifier.
type License struct {
	// Name is the name of the licence.
	Name string
	// Properties are properties of the licence in this component.
	Properties []Property
}

// MarshalJSONTo writes the licence as CycloneDX nests it: {"license": {"name": …}}.
func (l License) MarshalJSONTo(enc *jsontext.Encoder) error {
	type body struct {
		Name       string     `json:"name"`
		Properties []Property `json:"properties,omitempty"`
	}
	return json.MarshalEncode(enc, struct {
		License body `json:"license"`
	}{License: body(l)}, runtime.JSONOptions)
}

// Component is a component of a BOM: what the document is about, a tool, or an entry of
// the inventory.
type Component struct {
	// Type is the type of component, for example ComponentTypeLibrary.
	Type string `json:"type"`
	// BOMRef identifies the component within the document. Vulnerabilities name the
	// components they affect by it. It must be unique in the document.
	BOMRef string `json:"bom-ref,omitempty"`
	// Name is the name of the component.
	Name string `json:"name"`
	// Version is its version, "" when unknown.
	Version string `json:"version,omitempty"`
	// Hashes are hashes of its content.
	Hashes []Hash `json:"hashes,omitempty"`
	// Licenses are the licences it is under.
	Licenses []License `json:"licenses,omitempty"`
	// PURL is its package URL, "" when it has none.
	PURL string `json:"purl,omitempty"`
	// Components are the components it is made of.
	Components []Component `json:"components,omitempty"`
	// Properties are properties of the component.
	Properties []Property `json:"properties,omitempty"`
}

// Source names where a vulnerability, a rating or an alias comes from.
type Source struct {
	// Name is the name of the source, for example "NVD".
	Name string `json:"name,omitempty"`
	// URL points to the source, or to the entry of the vulnerability there.
	URL string `json:"url,omitempty"`
}

// Rating rates a vulnerability.
type Rating struct {
	// Source is who rated, nil when unknown.
	Source *Source `json:"source,omitempty"`
	// Score is the score, nil for a rating without one. A score of 0 is a score.
	Score *float64 `json:"score,omitempty"`
	// Severity is one of the Severity constants, "" without one.
	Severity string `json:"severity,omitempty"`
	// Method is how the score was computed, for example MethodCVSSv31.
	Method string `json:"method,omitempty"`
	// Vector is the vector of the score, with its "CVSS:x.y/" prefix.
	Vector string `json:"vector,omitempty"`
}

// Reference is another id the vulnerability goes by.
type Reference struct {
	// ID is the other id.
	ID string `json:"id"`
	// Source is where the vulnerability has that id.
	Source Source `json:"source"`
}

// Advisory points to an advisory about a vulnerability.
type Advisory struct {
	URL string `json:"url"`
}

// Affect names a component a vulnerability affects.
type Affect struct {
	// Ref is the BOMRef of the component.
	Ref string `json:"ref"`
}

// Vulnerability is a vulnerability that affects components of the document. The same
// vulnerability may be listed more than once: an entry has one analysis, so components
// that are assessed differently have entries of their own.
type Vulnerability struct {
	// ID is the id of the vulnerability, for example "CVE-2024-0001".
	ID string `json:"id"`
	// Source is where the vulnerability is defined, nil when unknown.
	Source *Source `json:"source,omitempty"`
	// References are other ids of the vulnerability.
	References []Reference `json:"references,omitempty"`
	// Ratings rate it.
	Ratings []Rating `json:"ratings,omitempty"`
	// Description describes it.
	Description string `json:"description,omitempty"`
	// Recommendation says how to remediate it.
	Recommendation string `json:"recommendation,omitempty"`
	// Advisories point to advisories about it.
	Advisories []Advisory `json:"advisories,omitempty"`
	// Analysis is what was concluded about it for the components it affects: the VEX
	// statement. Nil when nothing is said.
	Analysis *Analysis `json:"analysis,omitempty"`
	// Affects are the components it affects.
	Affects []Affect `json:"affects,omitempty"`
	// Properties are properties of the vulnerability for the components it affects.
	Properties []Property `json:"properties,omitempty"`
}

// writtenDocument is the CycloneDX JSON form of a BOM.
type writtenDocument struct {
	Schema          string           `json:"$schema"`
	BOMFormat       string           `json:"bomFormat"`
	SpecVersion     string           `json:"specVersion"`
	SerialNumber    string           `json:"serialNumber,omitempty"`
	Version         int              `json:"version"`
	Metadata        *writtenMetadata `json:"metadata,omitempty"`
	Components      []Component      `json:"components,omitempty"`
	Vulnerabilities []Vulnerability  `json:"vulnerabilities,omitempty"`
}

type writtenMetadata struct {
	Timestamp  time.Time     `json:"timestamp,omitzero"`
	Tools      *writtenTools `json:"tools,omitempty"`
	Component  *Component    `json:"component,omitempty"`
	Properties []Property    `json:"properties,omitempty"`
}

type writtenTools struct {
	Components []Component `json:"components"`
}

// Validate checks what a reader of the document relies on: every component and every
// vulnerability is named, no bom-ref is used twice, and every vulnerability affects
// components of the document.
func (b *BOM) Validate() error {
	refs := map[string]struct{}{}
	var check func(path string, c *Component) error
	check = func(path string, c *Component) error {
		switch {
		case c.Name == "":
			return fmt.Errorf("%s has no name", path)
		case c.Type == "":
			return fmt.Errorf("%s %q has no type", path, c.Name)
		}
		if c.BOMRef != "" {
			if _, ok := refs[c.BOMRef]; ok {
				return fmt.Errorf("%s %q: the bom-ref %q is used more than once", path, c.Name, c.BOMRef)
			}
			refs[c.BOMRef] = struct{}{}
		}
		for i := range c.Components {
			if err := check(fmt.Sprintf("%s.components[%d]", path, i), &c.Components[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if b.Subject != nil {
		if err := check("metadata.component", b.Subject); err != nil {
			return err
		}
	}
	for i := range b.Components {
		if err := check(fmt.Sprintf("components[%d]", i), &b.Components[i]); err != nil {
			return err
		}
	}
	for i := range b.Tools {
		if b.Tools[i].Name == "" || b.Tools[i].Type == "" {
			return fmt.Errorf("metadata.tools.components[%d] has no name or no type", i)
		}
	}
	for i := range b.Vulnerabilities {
		v := &b.Vulnerabilities[i]
		if v.ID == "" {
			return fmt.Errorf("vulnerabilities[%d] has no id", i)
		}
		for _, affected := range v.Affects {
			if _, ok := refs[affected.Ref]; !ok {
				return fmt.Errorf("vulnerabilities[%d] (%s) affects %q, which is no component of the document", i, v.ID, affected.Ref)
			}
		}
	}
	return nil
}

// Write writes the BOM as a CycloneDX JSON document of SpecVersion, indented and with a
// trailing newline. The output is the same for the same BOM: lists are written in the
// order they have. It fails for a BOM that is not valid (Validate).
func (b *BOM) Write(w io.Writer) error {
	if b == nil {
		return errors.New("no cyclonedx document to write")
	}
	if err := b.Validate(); err != nil {
		return fmt.Errorf("invalid cyclonedx document: %w", err)
	}
	doc := writtenDocument{
		Schema:          schemaURL,
		BOMFormat:       bomFormat,
		SpecVersion:     SpecVersion,
		SerialNumber:    b.SerialNumber,
		Version:         max(b.Version, 1),
		Components:      b.Components,
		Vulnerabilities: b.Vulnerabilities,
	}
	if !b.Timestamp.IsZero() || len(b.Tools) > 0 || b.Subject != nil || len(b.Properties) > 0 {
		doc.Metadata = &writtenMetadata{Timestamp: b.Timestamp.UTC(), Component: b.Subject, Properties: b.Properties}
		if len(b.Tools) > 0 {
			doc.Metadata.Tools = &writtenTools{Components: b.Tools}
		}
	}
	if doc.SerialNumber == "" {
		content, err := json.Marshal(doc, runtime.JSONOptions)
		if err != nil {
			return fmt.Errorf("failed to encode the cyclonedx document: %w", err)
		}
		doc.SerialNumber = serialNumberOf(content)
	}
	data, err := json.Marshal(doc, runtime.JSONOptions, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("failed to encode the cyclonedx document: %w", err)
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// serialNumberOf derives a serial number from the content of a document: a UUID of
// version 8, whose bits are the first of the SHA-256 of the content.
func serialNumberOf(content []byte) string {
	sum := sha256.Sum256(content)
	id := sum[:16]
	id[6] = id[6]&0x0f | 0x80
	id[8] = id[8]&0x3f | 0x80
	text := hex.EncodeToString(id)
	return "urn:uuid:" + text[0:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:32]
}

// Header is what a CycloneDX document says about itself.
type Header struct {
	// SpecVersion is the version of the specification the document is written in.
	SpecVersion string
	// SerialNumber identifies the document, "" when it has none.
	SerialNumber string
	// Version is the version of the document under its serial number.
	Version int
	// Timestamp is when the document was made (metadata.timestamp). Zero when it does
	// not say, or says something that is no RFC 3339 instant.
	Timestamp time.Time
}

// ReadHeader returns the header of a CycloneDX JSON document. It reports false for
// anything else: what is no JSON object, or does not say that it is CycloneDX.
func ReadHeader(doc []byte) (Header, bool) {
	// Only what says that the document is CycloneDX has to be what it should be: a
	// document that is wrong elsewhere is still one, and is refused where it is read.
	var read struct {
		BOMFormat    jsontext.Value `json:"bomFormat"`
		SpecVersion  jsontext.Value `json:"specVersion"`
		SerialNumber jsontext.Value `json:"serialNumber"`
		Version      jsontext.Value `json:"version"`
		Metadata     jsontext.Value `json:"metadata"`
	}
	if jsontext.Value(doc).Kind() != jsontext.KindBeginObject {
		return Header{}, false
	}
	var format string
	if err := json.Unmarshal(doc, &read); err != nil || json.Unmarshal(read.BOMFormat, &format) != nil || format != bomFormat {
		return Header{}, false
	}
	var (
		header Header
		about  struct {
			Timestamp string `json:"timestamp"`
		}
	)
	// What is not of the expected kind is left at its zero value.
	_ = json.Unmarshal(read.SpecVersion, &header.SpecVersion)
	_ = json.Unmarshal(read.SerialNumber, &header.SerialNumber)
	_ = json.Unmarshal(read.Version, &header.Version)
	_ = json.Unmarshal(read.Metadata, &about)
	header.Timestamp = instant(about.Timestamp)
	return header, true
}
