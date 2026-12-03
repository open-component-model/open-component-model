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
// rescorings from a file. A rescoring that says that a finding does not count can say why in the terms of VEX
// (Justification); the Assessment carries the justification of the rescoring that decided. The package vex turns
// VEX documents into rescorings, and the package exchange writes assessed findings as CycloneDX, OpenVEX and SARIF.
//
// # Writing decisions back
//
// Some sources keep a triage state of their own per finding, which they report with the finding (Policy.ExternalFor).
// A Policy may say that decisions made here are written back to such a source: an entry per source (WritebackSource,
// given to NewPolicy with WithWriteback) maps categorisations to the statuses of the source and names its status for
// a finding nobody decided about. The entries are part of the policy and of its Hash; a policy without any writes
// nothing back.
//
// A source holds one state per finding of an artifact, whoever uses the artifact. Policy.WritebackFor is the rule
// for what that state is to be, given the assessments the finding has in every usage of the artifact
// (WritebackUsage): a decision only when every usage has the finding rescored and all of those rescorings come to
// the same status of the source, and the undecided status in every other case. That way the decision of one user of
// an artifact never reaches another one through the source. The comment that goes with a decision
// (WritebackState.Comment) starts with scan.WrittenAssessmentPrefix, by which a state that was written back is told
// from one a person set at the source, and repeats what a rescoring says only when one and the same rescoring decides
// every usage. The package decides what is to be written; when it is written, and what is done when the source says
// something else afterwards, is the caller's.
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
