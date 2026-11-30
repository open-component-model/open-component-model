// Package license reports the licences of the packages of an artifact: a [Scanner] that
// reads SBOMs and turns every licence a package is under into a finding of type
// [scan.FindingTypeLicense].
//
// The scanner needs no tool, no database and no content: it is given the SBOMs another
// scanner stored for an artifact, or the ones attached to it, as CycloneDX or SPDX JSON.
// It states facts and knows no policy. Which licences matter is decided by the triage
// policy, which categorises a finding by the name of its licence; a licence no
// categorisation selects is recorded and not reported.
//
// The licences of an artifact do not change, so a scanner service of this package is
// asked once per artifact.
package license
