package bdba

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// UnknownVersion is the package version of a vulnerability of a component BDBA gives no
// version for. A vulnerability finding needs a version; this one says that there is
// none. It is the literal the Black Duck scanner reports such a component with.
const UnknownVersion = "unknown"

// RatingSource is the rating source of a finding whose rating names none: the score is
// the one BDBA shows. A rating BDBA exports with its source keeps that source.
const RatingSource = Name

// StatusUntriaged is the status of the assessment of a vulnerability nobody triaged in
// BDBA: BDBA has no literal for it.
//
// The status of a vulnerability somebody triaged is the reason literal of the triage as
// BDBA lists it in its own format ("NA", "OT", …): the literal BDBA keeps a triage
// under, and the one a triage is written with ([Scanner.WriteAssessments]). When BDBA
// exports an analysis for a vulnerability nobody is on record for, because it concluded
// something on its own, the status is the state of that analysis, one of the states
// CycloneDX knows ("not_affected", …).
const StatusUntriaged = ""

const (
	// vectorPrefix begins a CVSS v3 vector that says its version; findings carry the
	// vector without it.
	vectorPrefix = "CVSS:3"
	// advisories is where a CVE is described.
	advisories = "https://nvd.nist.gov/vuln/detail/"
)

// counts is what was left out of the results of a scan, or changed on its way in.
type counts struct {
	unrated, historical, withoutID, unversioned, duplicate int
}

func (c *counts) add(other counts) {
	c.unrated += other.unrated
	c.historical += other.historical
	c.withoutID += other.withoutID
	c.unversioned += other.unversioned
	c.duplicate += other.duplicate
}

// vulnerabilityID is what a vulnerability of a component of a product is known by, in
// the export of BDBA and in its own format alike.
type vulnerabilityID struct {
	component, version, id string
}

// fromExport converts what BDBA exports of the product of an item into the result of
// its platform. The export is read by the readers every CycloneDX document of a scanner
// is read with; what follows is all this scanner adds.
//
//   - A vulnerability BDBA lists in its own format as affecting other versions of the
//     component only ("historical") is left out and counted, should the export list
//     it. One without a score or a severity is counted and left out by the reader.
//   - A vulnerability of a component without a version is reported with the version
//     [UnknownVersion].
//   - Every vulnerability carries an assessment, whatever it says: one that somebody
//     triaged, or that BDBA exports as not affected, is reported with that, never
//     dropped. See [Scanner.exportedAssessment].
//
// A licence becomes a finding per component version, in the shape the licence scanner
// reports, with the id, the name or the expression BDBA exports as its name. The SBOM
// of the result is the export without its vulnerabilities.
//
// An error means that the export is not what the readers read; the caller then reports
// the product from the format of BDBA itself.
func (r *scanRun) fromExport(ctx context.Context, current *item, withSBOM bool) (scan.PlatformResult, counts, error) {
	exported := current.export
	found, unrated, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(exported.Document), cyclonedx.AllowMissingVersions())
	if err != nil {
		return scan.PlatformResult{}, counts{}, err
	}
	statements, err := cyclonedx.ParseLicenses(bytes.NewReader(exported.Document))
	if err != nil {
		return scan.PlatformResult{}, counts{}, err
	}
	triaged := r.exportedTriages(ctx, current)
	known, counted := analysedVulnerabilities(current.analysis)
	counted.unrated = unrated

	result := scan.PlatformResult{Platform: current.platform, Digest: current.digest}
	seen := make(map[string]struct{}, len(found))
	alike := 0
	for i := range found {
		finding := found[i].VulnerabilityFinding
		id := vulnerabilityID{component: finding.PackageName, version: finding.PackageVersion, id: finding.CVE}
		entry := known[id]
		if entry != nil {
			alike++
			if !entry.Exact {
				// Counted with the analysis, whether the export lists it or not.
				continue
			}
		}
		analysis := found[i].Analysis
		if statement, ok := triaged[id]; ok {
			analysis = statement
		}
		finding.Assessment, err = r.scanner.exportedAssessment(analysis, entry)
		if err != nil {
			return scan.PlatformResult{}, counts{}, fmt.Errorf("the assessment of %s: %w", finding.Key(), err)
		}
		finding.PackageVersion = cmp.Or(finding.PackageVersion, UnknownVersion)
		finding.RatingSource = cmp.Or(finding.RatingSource, RatingSource)
		if _, twice := seen[finding.Key()]; twice {
			counted.duplicate++
			continue
		}
		seen[finding.Key()] = struct{}{}
		if id.version == "" {
			counted.unversioned++
		}
		result.Vulnerabilities = append(result.Vulnerabilities, finding)
	}
	if len(found) > 0 && len(known) > 0 && alike == 0 {
		// Both list vulnerabilities and agree on none: they name components
		// differently. Nothing of the analysis can be told about the findings then.
		slog.WarnContext(ctx, "the export of a product and what bdba says about it in its own format name no vulnerability alike; "+
			"historical vulnerabilities are not left out, and every exported triage counts as automated",
			"product", current.id, "platform", current.platform, "exported", len(found), "analysed", len(known))
	}

	type licenceID struct{ name, version, licence string }
	licences := make(map[licenceID]struct{}, len(statements))
	for i := range statements {
		statement := &statements[i]
		id := licenceID{name: statement.Name, version: statement.Version, licence: statement.Expression}
		if _, twice := licences[id]; twice {
			counted.duplicate++
			continue
		}
		licences[id] = struct{}{}
		finding, err := licenceFinding(statement.Name, statement.Version, statement.Expression)
		if err != nil {
			return scan.PlatformResult{}, counts{}, fmt.Errorf("component %q: %w", statement.Name, err)
		}
		result.Other = append(result.Other, finding)
	}
	sortFindings(&result)

	if withSBOM {
		document, err := cyclonedx.StripVulnerabilities(exported.Document)
		if err != nil {
			return scan.PlatformResult{}, counts{}, err
		}
		result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: document}
	}
	return result, counted, nil
}

// exportedTriages returns the analyses of the document of triages BDBA exported for
// the product of an item, by vulnerability; nil when it exported none. A document that
// cannot be read is none: the product is counted, and its triages are then read from
// the format of BDBA itself.
//
// The reader finds the component of a statement in the document the statement is in. A
// document of triages that points into the other document instead cannot be read.
func (r *scanRun) exportedTriages(ctx context.Context, current *item) map[vulnerabilityID]*cyclonedx.Analysis {
	if current.export.Triages == nil {
		return nil
	}
	// A statement rates nothing: it is read for its analysis.
	statements, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(current.export.Triages),
		cyclonedx.AllowMissingVersions(), cyclonedx.IncludeUnrated())
	if err != nil {
		r.withoutTriages[current.id] = struct{}{}
		slog.WarnContext(ctx, "the export of the triages of a product cannot be read; they are read from the format of bdba itself",
			"product", current.id, "platform", current.platform, "error", err)
		return nil
	}
	triaged := make(map[vulnerabilityID]*cyclonedx.Analysis, len(statements))
	for i := range statements {
		statement := &statements[i]
		if statement.Analysis == nil {
			continue
		}
		id := vulnerabilityID{component: statement.PackageName, version: statement.PackageVersion, id: statement.CVE}
		if _, twice := triaged[id]; !twice {
			triaged[id] = statement.Analysis
		}
	}
	return triaged
}

// analysedVulnerabilities returns what the analysis of a product in the format of BDBA
// itself says about its vulnerabilities, by vulnerability, and counts what of it is no
// finding however the product is reported: the vulnerabilities that affect other
// versions of a component only, and those without an id.
func analysedVulnerabilities(analysis *Analysis) (map[vulnerabilityID]*Vulnerability, counts) {
	known := map[vulnerabilityID]*Vulnerability{}
	var counted counts
	for i := range analysis.Components {
		component := &analysis.Components[i]
		for j := range component.Vulnerabilities {
			vulnerability := &component.Vulnerabilities[j]
			switch {
			case vulnerability.Vuln.CVE == "":
				counted.withoutID++
				continue
			case !vulnerability.Exact:
				counted.historical++
			}
			id := vulnerabilityID{component: component.Lib, version: component.Version, id: vulnerability.Vuln.CVE}
			if _, twice := known[id]; !twice {
				known[id] = vulnerability
			}
		}
	}
	return known, counted
}

// fromAnalysis converts the finished analysis of an item, in the format of BDBA itself,
// into the result of its platform. It is how a product is reported that BDBA gives no
// export of.
//
// A vulnerability becomes a finding when BDBA says that the version it found is
// affected; one that affects other versions only ("historical") is counted and left
// out, as is one without an id.
//
//   - The score is the CVSS v3 score, with the v3 vector when BDBA gives one. BDBA
//     writes a score of zero for one it lacks. A vulnerability with a CVSS v2 score
//     only carries no score but the severity that score means (low below 4, medium
//     below 7, high from there): a v2 score is no v3 score, and the vulnerability is
//     not dropped for it. With neither score the vulnerability is counted and left out.
//   - The assessment is the triage in BDBA. Every finding has one: a vulnerability
//     nobody triaged has the status [StatusUntriaged], so that a triage that is removed
//     in BDBA is seen as removed. Of several triages the one changed last counts; its
//     reason literal is the status and its description the comment.
//
// A licence becomes a finding per component version, in the shape the licence scanner
// reports: a name is reported as it is. The SBOM of the result is a small document the
// scanner writes itself: there is none of BDBA.
//
// A component without a name is an error: it means that BDBA did not answer in the
// shape the scanner reads, and a report without the findings BDBA has would resolve
// them all.
func (s *Scanner) fromAnalysis(current *item, withSBOM bool) (scan.PlatformResult, counts, error) {
	analysis := current.analysis
	result := scan.PlatformResult{Platform: current.platform, Digest: current.digest}
	var counted counts

	type licenceID struct{ name, version, licence string }
	vulnerabilities := map[string]struct{}{}
	licences := map[licenceID]struct{}{}
	for i := range analysis.Components {
		component := &analysis.Components[i]
		if component.Lib == "" {
			return scan.PlatformResult{}, counts{}, fmt.Errorf("component %d has no name (lib): bdba did not answer in the shape the scanner reads", i)
		}

		for _, name := range licenceNames(component) {
			id := licenceID{name: component.Lib, version: component.Version, licence: name}
			if _, ok := licences[id]; ok {
				counted.duplicate++
				continue
			}
			licences[id] = struct{}{}
			finding, err := licenceFinding(component.Lib, component.Version, name)
			if err != nil {
				return scan.PlatformResult{}, counts{}, fmt.Errorf("component %q: %w", component.Lib, err)
			}
			result.Other = append(result.Other, finding)
		}

		for j := range component.Vulnerabilities {
			vulnerability := &component.Vulnerabilities[j]
			switch {
			case vulnerability.Vuln.CVE == "":
				counted.withoutID++
				continue
			case !vulnerability.Exact:
				counted.historical++
				continue
			}
			finding, rated := s.vulnerabilityFinding(component, vulnerability)
			if !rated {
				counted.unrated++
				continue
			}
			if _, ok := vulnerabilities[finding.Key()]; ok {
				counted.duplicate++
				continue
			}
			vulnerabilities[finding.Key()] = struct{}{}
			if component.Version == "" {
				counted.unversioned++
			}
			result.Vulnerabilities = append(result.Vulnerabilities, finding)
		}
	}
	sortFindings(&result)

	if withSBOM {
		document, err := inventory(analysis)
		if err != nil {
			return scan.PlatformResult{}, counts{}, err
		}
		result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: document}
	}
	return result, counted, nil
}

// sortFindings orders the findings of a result: nothing in a report depends on the
// order BDBA lists components in.
func sortFindings(result *scan.PlatformResult) {
	slices.SortFunc(result.Vulnerabilities, func(a, b scan.VulnerabilityFinding) int { return cmp.Compare(a.Key(), b.Key()) })
	slices.SortStableFunc(result.Other, func(a, b scan.Finding) int { return cmp.Compare(string(a.Data), string(b.Data)) })
}

// vulnerabilityFinding converts a vulnerability of a component. rated is false when
// BDBA gives nothing to rate it by.
func (s *Scanner) vulnerabilityFinding(component *Component, vulnerability *Vulnerability) (finding scan.VulnerabilityFinding, rated bool) {
	vuln := &vulnerability.Vuln
	finding = scan.VulnerabilityFinding{
		PackageName:    component.Lib,
		PackageVersion: cmp.Or(component.Version, UnknownVersion),
		CVE:            vuln.CVE,
		RatingSource:   RatingSource,
		Summary:        vuln.Summary,
		Assessment:     s.assessment(vulnerability),
	}
	if strings.HasPrefix(vuln.CVE, "CVE-") {
		finding.URLs = []string{advisories + vuln.CVE}
	}
	switch {
	case isScore(vuln.CVSS3Score):
		finding.CVSSScore = new(float64(*vuln.CVSS3Score))
		finding.CVSSVector = vector(vuln.CVSS3Vector)
	case isScore(vuln.CVSS):
		finding.Severity = severityOfV2(float64(*vuln.CVSS))
	default:
		return scan.VulnerabilityFinding{}, false
	}
	return finding, true
}

// isScore reports whether n is a CVSS score BDBA has: above 0, the value it writes for
// a score it lacks, and at most 10.
func isScore(n *Number) bool {
	return n != nil && *n > 0 && *n <= 10
}

// vector returns a CVSS v3 vector without the prefix that says its version.
func vector(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, vectorPrefix) {
		if _, rest, ok := strings.Cut(value, "/"); ok {
			return rest
		}
	}
	return value
}

// severityOfV2 returns the severity a CVSS v2 base score means, as the National
// Vulnerability Database rates v2 scores.
func severityOfV2(score float64) string {
	switch {
	case score >= 7:
		return "HIGH"
	case score >= 4:
		return "MEDIUM"
	default:
		return "LOW"
	}
}

// The raw form of an assessment is an object with the triages of the vulnerability as
// BDBA sent them in its own format, {"triage": […]}, after the analysis BDBA exports
// for the vulnerability when there is one: {"analysis": {…}, "triage": […]}.
const (
	rawAnalysisOpen = `{"analysis":`
	rawTriagesOpen  = `"triage":`
	rawNoTriages    = `[]`
	rawUntriaged    = `{` + rawTriagesOpen + rawNoTriages + `}`
)

// rawAnalysis is the analysis of an export in the raw form of an assessment, under the
// names CycloneDX gives its members.
type rawAnalysis struct {
	State         string    `json:"state,omitzero"`
	Justification string    `json:"justification,omitzero"`
	Response      []string  `json:"response,omitempty"`
	Detail        string    `json:"detail,omitzero"`
	FirstIssued   time.Time `json:"firstIssued,omitzero"`
	LastUpdated   time.Time `json:"lastUpdated,omitzero"`
}

// untriaged is the assessment of a vulnerability nobody decided anything about: that is
// no decision of a person either.
func untriaged() *scan.SourceAssessment {
	return &scan.SourceAssessment{Status: StatusUntriaged, Automated: true, Raw: jsontext.Value(rawUntriaged)}
}

// latestTriage returns the triage that was changed last; triages has at least one.
func latestTriage(triages []Triage) Triage {
	return slices.MaxFunc(triages, func(a, b Triage) int {
		if order := parseTime(a.Modified).Compare(parseTime(b.Modified)); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// assessment returns the triage state of a vulnerability as the format of BDBA itself
// records it.
func (s *Scanner) assessment(vulnerability *Vulnerability) *scan.SourceAssessment {
	if len(vulnerability.Triages) == 0 {
		return untriaged()
	}
	raw := make(jsontext.Value, 0, len(rawUntriaged)+len(vulnerability.Raw))
	raw = append(append(append(append(raw, '{'), rawTriagesOpen...), vulnerability.Raw...), '}')
	latest := latestTriage(vulnerability.Triages)
	return &scan.SourceAssessment{
		Status:    latest.Reason,
		Comment:   latest.Description,
		Automated: s.automated(latest.Description),
		UpdatedAt: parseTime(latest.Modified),
		Raw:       raw,
	}
}

// exportedAssessment returns the triage state of a vulnerability of an export. analysis
// is the analysis BDBA exports for it, nil when it exports none; listed is what BDBA
// says about the vulnerability in its own format, nil when it does not list it there.
//
// With a triage on record in the format of BDBA itself, the assessment is that triage,
// as on a server without the export: the reason of the triage that was changed last is
// the status and its description the comment. The reason is what BDBA keeps and what a
// triage is written with; the state of an exported analysis is what BDBA makes of it
// for the export, and nothing says how the two map. The analysis is kept in the raw
// form of the assessment, gives the time of the triage when it says one, and gives the
// status or the comment a triage leaves empty.
//
// An analysis BDBA exports for a vulnerability nobody is on record for is one BDBA made
// on its own, which is no decision of a person: its state is the status and its detail
// the comment.
//
// Without an analysis, the assessment is the triage as the format of BDBA itself
// records it, and the status [StatusUntriaged] when there is none.
func (s *Scanner) exportedAssessment(analysis *cyclonedx.Analysis, listed *Vulnerability) (*scan.SourceAssessment, error) {
	switch {
	case analysis == nil && listed == nil:
		return untriaged(), nil
	case analysis == nil:
		return s.assessment(listed), nil
	}
	var latest Triage
	triages := jsontext.Value(rawNoTriages)
	onRecord := listed != nil && len(listed.Triages) > 0
	if onRecord {
		latest, triages = latestTriage(listed.Triages), listed.Raw
	}

	updated := analysis.LastUpdated
	if updated.IsZero() {
		updated = parseTime(latest.Modified)
	}
	if updated.IsZero() {
		updated = analysis.FirstIssued
	}
	encoded, err := json.Marshal(rawAnalysis{
		State:         analysis.State,
		Justification: analysis.Justification,
		Response:      analysis.Response,
		Detail:        analysis.Detail,
		FirstIssued:   analysis.FirstIssued,
		LastUpdated:   analysis.LastUpdated,
	}, runtime.JSONOptions)
	if err != nil {
		return nil, err
	}
	raw := make(jsontext.Value, 0, len(rawAnalysisOpen)+len(encoded)+len(rawUntriaged)+len(triages))
	raw = append(append(append(raw, rawAnalysisOpen...), encoded...), ',')
	raw = append(append(append(raw, rawTriagesOpen...), triages...), '}')

	comment := cmp.Or(latest.Description, analysis.Detail)
	return &scan.SourceAssessment{
		Status:    cmp.Or(latest.Reason, analysis.State),
		Comment:   comment,
		Automated: !onRecord || s.automated(comment),
		UpdatedAt: updated.UTC(),
		Raw:       raw,
	}, nil
}

// automated reports whether a triage with the given description was set by automation
// and not by a person: Open Delivery Gear wrote it ([ODGCommentPattern]), or the
// description matches one of the patterns of automated comments. BDBA itself keeps
// nothing that tells a person from a program.
func (s *Scanner) automated(description string) bool {
	if odgComment.MatchString(description) {
		return true
	}
	for _, pattern := range s.automatedComment {
		if pattern.MatchString(description) {
			return true
		}
	}
	return false
}

// licenceNames returns the names of the licences of a component: those of its list of
// licences, without one the licence BDBA shows for it. BDBA shows the newest version
// of a licence there and keeps the right one in the list.
func licenceNames(component *Component) []string {
	var names []string
	if component.Licenses != nil {
		for _, licence := range component.Licenses.Licenses {
			if name := strings.TrimSpace(licence.Name); name != "" {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 && component.License != nil {
		if name := strings.TrimSpace(component.License.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// licenceData is the data of a licence finding, in the shape the licence scanner
// reports.
type licenceData struct {
	PackageName string `json:"package_name"`
	// PackageVersion is null when BDBA gives the component no version.
	PackageVersion *string     `json:"package_version"`
	License        licenceName `json:"license"`
}

type licenceName struct {
	Name string `json:"name"`
}

// licenceFinding returns the finding that a component, of the given version unless it
// is empty, has a licence.
func licenceFinding(component, version, licence string) (scan.Finding, error) {
	data := licenceData{PackageName: component, License: licenceName{Name: licence}}
	if version != "" {
		data.PackageVersion = &version
	}
	encoded, err := json.Marshal(data, runtime.JSONOptions)
	if err != nil {
		return scan.Finding{}, err
	}
	return scan.Finding{Type: scan.FindingTypeLicense, Data: encoded}, nil
}

// The inventory of a product BDBA exports nothing of: a CycloneDX document.
const (
	bomFormat      = "CycloneDX"
	bomSpecVersion = "1.5"
)

type bom struct {
	BOMFormat   string         `json:"bomFormat"`
	SpecVersion string         `json:"specVersion"`
	Version     int            `json:"version"`
	Metadata    bomMetadata    `json:"metadata"`
	Components  []bomComponent `json:"components"`
}

type bomMetadata struct {
	Component bomComponent `json:"component"`
}

type bomComponent struct {
	Type     string             `json:"type"`
	BOMRef   string             `json:"bom-ref"`
	Name     string             `json:"name"`
	Version  string             `json:"version,omitempty"`
	Licenses []bomLicenseChoice `json:"licenses,omitempty"`
}

type bomLicenseChoice struct {
	License licenceName `json:"license"`
}

// inventory returns the components BDBA found in a product as a minimal CycloneDX
// document: names, versions and licences, sorted, and nothing that changes from one
// reading to the next. It is the SBOM of a product BDBA exports no document of: without
// one, a caller that keeps SBOMs to scan an artifact again without its content would
// have to fetch the content for every reading. The scanner does not read it then; it
// stands for the product.
func inventory(analysis *Analysis) ([]byte, error) {
	document := bom{
		BOMFormat:   bomFormat,
		SpecVersion: bomSpecVersion,
		Version:     1,
		Metadata: bomMetadata{Component: bomComponent{
			Type:   "application",
			BOMRef: "product",
			Name:   cmp.Or(analysis.Name, analysis.Filename, "product"),
		}},
		Components: make([]bomComponent, 0, len(analysis.Components)),
	}
	seen := make(map[string]struct{}, len(analysis.Components))
	for i := range analysis.Components {
		component := &analysis.Components[i]
		reference := component.Lib + "@" + component.Version
		if _, ok := seen[reference]; ok || component.Lib == "" {
			continue
		}
		seen[reference] = struct{}{}
		entry := bomComponent{Type: "library", BOMRef: reference, Name: component.Lib, Version: component.Version}
		for _, name := range licenceNames(component) {
			entry.Licenses = append(entry.Licenses, bomLicenseChoice{License: licenceName{Name: name}})
		}
		document.Components = append(document.Components, entry)
	}
	slices.SortFunc(document.Components, func(a, b bomComponent) int { return cmp.Compare(a.BOMRef, b.BOMRef) })
	encoded, err := json.Marshal(document, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("writing the inventory of product %d: %w", analysis.ProductID, err)
	}
	return encoded, nil
}
