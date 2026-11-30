package clitool

import (
	"bytes"
	"fmt"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// CycloneDXResult turns the CycloneDX document a tool wrote for the unit u into the
// result of that unit: the vulnerabilities of the document under the platform and
// digest of the unit. For a unit that is not itself an SBOM, the document without its
// vulnerabilities is the result's SBOM. stdout is not modified but may be referred to
// by the result.
//
// unrated counts the vulnerabilities of the document that are in no result because
// they have neither a score nor a severity; a driver adds it up over its units and
// reports it as [scan.DetailUnratedVulnerabilities].
func CycloneDXResult(u Unit, stdout []byte) (result scan.PlatformResult, unrated int, err error) {
	vulnerabilities, unrated, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(stdout))
	if err != nil {
		return scan.PlatformResult{}, 0, fmt.Errorf("output for %s: %w", describe(u), err)
	}
	result = scan.PlatformResult{Platform: u.Platform, Digest: u.Digest, Vulnerabilities: vulnerabilities}
	if u.Kind != scan.TargetKindSBOM {
		inventory, err := cyclonedx.StripVulnerabilities(stdout)
		if err != nil {
			return scan.PlatformResult{}, 0, fmt.Errorf("output for %s: %w", describe(u), err)
		}
		result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: inventory}
	}
	return result, unrated, nil
}

func describe(u Unit) string {
	if u.Platform == "" {
		return string(u.Kind)
	}
	return string(u.Kind) + " " + u.Platform
}
