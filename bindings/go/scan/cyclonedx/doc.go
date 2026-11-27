// Package cyclonedx reads the CycloneDX JSON documents scanners produce: it turns the
// vulnerabilities of a document into findings and reduces a document to its component
// inventory, the SBOM.
//
// It reads only what it needs and holds no CycloneDX model: a document is processed as a
// stream, so that its size is bounded by the scanner, not by this package.
package cyclonedx
