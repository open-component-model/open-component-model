// Package triage provides finding categorisation, CVSS-based rescoring rules and rescoring scopes for assessing scan
// findings.
//
// It is the one place that decides what the effective state of a finding is. It knows neither where findings are
// stored nor how they are scanned: a command line tool and a service compose the same functions and differ only in
// where the rescorings and the policy come from.
//
// # From a scan report to an assessment
//
//   - Observations turns the report of a scanner (scan.Report) into the findings of an artifact, one Observation per
//     finding with the platforms that report it. ReportHash tells whether two reports say the same.
//   - A Policy, made by NewPolicy from finding configurations (Load, DefaultConfig) and external sources, says how
//     findings are categorised. Its Hash identifies it.
//   - Policy.Assess gives the Assessment of one finding in one usage (scan.Resource): the categorisation its source
//     reports, the categorisation that counts after the rescoring that applies (SelectRescoring) or an accepted
//     assessment of the finding's own source (Policy.ExternalFor), and the date it is due.
//
// # Matching rescorings
//
// A Rescoring is about a Subject (RescoringSubject) in a RescoringScope (ScopeFor). The subject of a finding
// (FindingSubject) carries every key of its package and every id of its issue, so that a rescoring keeps matching
// when another scanner names the package by its package URL or the issue by another id. LoadRescorings reads
// rescorings from a file.
//
// # Proposing rescorings
//
// A RuleSet derives the categorisation of a vulnerability from its CVSS vector (ParseCVSSv3, CVSSv3FromData) and
// the RiskProfile of the resource it was found in (RiskProfileFromLabels).
//
// # Formats
//
// The finding configuration, the data of findings and the keys built from them are the ones of odg-core, the
// implementation this package succeeds, so that its configurations and its data can be used as they are. The typed
// OCM configuration that carries a policy is in the package spec/config/v1alpha1.
package triage
