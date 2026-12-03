package blackduck_test

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
)

// odgComment is a comment as the service writes it: the marker and the rescoring first.
const odgComment = scan.WrittenAssessmentPrefix + " rescoring 7d1c7e0e-6e2b-4f55-9d0b-0d6d2a6c0d11: the code is not reachable"

// scanned scans the artifact of the tests and returns its findings by their id.
func scanned(t *testing.T, scanner *blackduck.Scanner) map[string]scan.VulnerabilityFinding {
	t.Helper()
	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	return byID(t, report)
}

// written writes decisions for the artifact of the tests.
func written(t *testing.T, scanner *blackduck.Scanner, decisions ...scan.AssessmentDecision) []scan.AssessmentResult {
	t.Helper()
	results, err := scanner.WriteAssessments(t.Context(), request(t, digest).Resource, decisions)
	require.NoError(t, err)
	require.Len(t, results, len(decisions), "one result per decision, in their order")
	return results
}

// accepted returns the updates the fake server took.
func accepted(fake *blackducktest.Server) []blackducktest.Update {
	var taken []blackducktest.Update
	for _, update := range fake.Updates() {
		if update.Refused == "" {
			taken = append(taken, update)
		}
	}
	return taken
}

func TestWriteAssessments(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl, zlib, busybox)
	scanner := connected(t, fake)
	findings := scanned(t, scanner)
	before := findings["BDSA-2021-3475"].Assessment

	results := written(t, scanner,
		decide(t, findings["BDSA-2021-3475"], "NOT_AFFECTED", odgComment),
		// A vulnerability the version does not have.
		scan.AssessmentDecision{
			Type: scan.FindingTypeVulnerability, Status: "NOT_AFFECTED", Comment: odgComment,
			Data: jsontext.Value(`{"package_name":"OpenSSL","package_version":"1.1.1k","cve":"CVE-1999-0001"}`),
		},
		// The same vulnerability of another version of the component.
		scan.AssessmentDecision{
			Type: scan.FindingTypeVulnerability, Status: "NOT_AFFECTED", Comment: odgComment,
			Data: jsontext.Value(`{"package_name":"OpenSSL","package_version":"3.0.0","cve":"BDSA-2021-3475"}`),
		},
		// The alias of a finding is not what Black Duck lists it under.
		scan.AssessmentDecision{
			Type: scan.FindingTypeVulnerability, Status: "NOT_AFFECTED", Comment: odgComment,
			Data: jsontext.Value(`{"package_name":"OpenSSL","package_version":"1.1.1k","cve":"CVE-2021-3711"}`),
		},
		// Something that is no vulnerability, and data that names no finding.
		scan.AssessmentDecision{Type: "finding/license", Status: "NOT_AFFECTED", Data: jsontext.Value(`{"package_name":"OpenSSL","license":{"name":"MIT"}}`)},
		scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Status: "NOT_AFFECTED", Data: jsontext.Value(`{"package_name":"OpenSSL"}`)},
		scan.AssessmentDecision{Type: scan.FindingTypeVulnerability, Status: "NOT_AFFECTED", Data: jsontext.Value(`{"package_name":7}`)},
		decide(t, findings["CVE-2018-25032"], "REMEDIATION_COMPLETE", scan.WrittenAssessmentPrefix+" decided in Open Delivery Gear"),
	)
	require.Equal(t, []scan.AssessmentOutcome{
		scan.AssessmentWritten,
		scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound,
		scan.AssessmentNotFound, scan.AssessmentNotFound, scan.AssessmentNotFound,
		scan.AssessmentWritten,
	}, outcomes(results))
	require.Empty(t, results[0].Message)
	require.Contains(t, results[1].Message, "no such vulnerable component")
	require.Contains(t, results[4].Message, "vulnerabilities only")
	require.Contains(t, results[5].Message, "package_name, package_version or cve")
	require.Contains(t, results[6].Message, "cannot be read")

	require.Equal(t, []blackducktest.Update{
		{
			Project: project, Version: digestHex, Component: "OpenSSL", ComponentVersion: "1.1.1k", ID: "BDSA-2021-3475",
			Status: "NOT_AFFECTED", Comment: odgComment, Justification: "NOT_CONTROLLED", ContentType: "application/json",
		},
		{
			Project: project, Version: digestHex, Component: "zlib", ComponentVersion: "1.2.11", ID: "CVE-2018-25032",
			Status: "REMEDIATION_COMPLETE", Comment: scan.WrittenAssessmentPrefix + " decided in Open Delivery Gear", ContentType: "application/json",
		},
	}, fake.Updates(), "status and comment as decided; a justification only with the status that needs one")

	t.Run("the next scan reports what was written, as set by automation", func(t *testing.T) {
		after := scanned(t, scanner)["BDSA-2021-3475"].Assessment
		require.Equal(t, "NOT_AFFECTED", after.Status)
		require.Equal(t, odgComment, after.Comment)
		require.True(t, after.Automated, "a state with the marker of Open Delivery Gear is no decision of a person at black duck")
		require.True(t, after.UpdatedAt.After(before.UpdatedAt))

		// Whatever the scanner is configured to take for automation.
		bare := connected(t, fake, blackduck.WithAutomatedComments(), blackduck.WithSystemUsers())
		require.True(t, scanned(t, bare)["BDSA-2021-3475"].Assessment.Automated)
	})

	t.Run("writing what black duck holds changes nothing", func(t *testing.T) {
		updates := len(fake.Updates())
		results := written(t, scanner,
			decide(t, findings["BDSA-2021-3475"], "NOT_AFFECTED", odgComment),
			decide(t, findings["BDSA-2021-3475"], "NOT_AFFECTED", "  "+odgComment+"\n"),
		)
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged, scan.AssessmentUnchanged}, outcomes(results))
		require.Len(t, fake.Updates(), updates, "black duck is read, not written")
	})

	t.Run("another comment or another status is written", func(t *testing.T) {
		other := scan.WrittenAssessmentPrefix + " rescoring 0b0c2f0e-1111-4222-8333-444455556666: accepted"
		results := written(t, scanner,
			decide(t, findings["BDSA-2021-3475"], "NOT_AFFECTED", other),
			// Two decisions about one finding in one call: the second sees the first.
			decide(t, findings["BDSA-2021-3475"], "NOT_AFFECTED", other),
			decide(t, findings["BDSA-2021-3475"], "MITIGATED", other),
		)
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten, scan.AssessmentUnchanged, scan.AssessmentWritten}, outcomes(results))
		after := scanned(t, scanner)["BDSA-2021-3475"].Assessment
		require.Equal(t, "MITIGATED", after.Status)
		require.Equal(t, other, after.Comment)
	})

	t.Run("no status, and the open status, reset the remediation", func(t *testing.T) {
		results := written(t, scanner, decide(t, findings["BDSA-2021-3475"], "", ""))
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(results))
		last := fake.Updates()[len(fake.Updates())-1]
		require.Equal(t, blackduck.StatusNew, last.Status)
		require.Empty(t, last.Comment)
		require.Empty(t, last.Justification)

		after := scanned(t, scanner)["BDSA-2021-3475"].Assessment
		require.Equal(t, "NEW", after.Status)
		require.Empty(t, after.Comment)
		require.True(t, after.Automated, "a remediation that was reset says that nobody decided, though the scanner's user set it")

		results = written(t, scanner,
			decide(t, findings["BDSA-2021-3475"], "", ""),
			decide(t, findings["BDSA-2021-3475"], blackduck.StatusNew, ""),
			// Nobody ever decided about this one.
			decide(t, findings["CVE-2021-42374"], "", ""),
		)
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged, scan.AssessmentUnchanged, scan.AssessmentUnchanged}, outcomes(results))
	})
}

func TestWriteAssessmentsSetsEveryOriginOfAComponentVersion(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r1", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r0", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
		// A component black duck knows no version of is reported with the version "unknown".
		blackducktest.Finding{Component: "libfoo", ID: "CVE-2024-0200", BaseScore: new(3.1), Severity: "LOW"},
	)
	scanner := connected(t, fake)
	findings := scanned(t, scanner)
	require.Equal(t, blackduck.UnknownVersion, findings["CVE-2024-0200"].PackageVersion)

	results := written(t, scanner,
		decide(t, findings["CVE-2024-0300"], "IGNORED", odgComment),
		decide(t, findings["CVE-2024-0200"], "IGNORED", odgComment),
	)
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten, scan.AssessmentWritten}, outcomes(results))
	require.Len(t, accepted(fake), 3, "one remediation per origin")

	// A person changes one of the origins back: only that one differs now.
	updates := len(fake.Updates())
	fake.Remediate(project, digestHex, "curl", "CVE-2024-0300", blackducktest.Remediation{Status: "IGNORED", Comment: odgComment, By: "jane"})
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged}, outcomes(written(t, scanner, decide(t, findings["CVE-2024-0300"], "IGNORED", odgComment))))
	require.Len(t, fake.Updates(), updates)
}

func TestWriteAssessmentsCutsTheCommentAtItsEnd(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithCommentLimit(blackduck.MaxRemediationComment))
	fake.SetFindings(zlib)
	scanner := connected(t, fake)
	finding := scanned(t, scanner)["CVE-2018-25032"]

	long := odgComment + " " + strings.Repeat("ä ", blackduck.MaxRemediationComment)
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(written(t, scanner, decide(t, finding, "IGNORED", long))))
	held := fake.Updates()[0].Comment
	require.Equal(t, blackduck.CutComment(long), held)
	require.LessOrEqual(t, utf8.RuneCountInString(held), blackduck.MaxRemediationComment)
	require.True(t, utf8.ValidString(held), "a comment is not cut within a character")
	require.True(t, strings.HasPrefix(held, odgComment), "the marker and the rescoring are first and stay")
	require.NotEqual(t, ' ', rune(held[len(held)-1]))

	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged}, outcomes(written(t, scanner, decide(t, finding, "IGNORED", long))),
		"what black duck holds is compared with the comment as it is written")
	require.True(t, scanned(t, scanner)["CVE-2018-25032"].Assessment.Automated)
}

// TestWriteAssessmentsReplacesWhatAPersonSetOnlyWhenAsked pins that the scanner keeps
// no history: it never writes on its own, and it writes whenever it is asked to and
// Black Duck holds something else, also when a person set that.
func TestWriteAssessmentsReplacesWhatAPersonSetOnlyWhenAsked(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl)
	scanner := connected(t, fake)
	finding := scanned(t, scanner)["BDSA-2021-3475"]
	decision := decide(t, finding, "NOT_AFFECTED", odgComment)
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(written(t, scanner, decision)))

	fake.Remediate(project, digestHex, "OpenSSL", "BDSA-2021-3475", blackducktest.Remediation{Status: "REMEDIATION_REQUIRED", Comment: "we do use SM2", By: "jane.doe@example.com"})
	puts := fake.Count(http.MethodPut, "/remediation")
	for range 2 {
		held := scanned(t, scanner)["BDSA-2021-3475"].Assessment
		require.Equal(t, "REMEDIATION_REQUIRED", held.Status, "a scan reports what the person set")
		require.Equal(t, "we do use SM2", held.Comment)
		require.False(t, held.Automated)
	}
	require.Equal(t, puts, fake.Count(http.MethodPut, "/remediation"), "a scan writes nothing")

	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(written(t, scanner, decision)),
		"a decision that is sent again is written again")
	held := scanned(t, scanner)["BDSA-2021-3475"].Assessment
	require.Equal(t, "NOT_AFFECTED", held.Status)
	require.Equal(t, odgComment, held.Comment)
	require.True(t, held.Automated)
}

func TestWriteAssessmentsForAnArtifactBlackDuckDoesNotHave(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl)
	scanner := connected(t, fake)
	finding := scanned(t, scanner)["BDSA-2021-3475"]

	other := request(t, "sha256:"+otherHex).Resource
	results, err := scanner.WriteAssessments(t.Context(), other, []scan.AssessmentDecision{
		decide(t, finding, "NOT_AFFECTED", odgComment), decide(t, finding, "", ""),
	})
	require.NoError(t, err)
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentNotFound, scan.AssessmentNotFound}, outcomes(results))
	require.Contains(t, results[0].Message, "no version of the project")
	require.Empty(t, fake.Updates())

	t.Run("without decisions nothing is asked", func(t *testing.T) {
		requests := len(fake.Requests())
		results, err := scanner.WriteAssessments(t.Context(), other, nil)
		require.NoError(t, err)
		require.Empty(t, results)
		require.Len(t, fake.Requests(), requests)
	})
}

func TestWriteAssessmentsRefusesWhatItCannotWriteFor(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl)
	decisions := []scan.AssessmentDecision{{
		Type: scan.FindingTypeVulnerability, Status: "IGNORED",
		Data: jsontext.Value(`{"package_name":"OpenSSL","package_version":"1.1.1k","cve":"BDSA-2021-3475"}`),
	}}

	t.Run("a scanner that is not connected", func(t *testing.T) {
		_, err := newScanner(t, fake).WriteAssessments(t.Context(), request(t, digest).Resource, decisions)
		require.ErrorIs(t, err, blackduck.ErrNotReady)
		require.ErrorIs(t, err, scan.ErrNotReady)
	})

	scanner := connected(t, fake)
	for name, digest := range map[string]string{
		"no digest":                     "",
		"a digest of another algorithm": "sha512:" + strings.Repeat("ab", 64),
		"a digest that is none":         "sha256:xyz",
	} {
		t.Run(name, func(t *testing.T) {
			resource := request(t, digest).Resource
			_, err := scanner.WriteAssessments(t.Context(), resource, decisions)
			require.ErrorIs(t, err, scan.ErrUnsupported)
		})
	}
	require.Zero(t, fake.Count(http.MethodPut, "/remediation"))
}

func TestWriteAssessmentsWhenBlackDuckRefusesAWrite(t *testing.T) {
	tests := []struct {
		name    string
		server  []blackducktest.Option
		scanner []blackduck.Option
		status  string
		refused string
	}{
		{name: "a status black duck does not know", status: "WONT_FIX", refused: "is none this server knows"},
		{name: "a status that came later than the server", server: []blackducktest.Option{blackducktest.WithVersion("2024.10.0")}, status: "NOT_AFFECTED", refused: "is none this server knows"},
		{name: "a status that needs a justification the scanner has none for", scanner: []blackduck.Option{blackduck.WithJustifications(nil)}, status: "NOT_AFFECTED", refused: "needs a remediationJustification"},
		{name: "a justification black duck does not know", scanner: []blackduck.Option{blackduck.WithJustifications(map[string]string{"AFFECTED": "NO_CODE"})}, status: "AFFECTED", refused: "needs a remediationJustification"},
		{name: "a comment that is too long for the server", server: []blackducktest.Option{blackducktest.WithCommentLimit(20)}, status: "IGNORED", refused: "longer than 20 characters"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := blackducktest.New(t, tc.server...)
			fake.SetFindings(openssl, zlib)
			scanner := connected(t, fake, tc.scanner...)
			findings := scanned(t, scanner)

			results := written(t, scanner,
				decide(t, findings["BDSA-2021-3475"], tc.status, odgComment),
				// The other decisions of the call are not held up by the one that fails.
				decide(t, findings["CVE-2018-25032"], "PATCHED", "[ODG] ok"),
			)
			require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentFailed, scan.AssessmentWritten}, outcomes(results))
			require.Contains(t, results[0].Message, "status 400")
			require.Contains(t, results[0].Message, tc.refused, "what black duck said is the message")
			require.Equal(t, "NEW", scanned(t, scanner)["BDSA-2021-3475"].Assessment.Status)
		})
	}

	t.Run("a justification of the configuration is sent with its status", func(t *testing.T) {
		fake := blackducktest.New(t)
		fake.SetFindings(openssl)
		scanner := connected(t, fake, blackduck.WithJustifications(map[string]string{"AFFECTED": "NO_FIX_PLANNED", "NOT_AFFECTED": "NO_CODE"}))
		finding := scanned(t, scanner)["BDSA-2021-3475"]
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten, scan.AssessmentWritten}, outcomes(written(t, scanner,
			decide(t, finding, "AFFECTED", odgComment), decide(t, finding, "NOT_AFFECTED", odgComment))))
		require.Equal(t, "NO_FIX_PLANNED", fake.Updates()[0].Justification)
		require.Equal(t, "NO_CODE", fake.Updates()[1].Justification)
	})
}

func TestWriteAssessmentsWhenBlackDuckCannotBeWrittenTo(t *testing.T) {
	setup := func(t *testing.T) (*blackducktest.Server, *blackduck.Scanner, scan.AssessmentDecision) {
		t.Helper()
		fake := blackducktest.New(t)
		fake.SetFindings(openssl)
		scanner := blackduck.New(newClient(t, fake, blackduck.WithRetryBudget(0)),
			blackduck.WithPollInterval(time.Millisecond), blackduck.WithScanTimeout(30*time.Second))
		require.NoError(t, scanner.Connect(t.Context()))
		findings := scanned(t, scanner)
		return fake, scanner, decide(t, findings["BDSA-2021-3475"], "IGNORED", odgComment)
	}

	for name, status := range map[string]int{"too many requests": http.StatusTooManyRequests, "unavailable": http.StatusServiceUnavailable} {
		t.Run(name+": the call ends as busy and is safe to repeat", func(t *testing.T) {
			fake, scanner, decision := setup(t)
			fake.RejectNextTo(http.MethodPut, "/remediation", 1, status, "60")
			_, err := scanner.WriteAssessments(t.Context(), request(t, digest).Resource, []scan.AssessmentDecision{decision})
			require.ErrorIs(t, err, scan.ErrBusy)
			require.Empty(t, accepted(fake))

			require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(written(t, scanner, decision)))
			require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged}, outcomes(written(t, scanner, decision)))
		})
	}

	t.Run("black duck turns the reading away", func(t *testing.T) {
		fake, scanner, decision := setup(t)
		fake.RejectNext(1, http.StatusTooManyRequests, "60")
		_, err := scanner.WriteAssessments(t.Context(), request(t, digest).Resource, []scan.AssessmentDecision{decision})
		require.ErrorIs(t, err, scan.ErrBusy)
	})

	t.Run("a server error is the failure of the decision", func(t *testing.T) {
		fake, scanner, decision := setup(t)
		fake.RejectNextTo(http.MethodPut, "/remediation", 1, http.StatusInternalServerError, "")
		results := written(t, scanner, decision)
		require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentFailed}, outcomes(results))
		require.Contains(t, results[0].Message, "status 500")
	})

	t.Run("a refused api token makes the scanner not ready", func(t *testing.T) {
		fake, scanner, decision := setup(t)
		fake.SetAPIToken("another-one")
		_, err := scanner.WriteAssessments(t.Context(), request(t, digest).Resource, []scan.AssessmentDecision{decision})
		require.ErrorIs(t, err, blackduck.ErrNotReady)
		_, err = scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, blackduck.ErrNotReady)
	})

	t.Run("a call that was given up", func(t *testing.T) {
		_, scanner, decision := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := scanner.WriteAssessments(ctx, request(t, digest).Resource, []scan.AssessmentDecision{decision})
		require.ErrorIs(t, err, context.Canceled)
	})
}

// TestWriteAssessmentsStaysOnItsHost pins that the remediation Black Duck names in its
// list is written on the configured host, whatever host the link names.
func TestWriteAssessmentsStaysOnItsHost(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithPublicURL("https://blackduck.example.invalid"))
	fake.SetFindings(openssl)
	scanner := connected(t, fake)
	finding := scanned(t, scanner)["BDSA-2021-3475"]
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(written(t, scanner, decide(t, finding, "IGNORED", odgComment))))
	require.Len(t, accepted(fake), 1, "the write reached the server the scanner is configured with")
}
