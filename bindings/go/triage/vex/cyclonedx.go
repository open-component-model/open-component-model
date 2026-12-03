package vex

import (
	"bytes"
	"fmt"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Justifications of the analysis of a CycloneDX vulnerability
// ("impactAnalysisJustification").
const (
	cdxCodeNotPresent               = "code_not_present"
	cdxCodeNotReachable             = "code_not_reachable"
	cdxRequiresConfiguration        = "requires_configuration"
	cdxRequiresDependency           = "requires_dependency"
	cdxRequiresEnvironment          = "requires_environment"
	cdxProtectedByCompiler          = "protected_by_compiler"
	cdxProtectedAtRuntime           = "protected_at_runtime"
	cdxProtectedAtPerimeter         = "protected_at_perimeter"
	cdxProtectedByMitigatingControl = "protected_by_mitigating_control"
)

// CycloneDXAnalysis returns the state and the justification the analysis of a CycloneDX
// vulnerability has for a VEX status and justification:
//
//	not_affected, component_not_present                              false_positive
//	not_affected, vulnerable_code_not_present                        not_affected, code_not_present
//	not_affected, vulnerable_code_not_in_execute_path                not_affected, code_not_reachable
//	not_affected, vulnerable_code_cannot_be_controlled_by_adversary  not_affected, requires_environment
//	not_affected, inline_mitigations_already_exist                   not_affected, protected_by_mitigating_control
//	not_affected without justification                               not_affected
//	affected                                                         exploitable
//	fixed                                                            resolved
//	under_investigation                                              in_triage
//
// CycloneDX has no justification for a component that is not there: it says that such a
// vulnerability was identified falsely, which is a state. Every pair maps to an analysis
// that FromCycloneDXAnalysis maps back to it. An unknown status has no state.
func CycloneDXAnalysis(status Status, justification triage.Justification) (state, cdxJustification string) {
	switch status {
	case StatusNotAffected:
		switch justification {
		case triage.JustificationComponentNotPresent:
			return cyclonedx.AnalysisFalsePositive, ""
		case triage.JustificationVulnerableCodeNotPresent:
			return cyclonedx.AnalysisNotAffected, cdxCodeNotPresent
		case triage.JustificationVulnerableCodeNotInExecutePath:
			return cyclonedx.AnalysisNotAffected, cdxCodeNotReachable
		case triage.JustificationVulnerableCodeCannotBeControlledByAdversary:
			return cyclonedx.AnalysisNotAffected, cdxRequiresEnvironment
		case triage.JustificationInlineMitigationsAlreadyExist:
			return cyclonedx.AnalysisNotAffected, cdxProtectedByMitigatingControl
		default:
			return cyclonedx.AnalysisNotAffected, ""
		}
	case StatusAffected:
		return cyclonedx.AnalysisExploitable, ""
	case StatusFixed:
		return cyclonedx.AnalysisResolved, ""
	case StatusUnderInvestigation:
		return cyclonedx.AnalysisInTriage, ""
	default:
		return "", ""
	}
}

// FromCycloneDXAnalysis returns the VEX status and justification the analysis of a
// CycloneDX vulnerability stands for:
//
//	resolved, resolved_with_pedigree   fixed
//	exploitable                        affected
//	in_triage                          under_investigation
//	false_positive                     not_affected, component_not_present
//	not_affected                       not_affected, with the justification
//	  code_not_present                   vulnerable_code_not_present
//	  code_not_reachable                 vulnerable_code_not_in_execute_path
//	  requires_configuration, requires_dependency, requires_environment
//	                                     vulnerable_code_cannot_be_controlled_by_adversary
//	  protected_by_compiler, protected_at_runtime, protected_at_perimeter,
//	  protected_by_mitigating_control    inline_mitigations_already_exist
//	  none, or any other                 none
//
// The nine justifications of CycloneDX are finer than the five of VEX: which of them it
// was is lost. It reports false for a state CycloneDX does not define, and for none.
func FromCycloneDXAnalysis(state, cdxJustification string) (Status, triage.Justification, bool) {
	switch state {
	case cyclonedx.AnalysisResolved, cyclonedx.AnalysisResolvedWithPedigree:
		return StatusFixed, "", true
	case cyclonedx.AnalysisExploitable:
		return StatusAffected, "", true
	case cyclonedx.AnalysisInTriage:
		return StatusUnderInvestigation, "", true
	case cyclonedx.AnalysisFalsePositive:
		return StatusNotAffected, triage.JustificationComponentNotPresent, true
	case cyclonedx.AnalysisNotAffected:
	default:
		return "", "", false
	}
	switch cdxJustification {
	case cdxCodeNotPresent:
		return StatusNotAffected, triage.JustificationVulnerableCodeNotPresent, true
	case cdxCodeNotReachable:
		return StatusNotAffected, triage.JustificationVulnerableCodeNotInExecutePath, true
	case cdxRequiresConfiguration, cdxRequiresDependency, cdxRequiresEnvironment:
		return StatusNotAffected, triage.JustificationVulnerableCodeCannotBeControlledByAdversary, true
	case cdxProtectedByCompiler, cdxProtectedAtRuntime, cdxProtectedAtPerimeter, cdxProtectedByMitigatingControl:
		return StatusNotAffected, triage.JustificationInlineMitigationsAlreadyExist, true
	default:
		return StatusNotAffected, "", true
	}
}

// cycloneDXAuthor is the author of a document made from a CycloneDX document: who made
// the analyses is not something the document is read for.
const cycloneDXAuthor = "CycloneDX document"

// FromCycloneDX reads a CycloneDX JSON document as the VEX document that says the same:
// one statement per vulnerability that carries an analysis and per component it
// affects.
//
//   - The status and the justification are the ones FromCycloneDXAnalysis gives the
//     analysis; a vulnerability without analysis, or with a state CycloneDX does not
//     define, makes no statement.
//   - The product is the component the affected component is part of: the one it is
//     nested in, else the one the document is about (metadata.component), named by its
//     package URL, else its bom-ref, else its name. The affected component is the
//     subcomponent (PackageComponent). Where the document names nothing the affected
//     component is part of, it is the product itself.
//   - The detail of the analysis is the impact statement of a statement that says
//     not_affected, the action statement of one that says affected, and the status notes
//     of any other.
//   - The timestamp is when the analysis was last updated, else first issued.
//
// The document is identified by the serial number of the CycloneDX document, its
// timestamp is the one of that document, and its author is not known: where the
// CycloneDX document has no serial number or no timestamp, the result is a document to
// read and not one that can be written. A CycloneDX VEX that refers to the components
// of another document (BOM-Link) cannot be read: a vulnerability must affect components
// the document itself lists.
func FromCycloneDX(doc []byte) (*Document, error) {
	header, ok := cyclonedx.ReadHeader(doc)
	if !ok {
		return nil, fmt.Errorf("%w: it does not say that it is CycloneDX", ErrNotVEX)
	}
	findings, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(doc),
		// A document that is read for its analyses need neither rate the
		// vulnerabilities nor know the versions of what they affect.
		cyclonedx.IncludeUnrated(), cyclonedx.AllowMissingVersions())
	if err != nil {
		return nil, err
	}

	document := &Document{
		Context:    Context,
		ID:         header.SerialNumber,
		Author:     cycloneDXAuthor,
		Timestamp:  header.Timestamp,
		Version:    max(header.Version, 1),
		Statements: make([]Statement, 0, len(findings)),
	}
	for i := range findings {
		finding := &findings[i]
		if finding.Analysis == nil {
			continue
		}
		status, justification, ok := FromCycloneDXAnalysis(finding.Analysis.State, finding.Analysis.Justification)
		if !ok {
			continue
		}
		statement := Statement{
			Vulnerability: Vulnerability{Name: finding.CVE, Description: finding.Summary, Aliases: finding.Aliases},
			Status:        status,
			Justification: justification,
			Timestamp:     finding.Analysis.LastUpdated,
		}
		if statement.Timestamp.IsZero() {
			statement.Timestamp = finding.Analysis.FirstIssued
		}
		switch status {
		case StatusNotAffected:
			statement.ImpactStatement = finding.Analysis.Detail
		case StatusAffected:
			statement.ActionStatement = finding.Analysis.Detail
		case StatusFixed, StatusUnderInvestigation:
			statement.StatusNotes = finding.Analysis.Detail
		}

		affected := PackageComponent(finding.PackageName, finding.PackageVersion, finding.PURL)
		if within := finding.Within; within != nil {
			product := Product{Subcomponents: []Component{affected}}
			switch {
			case within.PURL != "":
				product.ID = within.PURL
				product.Identifiers = map[string]string{IdentifierPURL: within.PURL}
			case within.BOMRef != "":
				product.ID = within.BOMRef
			default:
				product.ID = within.Name
			}
			statement.Products = []Product{product}
		} else {
			statement.Products = []Product{{Component: affected}}
		}
		document.Statements = append(document.Statements, statement)
	}
	return document, nil
}
