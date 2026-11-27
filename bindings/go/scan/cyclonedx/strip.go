package cyclonedx

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
)

// vulnerabilitiesMember is the top-level member of a CycloneDX document that holds the
// vulnerabilities.
const vulnerabilitiesMember = "vulnerabilities"

// StripVulnerabilities returns the CycloneDX JSON document doc without its vulnerabilities:
// the component inventory that is stored as SBOM and matched again later.
//
// Everything else is returned byte for byte. A document without vulnerabilities is
// returned as it is, without copying it. doc is validated to be one JSON object.
func StripVulnerabilities(doc []byte) ([]byte, error) {
	// A bytes.Buffer makes the decoder read doc in place.
	dec := jsontext.NewDecoder(bytes.NewBuffer(doc))
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		return nil, errors.New("failed to read cyclonedx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}

	// [from, to) is cut out: the member with the separator that precedes it or, for the
	// first member, the one that follows it.
	from, to := int64(-1), int64(-1)
	for first := true; dec.PeekKind() != '}'; first = false {
		// The offset is behind the previous value, in front of the separator.
		start := dec.InputOffset()
		name, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		found := name.String() == vulnerabilitiesMember
		if err := dec.SkipValue(); err != nil {
			return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		if !found {
			continue
		}
		from, to = start, dec.InputOffset()
		if first && dec.PeekKind() != '}' {
			// Peeking moved past the separator in front of the next member name.
			if comma := bytes.IndexByte(doc[to:], ','); comma >= 0 {
				to += int64(comma) + 1
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, errors.New("failed to read cyclonedx document: unexpected data after the document")
	}

	if from < 0 {
		return doc, nil
	}
	stripped := make([]byte, 0, int64(len(doc))-(to-from))
	stripped = append(stripped, doc[:from]...)
	return append(stripped, doc[to:]...), nil
}
