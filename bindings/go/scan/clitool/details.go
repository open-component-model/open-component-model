package clitool

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"

	"ocm.software/open-component-model/bindings/go/scan"
)

// DetailComponents is the key of Report.Details under which a driver says how many
// components the inventories of a content scan hold: the sum over the results that
// carry a CycloneDX SBOM, as a decimal number. It is there for every scan that took such
// an inventory, also as "0": a scan that succeeded and looked at nothing can then be
// told from one that looked and found nothing. It is absent for sbom targets, whose
// inventory the caller already has.
const DetailComponents = "components"

// componentsMember is the top-level member of a CycloneDX document that holds the
// components.
const componentsMember = "components"

// Details returns the details of a report with the results a driver collected from its
// units: [DetailComponents] when a result carries an inventory, and
// [scan.DetailUnratedVulnerabilities] for unrated, the sum of what [CycloneDXResult]
// counted, when it is not zero. It returns nil when there is nothing to say.
func Details(results []scan.PlatformResult, unrated int) (map[string]string, error) {
	var details map[string]string
	set := func(key string, count int) {
		if details == nil {
			details = map[string]string{}
		}
		details[key] = strconv.Itoa(count)
	}

	components, inventories := 0, false
	for i := range results {
		sbom := results[i].SBOM
		if sbom == nil || sbom.Format != scan.SBOMFormatCycloneDX {
			continue
		}
		count, err := Components(sbom.Document)
		if err != nil {
			return nil, fmt.Errorf("inventory of result %d: %w", i, err)
		}
		components += count
		inventories = true
	}
	if inventories {
		set(DetailComponents, components)
	}
	if unrated > 0 {
		set(scan.DetailUnratedVulnerabilities, unrated)
	}
	return details, nil
}

// Components returns the number of components of the CycloneDX JSON document doc: the
// entries of its components list, without what is nested in them and without the
// component the document is about. A document without the list has none. doc is read
// once and not decoded.
func Components(doc []byte) (int, error) {
	// A bytes.Buffer makes the decoder read doc in place.
	dec := jsontext.NewDecoder(bytes.NewBuffer(doc))
	if dec.PeekKind() != jsontext.KindBeginObject {
		return 0, errors.New("failed to read cyclonedx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	for dec.PeekKind() != jsontext.KindEndObject {
		name, err := dec.ReadToken()
		if err != nil {
			return 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		if name.String() != componentsMember || dec.PeekKind() != jsontext.KindBeginArray {
			if err := dec.SkipValue(); err != nil {
				return 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
			}
			continue
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		count := 0
		for dec.PeekKind() != jsontext.KindEndArray {
			if err := dec.SkipValue(); err != nil {
				return 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
			}
			count++
		}
		return count, nil
	}
	return 0, nil
}
