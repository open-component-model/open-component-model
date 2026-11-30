// Package grype scans with Grype (https://github.com/anchore/grype): a [Scanner] that
// runs the grype command-line tool and reports its vulnerability findings.
//
// The scanner needs the grype executable and the vulnerability database Grype
// downloads. It never lets Grype download anything during a scan.
// [Scanner.RefreshDB] downloads the database, [Scanner.Run] keeps it fresh, and
// without a database, or with one that is older than Grype accepts, the scanner is not
// ready.
//
// One unit is scanned at a time: an SBOM document, one image of an OCI layout, an
// unpacked archive or a file. A multi-platform image is scanned platform by platform,
// and a failure on any platform fails the scan.
//
// For content, the component inventory Grype took is part of the result as CycloneDX,
// and the findings of the result are those Grype reports for that inventory, not those
// it reports for the content: matching its own inventory, Grype finds everything it
// found in the content and at times more. Reporting the findings of the inventory makes
// a later scan of that inventory give the findings of the content scan with the
// database of that moment, so that findings change only when the database does.
package grype
