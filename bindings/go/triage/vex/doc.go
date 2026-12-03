// Package vex reads and writes VEX documents (Vulnerability Exploitability eXchange) and
// turns what they say into rescorings.
//
// Its model is OpenVEX 0.2.0 ([Document]): [Read] reads an OpenVEX document as it is and
// a CycloneDX document whose vulnerabilities carry an analysis as the OpenVEX document
// that says the same. [Document.Rescorings] and [Document.RescoringsFor] turn the
// statements that say "not affected" or "fixed" into candidates for rescorings; the scope
// they get is the caller's to give and is never taken from what a document names.
//
// The package also holds what the two formats and the triage library do not share and
// have to agree on: how a product is named for a resource ([ProductFor]), how a package
// is named ([PackageComponent]), and how the justifications of VEX map to the analysis
// of CycloneDX and back ([CycloneDXAnalysis], [FromCycloneDXAnalysis]).
package vex
