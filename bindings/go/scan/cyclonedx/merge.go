package cyclonedx

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// separators are the bytes between a JSON value and what precedes it in an array or an
// object.
const separators = ",: \t\r\n"

// canonical is the option under which a JSON value is written in one form however it was
// written before: without whitespace, its strings in their shortest form and the members
// of its objects sorted by name. Numbers stay as they are, so that none loses precision.
var canonical = jsontext.ReorderRawObjects(true)

// identity is what is read of a CycloneDX component to tell whether two are the same.
type identity struct {
	BOMRef  string `json:"bom-ref"`
	PURL    string `json:"purl"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// key returns what makes a component the same as another: its bom-ref, without one its
// purl, without both its name and version.
func (id *identity) key() string {
	switch {
	case id.BOMRef != "":
		return id.BOMRef
	case id.PURL != "":
		return id.PURL
	default:
		return id.Name + "@" + id.Version
	}
}

// dependency is an entry of the dependencies of a CycloneDX document. Its members are in
// the order of their names, the order they are written in.
type dependency struct {
	DependsOn []string `json:"dependsOn"`
	Provides  []string `json:"provides,omitempty"`
	Ref       string   `json:"ref"`
}

// subject is the component a merged document is about.
type subject struct {
	BOMRef string `json:"bom-ref"`
	Name   string `json:"name"`
	Type   string `json:"type"`
}

// document is the CycloneDX document Merge writes. Its members are in the order of their
// names, the order they are written in.
type document struct {
	BOMFormat    string           `json:"bomFormat"`
	Components   []jsontext.Value `json:"components"`
	Dependencies []*dependency    `json:"dependencies"`
	Metadata     struct {
		Component subject `json:"component"`
	} `json:"metadata"`
	SerialNumber string `json:"serialNumber"`
	SpecVersion  string `json:"specVersion,omitzero"`
	Version      int    `json:"version"`
}

// Merge returns one CycloneDX JSON document describing what all of docs describe: every
// component of every document, each of them once. It is made for the SBOMs of the
// platforms of a multi-arch image, which are kept and uploaded as the one SBOM of the
// image. name names what the merged document is about.
//
// The document depends on name and on what docs say only: not on their order, not on how
// often one of them is given, not on their whitespace or the order of the members of
// their objects. It is written without whitespace and with the members of all objects
// sorted by name, and it has these members and no others:
//
//   - bomFormat is "CycloneDX".
//   - specVersion is the highest specVersion of docs, compared number by number: "1.10"
//     is higher than "1.7". A specVersion that is no dotted number counts as lowest, and
//     without any that is one the member is left out.
//   - serialNumber is "urn:uuid:" and a UUID of version 8 that is made of the first 16
//     bytes of the SHA-256 of name.
//   - version is 1.
//   - metadata holds only its component: an application called name, with the serial
//     number as its bom-ref. There is no timestamp.
//   - components are the components of all docs and the metadata.component of each: the
//     scanned image, which is kept as one more component. Two components are the same
//     when they have the same key: the bom-ref, without one the purl, without both the
//     name, "@" and the version. Of different components with one key the one is kept
//     whose JSON, written as described above, sorts first by its bytes. The components
//     are sorted by key and keep all their members, the components nested in them too.
//   - dependencies has one entry per ref, sorted by ref. Its dependsOn lists what the
//     entries of that ref in docs depend on, sorted and each once, and is empty when
//     they depend on nothing. provides is merged in the same way and left out when it
//     is empty. Other members of an entry and entries without ref are dropped.
//
// Everything else of docs is dropped: the vulnerabilities, which are the result of one
// scan and no part of the inventory, the rest of the metadata, and members such as
// $schema, services and compositions.
//
// Merging a merged document again under its name returns it as it is: its
// metadata.component is recognised by its bom-ref and not repeated as a component.
//
// docs are not changed and at least one is needed. The error names the index of the
// document it is about, and it matches [ErrNotCycloneDX] for a JSON object that is no
// CycloneDX document.
func Merge(name string, docs ...[]byte) ([]byte, error) {
	if len(docs) == 0 {
		return nil, errors.New("failed to merge cyclonedx documents: there is none")
	}

	serial := serialNumber(name)
	m := merger{
		root:         serial,
		components:   map[string]jsontext.Value{},
		dependencies: map[string]*dependency{},
	}
	for i, doc := range docs {
		if err := m.read(doc); err != nil {
			return nil, fmt.Errorf("document %d: %w", i, err)
		}
	}

	out := document{
		BOMFormat:    bomFormat,
		SerialNumber: serial,
		SpecVersion:  m.specVersion(),
		Version:      1,
	}
	out.Metadata.Component = subject{BOMRef: serial, Name: name, Type: "application"}

	// size is at least what the document takes: the components shrink when written, and
	// the rest is counted generously.
	size := 512 + 2*len(name)

	out.Components = make([]jsontext.Value, 0, len(m.components))
	for _, key := range slices.Sorted(maps.Keys(m.components)) {
		c := m.components[key]
		out.Components = append(out.Components, c)
		size += len(c) + 1
	}

	out.Dependencies = make([]*dependency, 0, len(m.dependencies))
	for _, ref := range slices.Sorted(maps.Keys(m.dependencies)) {
		d := m.dependencies[ref]
		if d.DependsOn = unique(d.DependsOn); d.DependsOn == nil {
			// An entry that depends on nothing says so with an empty list, not with null.
			d.DependsOn = []string{}
		}
		d.Provides = unique(d.Provides)
		out.Dependencies = append(out.Dependencies, d)
		size += 64 + 2*len(d.Ref)
		for _, list := range [...][]string{d.DependsOn, d.Provides} {
			for _, entry := range list {
				size += 4 + 2*len(entry)
			}
		}
	}

	// The encoder writes into the buffer and grows it as soon as less than a quarter of
	// what is written is free. Growing copies the document, so there is room for it all.
	var buf bytes.Buffer
	buf.Grow(size + size/4)
	if err := json.MarshalWrite(&buf, &out, runtime.JSONOptions, canonical); err != nil {
		return nil, fmt.Errorf("failed to write cyclonedx document: %w", err)
	}
	return buf.Bytes(), nil
}

// serialNumber returns the serial number of the document merged under name: a UUID whose
// bytes are the first 16 of the SHA-256 of name, marked as a UUID of version 8, the
// version for values that are neither random nor a time.
func serialNumber(name string) string {
	sum := sha256.Sum256([]byte(name))
	sum[6] = sum[6]&0x0f | 0x80 // version 8
	sum[8] = sum[8]&0x3f | 0x80 // variant of RFC 4122
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// unique sorts list and returns it with every entry once.
func unique(list []string) []string {
	slices.Sort(list)
	return slices.Compact(list)
}

// numbers returns the numbers of a dotted version such as "1.6", nil when version is
// none.
func numbers(version string) []uint64 {
	var parts []uint64
	for part := range strings.SplitSeq(version, ".") {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return nil
		}
		parts = append(parts, n)
	}
	return parts
}

// merger collects what Merge writes out of the documents it reads.
type merger struct {
	// root is the bom-ref of the component the merged document is about.
	root string
	// components are the components by their key. They are parts of the documents read,
	// not copies of them.
	components map[string]jsontext.Value
	// dependencies are the dependency entries by their ref. Their lists hold everything
	// read, also what is read twice.
	dependencies map[string]*dependency
	// spec are the numbers of the highest specVersion read, nil while none was read.
	spec []uint64
	// offered and kept are the buffers two components of one key are compared in.
	offered, kept jsontext.Value
}

// specVersion returns the highest specVersion read, "" when none was read.
func (m *merger) specVersion() string {
	var version []byte
	for i, n := range m.spec {
		if i > 0 {
			version = append(version, '.')
		}
		version = strconv.AppendUint(version, n, 10)
	}
	return string(version)
}

// read adds what the CycloneDX document doc holds.
func (m *merger) read(doc []byte) error {
	// A bytes.Buffer makes the decoder read doc in place.
	dec := jsontext.NewDecoder(bytes.NewBuffer(doc))
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		return errors.New("failed to read cyclonedx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("failed to read cyclonedx document: %w", err)
	}

	var format string
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		// The token is gone with the next read.
		member := name.String()
		switch member {
		case "bomFormat":
			format, err = readString(dec)
		case "specVersion":
			var version string
			if version, err = readString(dec); err == nil {
				if spec := numbers(version); slices.Compare(spec, m.spec) > 0 {
					m.spec = spec
				}
			}
		case "components":
			err = readArray(dec, func() error {
				return m.component(dec, doc, false)
			})
		case "metadata":
			err = m.metadata(dec, doc)
		case "dependencies":
			err = readArray(dec, func() error {
				return m.dependency(dec)
			})
		default:
			err = dec.SkipValue()
		}
		if err != nil {
			return fmt.Errorf("failed to read cyclonedx %s: %w", member, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return errors.New("failed to read cyclonedx document: unexpected data after the document")
	}
	if format != bomFormat {
		return fmt.Errorf("%w: bomFormat is %q", ErrNotCycloneDX, format)
	}
	return nil
}

// readString reads the JSON value dec is positioned at and returns it when it is a
// string, "" when it is anything else.
func readString(dec *jsontext.Decoder) (string, error) {
	if dec.PeekKind() != '"' {
		return "", dec.SkipValue()
	}
	token, err := dec.ReadToken()
	if err != nil {
		return "", err
	}
	return token.String(), nil
}

// metadata reads the metadata dec is positioned at, of which the component is kept as a
// component. A JSON null is no metadata.
func (m *merger) metadata(dec *jsontext.Decoder, doc []byte) error {
	switch kind := dec.PeekKind(); kind {
	case 'n':
		return dec.SkipValue()
	case '{':
	default:
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return fmt.Errorf("expected an object, got %s", kind)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if name.String() != "component" || dec.PeekKind() == 'n' {
			err = dec.SkipValue()
		} else {
			err = m.component(dec, doc, true)
		}
		if err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}

// component reads the component dec is positioned at in doc and keeps it, unless a
// component of the same key that sorts before it is kept already. described tells that it
// is the metadata.component of doc, which is left out when it is the one of a document
// merged before.
func (m *merger) component(dec *jsontext.Decoder, doc []byte, described bool) error {
	if kind := dec.PeekKind(); kind != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return fmt.Errorf("expected an object, got %s", kind)
	}

	// The offset is behind what was read last: the separators that lead to the component
	// are still to come.
	start := dec.InputOffset()
	var id identity
	if err := json.UnmarshalDecode(dec, &id); err != nil {
		return err
	}
	if described && id.BOMRef == m.root {
		return nil
	}
	offered := jsontext.Value(bytes.TrimLeft(doc[start:dec.InputOffset()], separators))

	key := id.key()
	kept, ok := m.components[key]
	if !ok {
		m.components[key] = offered
		return nil
	}
	if bytes.Equal(offered, kept) {
		return nil
	}

	// Formatting writes into the value it formats, which must not be a part of doc.
	m.offered = append(m.offered[:0], offered...)
	if err := m.offered.Format(canonical); err != nil {
		return err
	}
	m.kept = append(m.kept[:0], kept...)
	if err := m.kept.Format(canonical); err != nil {
		return err
	}
	if bytes.Compare(m.offered, m.kept) < 0 {
		m.components[key] = offered
	}
	return nil
}

// dependency reads the dependency entry dec is positioned at and adds what it lists to
// the entry of its ref.
func (m *merger) dependency(dec *jsontext.Decoder) error {
	var d dependency
	if err := json.UnmarshalDecode(dec, &d); err != nil {
		return err
	}
	if d.Ref == "" {
		return nil
	}
	if held, ok := m.dependencies[d.Ref]; ok {
		held.DependsOn = append(held.DependsOn, d.DependsOn...)
		held.Provides = append(held.Provides, d.Provides...)
		return nil
	}
	m.dependencies[d.Ref] = &d
	return nil
}
