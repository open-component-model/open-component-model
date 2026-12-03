package cyclonedx

import (
	"io"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// The states of the analysis of a vulnerability (CycloneDX "impactAnalysisState"): what
// the producer of a document, or the people who triage in it, concluded about a
// vulnerability for the components it affects. A state is part of a VEX statement.
const (
	// AnalysisResolved says that the vulnerability has been remediated.
	AnalysisResolved = "resolved"
	// AnalysisResolvedWithPedigree says that it has been remediated and that the
	// pedigree of the component documents the change.
	AnalysisResolvedWithPedigree = "resolved_with_pedigree"
	// AnalysisExploitable says that the vulnerability can be exploited.
	AnalysisExploitable = "exploitable"
	// AnalysisInTriage says that the vulnerability is being investigated.
	AnalysisInTriage = "in_triage"
	// AnalysisFalsePositive says that the vulnerability was identified falsely.
	AnalysisFalsePositive = "false_positive"
	// AnalysisNotAffected says that the component is not affected by the vulnerability.
	AnalysisNotAffected = "not_affected"
)

// Analysis is the analysis a CycloneDX document carries for a vulnerability: the VEX
// statement of its producer. Its JSON form is the one of the document.
type Analysis struct {
	// State is the state literal, one of the Analysis constants for a document that
	// keeps to the specification. It is returned as the document writes it.
	State string `json:"state,omitempty"`
	// Justification is why the component is not affected, for example
	// "code_not_reachable"; "" when the document gives none.
	Justification string `json:"justification,omitempty"`
	// Response is what the producer does about the vulnerability, for example
	// "will_not_fix" or "workaround_available".
	Response []string `json:"response,omitempty"`
	// Detail is the free text of the analysis.
	Detail string `json:"detail,omitempty"`
	// FirstIssued and LastUpdated are when the analysis was first made and last
	// changed (CycloneDX 1.5 and later). Zero when the document gives none, or
	// something that is no RFC 3339 instant.
	FirstIssued time.Time `json:"firstIssued,omitzero"`
	LastUpdated time.Time `json:"lastUpdated,omitzero"`
}

// clone returns a copy that shares nothing with a; nil for nil.
func (a *Analysis) clone() *Analysis {
	if a == nil {
		return nil
	}
	copied := *a
	copied.Response = slices.Clone(a.Response)
	return &copied
}

// analysisOf returns the analysis of a vulnerability, nil when it has none: an analysis
// member that says nothing is none.
func analysisOf(v *vulnerability) *Analysis {
	read := &v.Analysis
	if read.State == "" && read.Justification == "" && read.Detail == "" && len(read.Response) == 0 && read.FirstIssued == "" && read.LastUpdated == "" {
		return nil
	}
	return &Analysis{
		State:         read.State,
		Justification: read.Justification,
		Detail:        read.Detail,
		Response:      slices.Clone(read.Response),
		FirstIssued:   instant(read.FirstIssued),
		LastUpdated:   instant(read.LastUpdated),
	}
}

// instant reads an RFC 3339 instant. Zero for what is none.
func instant(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// AnalysedFinding is a vulnerability finding with the analysis its document carries for
// it.
type AnalysedFinding struct {
	scan.VulnerabilityFinding
	// Analysis is the analysis of the vulnerability, nil when the document has none
	// for it. A vulnerability that affects several components has one analysis; every
	// finding carries a copy of its own.
	Analysis *Analysis
	// Within is the component the affected component is part of: the one it is nested
	// in, else the one the document is about (metadata.component). Of it the bom-ref,
	// the name, the version and the package URL are read. Nil when the document names
	// neither, and for a finding about the component the document is about. It is what
	// a VEX statement calls the product, where the affected component is the
	// subcomponent.
	Within *Component
}

// AnalysisOption configures [ParseVulnerabilitiesWithAnalysis].
type AnalysisOption func(*parseOptions)

// AllowMissingVersions makes a vulnerability that affects a component without a version
// a finding with an empty PackageVersion, where the document is refused otherwise. It
// is for producers that find components they cannot tell the version of; the caller
// decides what such a finding is reported as.
func AllowMissingVersions() AnalysisOption {
	return func(o *parseOptions) { o.versionless = true }
}

// IncludeUnrated makes a vulnerability with neither a score nor a severity a finding,
// with a nil CVSSScore and an empty Severity, where it is counted as skipped otherwise.
// It is for documents that are read for their analyses and rate nothing: a VEX document
// that only says what was concluded about vulnerabilities another document lists.
func IncludeUnrated() AnalysisOption {
	return func(o *parseOptions) { o.unrated = true }
}

// ParseVulnerabilitiesWithAnalysis reads a CycloneDX JSON document like
// [ParseVulnerabilities] and returns, beside every finding, the analysis the document
// carries for its vulnerability. It is for producers whose findings are triaged at
// their source, where the triage is reported with the finding instead of deciding
// whether there is one.
//
// It keeps to the rules of [ParseVulnerabilities], with one difference: a vulnerability
// whose analysis state is not_affected is a finding as well, with its analysis. What the
// analysis means for the finding is the caller's to decide. For a document without
// analyses, in which every affected component has a version, both functions return the
// same findings.
//
// skipped counts as for [ParseVulnerabilities]; with [IncludeUnrated] it only counts the
// vulnerabilities that name no affected component.
func ParseVulnerabilitiesWithAnalysis(r io.Reader, opts ...AnalysisOption) (findings []AnalysedFinding, skipped int, err error) {
	var (
		analyses []*Analysis
		within   []*Component
	)
	options := parseOptions{analyses: &analyses, within: &within}
	for _, opt := range opts {
		opt(&options)
	}
	plain, skipped, err := parseVulnerabilities(r, options)
	if err != nil {
		return nil, 0, err
	}
	if len(plain) == 0 {
		return nil, skipped, nil
	}
	findings = make([]AnalysedFinding, len(plain))
	for i := range plain {
		findings[i] = AnalysedFinding{VulnerabilityFinding: plain[i], Analysis: analyses[i], Within: within[i]}
	}
	return findings, skipped, nil
}
