// Package bdba has content analysed by a BDBA server (Black Duck Binary Analysis,
// formerly Protecode SC): it is the driver of the scanner "bdba", a [scan.Scanner].
//
// BDBA looks at binaries. It is given the content of an artifact, unpacks it, and
// reports the components it recognises in it with their known vulnerabilities and
// their licences. People triage vulnerabilities in BDBA; a triage is reported as the
// assessment of the finding ([scan.SourceAssessment]), and what it means is decided by
// the triage policy of the caller, not here.
//
// # How artifacts are kept in BDBA
//
// BDBA keeps an upload as a product, in a group. The scanner keeps one product per
// artifact and platform, all in the one group of its configuration:
//
//   - An OCI image is uploaded once per platform, as a tar of the layers of that
//     platform's image, which BDBA unpacks layer by layer. Every platform of a
//     multi-platform image is analysed; attestation manifests are no images.
//   - An archive or a file is uploaded as it is, as one product.
//
// A product carries two custom data attributes it is found again by: [CustomDataDigest]
// with the digest of the artifact and [CustomDataPlatform] with the platform. Its name
// is for people who look at BDBA and tells the resource the upload was made for. A
// digest never changes: an artifact BDBA holds is not uploaded again, and a later scan
// reads what BDBA says about it now.
//
// # What is read of a product
//
// The findings of a product are read from what BDBA exports of it in CycloneDX, by the
// reader every CycloneDX document of a scanner is read with
// (ocm.software/open-component-model/bindings/go/scan/cyclonedx): the vulnerabilities
// of its components and their licences. The triage of a vulnerability is the analysis
// BDBA exports for it, a VEX statement, and its state is the status of the assessment.
// BDBA exports the triages as a document of their own; the scanner reads that as well.
// A vulnerability BDBA exports as not affected is a finding with that assessment.
//
// What BDBA says about a product in its own format is read too, for what the export
// does not say: whether the analysis is done, failed or stale; which vulnerabilities
// affect other versions of a component only; and who recorded a triage and when, which
// tells the triage of a person from what BDBA concluded on its own.
//
// A server without the export, a report BDBA fails to make or does not make in time,
// and a document that cannot be read do not fail a scan: the product is then reported
// from the format of BDBA itself, and the details of the report count the products
// that were ([DetailWithoutExport], [DetailWithoutTriageExport]).
//
// One reading of a product takes nine requests: its state, and for each of the two
// reports the request for it, a question for its state, the download and its removal.
// A report BDBA has not made when it is first asked about costs further questions, at
// waits that double up to the poll interval, until the report timeout of the client:
// with the defaults at most eight questions for a report. All requests share the rate
// limit of the client.
//
// # Scanning again without content
//
// The result of a content scan carries the document BDBA exports of the product,
// without its vulnerabilities. A caller that keeps the SBOMs of a scan and sends them
// back later, as an sbom target, gets the products of the artifact read again, with a
// fresh export: the documents are not read, they stand for "the artifact you know".
// SBOMs of an artifact BDBA holds nothing of are refused as unsupported
// ([ErrNoProduct]): BDBA cannot analyse an SBOM, so an artifact has to be scanned with
// its content once (scan mode "binary").
//
// # What changes without a scan
//
// BDBA learns about vulnerabilities on its own, and people triage there. Nothing
// announces either: the scanner has no change feed, and both are seen when an artifact
// is scanned again, which the caller does periodically. When BDBA has changed how it
// analyses, it marks a product as stale; the scanner then has it analysed again if
// BDBA still has the content.
//
// # Waiting for BDBA
//
// BDBA analyses an upload later, in minutes for an image. A scan uploads what is
// missing for every platform first and then waits for all of them, asking BDBA at the
// poll interval, for at most the scan timeout. A scan that runs out of time fails; the
// next one finds the products and goes on waiting. The scanner contract could hand
// such a scan back to the caller to ask for later, but the service the drivers are
// served by answers scans in one go, so this driver waits inside the scan.
//
// # The REST API
//
// [Client] is the only place that knows the REST API of BDBA. The calls that upload
// content and read a product are those of the client the former Open Delivery Gear
// used; the export is made of the reports of the newer API of BDBA, as its OpenAPI
// document describes them. No server was at hand when either was written, see the type
// for what it keeps to.
//
// # Writing triages
//
// The scanner only reads. What a later version needs to write a triage decision back
// is in place: every result names its products in the details of the report
// ([DetailProducts]), products are found by digest and platform, and a triage Open
// Delivery Gear writes is recognised by its description ([ODGCommentPattern]) and never
// taken for a decision of a person.
//
// The scanner service is configured by
// ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1, and
// ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest is a BDBA server for
// tests.
package bdba
