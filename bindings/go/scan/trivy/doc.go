// Package trivy scans with Trivy (https://trivy.dev): a [Scanner] that runs the trivy
// command-line tool and reports its vulnerability findings.
//
// The scanner needs the trivy executable and two databases Trivy downloads: the
// vulnerability database and the Java index database. It never lets Trivy download
// anything during a scan. [Scanner.RefreshDB] downloads the databases, [Scanner.Run]
// keeps them fresh, and until both are there the scanner is not ready.
//
// One run of trivy scans one unit: an SBOM document, one image of an OCI layout, an
// unpacked archive or a file. A multi-platform image is scanned platform by platform,
// and a failure on any platform fails the scan. For content, the component inventory
// Trivy took is part of the result as CycloneDX; scanning that inventory later gives
// the findings a scan of the content would give with the database of that moment.
package trivy
