package bdba_test

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

// decided is the comment of the decisions the tests write.
const decided = scan.WrittenAssessmentPrefix + " rescoring 7f3c: not reachable"

// TestScannerKeepsTheWriterContract runs the conformance suite for writers against
// servers that export their triages differently: what is written is what the next scan
// reports, wherever BDBA exports an analysis for it and whether it does at all.
func TestScannerKeepsTheWriterContract(t *testing.T) {
	servers := []struct {
		name    string
		options []bdbatest.Option
	}{
		{name: "triages exported as a report of their own"},
		{name: "analyses exported with the product", options: []bdbatest.Option{bdbatest.WithAnalysisInExport(), bdbatest.WithoutTriageReport()}},
		{name: "no report of triages", options: []bdbatest.Option{bdbatest.WithoutTriageReport()}},
		{name: "a report of triages that points into the other report", options: []bdbatest.Option{bdbatest.WithDetachedTriageReport()}},
	}
	for _, server := range servers {
		t.Run(server.name, func(t *testing.T) {
			scantest.RunWriter(t, func(t *testing.T) scan.Scanner {
				t.Helper()
				fake := bdbatest.New(t, server.options...)
				// BDBA holds the artifact: a decision is about something that was scanned.
				fake.AddProduct("image_amd64", attributes(scantestHex, amd64), openssl, zlib, busybox, musl)
				fake.AddProduct("image_arm64", attributes(scantestHex, arm64), openssl, zlib)
				return connected(t, fake)
			}, scantest.NewFixtures(t), scantest.Writeback{Status: "OT"})
		})
	}
}

// vulnerability is the data of a vulnerability finding as a decision carries it.
func vulnerability(component, version, cve string) jsontext.Value {
	return jsontext.Value(fmt.Sprintf(`{"package_name":%q,"package_version":%q,"cve":%q,"cvss_score":9.8}`, component, version, cve))
}

// decision is a decision about a vulnerability: a triage with the given reason, and
// none for an empty one.
func decision(component, version, cve, reason string) scan.AssessmentDecision {
	d := scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Data: vulnerability(component, version, cve), Status: reason}
	if reason != "" {
		d.Comment = decided
	}
	return d
}

// written returns the triages the server holds for a product, as "component cve reason
// scope by: description".
func written(fake *bdbatest.Server, product int) []string {
	var triages []string
	for _, triage := range fake.Triages(product) {
		triages = append(triages, fmt.Sprintf("%s %s %s %s %s: %s", triage.Component, triage.CVE, triage.Reason, triage.Scope, triage.By, triage.Description))
	}
	return triages
}

// outcomes writes decisions for the artifact of the tests and returns what became of
// them.
func outcomes(t *testing.T, scanner *bdba.Scanner, decisions ...scan.AssessmentDecision) []scan.AssessmentResult {
	t.Helper()
	results, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, decisions)
	require.NoError(t, err)
	require.Len(t, results, len(decisions))
	return results
}

func results(outcomes ...scan.AssessmentOutcome) []scan.AssessmentOutcome { return outcomes }

// of returns the outcomes of results, without their messages.
func of(results []scan.AssessmentResult) []scan.AssessmentOutcome {
	got := make([]scan.AssessmentOutcome, len(results))
	for i, result := range results {
		got[i] = result.Outcome
	}
	return got
}

// status returns the assessment a scan of the artifact of the tests reports for a
// vulnerability on a platform.
func status(t *testing.T, scanner *bdba.Scanner, platform, cve string) *scan.SourceAssessment {
	t.Helper()
	report, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.NoError(t, err)
	for _, result := range report.Results {
		if result.Platform == platform {
			return byCVE(t, result)[cve].Assessment
		}
	}
	require.FailNow(t, "the scan reports nothing for "+platform)
	return nil
}

// twoPlatforms is a BDBA that holds the artifact of the tests for two platforms: both
// have openssl and zlib, and only linux/amd64 has busybox, a component without a
// version.
func twoPlatforms(t *testing.T, opts ...bdbatest.Option) (fake *bdbatest.Server, first, second int) {
	t.Helper()
	fake = bdbatest.New(t, opts...)
	first = fake.AddProduct("image_amd64", attributes(digestHex, amd64), openssl, zlib, busybox)
	second = fake.AddProduct("image_arm64", attributes(digestHex, arm64), openssl, zlib)
	return fake, first, second
}

func TestWriteAssessmentsWritesEveryPlatformOfTheArtifact(t *testing.T) {
	fake, first, second := twoPlatforms(t)
	// The same vulnerability in an artifact nobody decided about.
	other := fake.AddProduct("other", attributes(otherHex, amd64), openssl)
	scanner := connected(t, fake)

	before := len(fake.Requests())
	got := outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))
	require.Equal(t, results(scan.AssessmentWritten), of(got))
	require.Empty(t, got[0].Message)
	triage := "openssl CVE-2021-3711 OT R " + bdbatest.APIUser + ": " + decided
	require.Equal(t, []string{triage}, written(fake, first), "a triage for this product alone")
	require.Equal(t, []string{triage}, written(fake, second), "every platform of the artifact holds the same state")
	require.Empty(t, written(fake, other), "and no other artifact: the triage is for the product, not for its group")
	require.Equal(t, []string{
		"GET /api/apps/42/",
		"GET /api/product/1001/", "GET /api-v2/triages", "GET /api/product/1002/", "GET /api-v2/triages",
		"POST /api-v2/triages", "POST /api-v2/triages",
	}, exchanges(fake, before), "one list, per product what it has and its triages, and one request per product that changes")

	t.Run("the next scan reports the triage on every platform, as no decision of a person", func(t *testing.T) {
		for _, platform := range []string{amd64, arm64} {
			reported := status(t, scanner, platform, "CVE-2021-3711")
			require.Equal(t, "OT", reported.Status, platform)
			require.Equal(t, decided, reported.Comment, platform)
			require.True(t, reported.Automated, platform)
			require.Equal(t, bdba.StatusUntriaged, status(t, scanner, platform, "CVE-2018-25032").Status, "a triage is about one vulnerability")
		}
	})

	t.Run("writing it again changes nothing", func(t *testing.T) {
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))))
		require.Equal(t, []string{
			"GET /api/apps/42/",
			"GET /api/product/1001/", "GET /api-v2/triages", "GET /api/product/1002/", "GET /api-v2/triages",
		}, exchanges(fake, before), "bdba is read, and not written")
		require.Equal(t, []string{triage}, written(fake, first))
	})

	t.Run("a platform that lacks the triage gets it", func(t *testing.T) {
		recorded := fake.Triages(second)
		require.Len(t, recorded, 1)
		fake.Untriage(second, "openssl", "CVE-2021-3711")
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))))
		require.Equal(t, 1, countOf(exchanges(fake, before), "POST /api-v2/triages"), "only the product that lacks it is written")
		require.Equal(t, []string{triage}, written(fake, second))
	})

	t.Run("another decision changes the triage that is there", func(t *testing.T) {
		ids := []int{fake.Triages(first)[0].ID, fake.Triages(second)[0].ID}
		changed := decision("openssl", "1.1.1k", "CVE-2021-3711", "MI")
		changed.Comment = scan.WrittenAssessmentPrefix + " decided in Open Delivery Gear"
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, changed)))
		sent := exchanges(fake, before)
		require.Equal(t, 2, countOf(sent, "PATCH /api-v2/triages/"), "%v", sent)
		require.Zero(t, countOf(sent, "POST /api-v2/triages"))
		for i, product := range []int{first, second} {
			recorded := fake.Triages(product)
			require.Len(t, recorded, 1, "no second triage")
			require.Equal(t, ids[i], recorded[0].ID)
			require.Equal(t, "MI", recorded[0].Reason)
			require.Equal(t, changed.Comment, recorded[0].Description)
		}
		require.Equal(t, "MI", status(t, scanner, amd64, "CVE-2021-3711").Status)
	})

	t.Run("a decision that is taken back removes the triage from every platform", func(t *testing.T) {
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))))
		require.Equal(t, 2, countOf(exchanges(fake, before), "DELETE /api-v2/triages/"))
		require.Empty(t, written(fake, first))
		require.Empty(t, written(fake, second))
		for _, platform := range []string{amd64, arm64} {
			reported := status(t, scanner, platform, "CVE-2021-3711")
			require.Equal(t, bdba.StatusUntriaged, reported.Status)
			require.True(t, reported.Automated)
		}
		require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))),
			"taking back what is not there changes nothing")
	})

	t.Run("a vulnerability only one platform has is written there", func(t *testing.T) {
		// A component BDBA gives no version for: the finding names it as unknown.
		got := outcomes(t, scanner, decision("busybox", bdba.UnknownVersion, "CVE-2011-2716", "FP"))
		require.Equal(t, results(scan.AssessmentWritten), of(got))
		require.Equal(t, []string{"busybox CVE-2011-2716 FP R " + bdbatest.APIUser + ": " + decided}, written(fake, first))
		require.Empty(t, written(fake, second))
		require.Empty(t, fake.Triages(first)[0].Version, "bdba is told the version it gives the component itself: none")
		require.Equal(t, "FP", status(t, scanner, amd64, "CVE-2011-2716").Status)
	})
}

// countOf returns how many of the requests begin with the given prefix.
func countOf(requests []string, prefix string) int {
	count := 0
	for _, request := range requests {
		if strings.HasPrefix(request, prefix) {
			count++
		}
	}
	return count
}

func TestWriteAssessmentsNeverTouchesTheTriageOfAPerson(t *testing.T) {
	fake, first, second := twoPlatforms(t)
	scanner := connected(t, fake)
	// Somebody triaged the vulnerability in one product, and for every product with
	// the file name of the other.
	fake.Triage(first, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "VP", Description: "patched downstream", By: "jane@example.com"})
	fake.Triage(second, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "WF", Description: "accepted", By: "joe@example.com", Scope: "FN"})
	jane := "openssl CVE-2021-3711 VP R jane@example.com: patched downstream"
	joe := "openssl CVE-2021-3711 WF FN joe@example.com: accepted"
	own := "openssl CVE-2021-3711 OT R " + bdbatest.APIUser + ": " + decided

	t.Run("taking back a decision that was never written leaves it alone", func(t *testing.T) {
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))))
		require.Zero(t, countOf(exchanges(fake, before), "DELETE "))
		require.Equal(t, []string{jane}, written(fake, first))
		require.Equal(t, []string{joe}, written(fake, second))
	})

	t.Run("a decision is recorded beside it, and is what a scan reports", func(t *testing.T) {
		before := len(fake.Requests())
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))))
		sent := exchanges(fake, before)
		require.Zero(t, countOf(sent, "PATCH "), "the triage of a person is not changed: %v", sent)
		require.Zero(t, countOf(sent, "DELETE "))
		require.Equal(t, []string{jane, own}, written(fake, first))
		require.Equal(t, []string{joe, own}, written(fake, second))
		for _, platform := range []string{amd64, arm64} {
			reported := status(t, scanner, platform, "CVE-2021-3711")
			require.Equal(t, "OT", reported.Status, "the triage that was changed last")
			require.True(t, reported.Automated)
		}
		require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))))
	})

	t.Run("a decision that is taken back removes what was written, and the triage of the person is what a scan reports again", func(t *testing.T) {
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))))
		require.Equal(t, []string{jane}, written(fake, first))
		require.Equal(t, []string{joe}, written(fake, second))
		reported := status(t, scanner, amd64, "CVE-2021-3711")
		require.Equal(t, "VP", reported.Status)
		require.Equal(t, "patched downstream", reported.Comment)
		require.False(t, reported.Automated, "the decision of a person")
		require.Equal(t, "WF", status(t, scanner, arm64, "CVE-2021-3711").Status)
	})

	t.Run("what a person records after a decision was written is not written over until the decision changes", func(t *testing.T) {
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("zlib", "1.2.11", "CVE-2018-25032", "OT"))))
		fake.Triage(first, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "FP", Description: "another zlib", By: "jane@example.com"})
		require.Equal(t, "FP", status(t, scanner, amd64, "CVE-2018-25032").Status, "the person was last")
		require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("zlib", "1.2.11", "CVE-2018-25032", "OT"))),
			"bdba holds the decision: writing it again writes nothing")
		require.Equal(t, "FP", status(t, scanner, amd64, "CVE-2018-25032").Status)

		// The decision changes: the triage that was written is changed, and is the
		// last one again. What the person recorded is still there.
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("zlib", "1.2.11", "CVE-2018-25032", "MI"))))
		require.Equal(t, "MI", status(t, scanner, amd64, "CVE-2018-25032").Status)
		require.Contains(t, written(fake, first), "zlib CVE-2018-25032 FP R jane@example.com: another zlib")
	})
}

func TestWriteAssessmentsAnswersEveryDecision(t *testing.T) {
	fake, first, second := twoPlatforms(t)
	scanner := connected(t, fake)

	license := scan.AssessmentDecision{
		Type: scan.FindingTypeLicense, Data: jsontext.Value(`{"package_name":"openssl","package_version":"1.1.1k","license":{"name":"OpenSSL"}}`),
		Status: "OT", Comment: decided,
	}
	unnamed := scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Data: jsontext.Value(`{"package_name":"openssl","cve":"CVE-2021-3711"}`), Status: "OT", Comment: decided}
	unreadable := scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Data: jsontext.Value(`[]`), Status: "OT", Comment: decided}
	unmarked := decision("zlib", "1.2.11", "CVE-2018-25032", "OT")
	unmarked.Comment = "not reachable"

	before := len(fake.Requests())
	got := outcomes(t, scanner,
		decision("openssl", "1.1.1k", "CVE-2099-0001", "OT"), // a vulnerability no product has
		decision("openssl", "3.0.0", "CVE-2021-3711", "OT"),  // another version of the component
		decision("openssl", "1.1.1k", "CVE-2014-0160", "OT"), // one that affects other versions only: no finding
		license,    // no vulnerability
		unnamed,    // names no version
		unreadable, // no object
		decision("zlib", "1.2.11", "CVE-2018-25032", "NA"),           // a reason bdba takes from nobody
		decision("zlib", "1.2.11", "CVE-2018-25032", "not_affected"), // no reason of bdba
		unmarked, // a comment without the marker
		decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"), // and one that is written
		decision("openssl", "1.1.1k", "CVE-2099-0001", ""),   // taking back what no product has
	)
	require.Equal(t, results(
		scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound,
		scan.AssessmentFailed, scan.AssessmentFailed, scan.AssessmentFailed,
		scan.AssessmentWritten, scan.AssessmentNotFound,
	), of(got), "one result per decision, in their order")
	assert.Contains(t, got[0].Message, "no product of the artifact has such a vulnerability")
	assert.Contains(t, got[3].Message, "triages of vulnerabilities only")
	assert.Contains(t, got[4].Message, "lacks package_name, package_version or cve")
	assert.Contains(t, got[5].Message, "cannot be read")
	assert.Contains(t, got[6].Message, `"NA" is no reason a triage can be written with: it is one of CO, FD, FP, MI, OT, VP, WF`)
	assert.Contains(t, got[7].Message, `"not_affected" is no reason`)
	assert.Contains(t, got[8].Message, `begins with "[ODG]"`)
	assert.Empty(t, got[9].Message)
	require.Equal(t, 2, countOf(exchanges(fake, before), "POST /api-v2/triages"), "only the decision that can be written is sent")
	require.Len(t, written(fake, first), 1)
	require.Len(t, written(fake, second), 1)

	t.Run("an artifact bdba holds no product of", func(t *testing.T) {
		results, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: "sha256:" + otherHex}, []scan.AssessmentDecision{
			decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"), decision("openssl", "1.1.1k", "CVE-2021-3711", ""),
		})
		require.NoError(t, err)
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentNotFound, scan.AssessmentNotFound}, of(results))
		require.Contains(t, results[0].Message, "bdba holds no product of the artifact")
	})

	t.Run("no decisions", func(t *testing.T) {
		before := len(fake.Requests())
		results, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, nil)
		require.NoError(t, err)
		require.Empty(t, results)
		require.Len(t, fake.Requests(), before, "nothing is asked")
	})

	t.Run("an artifact without a sha256 digest", func(t *testing.T) {
		_, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: "sha512:" + digestHex + digestHex}, []scan.AssessmentDecision{decision("openssl", "1.1.1k", "CVE-2021-3711", "OT")})
		require.ErrorIs(t, err, scan.ErrUnsupported)
	})
}

func TestWriteAssessmentsCutsTheComment(t *testing.T) {
	// A server that takes no longer description than the scanner writes.
	fake, first, _ := twoPlatforms(t, bdbatest.WithDescriptionLimit(bdba.MaxTriageDescription))
	scanner := connected(t, fake)

	long := decision("openssl", "1.1.1k", "CVE-2021-3711", "OT")
	long.Comment = "  " + scan.WrittenAssessmentPrefix + " rescoring 7f3c: " + strings.Repeat("grün ", 400) + "\n"
	require.Greater(t, utf8.RuneCountInString(long.Comment), bdba.MaxTriageDescription)

	require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, long)), "bdba took it: it was cut")
	recorded := fake.Triages(first)[0].Description
	require.LessOrEqual(t, utf8.RuneCountInString(recorded), bdba.MaxTriageDescription)
	require.Greater(t, utf8.RuneCountInString(recorded), bdba.MaxTriageDescription-5, "cut at the limit, not within a character")
	require.True(t, strings.HasPrefix(recorded, scan.WrittenAssessmentPrefix+" rescoring 7f3c: grün"), "the marker and the beginning are kept: %q", recorded[:40])
	require.True(t, utf8.ValidString(recorded))
	require.Equal(t, strings.TrimSpace(recorded), recorded)

	require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, long)), "the same decision is recognised by what was written of it")
}

func TestWriteAssessmentsWhenBDBARefusesAWrite(t *testing.T) {
	fake, first, second := twoPlatforms(t)
	scanner := connected(t, fake)

	// BDBA refuses the first triage it is sent, and takes what follows.
	fake.RejectNextTo(http.MethodPost, "/api-v2/triages", 1, http.StatusBadRequest, "")
	got := outcomes(t, scanner,
		decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"),
		decision("zlib", "1.2.11", "CVE-2018-25032", "OT"),
	)
	require.Equal(t, results(scan.AssessmentFailed, scan.AssessmentWritten), of(got), "a refused write is the result of its decision; the others are written")
	require.Contains(t, got[0].Message, "product 1001 (linux/amd64)")
	require.Contains(t, got[0].Message, "bdba answered POST /api-v2/triages with status 400")
	require.Len(t, written(fake, first), 1)
	require.Len(t, written(fake, second), 1, "the platforms after the one that refused are not written for that decision")

	// Writing again is safe: what is there stays, what is missing is written.
	got = outcomes(t, scanner,
		decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"),
		decision("zlib", "1.2.11", "CVE-2018-25032", "OT"),
	)
	require.Equal(t, results(scan.AssessmentWritten, scan.AssessmentUnchanged), of(got))
	require.Len(t, written(fake, first), 2)
	require.Len(t, written(fake, second), 2)
}

func TestWriteAssessmentsRemovesWhatItWroteTwice(t *testing.T) {
	// Two triages of Open Delivery Gear for one vulnerability: a write that was cut
	// off and repeated may leave that behind.
	fake, first, _ := twoPlatforms(t)
	scanner := connected(t, fake)
	fake.Triage(first, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: decided, By: bdbatest.APIUser})
	fake.Triage(first, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "MI", Description: decided, By: bdbatest.APIUser})
	newest := fake.Triages(first)[1].ID

	require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "OT"))))
	recorded := fake.Triages(first)
	require.Len(t, recorded, 1, "one triage is left")
	require.Equal(t, newest, recorded[0].ID, "the newest, changed to what was decided")
	require.Equal(t, "OT", recorded[0].Reason)

	fake.Triage(first, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: decided, By: bdbatest.APIUser})
	require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))))
	require.Empty(t, fake.Triages(first), "taking the decision back removes all of them")
}

func TestWriteAssessmentsDoesNotRelyOnTheFiltersOfBDBA(t *testing.T) {
	// A server that lists every triage it has, whatever is asked for.
	fake, first, _ := twoPlatforms(t, bdbatest.WithUnfilteredTriages())
	other := fake.AddProduct("other", attributes(otherHex, amd64), openssl)
	scanner := connected(t, fake)
	fake.Triage(other, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: decided, By: bdbatest.APIUser})

	require.Equal(t, results(scan.AssessmentUnchanged), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", ""))),
		"what was written for another artifact is nothing this artifact holds")
	require.Len(t, fake.Triages(other), 1, "and is not removed")

	require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, decision("openssl", "1.1.1k", "CVE-2021-3711", "MI"))))
	require.Equal(t, "OT", fake.Triages(other)[0].Reason, "nor changed")
	require.Equal(t, "MI", fake.Triages(first)[0].Reason)
}

func TestWriteAssessmentsWhenBDBACannotBeWritten(t *testing.T) {
	one := []scan.AssessmentDecision{decision("openssl", "1.1.1k", "CVE-2021-3711", "OT")}

	t.Run("a server without the api for triages", func(t *testing.T) {
		fake, _, _ := twoPlatforms(t, bdbatest.WithoutAPIv2())
		scanner := connected(t, fake)
		_, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, scan.ErrUnsupported, "nothing can be written for any artifact: the service gives the task up")
		require.ErrorIs(t, err, bdba.ErrNoTriageAPI)
		require.ErrorContains(t, err, "GET /api-v2/triages with status 404")
		_, err = scanner.Capabilities(t.Context())
		require.NoError(t, err, "the scanner still scans")
	})

	t.Run("a product bdba is analysing", func(t *testing.T) {
		fake := bdbatest.New(t, bdbatest.WithProcessing(1<<30))
		fake.SetComponents(openssl)
		impatient := connected(t, fake, bdba.WithScanTimeout(4*time.Second), bdba.WithPollInterval(time.Hour))
		_, err := impatient.Scan(t.Context(), request(digest, file(scan.TargetKindFile, "content")))
		require.Error(t, err, "bdba has taken the upload and is not done with it")

		_, err = impatient.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, scan.ErrBusy, "what the product has is not known yet: the write is repeated later")
		require.ErrorContains(t, err, "bdba is analysing product 1001")
		require.Zero(t, fake.Count(http.MethodPost, "/api-v2/triages"))
	})

	t.Run("a token bdba refuses", func(t *testing.T) {
		fake, _, _ := twoPlatforms(t)
		scanner := connected(t, fake)
		fake.SetAPIToken("another")
		_, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, bdba.ErrNotReady)
		require.ErrorIs(t, err, scan.ErrNotReady)
		requests := len(fake.Requests())
		_, err = scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, bdba.ErrNotReady)
		require.Len(t, fake.Requests(), requests, "a scanner that is not ready asks nothing")
	})

	t.Run("a scanner that is not connected", func(t *testing.T) {
		fake, _, _ := twoPlatforms(t)
		_, err := newScanner(t, fake).WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, scan.ErrNotReady)
	})

	t.Run("a bdba that turns the write away for longer than the call can wait", func(t *testing.T) {
		fake, first, _ := twoPlatforms(t)
		scanner := connected(t, fake)
		fake.RejectNextTo(http.MethodPost, "/api-v2/triages", 1, http.StatusTooManyRequests, "3600")
		_, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		require.ErrorIs(t, err, scan.ErrBusy, "the write is repeated later, without counting as an attempt")
		require.Empty(t, written(fake, first))
	})

	t.Run("a write bdba turns away is sent again after the time it names", func(t *testing.T) {
		fake, first, second := twoPlatforms(t)
		scanner := connected(t, fake)
		fake.RejectNextTo(http.MethodPost, "/api-v2/triages", 1, http.StatusServiceUnavailable, "1")
		started := time.Now()
		require.Equal(t, results(scan.AssessmentWritten), of(outcomes(t, scanner, one...)))
		require.GreaterOrEqual(t, time.Since(started), time.Second, "waited as asked")
		require.Len(t, written(fake, first), 1)
		require.Len(t, written(fake, second), 1)
	})

	t.Run("a bdba that fails", func(t *testing.T) {
		fake, _, _ := twoPlatforms(t)
		scanner := connected(t, fake)
		fake.RejectNextTo(http.MethodGet, "/api-v2/triages", 1, http.StatusInternalServerError, "")
		_, err := scanner.WriteAssessments(t.Context(), scan.Resource{Digest: digest}, one)
		var failure *bdba.APIError
		require.ErrorAs(t, err, &failure, "what bdba holds is not known: nothing is written, and the call fails")
		require.Equal(t, http.StatusInternalServerError, failure.Status)
		require.Zero(t, fake.Count(http.MethodPost, "/api-v2/triages"))
	})
}
