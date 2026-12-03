package exchange

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// ociResourceTypes are the types of the resources that are container images.
var ociResourceTypes = []string{"ociImage", "ociArtifact"}

// cdxSeverities are the severities CycloneDX has for a rating.
var cdxSeverities = []string{
	cyclonedx.SeverityCritical, cyclonedx.SeverityHigh, cyclonedx.SeverityMedium, cyclonedx.SeverityLow,
	cyclonedx.SeverityInfo, cyclonedx.SeverityNone, cyclonedx.SeverityUnknown,
}

// CycloneDX returns one CycloneDX BOM for the given results: the component version they
// are of, its resources, the packages findings were reported for, and the
// vulnerabilities with the analysis triage made of each.
//
//   - The document is about a component version (metadata.component, of type
//     application): the one the options name, else the one of the first result.
//   - Every result is a component: of type container for an OCI image, file for anything
//     else, named by the name and version of the resource, with the package URL of its
//     artifact (vex.ProductID), the digest as hash, and properties for the usage and for
//     how its scan went. Its bom-ref is "<component>:<version>/<resource>:<version>",
//     followed by the extra identity in brackets and "@<digest>" where there are any.
//     A resource that was skipped, or failed to scan, is such a component without
//     packages; PropertyScanStatus and PropertyScanReason say so.
//   - The packages of a resource are nested in its component, of type library. Their
//     bom-ref is the one of the resource, "#", and the package URL of the package or,
//     without one, "<name>@<version>": the same package in two resources is two
//     components, because what is concluded about it may differ.
//   - Every vulnerability finding is an entry of vulnerabilities that affects its
//     package: id, source (NVD for a CVE, GITHUB for a GHSA id), references for the
//     aliases, one rating (score, the CVSS v3 vector as CVSS v3.1, the severity where it
//     is one of CycloneDX), description, recommendation and advisories. Findings of one
//     resource that differ in nothing but the package share an entry.
//   - The analysis is the state of the finding (see the package documentation), with
//     the comment of the rescoring as detail, the response "update" for an exploitable
//     vulnerability that has a recommendation, and the time of the rescoring as
//     firstIssued and lastUpdated.
//   - Every licence finding is a licence of its package, by name, with the properties
//     of the finding as properties of the licence. What triage decided about it beyond
//     the severities and the due date (the rescoring, its comment) has no place there.
//   - Findings of any other type have no place in a BOM: omitted counts them.
//
// The scanners are the tools of the document, with the state of their databases. The
// order of everything is fixed, so that the same results give the same document.
//
// What cyclonedx.ParseVulnerabilitiesWithAnalysis reads from the written document are
// the vulnerability findings and their analyses again.
func CycloneDX(results []Result, o Options) (bom *cyclonedx.BOM, omitted int, err error) {
	component, version := o.ComponentName, o.ComponentVersion
	if component == "" {
		if len(results) == 0 {
			return nil, 0, errors.New("a CycloneDX document needs a component version to be about: there are no results and the options name none")
		}
		component, version = results[0].Resource.ComponentName, results[0].Resource.ComponentVersion
	}
	bom = &cyclonedx.BOM{
		Timestamp: o.Timestamp,
		Subject: &cyclonedx.Component{
			Type:    cyclonedx.ComponentTypeApplication,
			BOMRef:  strings.TrimSuffix(component+":"+version, ":"),
			Name:    component,
			Version: version,
		},
	}
	if o.TriagePolicy != "" {
		bom.Properties = []cyclonedx.Property{{Name: PropertyTriagePolicy, Value: o.TriagePolicy}}
	}

	var scanners []Scanner
	for ri := range results {
		result := &results[ri]
		for _, scanner := range result.Scanners {
			// The same instant, wherever it was read: a tool is listed once.
			scanner.DBUpdatedAt = scanner.DBUpdatedAt.UTC().Round(0)
			if !slices.Contains(scanners, scanner) {
				scanners = append(scanners, scanner)
			}
		}
		resource, vulnerabilities, left, err := cdxResource(result)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", usageName(result.Resource), err)
		}
		omitted += left
		bom.Components = append(bom.Components, resource)
		bom.Vulnerabilities = append(bom.Vulnerabilities, vulnerabilities...)
	}
	slices.SortFunc(scanners, func(a, b Scanner) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version), a.DBUpdatedAt.Compare(b.DBUpdatedAt))
	})
	for _, scanner := range scanners {
		tool := cyclonedx.Component{Type: cyclonedx.ComponentTypeApplication, Name: scanner.Name, Version: scanner.Version}
		if !scanner.DBUpdatedAt.IsZero() {
			tool.Properties = []cyclonedx.Property{{Name: PropertyDBUpdatedAt, Value: scanner.DBUpdatedAt.UTC().Format(time.RFC3339)}}
		}
		bom.Tools = append(bom.Tools, tool)
	}
	if err := bom.Validate(); err != nil {
		return nil, 0, err
	}
	return bom, omitted, nil
}

// cdxResource returns the component of a result with the packages of its findings, and
// the vulnerabilities that affect them.
func cdxResource(r *Result) (resource cyclonedx.Component, vulnerabilities []cyclonedx.Vulnerability, omitted int, err error) {
	ref := usageRef(r.Resource)
	resource = cyclonedx.Component{
		Type:    cyclonedx.ComponentTypeFile,
		BOMRef:  ref,
		Name:    r.Resource.Name,
		Version: r.Resource.Version,
		PURL:    vex.ProductID(r.Resource),
	}
	if slices.Contains(ociResourceTypes, r.Resource.Type) {
		resource.Type = cyclonedx.ComponentTypeContainer
	}
	if algorithm, content, ok := strings.Cut(r.Resource.Digest, ":"); ok {
		switch algorithm {
		case "sha256":
			resource.Hashes = []cyclonedx.Hash{{Algorithm: "SHA-256", Content: content}}
		case "sha512":
			resource.Hashes = []cyclonedx.Hash{{Algorithm: "SHA-512", Content: content}}
		}
	}
	properties := resourceProperties(r)
	if len(r.Platforms) > 0 {
		properties = append(properties, property{PropertyScannedPlatforms, r.Platforms})
	}
	properties = append(properties, property{PropertyScanStatus, cmp.Or(r.Status, StatusSucceeded)})
	if r.Reason != "" {
		properties = append(properties, property{PropertyScanReason, r.Reason})
	}
	resource.Properties = cdxProperties(properties)

	packages := cdxPackages{ref: ref, index: map[string]int{}}
	// Vulnerabilities first: they know the package URL of a package, licences only its
	// name.
	for i := range r.Findings {
		finding := &r.Findings[i]
		if finding.Observation.Type != scan.FindingTypeVulnerability {
			continue
		}
		data := finding.Observation.Data
		name, id := stringMember(data, "package_name"), stringMember(data, "cve")
		if name == "" || id == "" {
			return resource, nil, 0, fmt.Errorf("vulnerability %q: its data names no package or no id", finding.Observation.Key)
		}
		affected := packages.refOf(name, stringMember(data, "package_version"), stringMember(data, "purl"))
		vulnerability := cdxVulnerability(r, finding)
		vulnerability.Affects = []cyclonedx.Affect{{Ref: affected}}
		vulnerabilities = append(vulnerabilities, vulnerability)
	}
	for i := range r.Findings {
		finding := &r.Findings[i]
		switch finding.Observation.Type {
		case scan.FindingTypeVulnerability:
		case scan.FindingTypeLicense:
			data := finding.Observation.Data
			license, _ := data["license"].(map[string]any)
			name, licenseName := stringMember(data, "package_name"), stringMember(license, "name")
			if name == "" || licenseName == "" {
				return resource, nil, 0, fmt.Errorf("licence %q: its data names no package or no licence", finding.Observation.Key)
			}
			packages.license(name, stringMember(data, "package_version"), cyclonedx.License{
				Name:       licenseName,
				Properties: cdxProperties(findingProperties(r, finding)),
			})
		default:
			omitted++
		}
	}
	resource.Components = packages.sorted()

	merged, err := mergeVulnerabilities(vulnerabilities)
	if err != nil {
		return resource, nil, 0, err
	}
	return resource, merged, omitted, nil
}

// cdxPackages are the packages of one resource, as components.
type cdxPackages struct {
	// ref is the bom-ref of the resource.
	ref        string
	components []cyclonedx.Component
	// index has the position of a component by its bom-ref.
	index map[string]int
}

// refOf returns the bom-ref of a package, adding its component when it is new. Two
// packages that share a package URL and differ in name or version are two components.
func (p *cdxPackages) refOf(name, version, purl string) string {
	plain := strings.TrimSuffix(name+"@"+version, "@")
	ref := p.ref + "#" + cmp.Or(purl, plain)
	if at, ok := p.index[ref]; ok {
		if existing := &p.components[at]; existing.Name == name && existing.Version == version {
			return ref
		}
		ref += "#" + plain
		if _, ok := p.index[ref]; ok {
			return ref
		}
	}
	p.index[ref] = len(p.components)
	p.components = append(p.components, cyclonedx.Component{
		Type: cyclonedx.ComponentTypeLibrary, BOMRef: ref, Name: name, Version: version, PURL: purl,
	})
	return ref
}

// license adds a licence to every component of the package of that name and version,
// adding a component for a package no vulnerability named.
func (p *cdxPackages) license(name, version string, license cyclonedx.License) {
	found := false
	for i := range p.components {
		component := &p.components[i]
		if component.Name != name || component.Version != version {
			continue
		}
		found = true
		if !slices.ContainsFunc(component.Licenses, func(l cyclonedx.License) bool { return l.Name == license.Name }) {
			component.Licenses = append(component.Licenses, license)
		}
	}
	if !found {
		at := p.index[p.refOf(name, version, "")]
		p.components[at].Licenses = append(p.components[at].Licenses, license)
	}
}

// sorted returns the components ordered by bom-ref, their licences by name.
func (p *cdxPackages) sorted() []cyclonedx.Component {
	for i := range p.components {
		slices.SortFunc(p.components[i].Licenses, func(a, b cyclonedx.License) int { return cmp.Compare(a.Name, b.Name) })
	}
	slices.SortFunc(p.components, func(a, b cyclonedx.Component) int { return cmp.Compare(a.BOMRef, b.BOMRef) })
	return p.components
}

// cdxVulnerability returns the entry of a vulnerability finding, without what it affects.
func cdxVulnerability(r *Result, f *Finding) cyclonedx.Vulnerability {
	data := f.Observation.Data
	id := stringMember(data, "cve")
	vulnerability := cyclonedx.Vulnerability{
		ID:             id,
		Description:    stringMember(data, "summary"),
		Recommendation: stringMember(data, "recommendation"),
		Properties:     cdxProperties(findingProperties(r, f)),
	}
	for _, alias := range stringsMember(data, "aliases") {
		reference := cyclonedx.Reference{ID: alias}
		if source := sourceOf(alias); source != nil {
			reference.Source = *source
		}
		vulnerability.References = append(vulnerability.References, reference)
	}
	for _, advisory := range stringsMember(data, "urls") {
		vulnerability.Advisories = append(vulnerability.Advisories, cyclonedx.Advisory{URL: advisory})
	}

	rating := cyclonedx.Rating{}
	if source := stringMember(data, "rating_source"); source != "" {
		rating.Source = &cyclonedx.Source{Name: source}
		// A reader takes the source of the vulnerability for the source of a rating
		// that names none: it is written only where the rating names its own.
		vulnerability.Source = sourceOf(id)
	}
	if score, ok := numberMember(data, "cvss_score"); ok {
		rating.Score = &score
		// The data keeps the literal of the scanner only for a finding without score;
		// with one, the categorisation says the same in the words of the policy.
		if severity := strings.ToLower(f.Assessment.Severity); slices.Contains(cdxSeverities, severity) {
			rating.Severity = severity
		}
	} else {
		rating.Severity = strings.ToLower(stringMember(data, "severity"))
		if !slices.Contains(cdxSeverities, rating.Severity) {
			rating.Severity = cyclonedx.SeverityUnknown
		}
	}
	if cvss, ok := triage.CVSSv3FromData(data); ok {
		// The version of the vector is not kept with a finding; the metrics of 3.0 and
		// 3.1 are written the same.
		rating.Method = cyclonedx.MethodCVSSv31
		rating.Vector = "CVSS:3.1/" + cvss.String()
	}
	vulnerability.Ratings = []cyclonedx.Rating{rating}

	decided := stateOf(f)
	analysis := &cyclonedx.Analysis{Detail: decided.detail}
	if !decided.at.IsZero() {
		analysis.FirstIssued, analysis.LastUpdated = decided.at.UTC(), decided.at.UTC()
	}
	analysis.State, analysis.Justification = vex.CycloneDXAnalysis(decided.status, decided.justification)
	if analysis.State == cyclonedx.AnalysisExploitable && vulnerability.Recommendation != "" {
		analysis.Response = []string{cyclonedx.ResponseUpdate}
	}
	vulnerability.Analysis = analysis
	return vulnerability
}

// sourceOf returns the source an id of a vulnerability comes from, nil when the id does
// not tell.
func sourceOf(id string) *cyclonedx.Source {
	switch {
	case strings.HasPrefix(id, "CVE-"):
		return &cyclonedx.Source{Name: "NVD", URL: "https://nvd.nist.gov/vuln/detail/" + id}
	case strings.HasPrefix(id, "GHSA-"):
		return &cyclonedx.Source{Name: "GITHUB", URL: "https://github.com/advisories/" + id}
	default:
		return nil
	}
}

// cdxProperties returns properties as CycloneDX has them.
func cdxProperties(properties []property) []cyclonedx.Property {
	converted := make([]cyclonedx.Property, len(properties))
	for i, p := range properties {
		converted[i] = cyclonedx.Property{Name: p.name, Value: p.text()}
	}
	return converted
}

// mergeVulnerabilities returns the entries of one resource with those merged that differ
// in nothing but what they affect, ordered by id and by what they affect.
func mergeVulnerabilities(entries []cyclonedx.Vulnerability) ([]cyclonedx.Vulnerability, error) {
	merged := make([]cyclonedx.Vulnerability, 0, len(entries))
	index := make(map[string]int, len(entries))
	for i := range entries {
		entry := entries[i]
		affects := entry.Affects
		entry.Affects = nil
		content, err := json.Marshal(entry, runtime.JSONOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to encode vulnerability %s: %w", entry.ID, err)
		}
		if at, ok := index[string(content)]; ok {
			merged[at].Affects = append(merged[at].Affects, affects...)
			continue
		}
		index[string(content)] = len(merged)
		entry.Affects = affects
		merged = append(merged, entry)
	}
	for i := range merged {
		slices.SortFunc(merged[i].Affects, func(a, b cyclonedx.Affect) int { return cmp.Compare(a.Ref, b.Ref) })
	}
	slices.SortStableFunc(merged, func(a, b cyclonedx.Vulnerability) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Affects[0].Ref, b.Affects[0].Ref))
	})
	return merged, nil
}
