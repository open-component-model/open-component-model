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
// of its components and their licences.
//
// What BDBA says about a product in its own format is read too, for what the export
// does not say: whether the analysis is done, failed or stale; which vulnerabilities
// affect other versions of a component only; and the triages people recorded, with
// their reasons, who recorded them and when.
//
// The assessment of a vulnerability is the triage that was changed last, and its
// status the reason literal BDBA keeps the triage under ("OT", "MI", …). That is the
// one literal a triage is read and written with, on a server with the export and on
// one without. BDBA exports the triages as VEX statements as well, in a document of
// their own, with a state for each; the scanner reads that document for what BDBA
// concluded on its own: a vulnerability nobody is on record for that BDBA exports as
// not affected is a finding with the state of that analysis as its status, and no
// decision of a person. The analysis BDBA exports for a triage of a person is kept in
// the raw form of the assessment.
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
// used; the export is made of the reports of the newer API of BDBA, and triages are
// written through that API, as its OpenAPI document describes them. No server was at
// hand when either was written, see the type for what it keeps to.
//
// # Writing triages
//
// The scanner writes triage decisions that were made elsewhere to BDBA
// ([Scanner.WriteAssessments]): it is a [scan.AssessmentWriter] and says so in its
// capabilities. A decision becomes a triage of its own in every product of the
// artifact, one per platform, that has the vulnerability. The reason of that triage is
// the status of the decision, a reason literal BDBA can be written ([WritableReasons]),
// and its description the comment of the decision, which begins with
// [scan.WrittenAssessmentPrefix]. A decision that is taken back removes those triages.
//
// Three rules bound what a write can do in BDBA:
//
//   - A triage is for one product (the scope BDBA calls "scan"). The scanner writes no
//     triage for a group, a file name, file content or the account: such a triage
//     would apply to artifacts nobody decided about.
//   - The scanner changes and removes only triages whose description begins with
//     [scan.WrittenAssessmentPrefix], which are its own. What a person recorded in
//     BDBA stays as it is: a decision is recorded beside it, and taking the decision
//     back leaves the triage of the person, which the next scan then reports again.
//   - BDBA is read before it is written, and a decision it holds already is not
//     written again. Whether a decision is to be written although a person recorded
//     something else since is the caller's to say: the scanner keeps no history.
//
// A scan reports a triage the scanner wrote as the assessment of the finding, with the
// reason as its status and as set by automation ([ODGCommentPattern]): it is never
// taken for a decision of a person.
//
// Triages are written through the newer API of BDBA (POST, PATCH and DELETE below
// /api-v2/triages), not through the call the former Open Delivery Gear set its triages
// with (PUT /api/triage/vulnerability/): nothing that is known of the older API
// removes a triage, and the newer one lists the triages of a product with the ids a
// change and a removal need. A server without the newer API cannot be written to; the
// write is refused as unsupported then ([ErrNoTriageAPI]).
//
// The scanner service is configured by
// ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1, and
// ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest is a BDBA server for
// tests.
package bdba
