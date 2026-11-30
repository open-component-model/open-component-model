package scantest

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"slices"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// unknownKind is a target kind no scanner knows.
const unknownKind scan.TargetKind = "scantest"

func capabilities(t testingT, scanner scan.Scanner) scan.Capabilities {
	t.Helper()
	declared, err := scanner.Capabilities(t.Context())
	require.NoError(t, err, "the scanner under test must be ready")
	return declared
}

// request returns a scan request for target on behalf of a resource the scanner scans.
func request(declared scan.Capabilities, target scan.Target) scan.Request {
	resourceType := "ociImage"
	if !declared.AcceptsResourceType(resourceType) {
		resourceType = declared.ResourceTypes[0]
	}
	return scan.Request{
		Resource: scan.Resource{
			ComponentName:    "example.org/scantest",
			ComponentVersion: "1.0.0",
			Name:             "image",
			Version:          "1.0.0",
			Type:             resourceType,
			Digest:           "sha256:5ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57",
		},
		Target: target,
	}
}

// target returns the fixture target of a kind, or a small one for kinds without fixture.
func target(kind scan.TargetKind, f Fixtures) scan.Target {
	switch kind {
	case scan.TargetKindSBOM:
		return scan.Target{Kind: kind, Parts: f.SBOMParts}
	case scan.TargetKindOCILayout:
		return scan.Target{Kind: kind, Parts: []scan.Part{{Content: f.Layout}}}
	default:
		return scan.Target{Kind: kind, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("scantest"))}}}
	}
}

func checkCapabilities(t testingT, scanner scan.Scanner) {
	t.Helper()
	declared := capabilities(t, scanner)
	require.NotEmpty(t, declared.Name, "a scanner has a name: it is the datasource of its findings")
	require.NotEmpty(t, declared.FindingTypes, "a scanner declares at least one finding type")
	for _, findingType := range declared.FindingTypes {
		require.NotEmpty(t, findingType, "a finding type has a name")
	}
	for _, kind := range declared.TargetKinds {
		require.True(t, kind.Valid(), "target kind %q does not exist", kind)
	}
	for _, resourceType := range declared.ResourceTypes {
		require.NotEmpty(t, resourceType, "a resource type has a name")
	}
}

func checkUnsupported(t testingT, scanner scan.Scanner, f Fixtures) {
	t.Helper()
	declared := capabilities(t, scanner)
	kinds := []scan.TargetKind{unknownKind}
	for _, kind := range []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile} {
		if !declared.AcceptsTarget(kind) {
			kinds = append(kinds, kind)
		}
	}
	for _, kind := range kinds {
		report, err := scanner.Scan(t.Context(), request(declared, target(kind, f)))
		require.ErrorIs(t, err, scan.ErrUnsupported, "a %s target must be refused as unsupported", kind)
		require.Nil(t, report, "a refused scan has no report")
	}
}

func checkSBOMTarget(t testingT, scanner scan.Scanner, f Fixtures) *scan.Report {
	t.Helper()
	declared := capabilities(t, scanner)
	report, err := scanner.Scan(t.Context(), request(declared, target(scan.TargetKindSBOM, f)))
	require.NoError(t, err)
	checkReport(t, declared, scan.TargetKindSBOM, report)

	checkSBOMResults(t, target(scan.TargetKindSBOM, f).Parts, report)
	return report
}

// checkSBOMResults checks that the results of an sbom target have one of the two shapes
// the contract allows: one result per part with the part's platform, in part order, or
// exactly one result without a platform from a scanner that cannot attribute findings.
func checkSBOMResults(t testingT, parts []scan.Part, report *scan.Report) {
	t.Helper()
	if len(report.Results) == 1 && report.Results[0].Platform == "" {
		// The scanner does not attribute findings to platforms.
		return
	}
	if len(report.Results) == 1 && len(parts) > 1 {
		require.Empty(t, report.Results[0].Platform,
			"one result for an sbom target of %d parts covers every part and must not name a platform", len(parts))
	}
	require.Len(t, report.Results, len(parts),
		"an sbom target has one result per part, or one result without a platform for all of them")
	for i, part := range parts {
		require.Equal(t, part.Platform, report.Results[i].Platform,
			"result %d must carry the platform of part %d: results are in part order", i, i)
	}
}

func checkLayoutTarget(t testingT, scanner scan.Scanner, f Fixtures) *scan.Report {
	t.Helper()
	declared := capabilities(t, scanner)
	report, err := scanner.Scan(t.Context(), request(declared, target(scan.TargetKindOCILayout, f)))
	require.NoError(t, err)
	checkReport(t, declared, scan.TargetKindOCILayout, report)

	require.Len(t, report.Results, 2, "the layout has two images; its attestation manifest is none")
	require.NotEqual(t, report.Results[0].Platform, report.Results[1].Platform, "the two images have different platforms")
	for i, result := range report.Results {
		require.NotEmpty(t, result.Platform, "result %d: the platform of an image comes from the layout", i)
	}
	return report
}

// checkReport checks what holds for every report.
func checkReport(t testingT, declared scan.Capabilities, kind scan.TargetKind, report *scan.Report) {
	t.Helper()
	require.NotNil(t, report, "a successful scan has a report")
	require.Equal(t, kind, report.Target, "the report names the kind of target that was scanned")
	require.NotEmpty(t, report.Results, "a report is never without results")
	require.False(t, report.StartedAt.IsZero(), "the report says when the scan started")
	require.False(t, report.FinishedAt.Before(report.StartedAt), "the scan finished after it started")

	for i, result := range report.Results {
		if len(result.Vulnerabilities) > 0 {
			require.Contains(t, declared.FindingTypes, scan.FindingTypeVulnerability,
				"result %d has vulnerabilities, a finding type the scanner does not declare", i)
		}
		for j, vulnerability := range result.Vulnerabilities {
			require.NotEmpty(t, vulnerability.PackageName, "result %d: vulnerability %d has no package name", i, j)
			require.NotEmpty(t, vulnerability.PackageVersion, "result %d: vulnerability %d has no package version", i, j)
			require.NotEmpty(t, vulnerability.CVE, "result %d: vulnerability %d has no id", i, j)
		}
		for j, finding := range result.Other {
			require.NotEqual(t, scan.FindingTypeVulnerability, finding.Type,
				"result %d: finding %d is a vulnerability and belongs to Vulnerabilities", i, j)
			require.Contains(t, declared.FindingTypes, finding.Type,
				"result %d: finding %d is of a type the scanner does not declare", i, j)
			require.True(t, finding.Data.IsValid() && finding.Data.Kind() == jsontext.KindBeginObject,
				"result %d: the data of finding %d is not a JSON object: %s", i, j, finding.Data)
		}
		if result.SBOM != nil {
			require.Contains(t, []string{scan.SBOMFormatCycloneDX, scan.SBOMFormatSPDX}, result.SBOM.Format, "result %d: sbom format", i)
			document := jsontext.Value(result.SBOM.Document)
			require.True(t, document.IsValid() && document.Kind() == jsontext.KindBeginObject, "result %d: the sbom is not a JSON object", i)
		}
	}
}

// checkService serves the scanner over the scanner contract and checks that what a
// client receives is what the scanner returned.
func checkService(t testingT, scanner scan.Scanner, f Fixtures, tempDir string) {
	t.Helper()
	recorder := &recordingScanner{Scanner: scanner}
	server := httptest.NewServer(service.NewHandler(recorder, 1, tempDir))
	defer server.Close()
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client, err := service.NewClient(server.URL, &http.Client{Transport: transport})
	require.NoError(t, err)

	declared := capabilities(t, scanner)
	remote, err := client.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, normaliseCapabilities(declared), normaliseCapabilities(*remote), "the capabilities change on their way through the service")

	scanned := 0
	for _, kind := range []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout} {
		if !declared.AcceptsTarget(kind) {
			continue
		}
		scanned++
		received, accepted, err := client.Scan(t.Context(), request(declared, target(kind, f)))
		require.NoError(t, err, "scanning a %s target through the service", kind)
		require.Nil(t, accepted)
		require.NotNil(t, recorder.report, "the scan did not reach the scanner")
		require.Equal(t, normaliseReport(t, recorder.report), normaliseReport(t, received),
			"the report of a %s target changes on its way through the service", kind)
	}
	require.Positive(t, scanned, "the scanner accepts neither sbom nor oci_layout targets: nothing was scanned")
}

// checkRematch scans the layout, then the SBOMs that scan returned, and compares.
func checkRematch(t testingT, scanner scan.Scanner, f Fixtures) {
	t.Helper()
	declared := capabilities(t, scanner)
	content, err := scanner.Scan(t.Context(), request(declared, target(scan.TargetKindOCILayout, f)))
	require.NoError(t, err)
	require.NotEmpty(t, content.Results)

	rematch := scan.Target{Kind: scan.TargetKindSBOM}
	for i, result := range content.Results {
		if result.SBOM == nil {
			continue
		}
		require.Len(t, rematch.Parts, i, "either every result of a content scan has an sbom or none has")
		mediaType := result.SBOM.MediaType()
		require.NotEmpty(t, mediaType, "result %d: sbom format %q is not known", i, result.SBOM.Format)
		rematch.Parts = append(rematch.Parts, scan.Part{
			Platform:  result.Platform,
			MediaType: mediaType,
			Content:   direct.NewFromBytes(result.SBOM.Document, direct.WithMediaType(mediaType)),
		})
	}
	if len(rematch.Parts) == 0 {
		// A scanner that takes no inventory has nothing to match again.
		return
	}
	require.Len(t, rematch.Parts, len(content.Results), "either every result of a content scan has an sbom or none has")

	matched, err := scanner.Scan(t.Context(), request(declared, rematch))
	require.NoError(t, err)
	checkSBOMResults(t, rematch.Parts, matched)
	for _, result := range matched.Results {
		require.Nil(t, result.SBOM, "platform %q: the result of an sbom target has no sbom", result.Platform)
	}
	if len(matched.Results) != len(content.Results) {
		// One result without a platform for all parts: it holds what the content scan
		// found on any platform.
		var all scan.PlatformResult
		for _, result := range content.Results {
			all.Vulnerabilities = append(all.Vulnerabilities, result.Vulnerabilities...)
			all.Other = append(all.Other, result.Other...)
		}
		require.Equal(t, findingKeys(t, all), findingKeys(t, matched.Results[0]),
			"scanning the sboms of the content scan must find what the content scan found")
		return
	}
	for i := range content.Results {
		require.Equal(t, findingKeys(t, content.Results[i]), findingKeys(t, matched.Results[i]),
			"platform %q: scanning the sbom of the content scan must find what the content scan found",
			content.Results[i].Platform)
	}
}

// findingKeys returns what identifies the findings of a result, sorted. Vulnerabilities
// are identified by their key, other findings by their type and data.
func findingKeys(t testingT, result scan.PlatformResult) []string {
	t.Helper()
	keys := make([]string, 0, len(result.Vulnerabilities)+len(result.Other))
	for _, vulnerability := range result.Vulnerabilities {
		keys = append(keys, string(scan.FindingTypeVulnerability)+"|"+vulnerability.Key())
	}
	for _, finding := range result.Other {
		keys = append(keys, string(finding.Type)+"|"+string(canonical(t, finding.Data)))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// recordingScanner remembers the last report of the scanner it wraps.
type recordingScanner struct {
	scan.Scanner
	report *scan.Report
}

func (r *recordingScanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	report, err := r.Scanner.Scan(ctx, req)
	r.report = report
	return report, err
}

// normaliseReport returns a copy of report in which everything the contract treats as
// equal is equal: instants in any zone, JSON in any formatting, empty and absent lists.
func normaliseReport(t testingT, report *scan.Report) scan.Report {
	t.Helper()
	normalised := scan.Report{
		Target:      report.Target,
		DBUpdatedAt: instant(report.DBUpdatedAt),
		StartedAt:   instant(report.StartedAt),
		FinishedAt:  instant(report.FinishedAt),
	}
	if len(report.Details) > 0 {
		normalised.Details = report.Details
	}
	for _, result := range report.Results {
		copied := scan.PlatformResult{Platform: result.Platform, Digest: result.Digest}
		for _, vulnerability := range result.Vulnerabilities {
			if len(vulnerability.Aliases) == 0 {
				vulnerability.Aliases = nil
			}
			if len(vulnerability.URLs) == 0 {
				vulnerability.URLs = nil
			}
			vulnerability.Assessment = normaliseAssessment(t, vulnerability.Assessment)
			copied.Vulnerabilities = append(copied.Vulnerabilities, vulnerability)
		}
		for _, finding := range result.Other {
			copied.Other = append(copied.Other, scan.Finding{
				Type:       finding.Type,
				Data:       canonical(t, finding.Data),
				Assessment: normaliseAssessment(t, finding.Assessment),
			})
		}
		if result.SBOM != nil {
			copied.SBOM = &scan.SBOM{Format: result.SBOM.Format, Document: canonical(t, result.SBOM.Document)}
		}
		normalised.Results = append(normalised.Results, copied)
	}
	return normalised
}

func normaliseAssessment(t testingT, assessment *scan.SourceAssessment) *scan.SourceAssessment {
	t.Helper()
	if assessment == nil {
		return nil
	}
	normalised := *assessment
	normalised.UpdatedAt = instant(assessment.UpdatedAt)
	normalised.Raw = nil
	if len(assessment.Raw) > 0 {
		normalised.Raw = canonical(t, assessment.Raw)
	}
	return &normalised
}

func normaliseCapabilities(declared scan.Capabilities) scan.Capabilities {
	declared.DBUpdatedAt = instant(declared.DBUpdatedAt)
	if len(declared.ResourceTypes) == 0 {
		declared.ResourceTypes = nil
	}
	if len(declared.TargetKinds) == 0 {
		declared.TargetKinds = nil
	}
	return declared
}

// instant returns t without what does not belong to the instant it names.
func instant(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Round(0)
}

// canonical returns the JSON value in its one canonical form.
func canonical(t testingT, value []byte) jsontext.Value {
	t.Helper()
	copied := jsontext.Value(value).Clone()
	require.NoError(t, copied.Canonicalize(), "not valid JSON: %s", value)
	return copied
}
