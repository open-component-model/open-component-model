package blackduck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// maxFallbackReason is the number of bytes of the reason a report says it did without
// the SBOM report for.
const maxFallbackReason = 300

// reportParser reads the CycloneDX report Black Duck writes of a project version and
// returns one finding per vulnerability and affected component. skipped counts the
// vulnerabilities of the document that could not become findings.
//
// It is the seam between the driver and the one reader of CycloneDX there is,
// [ocm.software/open-component-model/bindings/go/scan/cyclonedx]: the driver holds no
// rule of its own about how a CycloneDX document is read.
type reportParser func(document io.Reader) (findings []scan.VulnerabilityFinding, skipped int, err error)

// parseReport is the reader of the report: [cyclonedx.ParseVulnerabilities].
//
// That function was made for the documents of scanners that list what affects an
// artifact, and it does two things a report of Black Duck does not go well with:
//
//   - It leaves out a vulnerability whose analysis state is not_affected. Black Duck
//     writes that state for the remediation statuses NOT_AFFECTED and MITIGATED, so the
//     report says nothing about a finding with one of them: the finding keeps what the
//     list of vulnerable components says about it and has no CVSS vector.
//   - It fails on a component without a version that a vulnerability affects. Black
//     Duck is documented to write the version "Unknown" for such a component; should it
//     write none, the report cannot be read and the scan does without it.
//
// The shared package gets a function that keeps both
// (ParseVulnerabilitiesWithAnalysis with AllowMissingVersions). It is to replace the
// body of this function, which then drops the analysis the driver has no use for: the
// remediation, with the literal of Black Duck, its author and its time, is read from
// the list of vulnerable components.
func parseReport(document io.Reader) ([]scan.VulnerabilityFinding, int, error) {
	return cyclonedx.ParseVulnerabilities(document)
}

// enrich replaces what the findings say about their vulnerabilities by what the
// CycloneDX report of the project version says, and notes in the details what became
// of the report.
//
// The findings are the vulnerable components Black Duck lists, and stay that: the
// report is no complete list (Black Duck leaves out what is remediated as ignored or
// duplicate, on some versions what is new, and all vulnerabilities when its SBOM
// template says so), and only the list of vulnerable components says who set a
// remediation and when. A vulnerability of the report is the finding with the same
// component name, component version and vulnerability id; one that is none of the
// findings is counted ([DetailReportUnmatched]) and not reported.
//
// From the report a finding takes
//
//   - its rating, when the report has a score for it: score, severity and CVSS vector,
//     which are those of one rating, chosen as for every other scanner;
//   - its description, recommendation and advisory URLs;
//   - further aliases, and the package URL when the list of vulnerable components
//     gives none.
//
// The identity of a finding, its first alias, its rating source and its assessment are
// never taken from the report.
//
// A scan does without the report, and says why in [DetailReportFallback], when Black
// Duck does not know the call or refuses it, fails to write the report, does not write
// it within the report timeout, or writes something that cannot be read. The error is
// not nil only for what fails the scan as it does everywhere else: a refused API
// token, a Black Duck that turns requests away, and the end of the scan itself.
func (s *Scanner) enrich(ctx context.Context, versionURL string, findings []scan.VulnerabilityFinding, details map[string]string) error {
	reported, err := s.report(ctx, versionURL)
	switch {
	case err == nil:
	case errors.Is(err, errNoReportWanted):
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return s.timedOut(fmt.Sprintf("black duck is writing the %s report", s.client.report), err)
	case ctx.Err() != nil, errors.Is(err, context.Canceled), errors.Is(err, ErrUnauthorized), errors.Is(err, scan.ErrBusy):
		return err
	default:
		slog.WarnContext(ctx, "black duck findings are read without the sbom report", "version", requestPath(versionURL), "reason", err)
		details[DetailReportFallback] = truncate(err.Error(), maxFallbackReason)
		return nil
	}

	byKey := make(map[string]*scan.VulnerabilityFinding, len(findings))
	for i := range findings {
		byKey[findings[i].Key()] = &findings[i]
	}
	var enriched, unmatched int
	seen := make(map[string]struct{}, len(reported))
	for i := range reported {
		from := &reported[i]
		// A component without a version is "Unknown" in a report and has none in the
		// list of vulnerable components.
		if from.PackageVersion == "" || strings.EqualFold(from.PackageVersion, UnknownVersion) {
			from.PackageVersion = UnknownVersion
		}
		key := from.Key()
		if _, again := seen[key]; again {
			// One component version is in a BOM once per origin.
			continue
		}
		seen[key] = struct{}{}
		finding, ok := byKey[key]
		if !ok {
			unmatched++
			continue
		}
		enriched++
		take(finding, from)
	}

	details[DetailReport] = s.client.report
	details[DetailReportFindings] = strconv.Itoa(enriched)
	if unmatched > 0 {
		details[DetailReportUnmatched] = strconv.Itoa(unmatched)
	}
	return nil
}

// errNoReportWanted is the error of a report nobody asked for, errReportLate that of
// one Black Duck did not write within the report timeout.
var (
	errNoReportWanted = errors.New("the scanner is told to read no sbom report")
	errReportLate     = errors.New("black duck did not write the report")
)

// report asks Black Duck for the CycloneDX report of a project version and reads it,
// within the report timeout. An error that matches [context.DeadlineExceeded] says that
// the scan ran out of time, not the report: for that the error is errReportLate.
func (s *Scanner) report(ctx context.Context, versionURL string) ([]scan.VulnerabilityFinding, error) {
	if s.client.report == "" {
		return nil, errNoReportWanted
	}
	scanEnds, limited := ctx.Deadline()
	reportEnds := time.Now().Add(s.reportTimeout)
	ctx, cancel := context.WithTimeout(ctx, s.reportTimeout)
	defer cancel()
	document, err := s.client.Report(ctx, versionURL, s.pollInterval)
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded) && (!limited || reportEnds.Before(scanEnds)):
		return nil, fmt.Errorf("%w within %s", errReportLate, s.reportTimeout)
	default:
		return nil, err
	}
	reported, _, err := s.parseReport(bytes.NewReader(document))
	if err != nil {
		return nil, fmt.Errorf("the %s report black duck wrote cannot be read: %w", s.client.report, err)
	}
	return reported, nil
}

// take gives a finding what a report says about it.
func take(finding, from *scan.VulnerabilityFinding) {
	if from.CVSSScore != nil {
		// Score, severity and vector are those of one rating.
		finding.CVSSScore = new(*from.CVSSScore)
		finding.CVSSVector = from.CVSSVector
		if from.Severity != "" {
			finding.Severity = from.Severity
		}
	}
	if from.Summary != "" {
		finding.Summary = from.Summary
	}
	finding.Recommendation = from.Recommendation
	finding.URLs = slices.Clone(from.URLs)
	if finding.PURL == "" {
		finding.PURL = from.PURL
	}
	for _, alias := range from.Aliases {
		if alias != finding.CVE && !slices.Contains(finding.Aliases, alias) {
			finding.Aliases = append(finding.Aliases, alias)
		}
	}
}

// truncate cuts text to at most limit bytes, at the end and not within a character.
func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "")
}
