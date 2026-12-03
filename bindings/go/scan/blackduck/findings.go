package blackduck

import (
	"cmp"
	"fmt"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// The keys of the details of a report besides [scan.DetailUnratedVulnerabilities],
// which counts the vulnerabilities Black Duck lists with neither a score nor a
// severity; those are in no result. A key is absent when its count is zero.
const (
	// DetailImported is "true" in the report of a scan that imported the SBOMs.
	DetailImported = "imported"
	// DetailUnknownVersions counts the findings about a component Black Duck gives no
	// version for. They are reported with the version [UnknownVersion].
	DetailUnknownVersions = "unknown_component_versions"
	// DetailDuplicates counts the entries left out because another entry is about the
	// same component version and vulnerability: Black Duck lists a component version
	// once per origin it has in the BOM.
	DetailDuplicates = "duplicate_findings"
	// DetailReport names the kind of SBOM report a scan read ratings, descriptions and
	// advisories from, for example "CYCLONEDX_16". It is absent when the scan read none.
	DetailReport = "report"
	// DetailReportFallback says why a scan that was to read the SBOM report did without
	// it: its findings are what the list of vulnerable components alone says.
	DetailReportFallback = "report_fallback"
	// DetailReportFindings counts the findings that took what the SBOM report says
	// about them; the report says nothing about the others.
	DetailReportFindings = "report_findings"
	// DetailReportUnmatched counts the vulnerabilities of the SBOM report that are none
	// of the vulnerable components Black Duck lists. They are in no result.
	DetailReportUnmatched = "report_unmatched"
)

// UnknownVersion is the package version of a finding about a component Black Duck
// gives no version for. A finding needs a version; this one says that there is none.
const UnknownVersion = "unknown"

// RatingSource is the rating source of the findings: the scores are the ones Black
// Duck shows, whichever advisory they come from.
const RatingSource = Name

// findings converts the vulnerable components of a project version into findings,
// sorted by their key, and counts what the report says in its details.
//
//   - The id of a finding is the id Black Duck lists the vulnerability under, a CVE or
//     a BDSA id; the id of the related vulnerability of the other source is its alias.
//     Black Duck gives the related one as a URL, of which the last path segment is the
//     id.
//   - The score is the overall score, without one the base score. Without a usable
//     score the severity literal stands in; an entry with neither is counted and left
//     out.
//   - The assessment is the remediation: status, comment, when it was last changed,
//     and whether automation set it. The whole vulnerabilityWithRemediation member is
//     kept as its raw form.
//   - Of several entries about one component version and vulnerability the one whose
//     remediation was changed last is kept, of equally old ones the one with the
//     smallest origin id.
//
// An entry without the name of a component or the id of a vulnerability is an error:
// it means that Black Duck did not answer in the shape that was asked for, and a
// report without the findings Black Duck has would resolve them all.
func (s *Scanner) findings(components iter.Seq2[VulnerableComponent, error]) ([]scan.VulnerabilityFinding, map[string]string, error) {
	type kept struct {
		finding     scan.VulnerabilityFinding
		updatedAt   time.Time
		origin      string
		unversioned bool
	}
	var (
		byKey                           = map[string]*kept{}
		unrated, unversioned, duplicate int
		index                           int
	)
	for component, err := range components {
		if err != nil {
			return nil, nil, err
		}
		vulnerability := &component.Vulnerability
		switch {
		case component.ComponentName == "":
			return nil, nil, fmt.Errorf("vulnerable component %d has no componentName: black duck did not answer in the shape of %s", index, mediaTypeBOM)
		case vulnerability.Name == "":
			return nil, nil, fmt.Errorf("vulnerable component %d (%s) has no vulnerabilityWithRemediation.vulnerabilityName: black duck did not answer in the shape of %s",
				index, component.ComponentName, mediaTypeBOM)
		}
		index++

		finding := scan.VulnerabilityFinding{
			PackageName:    component.ComponentName,
			PackageVersion: component.ComponentVersionName,
			PURL:           component.PackageURL,
			CVE:            vulnerability.Name,
			CVSSScore:      score(vulnerability),
			Severity:       strings.ToUpper(strings.TrimSpace(vulnerability.Severity)),
			RatingSource:   RatingSource,
			Summary:        vulnerability.Description,
		}
		if finding.CVSSScore == nil && finding.Severity == "" {
			unrated++
			continue
		}
		if related := lastSegment(vulnerability.Related); related != "" && related != finding.CVE {
			finding.Aliases = []string{related}
		}
		noVersion := finding.PackageVersion == ""
		if noVersion {
			finding.PackageVersion = UnknownVersion
		}
		updatedAt := parseTime(vulnerability.RemediationUpdatedAt)
		if vulnerability.RemediationStatus != "" {
			finding.Assessment = &scan.SourceAssessment{
				Status:    vulnerability.RemediationStatus,
				Comment:   vulnerability.RemediationComment,
				Automated: s.automated(vulnerability),
				UpdatedAt: updatedAt,
				Raw:       component.Raw,
			}
		}

		candidate := &kept{finding: finding, updatedAt: updatedAt, origin: component.ComponentVersionOriginID, unversioned: noVersion}
		key := findingKey(&component)
		current, ok := byKey[key]
		if !ok {
			byKey[key] = candidate
			continue
		}
		duplicate++
		if order := candidate.updatedAt.Compare(current.updatedAt); order > 0 || (order == 0 && candidate.origin < current.origin) {
			byKey[key] = candidate
		}
	}

	findings := make([]scan.VulnerabilityFinding, 0, len(byKey))
	for _, entry := range byKey {
		if entry.unversioned {
			unversioned++
		}
		findings = append(findings, entry.finding)
	}
	slices.SortFunc(findings, func(a, b scan.VulnerabilityFinding) int { return cmp.Compare(a.Key(), b.Key()) })

	details := map[string]string{}
	for key, count := range map[string]int{
		scan.DetailUnratedVulnerabilities: unrated,
		DetailUnknownVersions:             unversioned,
		DetailDuplicates:                  duplicate,
	} {
		if count > 0 {
			details[key] = strconv.Itoa(count)
		}
	}
	return findings, details, nil
}

// score returns the score of a vulnerability: the overall score, without one the base
// score. A number that is no CVSS score, outside of 0 to 10, counts as none.
func score(v *Vulnerability) *float64 {
	for _, candidate := range [...]*float64{v.OverallScore, v.BaseScore} {
		if candidate != nil && !math.IsNaN(*candidate) && *candidate >= 0 && *candidate <= 10 {
			return new(*candidate)
		}
	}
	return nil
}

// findingKey returns the key of the finding a vulnerable component is reported as: the
// name of the component, its version ([UnknownVersion] without one) and the id Black
// Duck lists the vulnerability under. It is how a finding is found again among the
// vulnerable components when its remediation is written.
func findingKey(component *VulnerableComponent) string {
	return scan.VulnerabilityFinding{
		PackageName:    component.ComponentName,
		PackageVersion: cmp.Or(component.ComponentVersionName, UnknownVersion),
		CVE:            component.Vulnerability.Name,
	}.Key()
}

// automated reports whether the remediation of a vulnerability was set by automation
// and not by a person at Black Duck. It was when one of these holds:
//
//   - The comment begins with [scan.WrittenAssessmentPrefix]: the state was written
//     back by [Scanner.WriteAssessments]. That holds whatever the scanner is configured
//     with.
//   - The status is [StatusNew] and there is no comment: that is what a remediation is
//     reset to, and it says that nobody decided, whoever set it. That holds whatever
//     the scanner is configured with as well.
//   - The comment matches one of the patterns of automated comments. That is how the
//     remediations of Black Duck's security advisories are told: they are written under
//     the name of the user who scanned.
//   - A system user changed it last.
//   - It was never changed after it was created: the states Black Duck gives a
//     vulnerability when it builds a BOM (new, needs review, patched, duplicate, or the
//     default an administrator set) are no decision of a person. A remediation without
//     a date of change counts as never changed: what cannot be told to be a decision
//     is not taken for one.
func (s *Scanner) automated(v *Vulnerability) bool {
	if strings.HasPrefix(v.RemediationComment, scan.WrittenAssessmentPrefix) {
		return true
	}
	if v.RemediationStatus == StatusNew && v.RemediationComment == "" {
		return true
	}
	for _, pattern := range s.automatedComment {
		if pattern.MatchString(v.RemediationComment) {
			return true
		}
	}
	if v.RemediationUpdatedBy != "" && slices.Contains(s.systemUsers, v.RemediationUpdatedBy) {
		return true
	}
	return !edited(v)
}

// edited reports whether a remediation was changed after it was created.
func edited(v *Vulnerability) bool {
	if v.RemediationUpdatedAt == "" {
		return false
	}
	created, updated := parseTime(v.RemediationCreatedAt), parseTime(v.RemediationUpdatedAt)
	if !created.IsZero() && !updated.IsZero() {
		return !updated.Equal(created)
	}
	return v.RemediationUpdatedAt != v.RemediationCreatedAt
}
