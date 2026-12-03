package scan

import (
	"encoding/json/jsontext"
	"time"
)

// FindingType names a kind of finding, for example "finding/vulnerability". A scanner
// declares the types it reports in its Capabilities.
type FindingType string

// FindingTypeVulnerability is the type of a VulnerabilityFinding.
const FindingTypeVulnerability FindingType = "finding/vulnerability"

// FindingTypeLicense is the type of a finding that says a package is under a licence.
// Its data is {"package_name", "package_version", "license": {"name"}}.
const FindingTypeLicense FindingType = "finding/license"

// FindingTypeMalware is the type of a finding that says a file is malware. Its data is
// {"finding": {"filename", "content_digest", "malware", "context"}, "octets_count",
// "severity"}.
const FindingTypeMalware FindingType = "finding/malware"

// VulnerabilityFinding is one vulnerability of one package, as a scanner reported it.
//
// The JSON form of a VulnerabilityFinding is the data object of a finding of type
// FindingTypeVulnerability in the scanner contract; Assessment is carried beside it and
// is therefore not part of that form.
type VulnerabilityFinding struct {
	// PackageName is the name of the affected package.
	PackageName string `json:"package_name"`
	// PackageVersion is the version of the affected package.
	PackageVersion string `json:"package_version"`
	// PURL is the package URL of the affected package, "" when the scanner gives none.
	PURL string `json:"purl,omitempty"`
	// CVE is the id of the vulnerability. Despite its name it is whatever id the scanner
	// reports, for example "GHSA-…" or "GO-…".
	CVE string `json:"cve"`
	// Aliases are other ids of the same vulnerability.
	Aliases []string `json:"aliases,omitempty"`
	// CVSSScore is the CVSS base score. It is nil when the scanner reports no score; such a
	// finding carries a Severity instead. A score of 0 is a score.
	CVSSScore *float64 `json:"cvss_score,omitzero"`
	// CVSSVector is the CVSS v3 vector without its "CVSS:x.y/" prefix, "" when there is none.
	CVSSVector string `json:"cvss_vector,omitempty"`
	// Severity is the scanner's severity literal in upper case, for example "HIGH", "" when
	// it gives none. It is what a finding without CVSSScore is categorised by.
	Severity string `json:"severity,omitempty"`
	// RatingSource names where the score, or without one the severity, comes from.
	RatingSource string `json:"rating_source,omitempty"`
	// Summary describes the vulnerability.
	Summary string `json:"summary,omitempty"`
	// Recommendation says how to remediate it.
	Recommendation string `json:"recommendation,omitempty"`
	// URLs point to advisories.
	URLs []string `json:"urls,omitempty"`
	// Assessment is the triage state the scanner's source holds for the finding, nil for
	// scanners without triage.
	Assessment *SourceAssessment `json:"-"`
}

// Key identifies the finding within the findings a scanner reports for one artifact and
// platform: "package_name|package_version|cve".
func (f VulnerabilityFinding) Key() string {
	return f.PackageName + "|" + f.PackageVersion + "|" + f.CVE
}

// Finding is a finding of any type other than FindingTypeVulnerability.
type Finding struct {
	// Type is the finding type.
	Type FindingType
	// Data is the finding as a JSON object in the per-type shape.
	Data jsontext.Value
	// Assessment is the triage state the scanner's source holds for the finding, nil for
	// scanners without triage.
	Assessment *SourceAssessment
}

// SourceAssessment is what the source of a finding itself says about it, for example a
// Black Duck remediation. It is recorded beside the finding and interpreted by triage.
type SourceAssessment struct {
	// Status is the source's own status literal.
	Status string
	// Comment is the source's comment on the status.
	Comment string
	// Automated reports that the status was set by the source's automation, not by a person.
	Automated bool
	// UpdatedAt is when the source says the status was set. Zero when it gives none.
	UpdatedAt time.Time
	// Raw is the source's payload as a JSON object, kept so it can be normalised again.
	Raw jsontext.Value
}
