// Package importer brings the data of an odg-core installation into the database of
// the Open Delivery Gear service: the rows of its table artefact_metadata, once.
//
// # What a row becomes
//
// What a row is says the package legacymodel; where it goes says this table.
//
//   - finding/*: a usage (a resource row of origin "import", of the kind of the row,
//     with an empty component version when the row has none) linked to an artifact, and
//     a finding of that artifact with the data of the row as it is, severity included.
//     First and last seen are the creation and the last update of the row; its
//     discovery date, else the day it was created, is the first discovery in the lineage
//     of the usage unless an earlier one is recorded. A row no triage policy can ever
//     categorise, or without a key, is left out.
//   - meta/artefact_scan_info: a succeeded scan of kind "upload" in the scan history, at
//     the time of the last update of the row, and the scan state of the artifact with
//     that datasource.
//   - rescorings: a rescoring of no tenant, with the scope the coordinates of the row
//     give it, the subject triage derives from its reduced finding, its author and the
//     instant it was made.
//   - compliance/snapshots: left out.
//   - everything else: kept as it is (legacy_metadata), under the id of its key.
//
// Two rescorings are duplicates when they are of the same tenant and say the same:
// finding type, subject, scope with the coordinates it binds, severity, comment, allowed
// processing time, due date and the instant they were made. Of duplicates the first in
// the order of the legacy primary key is imported; one the service holds already,
// revoked or not, is not imported again.
//
// # How it runs
//
// An import is one operation of kind legacy_import whose subject is the fingerprint of
// the source ([Source.Fingerprint]). It has three phases, and the position in each is
// the cursor of the operation:
//
//  1. rows: the legacy table is read in three passes (rescorings, scan information,
//     everything else), each in the order of its primary key and a batch at a time, by
//     the key of the last row read. The cursor is
//     {"phase": "rows", "pass": "rescorings" | "scan_infos" | "entries", "last_id": <key>}.
//  2. reassess: every finding is assessed in every usage, with the cause "upload", a
//     batch of pairs at a time. The cursor is
//     {"phase": "reassess", "resource_id": <id>, "finding_id": <id>}.
//  3. legacy_effective: for every imported finding the effective state it had in
//     odg-core is recorded as an import.legacy_effective event ([LegacyEffective]). The
//     cursor is {"phase": "legacy_effective", "last_id": <key>}.
//
// The cursor also carries the counts of what was done so far ("counts"), and is
// {"phase": "done"} in the end.
//
// A batch is one transaction of the service's database, and the cursor is advanced in
// it: what a batch wrote and the position after it are committed together or not at
// all. An import that was interrupted therefore continues after the last batch it
// committed, and every row is imported exactly once. While a process runs an import it
// holds the lease of the operation, and a second process is refused. The operation is
// taken by its subject: imports of different sources neither wait for each other nor
// take each other's operation.
//
// # Tenants
//
// odg-core knew no tenants. Every usage is imported as a usage of the empty tenant, and
// every rescoring as a rescoring of no tenant, which applies to the usages of every
// tenant: also to those a scan policy of a tenant creates later for the same resource.
// Such a usage is the tenant's own; the imported usage keeps its findings and its
// assessments beside it.
//
// A source that was imported is not imported again unless that is forced. A forced
// import goes over every row again under a new operation. Findings, scan information
// and rescorings the service holds as the rows have them are not written again; entries
// that are kept as they are, are replaced by themselves; the legacy effective states are
// recorded again, as of that import.
//
// # SQL
//
// The statements that read the legacy database are in this package (source.go): they
// are about a schema of odg-core, not of the service, and the connection they run on is
// read only. Everything the import writes, and everything it reads of the service's own
// database, goes through the methods of the store, as for every other part of the
// service.
package importer
