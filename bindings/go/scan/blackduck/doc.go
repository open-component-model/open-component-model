// Package blackduck scans SBOMs with a Black Duck server: it is the driver of the
// scanner "blackduck", a [scan.Scanner] with a [scan.ChangeFeed].
//
// Black Duck is not asked to look at content. It is given the SBOMs another scanner
// took of an artifact, and what it reports is what it knows about the components in
// them: their vulnerabilities, and for every vulnerability the remediation state people
// and Black Duck's own automation set there. That state is reported as the assessment
// of the finding ([scan.SourceAssessment]); what it means is decided by the triage
// policy of the caller, not here.
//
// # How artifacts are kept in Black Duck
//
// There is one Black Duck project ("odg" unless configured otherwise). An artifact is
// one version of it, named by the hexadecimal part of the sha256 digest of the
// artifact. The SBOMs of the platforms of an artifact are merged into one CycloneDX
// document ([cyclonedx.Merge]) that says it is about "<project>/<digest>", which is
// the name Black Duck gives the scan the import becomes. One document is imported per
// artifact, once: Black Duck attributes no vulnerability to a platform, so the report
// of a scan has one result without a platform, and a digest never changes, so a later
// scan reads what Black Duck says now and imports nothing.
//
// # What changes without a scan
//
// Black Duck learns about vulnerabilities on its own, and people change remediations
// there. [Scanner.Changes] returns the artifacts Black Duck announced changes for; it
// announces new and removed vulnerabilities, and nothing about remediations and
// scores. Those are seen when an artifact is scanned again, which the caller does
// periodically.
//
// The feed is read from a cursor, which is a time of this process's clock, while the
// notifications carry the time of the Black Duck server. Every read goes back by the
// feed overlap (feedOverlap of the configuration, ten minutes by default), which
// therefore has to exceed the difference between the two clocks: a server that is
// further behind than the overlap announces changes the feed never returns. A change
// is returned by every read within the overlap after it, and by none later.
//
// # The REST API
//
// [Client] is the only place that knows the REST API of Black Duck. Its calls follow
// the vendor's own clients and the public product documentation; see the type for the
// rules it keeps (media types, paging, rate limit, authentication).
//
// The scanner service is configured by
// ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1,
// and ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest is a
// Black Duck server for tests.
package blackduck
