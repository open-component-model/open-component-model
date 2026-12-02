// Package legacy serves the HTTP surface of odg-core, the Python service Open Delivery
// Gear replaces, from the new model: the routes the ported dashboard, odg-client and the
// Python extensions call, under the paths and with the wire shapes of odg-core at commit
// d8aa2fcb7dd97fdac1db52d1fd9b1a8ccf7949ed.
//
// The package translates and nothing else. What a principal may see or change, what a
// finding is categorised as, which rescoring applies and what is scanned is decided by
// the domain services (package service), the triage library and the store; the handlers
// read requests in the shapes odg-core reads, call those, and write what they return in
// the shapes the Python serialisers write:
//
//   - an artefact is a ComponentArtefactId, an entry the ArtefactMetadata envelope
//     (artefact, meta, data, discovery_date, allowed_processing_time), with null where
//     odg-core has None and snake_case members; the compliance summary and the component
//     routes use the camelCase members odg-core uses there;
//   - an error is answered the way aiohttp answers one: the status and a plain text;
//   - instants are written as RFC 3339 in UTC and read in every form Python's
//     datetime.fromisoformat reads, an instant without offset being UTC.
//
// The envelope, and what an entry in it is to the service (a finding of a usage, scan
// information, a rescoring, or an entry that is kept as it is, under which key), are
// those of the package importer/legacymodel, which maps the rows of an imported odg-core
// database with the same rules.
//
// odg-core knows no tenants; here a usage, its assessments and the rescorings that
// decide them belong to one. Every route takes the query parameter tenant, every entry
// that is answered carries the member tenant, and an entry that is sent may carry it.
// What the parameter selects is said with each handler, the rules are in tenants.go.
//
// A few things the services do not offer are done on the store here, each behind one
// function that checks the roles of the caller first: single findings, scan information
// and metadata of other datatypes that are uploaded. They are listed in uploads.go.
//
// Routes of odg-core that are not listed in Mount are not provided; the features that
// would make the dashboard call them are reported as unavailable.
package legacy
