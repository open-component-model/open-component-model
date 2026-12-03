// Package blackduck scans SBOMs with a Black Duck server: it is the driver of the
// scanner "blackduck", a [scan.Scanner] with a [scan.ChangeFeed] that is a
// [scan.AssessmentWriter] as well.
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
// # Where the findings are read from
//
// Black Duck says what it knows about a project version in two places, and a scan
// reads both.
//
// The list of vulnerable components, in Black Duck's own JSON, is the complete one:
// every vulnerability of every component version, with its remediation, who set it
// and when. It decides which findings a scan reports, what they are called, and their
// assessment, including whether a person or automation set it.
//
// The SBOM report of the version is a CycloneDX document, the standard format, and is
// read by the one reader of CycloneDX there is,
// ocm.software/open-component-model/bindings/go/scan/cyclonedx. For the vulnerabilities
// it lists it says more than the list: the rating with its CVSS vector, and advisories.
// A finding takes those from the report. The report is no list of findings, though:
// Black Duck leaves out what is remediated as ignored or duplicate (on some versions
// also what is new), and everything when its SBOM template says so. What the report
// leaves out is reported as the list says it.
//
// A scan does without the report when Black Duck cannot write it (a server that does
// not know the call, a report that fails or takes longer than reportTimeout, a
// document that cannot be read) and says so in the details of its report, under
// [DetailReportFallback]. With report "none" in the configuration the report is never
// asked for.
//
// A scan returns no SBOM. Black Duck is given SBOMs, the scanner contract has a result
// for an SBOM target carry none, and the BOM Black Duck would write is the SBOM it was
// given without the components it does not know: nothing a later scan could use
// better than what the caller already stores.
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
// # Writing decisions back
//
// [Scanner.WriteAssessments] sets the remediation of vulnerabilities at Black Duck:
// status and comment, for every origin a component version has in the BOM. The scanner
// declares that in its capabilities; whether it is used is the caller's configuration.
// A state that was written carries the marker of the caller at the beginning of its
// comment ([scan.WrittenAssessmentPrefix]) and is reported as set by automation when
// it is read back, so that it is never taken for the decision of a person at Black
// Duck. The scanner keeps no memory of what it wrote: it compares what it is asked to
// write with what Black Duck holds, writes when they differ, and so replaces what a
// person set there whenever the caller sends a decision again.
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
