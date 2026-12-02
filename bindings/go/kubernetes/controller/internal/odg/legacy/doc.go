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
// A few things the services do not offer are done on the store here, each behind one
// function that checks the role and the tenant of the principal first: single findings,
// scan information and metadata of other datatypes that are uploaded (uploads belong to
// no tenant). They are listed in uploads.go.
//
// Routes of odg-core that are not listed in Mount are not provided; the features that
// would make the dashboard call them are reported as unavailable.
package legacy
