package exchange

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// Status of the scan of a resource.
const (
	// StatusSucceeded: the resource was scanned and its findings were assessed. It is
	// the status of a result that names none.
	StatusSucceeded = "succeeded"
	// StatusSkipped: the resource is not something the scanner scans.
	StatusSkipped = "skipped"
	// StatusFailed: the resource should have been scanned and was not.
	StatusFailed = "failed"
)

// DefaultAuthor is the author of the documents when the options name none.
const DefaultAuthor = "Open Delivery Gear"

// Tooling is what the documents name as the software that generated them.
const Tooling = "ocm.software/open-component-model/bindings/go/triage/exchange"

// PropertyPrefix starts the name of every property the documents carry for values that
// have no member in their format.
const PropertyPrefix = "ocm.software:odg:"

// PropertyTriagePolicy is the name of the property that holds the hash of the triage
// policy the findings were assessed with. It is a property of the document (CycloneDX)
// or of the run (SARIF).
const PropertyTriagePolicy = PropertyPrefix + "triage-policy"

// Names of the properties of a resource: of its component in CycloneDX, of every result
// about it in SARIF. In CycloneDX every value is a string; in SARIF numbers, booleans
// and lists are what they are.
const (
	// PropertyComponentName is the name of the component the resource is part of.
	PropertyComponentName = PropertyPrefix + "component-name"
	// PropertyComponentVersion is the version of that component.
	PropertyComponentVersion = PropertyPrefix + "component-version"
	// PropertyResourceName is the name of the resource.
	PropertyResourceName = PropertyPrefix + "resource-name"
	// PropertyResourceVersion is the version of the resource.
	PropertyResourceVersion = PropertyPrefix + "resource-version"
	// PropertyResourceType is the type of the resource.
	PropertyResourceType = PropertyPrefix + "resource-type"
	// PropertyResourceExtraIdentity is the extra identity as "k1:v1_k2:v2"
	// (scan.NormaliseExtraIdentity); absent without one.
	PropertyResourceExtraIdentity = PropertyPrefix + "resource-extra-identity"
	// PropertyArtefactKind is the kind of artefact; absent for a resource.
	PropertyArtefactKind = PropertyPrefix + "artefact-kind"
	// PropertyDigest is the digest of the artifact, "<algorithm>:<hex>".
	PropertyDigest = PropertyPrefix + "digest"
	// PropertyArtifact is the package URL the artifact is named by (vex.ProductID).
	// SARIF only: CycloneDX has a member for it.
	PropertyArtifact = PropertyPrefix + "artifact"
	// PropertyScannedPlatforms are the platforms of the resource that were scanned,
	// joined by "," in CycloneDX. CycloneDX only.
	PropertyScannedPlatforms = PropertyPrefix + "scanned-platforms"
	// PropertyScanStatus is the status of the scan of the resource. CycloneDX only:
	// SARIF has notifications for what was not scanned.
	PropertyScanStatus = PropertyPrefix + "scan-status"
	// PropertyScanReason is why the resource was skipped or failed. CycloneDX only.
	PropertyScanReason = PropertyPrefix + "scan-reason"
)

// Names of the properties of a finding: of its vulnerability entry, or of its licence,
// in CycloneDX; of its result in SARIF.
const (
	// PropertyFindingType is the type of the finding.
	PropertyFindingType = PropertyPrefix + "finding-type"
	// PropertyDatasource is the name of the scanner that reported the finding.
	PropertyDatasource = PropertyPrefix + "datasource"
	// PropertyDBUpdatedAt is the state of the database of that scanner. In CycloneDX
	// it is a property of the tool.
	PropertyDBUpdatedAt = PropertyPrefix + "db-updated-at"
	// PropertySeverity is the id of the categorisation the finding has as its scanner
	// reports it.
	PropertySeverity = PropertyPrefix + "severity"
	// PropertyEffectiveSeverity is the id of the categorisation that counts.
	PropertyEffectiveSeverity = PropertyPrefix + "effective-severity"
	// PropertyEffectiveSeverityValue is the value of that categorisation.
	PropertyEffectiveSeverityValue = PropertyPrefix + "effective-severity-value"
	// PropertyDueDate is when the finding has to be dealt with (YYYY-MM-DD); absent
	// without deadline.
	PropertyDueDate = PropertyPrefix + "due-date"
	// PropertyPlatforms are the platforms the finding was found on, joined by "," in
	// CycloneDX; absent when the scanner attributes it to none.
	PropertyPlatforms = PropertyPrefix + "platforms"
	// PropertyRescoringScope is the scope of the rescoring that decided.
	PropertyRescoringScope = PropertyPrefix + "rescoring-scope"
	// PropertyRescoringID is the id of that rescoring, when it has one.
	PropertyRescoringID = PropertyPrefix + "rescoring-id"
	// PropertyJustification is the justification of that rescoring, in the code of VEX.
	PropertyJustification = PropertyPrefix + "justification"
	// PropertyExternalSource names the source of the finding whose own assessment of
	// it is known.
	PropertyExternalSource = PropertyPrefix + "external-source"
	// PropertyExternalStatus is the status the finding has at that source.
	PropertyExternalStatus = PropertyPrefix + "external-status"
	// PropertyExternalMeaning is what the triage policy takes that status to mean.
	PropertyExternalMeaning = PropertyPrefix + "external-meaning"
	// PropertyExternalAutomated says whether the automation of the source set it.
	PropertyExternalAutomated = PropertyPrefix + "external-automated"
	// PropertyExternalApplied says whether it decided the effective severity.
	PropertyExternalApplied = PropertyPrefix + "external-applied"
)

// Scanner is a scanner in the state it scanned a resource in.
type Scanner struct {
	// Name is the name of the scanner: the datasource of its findings.
	Name string
	// Version is its version, "" when unknown.
	Version string
	// DBUpdatedAt is the state of its vulnerability database. Zero for a scanner
	// without one.
	DBUpdatedAt time.Time
}

// Finding is a finding and its effective state in the usage it was found in.
type Finding struct {
	// Observation is the finding: its type, its data in the shape odg-core stores, its
	// key and the platforms it was found on.
	Observation triage.Observation
	// Assessment is what triage made of it.
	Assessment triage.Assessment
	// Scanner is the name of the scanner that reported it. It may be left empty for a
	// result with exactly one scanner.
	Scanner string
}

// Result is a resource with the findings of its scans: one usage, and what is known
// about it.
type Result struct {
	// Resource is the usage.
	Resource scan.Resource
	// Target is the kind of target the scanner was given, "" when unknown.
	Target scan.TargetKind
	// Platforms are the platforms that were scanned, empty for content without.
	Platforms []string
	// Status is StatusSucceeded, StatusSkipped or StatusFailed; empty means
	// StatusSucceeded.
	Status string
	// Reason says why the resource was skipped or failed.
	Reason string
	// Scanners are the scanners whose findings the result holds, or would hold had
	// the scan not been skipped or failed.
	Scanners []Scanner
	// Findings are the findings triage reports.
	Findings []Finding
}

// Succeeded reports whether the resource was scanned.
func (r *Result) Succeeded() bool {
	return r.Status == "" || r.Status == StatusSucceeded
}

// scannerOf returns the scanner of a finding of the result, with what the result knows
// about it.
func (r *Result) scannerOf(f *Finding) Scanner {
	name := f.Scanner
	if name == "" && len(r.Scanners) == 1 {
		return r.Scanners[0]
	}
	for _, scanner := range r.Scanners {
		if scanner.Name == name {
			return scanner
		}
	}
	return Scanner{Name: name}
}

// Options say what the documents are written with.
type Options struct {
	// TriagePolicy is the hash of the triage policy the findings were assessed with.
	TriagePolicy string
	// Timestamp is when the documents are issued. OpenVEX needs one.
	Timestamp time.Time
	// Author names who issues an OpenVEX document: a person or an organisation.
	// DefaultAuthor when empty.
	Author string
	// ID is the IRI of an OpenVEX document. When empty one is derived from what the
	// document says.
	ID string
	// ComponentName and ComponentVersion name the component version a CycloneDX BOM
	// is about. When empty it is the one of the first result.
	ComponentName, ComponentVersion string
}

// usageName names a usage for people: "<component>:<version>/<resource>:<version>",
// followed by the extra identity in brackets when there is one, and preceded by the
// kind of artefact for what is no resource.
func usageName(r scan.Resource) string {
	var b strings.Builder
	if kind := r.EffectiveKind(); kind != scan.KindResource {
		b.WriteString(kind + ":")
	}
	b.WriteString(r.ComponentName)
	if r.ComponentVersion != "" {
		b.WriteString(":" + r.ComponentVersion)
	}
	b.WriteString("/" + r.Name)
	if r.Version != "" {
		b.WriteString(":" + r.Version)
	}
	if extra := scan.NormaliseExtraIdentity(r.ExtraIdentity, false); extra != "" {
		b.WriteString("[" + extra + "]")
	}
	return b.String()
}

// usageRef identifies a usage and its content within a document: usageName, followed by
// "@<digest>" when the digest is known.
func usageRef(r scan.Resource) string {
	if r.Digest == "" {
		return usageName(r)
	}
	return usageName(r) + "@" + r.Digest
}

// usagePath names a usage as a relative path that stays the same across its versions:
// "<component>/<resource>", followed by the extra identity without its version when
// there is one.
func usagePath(r scan.Resource) string {
	segments := strings.Split(r.ComponentName, "/")
	segments = append(segments, r.Name)
	if extra := scan.NormaliseExtraIdentity(r.ExtraIdentity, true); extra != "" {
		segments = append(segments, extra)
	}
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	return strings.Join(segments, "/")
}

// fingerprint identifies a finding of a usage across scans and across the versions of
// the usage: the SHA-256 of the lineage of the usage, the type of the finding and its
// key.
func fingerprint(r scan.Resource, f *Finding) string {
	sum := sha256.Sum256([]byte(r.LineageKey() + "\x00" + string(f.Observation.Type) + "\x00" + f.Observation.Key))
	return hex.EncodeToString(sum[:])
}

// state is what the assessment of a finding says in the terms of VEX.
type state struct {
	status        vex.Status
	justification triage.Justification
	// detail explains the status: the comment of the rescoring, or what the source of
	// the finding says.
	detail string
	// at is when the status was decided. Zero when unknown.
	at time.Time
}

// stateOf returns the state of a finding. It is the table of the package documentation.
func stateOf(f *Finding) state {
	assessment := &f.Assessment
	switch {
	case assessment.Rescoring != nil:
		decided := state{status: vex.StatusAffected, detail: assessment.Rescoring.Comment, at: assessment.Rescoring.CreatedAt}
		if assessment.EffectiveValue == 0 {
			decided.status = vex.StatusNotAffected
			decided.justification = assessment.Justification
		}
		return decided
	case assessment.ExternalApplied && assessment.External != nil:
		external := assessment.External
		decided := state{status: vex.StatusNotAffected, detail: external.Source + ": " + external.Status, at: external.UpdatedAt}
		if external.Meaning == triage.ExternalFixed {
			decided.status = vex.StatusFixed
		}
		if external.Comment != "" {
			decided.detail += ": " + external.Comment
		}
		return decided
	default:
		return state{status: vex.StatusUnderInvestigation}
	}
}

// property is a property of a finding or a resource: a name and a value that is a
// string, a number, a boolean or a list of strings.
type property struct {
	name  string
	value any
}

// text returns the value as CycloneDX writes it: a string.
func (p property) text() string {
	switch value := p.value.(type) {
	case string:
		return value
	case int:
		return strconv.Itoa(value)
	case bool:
		return strconv.FormatBool(value)
	case []string:
		return strings.Join(value, ",")
	default:
		return ""
	}
}

// findingProperties returns the properties of a finding, in the order they are written.
func findingProperties(r *Result, f *Finding) []property {
	assessment := &f.Assessment
	properties := []property{{PropertyFindingType, string(f.Observation.Type)}}
	if scanner := r.scannerOf(f); scanner.Name != "" {
		properties = append(properties, property{PropertyDatasource, scanner.Name})
	}
	properties = append(properties,
		property{PropertySeverity, assessment.Severity},
		property{PropertyEffectiveSeverity, assessment.EffectiveSeverity},
		property{PropertyEffectiveSeverityValue, assessment.EffectiveValue},
	)
	if !assessment.DueDate.IsZero() {
		properties = append(properties, property{PropertyDueDate, assessment.DueDate.Format(time.DateOnly)})
	}
	if len(f.Observation.Platforms) > 0 {
		properties = append(properties, property{PropertyPlatforms, slices.Clone(f.Observation.Platforms)})
	}
	if rescoring := assessment.Rescoring; rescoring != nil {
		properties = append(properties, property{PropertyRescoringScope, string(rescoring.Scope.Scope)})
		if rescoring.ID != "" {
			properties = append(properties, property{PropertyRescoringID, rescoring.ID})
		}
		if assessment.Justification != "" {
			properties = append(properties, property{PropertyJustification, string(assessment.Justification)})
		}
	}
	if external := assessment.External; external != nil {
		properties = append(properties,
			property{PropertyExternalSource, external.Source},
			property{PropertyExternalStatus, external.Status},
			property{PropertyExternalMeaning, string(external.Meaning)},
			property{PropertyExternalAutomated, external.Automated},
			property{PropertyExternalApplied, assessment.ExternalApplied},
		)
	}
	return properties
}

// resourceProperties returns the properties that say which usage a resource is.
func resourceProperties(r *Result) []property {
	resource := &r.Resource
	properties := []property{
		{PropertyComponentName, resource.ComponentName},
		{PropertyComponentVersion, resource.ComponentVersion},
		{PropertyResourceName, resource.Name},
		{PropertyResourceVersion, resource.Version},
		{PropertyResourceType, resource.Type},
	}
	if extra := scan.NormaliseExtraIdentity(resource.ExtraIdentity, false); extra != "" {
		properties = append(properties, property{PropertyResourceExtraIdentity, extra})
	}
	if kind := resource.EffectiveKind(); kind != scan.KindResource {
		properties = append(properties, property{PropertyArtefactKind, kind})
	}
	if resource.Digest != "" {
		properties = append(properties, property{PropertyDigest, resource.Digest})
	}
	return properties
}

// stringMember returns a member of the data of a finding that is a string, "" for
// anything else.
func stringMember(data map[string]any, name string) string {
	value, _ := data[name].(string)
	return value
}

// stringsMember returns a member of the data of a finding that is a list of strings,
// nil for an empty one.
func stringsMember(data map[string]any, name string) []string {
	switch list := data[name].(type) {
	case []string:
		if len(list) == 0 {
			return nil
		}
		return list
	case []any:
		var values []string
		for _, item := range list {
			if value, ok := item.(string); ok && value != "" {
				values = append(values, value)
			}
		}
		return values
	default:
		return nil
	}
}

// numberMember returns a member of the data of a finding that is a number.
func numberMember(data map[string]any, name string) (float64, bool) {
	switch value := data[name].(type) {
	case float64:
		return value, true
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	default:
		return 0, false
	}
}
