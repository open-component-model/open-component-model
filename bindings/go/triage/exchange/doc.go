// Package exchange turns assessed findings into the standard formats they are exchanged
// in: a CycloneDX BOM with vulnerabilities and their analysis ([CycloneDX]), an OpenVEX
// document ([OpenVEX]) and a SARIF log ([SARIF]). It is the one place that says what a
// finding and its assessment are in each of them.
//
// The input is the same for every format: resources with the findings scanners reported
// for them and what triage made of each ([Result], [Finding]). A local scan fills it
// from what it just scanned, a service from what it has stored.
//
// # The state of a finding
//
// What triage decided about a finding is told in the terms of VEX, and from there in the
// terms of each format (the CycloneDX column is vex.CycloneDXAnalysis):
//
//	assessment                                    VEX status           CycloneDX state
//	a rescoring decides, effective value 0        not_affected         the same, or false_positive when the
//	                                                                   justification is component_not_present
//	a rescoring decides, effective value above 0  affected             exploitable
//	an external assessment was applied,           fixed                resolved
//	  meaning fixed
//	an external assessment was applied,           not_affected         the same
//	  meaning not_affected or suppressed
//	anything else: nobody decided                 under_investigation  in_triage
//
// The justification of the rescoring is the justification of a not_affected statement;
// its comment is the impact statement, and the detail of the analysis.
//
// # What has no member in a format
//
// Values a format has no member for are written as properties whose names start with
// PropertyPrefix: properties of the vulnerability and of the components in CycloneDX,
// members of the property bags in SARIF. OpenVEX takes no members beyond its own (its
// schema forbids them): there the same values are listed in the status notes of a
// statement, as text.
//
// Reading goes through the format packages: vex.Read and Document.RescoringsFor turn
// VEX documents into rescorings, [SARIFReport] turns a SARIF log into a scan report.
package exchange
