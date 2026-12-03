package componentversion_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// justifiedRescoring says why the vulnerability the tests are about does not count, in
// the terms of VEX.
const justifiedRescoring = `
- finding_type: finding/vulnerability
  subject: {package_name: openssl, cve: CVE-2024-0001}
  scope: artefact
  resource: {component_name: example.org/app, name: data}
  severity: NONE
  comment: the vulnerable function is not linked
  justification: vulnerable_code_not_present
  created_at: 2026-11-20T08:30:00Z
`

// twoResources describes example.org/app:1.0.0 with a resource the scanner scans and one
// it does not.
const twoResources = `
components:
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    resources:
      - name: data
        version: 1.0.0
        type: blob
        input: {type: utf8/v1, text: "some content"}
      - name: more
        version: 2.0.0
        type: blob
        input: {type: utf8/v1, text: "other content"}
`

func TestScanCycloneDX(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "cyclonedx")
	r.NoError(err)
	header, ok := cyclonedx.ReadHeader([]byte(output))
	r.True(ok, "output: %s", output)
	r.Equal("1.6", header.SpecVersion)
	r.Regexp(`^urn:uuid:[0-9a-f-]{36}$`, header.SerialNumber)
	r.False(header.Timestamp.IsZero())
	r.Contains(output, `"name": "example.org/app"`, "the document is about the component version")
	r.Contains(output, `"ocm.software:odg:triage-policy"`)

	// The document is read back as the finding the scanner reported.
	findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(output))
	r.NoError(err)
	r.Zero(skipped)
	r.Len(findings, 1)
	want := criticalVulnerability()
	want.URLs = []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0001"}
	r.Equal(want, findings[0].VulnerabilityFinding)
	r.Equal(&cyclonedx.Analysis{State: cyclonedx.AnalysisInTriage}, findings[0].Analysis, "nobody decided")
	r.Equal("data", findings[0].Within.Name)
	r.Regexp(`^pkg:generic/data@1\.0\.0\?checksum=sha256:[0-9a-f]{64}$`, findings[0].Within.PURL)

	// A rescoring with its justification is the analysis.
	output, err = runOCMScan(t, ref, "--config", cfg, "-o", "cyclonedx", "--rescorings", writeFile(t, "rescorings.yaml", justifiedRescoring))
	r.NoError(err)
	findings, _, err = cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(output))
	r.NoError(err)
	r.Len(findings, 1)
	r.Equal(cyclonedx.AnalysisNotAffected, findings[0].Analysis.State)
	r.Equal("code_not_present", findings[0].Analysis.Justification)
	r.Equal("the vulnerable function is not linked", findings[0].Analysis.Detail)
	r.Equal("2026-11-20T08:30:00Z", findings[0].Analysis.FirstIssued.UTC().Format("2006-01-02T15:04:05Z"))
	r.Contains(output, `"value": "vulnerable_code_not_present"`, "the code of VEX, as a property")
	r.Contains(output, `"name": "ocm.software:odg:rescoring-scope"`)
}

// TestScanCycloneDXOfSeveralResources: one document for the run, a component per
// resource, and what was not scanned among them.
func TestScanCycloneDXOfSeveralResources(t *testing.T) {
	r := require.New(t)
	scanner := newVulnerabilityScannerStub("trivy")
	scanner.report = func(req scan.Request) (*scan.Report, error) {
		if req.Resource.Name == "more" {
			return nil, scan.ErrUnsupported
		}
		return newReport(req, scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability()}}), nil
	}
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	ref := buildCTFRepository(t, twoResources) + "//example.org/app:1.0.0"

	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "cyclonedx")
	r.NoError(err, "a skipped resource is no failure")
	// The reader has no model of components: the properties are checked as text, the
	// findings as it reads them.
	r.Equal(1, strings.Count(output, `"bomFormat"`), "one document")
	r.Contains(output, `"bom-ref": "example.org/app:1.0.0/data:1.0.0@sha256:`)
	r.Contains(output, `"bom-ref": "example.org/app:1.0.0/more:2.0.0@sha256:`)
	r.Equal(1, strings.Count(output, `"value": "skipped"`))
	r.Equal(1, strings.Count(output, `"value": "succeeded"`))
	r.Contains(output, `"name": "ocm.software:odg:scan-reason"`)
	findings, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(output))
	r.NoError(err)
	r.Len(findings, 1)
	r.Equal("data", findings[0].Within.Name)
}

func TestScanOpenVEX(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "openvex")
	r.NoError(err)
	document, err := vex.Read(strings.NewReader(output))
	r.NoError(err, "output: %s", output)
	r.NoError(document.Validate())
	r.Len(document.Statements, 1)
	statement := document.Statements[0]
	r.Equal("CVE-2024-0001", statement.Vulnerability.Name)
	r.Equal(vex.StatusUnderInvestigation, statement.Status)
	r.Len(statement.Products, 1)
	r.Regexp(`^pkg:generic/data@1\.0\.0\?checksum=sha256:[0-9a-f]{64}$`, statement.Products[0].ID)
	r.Len(statement.Products[0].Hashes["sha-256"], 64)
	r.Equal([]vex.Component{vex.PackageComponent("openssl", "1.1.1", "pkg:apk/alpine/openssl@1.1.1")}, statement.Products[0].Subcomponents)
	r.Contains(statement.StatusNotes, "odg: datasource=trivy severity=CRITICAL effective-severity=CRITICAL effective-severity-value=8 due-date=")

	output, err = runOCMScan(t, ref, "--config", cfg, "-o", "openvex", "--rescorings", writeFile(t, "rescorings.yaml", justifiedRescoring))
	r.NoError(err)
	document, err = vex.Read(strings.NewReader(output))
	r.NoError(err)
	statement = document.Statements[0]
	r.Equal(vex.StatusNotAffected, statement.Status)
	r.Equal(triage.JustificationVulnerableCodeNotPresent, statement.Justification)
	r.Equal("the vulnerable function is not linked", statement.ImpactStatement)
	r.Equal("2026-11-20T08:30:00Z", statement.Timestamp.UTC().Format("2006-01-02T15:04:05Z"))
	r.Contains(statement.StatusNotes, "effective-severity=NONE")
	r.Contains(statement.StatusNotes, "rescoring-scope=artefact")
}

func TestScanSARIF(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "sarif")
	r.NoError(err)
	log, err := sarif.Read(strings.NewReader(output))
	r.NoError(err, "output: %s", output)
	r.Len(log.Runs, 1)
	run := log.Runs[0]
	r.Equal("trivy", run.Tool.Driver.Name)
	r.Equal("1.2.3", run.Tool.Driver.Version)
	r.Len(run.Tool.Driver.Rules, 1)
	r.Equal("CVE-2024-0001", run.Tool.Driver.Rules[0].ID)
	r.Equal("9.8", run.Tool.Driver.Rules[0].Properties["security-severity"])
	r.True(run.Invocations[0].ExecutionSuccessful)
	r.Len(run.Results, 1)
	result := run.Results[0]
	r.Equal("CVE-2024-0001", result.RuleID)
	r.Equal("error", result.Level)
	r.Empty(result.Suppressions)
	r.Equal("example.org/app/data", result.Locations[0].PhysicalLocation.ArtifactLocation.URI)
	r.Equal("CRITICAL", result.Properties["ocm.software:odg:effective-severity"])
	r.Len(result.PartialFingerprints["odgFinding/v1"], 64)

	output, err = runOCMScan(t, ref, "--config", cfg, "-o", "sarif", "--rescorings", writeFile(t, "rescorings.yaml", justifiedRescoring))
	r.NoError(err)
	log, err = sarif.Read(strings.NewReader(output))
	r.NoError(err)
	rescored := log.Runs[0].Results[0]
	r.Equal("informational", rescored.Kind)
	r.Equal("none", rescored.Level)
	r.Equal([]sarif.Suppression{{
		Kind: "external", Status: "accepted", Justification: "the vulnerable function is not linked [vulnerable_code_not_present]",
	}}, rescored.Suppressions)
	r.Equal("vulnerable_code_not_present", rescored.Properties["ocm.software:odg:justification"])
	r.Equal(result.PartialFingerprints, rescored.PartialFingerprints, "the same finding in every run")
}

func TestScanJustification(t *testing.T) {
	r := require.New(t)
	scanner, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	document, err := runOCMScanJSON(t, ref, "--config", cfg, "--rescorings", writeFile(t, "rescorings.yaml", justifiedRescoring))
	r.NoError(err)
	rescoring := document.Results[0].Findings[0].Rescoring
	r.NotNil(rescoring)
	r.Equal("vulnerable_code_not_present", rescoring.Justification)
	r.Equal("artefact", rescoring.Scope)

	// A justification says why a finding does not count: it cannot come with a severity
	// that does. Found when the file is read, before anything is scanned.
	requests := len(scanner.scannedResourceNames())
	path := writeFile(t, "rescorings.yaml", strings.Replace(justifiedRescoring, "severity: NONE", "severity: LOW", 1))
	_, err = runOCMScan(t, ref, "--config", cfg, "--rescorings", path)
	r.EqualError(err, `invalid rescorings file "`+path+`": entry 1 has the justification "vulnerable_code_not_present" and the severity "LOW": `+
		`a justification says why a finding does not affect the resource, and belongs to a rescoring to a severity of value 0`)
	path = writeFile(t, "rescorings.yaml", strings.Replace(justifiedRescoring, "vulnerable_code_not_present", "code_not_present", 1))
	_, err = runOCMScan(t, ref, "--config", cfg, "--rescorings", path)
	r.ErrorContains(err, `unknown justification "code_not_present", must be one of component_not_present`)
	r.Len(scanner.scannedResourceNames(), requests, "nothing is scanned")
}

// TestScanAppliesVEX: a VEX document in place of a rescorings file. The documents are the
// ones the command writes: what one run decided is what the next run reads.
func TestScanAppliesVEX(t *testing.T) {
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)
	rescorings := writeFile(t, "rescorings.yaml", justifiedRescoring)

	for _, format := range []string{"openvex", "cyclonedx"} {
		t.Run(format, func(t *testing.T) {
			r := require.New(t)
			written, err := runOCMScan(t, ref, "--config", cfg, "-o", format, "--rescorings", rescorings)
			r.NoError(err)
			path := writeFile(t, "vex.json", written)

			document, err := runOCMScanJSON(t, ref, "--config", cfg, "--rescorings", path)
			r.NoError(err)
			finding := document.Results[0].Findings[0]
			r.Equal("CRITICAL", finding.Severity)
			r.Equal("NONE", finding.EffectiveSeverity)
			r.Nil(finding.DueDate)
			r.NotNil(finding.Rescoring)
			r.Equal("NONE", finding.Rescoring.Severity)
			r.Equal("vulnerable_code_not_present", finding.Rescoring.Justification, "the justification is kept")
			r.Contains(finding.Rescoring.Comment, "VEX not_affected: the vulnerable function is not linked")
			r.Equal("artefact", finding.Rescoring.Scope, "the default scope of what a VEX document says")

			// How far the statement reaches is the caller's to say.
			document, err = runOCMScanJSON(t, ref, "--config", cfg, "--rescorings", path, "--rescoring-scope", "single")
			r.NoError(err)
			r.Equal("single", document.Results[0].Findings[0].Rescoring.Scope)

			// What does not count does not fail the command.
			_, err = runOCMScan(t, ref, "--config", cfg, "--rescorings", path, "--fail-on", "LOW")
			r.NoError(err)
		})
	}
}

func TestScanAppliesVEXOfOthers(t *testing.T) {
	r := require.New(t)
	scanner, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)
	statement := func(product, status, more string) string {
		return `{"@context": "https://openvex.dev/ns/v0.2.0", "@id": "https://example.org/vex/1", "author": "Example Inc.",
			"timestamp": "2026-11-01T12:00:00Z", "version": 1, "statements": [{
				"vulnerability": {"name": "CVE-2024-0001"}, "products": [` + product + `], "status": "` + status + `"` + more + `}]}`
	}
	effective := func(document string, args ...string) string {
		t.Helper()
		out, err := runOCMScanJSON(t, append([]string{ref, "--config", cfg, "--rescorings", writeFile(t, "vex.json", document)}, args...)...)
		r.NoError(err)
		return out.Results[0].Findings[0].EffectiveSeverity
	}
	const justified = `, "justification": "component_not_present"`

	// A statement about the package, wherever it is found.
	r.Equal("NONE", effective(statement(`{"@id": "pkg:apk/alpine/openssl@1.1.1"}`, "not_affected", justified)))
	r.Equal("NONE", effective(statement(`{"@id": "pkg:apk/alpine/openssl"}`, "fixed", "")), "every version")
	r.Equal("CRITICAL", effective(statement(`{"@id": "pkg:apk/alpine/openssl@3.0.0"}`, "fixed", "")), "another version")
	r.Equal("CRITICAL", effective(statement(`{"@id": "pkg:apk/alpine/zlib@1.1.1"}`, "not_affected", justified)), "another package")
	// A statement that decides nothing.
	r.Equal("CRITICAL", effective(statement(`{"@id": "pkg:apk/alpine/openssl@1.1.1"}`, "affected", `, "action_statement": "update"`)))
	r.Equal("CRITICAL", effective(statement(`{"@id": "pkg:apk/alpine/openssl@1.1.1"}`, "under_investigation", "")))
	// A statement about another artifact.
	other := `{"@id": "pkg:oci/app@sha256%3A` + strings.Repeat("0", 64) + `"}`
	r.Equal("CRITICAL", effective(statement(other, "not_affected", justified)))

	// A statement about the artifact as a whole: the digest of the resource is the one
	// the scanner was told.
	digest := scanner.requests[0].Resource.Digest
	whole := `{"@id": "https://example.org/artifacts/data", "hashes": {"sha-256": "` + strings.TrimPrefix(digest, "sha256:") + `"}}`
	r.Equal("NONE", effective(statement(whole, "not_affected", justified)))

	// What cannot be read as VEX is an error of the file, before anything is scanned.
	requests := len(scanner.scannedResourceNames())
	path := writeFile(t, "vex.json", statement(whole, "wontfix", ""))
	_, err := runOCMScan(t, ref, "--config", cfg, "--rescorings", path)
	r.EqualError(err, `reading the VEX document "`+path+`" failed: invalid OpenVEX document: statements[0]: unknown status "wontfix", `+
		`must be one of "not_affected", "affected", "fixed", "under_investigation"`)
	r.Len(scanner.scannedResourceNames(), requests)

	// The scope is for what a VEX document says: a rescorings file names its own.
	_, err = runOCMScan(t, ref, "--config", cfg, "--rescoring-scope", "global")
	r.EqualError(err, "--rescoring-scope is the scope of the rescorings read from a VEX document: give one with --rescorings")
	path = writeFile(t, "rescorings.yaml", justifiedRescoring)
	_, err = runOCMScan(t, ref, "--config", cfg, "--rescorings", path, "--rescoring-scope", "global")
	r.EqualError(err, `--rescoring-scope is the scope of the rescorings read from a VEX document; "`+path+`" is a rescorings file, whose entries name their scope`)
	_, err = runOCMScan(t, ref, "--config", cfg, "--rescorings", path, "--rescoring-scope", "everywhere")
	r.ErrorContains(err, "rescoring-scope")
	r.Len(scanner.scannedResourceNames(), requests)
}

// TestScanFailOnWhateverTheFormat: the format of the output changes nothing about when
// the command fails, and the document is written all the same.
func TestScanFailOnWhateverTheFormat(t *testing.T) {
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)
	rescorings := writeFile(t, "rescorings.yaml", justifiedRescoring)
	for _, format := range []string{"cyclonedx", "openvex", "sarif"} {
		t.Run(format, func(t *testing.T) {
			output, err := runOCMScan(t, ref, "--config", cfg, "-o", format, "--fail-on", "HIGH")
			require.EqualError(t, err, "findings at or above HIGH found")
			require.Contains(t, output, "CVE-2024-0001")

			_, err = runOCMScan(t, ref, "--config", cfg, "-o", format, "--fail-on", "HIGH", "--rescorings", rescorings)
			require.NoError(t, err, "rescored below it")
		})
	}
}

// TestScanFormatsOfWhatWasNotScanned: where a resource that was skipped, or failed to
// scan, shows in each format.
func TestScanFormatsOfWhatWasNotScanned(t *testing.T) {
	r := require.New(t)
	scanner := newVulnerabilityScannerStub("trivy")
	scanner.report = func(req scan.Request) (*scan.Report, error) {
		if req.Resource.Name == "more" {
			return nil, scan.NewToolError(nil, []byte("FATAL\tthe archive is damaged\n"))
		}
		return nil, scan.ErrUnsupported
	}
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	ref := buildCTFRepository(t, twoResources) + "//example.org/app:1.0.0"

	// SARIF: notifications of the run, which did not succeed.
	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "sarif")
	r.EqualError(err, "1 resource(s) failed to scan")
	log, err := sarif.Read(strings.NewReader(output))
	r.NoError(err)
	r.Len(log.Runs, 1)
	r.Empty(log.Runs[0].Results)
	r.False(log.Runs[0].Invocations[0].ExecutionSuccessful)
	notifications := log.Runs[0].Invocations[0].ToolExecutionNotifications
	r.Len(notifications, 2)
	r.Equal("note", notifications[0].Level)
	r.Contains(notifications[0].Message.Text, "example.org/app:1.0.0/data:1.0.0 was skipped: ")
	r.Equal("error", notifications[1].Level)
	r.Contains(notifications[1].Message.Text, "example.org/app:1.0.0/more:2.0.0 failed to scan: ")
	r.Contains(notifications[1].Message.Text, "the archive is damaged")

	// CycloneDX: components that say what became of their scan.
	output, err = runOCMScan(t, ref, "--config", cfg, "-o", "cyclonedx")
	r.EqualError(err, "1 resource(s) failed to scan")
	_, ok := cyclonedx.ReadHeader([]byte(output))
	r.True(ok)
	r.Equal(1, strings.Count(output, `"value": "skipped"`))
	r.Equal(1, strings.Count(output, `"value": "failed"`))
	r.Contains(output, "the archive is damaged")
	r.NotContains(output, `"vulnerabilities"`)

	// OpenVEX: nothing. A document without statements, and the log says that it is
	// not one a validator accepts.
	output, logged, err := runOCMScanWithLogs(t, ref, "--config", cfg, "-o", "openvex")
	r.EqualError(err, "1 resource(s) failed to scan")
	document, err := vex.Read(bytes.NewReader([]byte(output)))
	r.NoError(err)
	r.Empty(document.Statements)
	r.Contains(strings.Join(logged, "\n"), "the OpenVEX document has no statements")
}

// TestScanFormatsOfOtherFindings: licences have a place in CycloneDX and SARIF, and none
// in a VEX document.
func TestScanFormatsOfOtherFindings(t *testing.T) {
	r := require.New(t)
	licenses := &stub{
		capabilities: scan.Capabilities{Name: "licenses", Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}},
		report: func(req scan.Request) (*scan.Report, error) {
			return newReport(req, scan.PlatformResult{Other: []scan.Finding{
				{Type: scan.FindingTypeLicense, Data: []byte(`{"package_name":"readline","package_version":"8.2","license":{"name":"GPL-3.0-or-later"}}`)},
			}}), nil
		},
	}
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"licenses": licenses}), map[string]any{
		"type": "triage.config.ocm.software/v1alpha1",
		"findings": []any{map[string]any{
			"type": "finding/license",
			"categorisations": []any{
				map[string]any{
					"id": "BLOCKER", "display_name": "blocker", "value": 4, "allowed_processing_time": "30d", "rescoring": "manual",
					"selector": map[string]any{"license_names": []any{"GPL-.*"}},
				},
				map[string]any{"id": "OK", "display_name": "ok", "value": 0, "selector": map[string]any{"license_names": []any{".*"}}},
			},
		}},
	})
	ref := appReferenceInNewRepository(t)

	output, err := runOCMScan(t, ref, "--config", cfg, "--scanner", "licenses", "-o", "cyclonedx")
	r.NoError(err)
	r.Contains(output, `"name": "GPL-3.0-or-later"`)
	r.Contains(output, `"name": "readline"`)
	r.NotContains(output, `"vulnerabilities"`)

	output, err = runOCMScan(t, ref, "--config", cfg, "--scanner", "licenses", "-o", "sarif")
	r.NoError(err)
	log, err := sarif.Read(strings.NewReader(output))
	r.NoError(err)
	r.Len(log.Runs[0].Results, 1)
	r.Equal("GPL-3.0-or-later", log.Runs[0].Results[0].RuleID)
	r.Equal("error", log.Runs[0].Results[0].Level)

	output, logged, err := runOCMScanWithLogs(t, ref, "--config", cfg, "--scanner", "licenses", "-o", "openvex")
	r.NoError(err)
	document, err := vex.Read(strings.NewReader(output))
	r.NoError(err)
	r.Empty(document.Statements)
	r.Contains(strings.Join(logged, "\n"), "findings that are no vulnerabilities have no place in the output format and were left out findings=1 format=openvex")
}
