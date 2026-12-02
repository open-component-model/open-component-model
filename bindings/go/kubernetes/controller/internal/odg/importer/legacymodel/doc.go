// Package legacymodel reads entries of odg-core's data model: the rows of its table
// artefact_metadata, which are the envelopes of its API (artefact, meta, data,
// discovery_date, allowed_processing_time), and says what each of them is in the model
// of the Open Delivery Gear service: a finding of a usage, scan information, a triage
// decision, or an entry that is kept as it is.
//
// The package only maps. It reads no database and writes none; every rule about
// findings, subjects, scopes and processing times comes from the triage library. What it
// ports from odg-core is named with the file and the lines of the commit
// d8aa2fcb7dd97fdac1db52d1fd9b1a8ccf7949ed it was ported from.
//
// An entry that cannot be mapped is refused with a [SkipError] whose reason is one
// of a few fixed texts, so that a caller can count by it.
package legacymodel
