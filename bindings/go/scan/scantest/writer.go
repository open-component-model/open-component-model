package scantest

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// Writeback says how the write-back of a scanner is exercised.
type Writeback struct {
	// Status is a status literal of the scanner's source that says a finding is decided,
	// for example "NOT_AFFECTED": what a triage policy maps a decision to.
	Status string
}

// RunWriter checks that the scanners newScanner returns keep the part of the scanner
// contract that is about writing assessments back ([scan.AssessmentWriter]). It is for
// scanners that declare [scan.Capabilities.Writeback], whose tests call it beside [Run].
// Each check is a subtest with a scanner of its own, which must report at least one
// finding for the fixtures:
//
//   - The scanner declares write-back and implements the writer.
//   - A decision for a finding of the last scan is written, and the next scan reports
//     it as the assessment of that finding, with the written status, a comment that
//     starts as the written one does and as set by automation: it is not the decision
//     of a person at the source. A decision for a finding the source does not hold is
//     answered not_found. Writing the same decisions again changes nothing and says so
//     (unchanged). A decision without status resets the finding: the next scan does
//     not report the written status any more.
//   - Served by [service.NewHandler] and written through a [service.Client], the
//     scanner does the same.
//   - An artifact without digest is refused with an error matching
//     [scan.ErrUnsupported].
func RunWriter(t *testing.T, newScanner func(t *testing.T) scan.Scanner, f Fixtures, w Writeback) {
	t.Helper()
	require.NotEmpty(t, w.Status, "the suite needs a status to write")

	t.Run("capabilities", func(t *testing.T) {
		checkWriterCapabilities(t, newScanner(t))
	})
	t.Run("a written decision is the assessment the next scan reports", func(t *testing.T) {
		scanner := newScanner(t)
		writer, ok := scanner.(scan.AssessmentWriter)
		require.True(t, ok, "the scanner does not implement scan.AssessmentWriter")
		checkWriteback(t, scanner, writer, f, w)
	})
	t.Run("service round trip", func(t *testing.T) {
		scanner := newScanner(t)
		server := httptest.NewServer(service.NewHandler(scanner, 1, t.TempDir()))
		defer server.Close()
		transport := &http.Transport{DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		client, err := service.NewClient(server.URL, &http.Client{Transport: transport})
		require.NoError(t, err)
		checkWriteback(t, scanner, client, f, w)
	})
	t.Run("an artifact without digest", func(t *testing.T) {
		checkWriterNeedsDigest(t, newScanner(t), w)
	})
}

func checkWriterCapabilities(t testingT, scanner scan.Scanner) {
	t.Helper()
	require.True(t, capabilities(t, scanner).Writeback, "a scanner that writes assessments back declares it in its capabilities")
	_, ok := scanner.(scan.AssessmentWriter)
	require.True(t, ok, "a scanner that declares write-back implements scan.AssessmentWriter")
}

func checkWriterNeedsDigest(t testingT, scanner scan.Scanner, w Writeback) {
	t.Helper()
	writer, ok := scanner.(scan.AssessmentWriter)
	require.True(t, ok, "the scanner does not implement scan.AssessmentWriter")
	_, err := writer.WriteAssessments(t.Context(), scan.Resource{Name: "image", Type: "ociImage"}, []scan.AssessmentDecision{{
		Type: scan.FindingTypeVulnerability, Data: unknownFinding(), Status: w.Status, Comment: scan.WrittenAssessmentPrefix + " scantest",
	}})
	require.ErrorIs(t, err, scan.ErrUnsupported, "an artifact is found at the source by its digest: without one the write must be refused as unsupported")
}

// unknownFinding is the data of a finding no source holds, in the shape of every type
// that is identified by one of its members.
func unknownFinding() jsontext.Value {
	return jsontext.Value(`{"package_name":"scantest-unknown","package_version":"0.0.0","cve":"CVE-0000-00000",` +
		`"license":{"name":"scantest-unknown"},"key":"scantest-unknown"}`)
}

// decided is a finding of a report as a decision is made about it.
type decided struct {
	findingType scan.FindingType
	data        jsontext.Value
	// vulnerability is the key of a vulnerability, data the canonical data of any other
	// finding: what the finding is found again by in a later report.
	vulnerability string
}

// firstFinding returns the first finding of a report: a vulnerability when it has one.
func firstFinding(t testingT, report *scan.Report) decided {
	t.Helper()
	for _, result := range report.Results {
		for _, vulnerability := range result.Vulnerabilities {
			data, err := plugins.MarshalJSON(vulnerability)
			require.NoError(t, err)
			return decided{findingType: scan.FindingTypeVulnerability, data: data, vulnerability: vulnerability.Key()}
		}
	}
	for _, result := range report.Results {
		for _, finding := range result.Other {
			return decided{findingType: finding.Type, data: canonical(t, finding.Data)}
		}
	}
	require.FailNow(t, "the scanner reports no finding for the fixtures: there is nothing to decide about")
	return decided{}
}

// assessmentsOf returns the assessments a report carries for a finding, one per result
// that reports it; nil for a result that reports it without one.
func assessmentsOf(t testingT, report *scan.Report, finding decided) []*scan.SourceAssessment {
	t.Helper()
	var assessments []*scan.SourceAssessment
	for _, result := range report.Results {
		for _, vulnerability := range result.Vulnerabilities {
			if finding.findingType == scan.FindingTypeVulnerability && vulnerability.Key() == finding.vulnerability {
				assessments = append(assessments, vulnerability.Assessment)
			}
		}
		for _, other := range result.Other {
			if other.Type == finding.findingType && string(canonical(t, other.Data)) == string(finding.data) {
				assessments = append(assessments, other.Assessment)
			}
		}
	}
	return assessments
}

// checkWriteback writes decisions through writer, which is the scanner itself or a
// client of the service it is served by, and looks at what the scanner reports next.
func checkWriteback(t testingT, scanner scan.Scanner, writer scan.AssessmentWriter, f Fixtures, w Writeback) {
	t.Helper()
	declared := capabilities(t, scanner)
	kind := scan.TargetKindSBOM
	if !declared.AcceptsTarget(kind) {
		kind = scan.TargetKindOCILayout
	}
	require.True(t, declared.AcceptsTarget(kind), "the scanner accepts neither sbom nor oci_layout targets: nothing can be scanned")
	req := request(declared, target(kind, f))
	scanned := func() *scan.Report {
		report, err := scanner.Scan(t.Context(), req)
		require.NoError(t, err)
		return report
	}
	outcomes := func(decisions ...scan.AssessmentDecision) []scan.AssessmentOutcome {
		results, err := writer.WriteAssessments(t.Context(), req.Resource, decisions)
		require.NoError(t, err)
		require.Len(t, results, len(decisions), "there is one result per decision")
		got := make([]scan.AssessmentOutcome, len(results))
		for i, result := range results {
			got[i] = result.Outcome
		}
		return got
	}

	finding := firstFinding(t, scanned())
	comment := scan.WrittenAssessmentPrefix + " scantest: decided elsewhere"
	decision := scan.AssessmentDecision{Type: finding.findingType, Data: finding.data, Status: w.Status, Comment: comment}
	unknown := scan.AssessmentDecision{Type: finding.findingType, Data: unknownFinding(), Status: w.Status, Comment: comment}

	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten, scan.AssessmentNotFound}, outcomes(decision, unknown),
		"a decision for a finding of the last scan is written, one for a finding the source does not hold is not found")
	reported := assessmentsOf(t, scanned(), finding)
	require.NotEmpty(t, reported, "the finding a decision was written for is no longer reported")
	for _, assessment := range reported {
		require.NotNil(t, assessment, "the scan after a write reports the finding without an assessment")
		require.Equal(t, w.Status, assessment.Status, "the scan after a write reports the written status")
		require.True(t, strings.HasPrefix(assessment.Comment, scan.WrittenAssessmentPrefix),
			"the scan after a write reports the written comment: %q does not start with %q", assessment.Comment, scan.WrittenAssessmentPrefix)
		require.True(t, assessment.Automated,
			"a status whose comment starts with %q was written back and is reported as automated: it is no decision of a person at the source",
			scan.WrittenAssessmentPrefix)
	}

	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged, scan.AssessmentNotFound}, outcomes(decision, unknown),
		"writing what the source holds already changes nothing and is answered unchanged")

	reset := scan.AssessmentDecision{Type: finding.findingType, Data: finding.data}
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentWritten}, outcomes(reset), "a decision without status resets the finding")
	reported = assessmentsOf(t, scanned(), finding)
	require.NotEmpty(t, reported, "the finding that was reset is no longer reported")
	for _, assessment := range reported {
		if assessment != nil {
			require.NotEqual(t, w.Status, assessment.Status, "the scan after a reset still reports the status that was written before")
		}
	}
	require.Equal(t, []scan.AssessmentOutcome{scan.AssessmentUnchanged}, outcomes(reset), "resetting a finding nobody decided about changes nothing")
}
