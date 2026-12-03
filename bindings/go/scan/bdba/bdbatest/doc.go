// Package bdbatest is a BDBA server (Black Duck Binary Analysis) for tests: an
// [httptest.Server] that keeps products with their components, vulnerabilities, licences
// and triages in memory and serves them the way a BDBA server does, as far as the
// scanner of ocm.software/open-component-model/bindings/go/scan/bdba goes.
//
// It follows what is known of the REST API from the client the former Open Delivery
// Gear used, from an analysis result of a real server that is public, and, for the
// reports and the triages that are written, from the OpenAPI document BDBA publishes
// of its newer API; no real server was at hand when it was written. What it keeps to:
//
//   - Every request needs the API token as bearer token; the answer is 401 without it.
//   - An upload (PUT /api/upload/<name>) is the content as the body of the request,
//     with the group in the header "Group" and custom data attributes in headers
//     "META-<NAME>". It is answered at once with the id of the product it became; a
//     name of more than 241 bytes is answered 500, as on a real server.
//   - Custom data attributes are kept under names in upper case with underscores,
//     whatever the header spelled; an attribute set to nothing is removed.
//   - A product is analysed over time: it is "B" (busy) and then "R" (ready), or "F"
//     (failed) with a reason. Time is counted in questions asked, not in seconds
//     ([WithProcessing]), so tests do not depend on a clock. A busy product is served
//     without components.
//   - The products of a group are listed page by page (GET /api/apps/<group>/); a page
//     names the URL of the next one. The q parameter (meta:NAME=VALUE …) matches values
//     that merely contain what is asked for, so a client has to compare.
//   - An analysis (GET /api/product/<id>/) is served in the shape a real server was
//     seen to use: some members are named with dashes ("rescan-possible",
//     "fail-reason"), scores are strings, a score BDBA lacks is "0", instants have no
//     zone. [WithSnakeCaseNames] serves the other spelling a server may use.
//   - A vulnerability lists its triages. The triage of a person ([Server.Triage]) is
//     modified at the time it is made. Nothing announces a triage or a change of what
//     BDBA knows.
//   - A product can be marked stale ([Server.MarkStale]); POST /api/product/<id>/rescan
//     analyses it again when the server still has its content, and is answered 400
//     otherwise.
//   - A report of a product is asked for (POST /api-v2/products/<id>/report), made over
//     time ([WithReportProcessing]), asked about (GET /api-v2/reports/<id>), downloaded
//     (GET /api-v2/reports/<id>/download) and deleted (DELETE /api-v2/reports/<id>).
//     Every request there has to name the media type of its answer, as the newer API
//     asks. A report holds the product as the server knew it when the report was asked
//     for.
//   - The report "CYCLONEDX" is a CycloneDX document the server writes from the state
//     of the product: its components with their licences, and the vulnerabilities of
//     the versions that were found, with a rating per score. The report
//     "VEX_TRIAGES_CYCLONEDX" holds a vulnerability with an analysis per triaged
//     vulnerability, and per vulnerability BDBA remediated on its own
//     ([Server.Remediate]).
//   - Triages are listed, recorded, changed and removed through the newer API (GET and
//     POST /api-v2/triages, PATCH and DELETE /api-v2/triages/<id>), with the media
//     type of the answer named by the request. A request names the reason of a triage
//     in words ("OTHER") and an answer by the literal the older format uses ("OT"); a
//     triage is answered without an id of its own, which is the end of the link it
//     has to itself. The list is sorted with the newest first, takes the filters
//     product (triages that are for that product alone), scope and vulnId, and says
//     how many triages there are. A triage that is recorded this way is for one
//     product (the scope "SCAN"; the server refuses any other), is added to those the
//     vulnerability has, is recorded under [APIUser] and is the one changed last.
//     [Server.Triages] returns what a product holds.
//
// What a real server writes into those documents is not known: how it names components,
// whether it lists vulnerabilities of other versions, where its analyses are, which
// state it exports for a reason, whether an analysis says a time. The server has an
// option for each of them ([WithHistoricalInExport], [WithAnalysisInExport],
// [WithDetachedTriageReport], [WithAnalysisTimes], [Triage.State]), and
// [Server.ReportsHold] serves a document a test brings. [WithoutAPIv2] and
// [WithoutTriageReport] are servers that do not have the reports at all; the former
// has no triages to write either. Neither is it known whether a real server keeps a
// second triage for a vulnerability of a product that has one for that product, how
// long a description it takes ([WithDescriptionLimit]) and whether its list filters as
// described ([WithUnfilteredTriages]).
//
// A test starts a server with [New], says what BDBA finds with [Server.SetComponents],
// points a scanner at [Server.URL] with [Server.APIToken] and [Server.Group] and then
// changes the state of the server through its methods.
package bdbatest
