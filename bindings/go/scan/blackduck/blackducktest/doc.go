// Package blackducktest is a Black Duck server for tests: an [httptest.Server] that
// keeps projects, versions, scans, vulnerable components with their remediation and
// notifications in memory and serves them the way a Black Duck server does, as far as
// the scanner of ocm.software/open-component-model/bindings/go/scan/blackduck goes.
//
// It follows what is known of the REST API from the vendor's own clients and the
// public product documentation; no real server was at hand when it was written. What
// it keeps to:
//
//   - A bearer token is obtained with the API token ("Authorization: token …") and
//     needed for everything but the version of the server. Tokens can be made to end
//     ([Server.ExpireTokens]); the answer is 401 then.
//   - Lists are paged with limit and offset and say their totalCount. The q filter
//     matches names that merely contain what is asked for, so a client has to compare.
//   - An import (POST /api/scan/data, multipart) creates project and version and is
//     answered 201 before anything is processed. The scan it becomes is named after
//     what the document says it is about (the name of its metadata.component), not
//     after anything the request says; a document of the same name replaces the scan
//     of the same version and is refused with 409 for another version.
//   - An import is processed over time: the scan is "STARTED" and then "SUCCESS", the
//     BOM of the version is "NOT_INCLUDED", "BUILDING" and then "SUCCESS" with regard
//     to the scan. Time is counted in questions asked, not in seconds
//     ([WithProcessing]), so tests do not depend on a clock. The vulnerable components
//     appear when the BOM is built, not before. An import without a component Black
//     Duck knows gets no BOM, and no status that ever says so.
//   - The status of a BOM and the vulnerable components are served in the shape of
//     "application/vnd.blackducksoftware.bill-of-materials-6+json" and only when that
//     media type is asked for. A real server answers other media types in other
//     shapes; this one refuses them with 406, so that a client that forgets the
//     header fails.
//   - A new vulnerable component has the remediation "NEW", created and updated at the
//     same instant by the user of the API token. A change by a person
//     ([Server.Remediate]) sets a later update time and the name of that person. No
//     notification follows a changed remediation.
//   - Notifications are created for vulnerabilities that are added to or removed from
//     a version ([Server.AddFinding], [Server.DropFinding]) and for every BOM that was
//     built, the latter of another type. The notification query needs dates with
//     milliseconds in UTC and ignores its filter parameter: a client has to tell the
//     types apart itself.
//
// A test starts a server with [New], says what Black Duck knows with
// [Server.SetFindings], points a scanner at [Server.URL] with [Server.APIToken] and
// then changes the state of the server through its methods.
package blackducktest
