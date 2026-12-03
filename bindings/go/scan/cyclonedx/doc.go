// Package cyclonedx reads the CycloneDX JSON documents scanners produce and writes
// CycloneDX documents of its own.
//
// Reading turns the vulnerabilities of a document into findings and reduces a document
// to its component inventory, the SBOM. It reads only what it needs and holds no model
// of what it reads: a document is processed as a stream, so that its size is bounded by
// the scanner, not by this package.
//
// Writing ([BOM]) goes the other way: an inventory with the vulnerabilities that affect
// it and what was concluded about each (the analysis, which makes the document a VEX
// document). What a BOM writes, [ParseVulnerabilitiesWithAnalysis] reads back.
package cyclonedx
