package componentversion_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	ocilayoutspec "ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// A scanner service configured under the name of a local scanner takes its place: the
// tests below scan with the default --scanner and never start a tool.
func serveTrivyStub(t *testing.T) (*stub, string) {
	t.Helper()
	scanner := newVulnerabilityScannerStub("trivy")
	return scanner, writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
}

const noneRescoring = `
- finding_type: finding/vulnerability
  subject:
    package_name: openssl
    cve: CVE-2024-0001
  scope: global
  severity: NONE
  comment: the vulnerable function is not linked
`

func TestScanTable(t *testing.T) {
	r := require.New(t)
	scanner, cfg := serveTrivyStub(t)

	output, logged, err := runOCMScanWithLogs(t, appReferenceInNewRepository(t), "--config", cfg)
	r.NoError(err)

	header := findTableRow(t, output, "COMPONENT")
	r.Equal([]string{"COMPONENT", "RESOURCE", "VERSION", "PLATFORMS", "PACKAGE", "INSTALLED", "ID", "CVSS", "SEVERITY", "EFFECTIVE", "DUE"}, header)
	// The built-in triage policy gives a critical vulnerability 30 days.
	due := time.Now().UTC().AddDate(0, 0, 30).Format(time.DateOnly)
	r.Equal([]string{"example.org/app:1.0.0", "data", "1.0.0", "-", "openssl", "1.1.1", "CVE-2024-0001", "9.8", "CRITICAL", "CRITICAL", due},
		findTableRow(t, output, "CVE-2024-0001"))

	r.Equal([]string{"example.org/app/data"}, scanner.scannedResourceNames())
	request := scanner.requests[0]
	r.Equal(scan.TargetKindFile, request.Target.Kind, "the default mode scans the content")
	r.Equal(scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0",
		Name: "data", Version: "1.0.0", Type: "blob", Kind: scan.KindResource,
		Digest: request.Resource.Digest,
	}, request.Resource)
	r.Regexp(`^sha256:[0-9a-f]{64}$`, request.Resource.Digest)
	r.Contains(logged, "scan finished failed=0 findings=1 resources=1 skipped=0 succeeded=1")
}

func TestScanJSONAndYAML(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	document, err := runOCMScanJSON(t, ref, "--config", cfg)
	r.NoError(err)
	r.Equal("trivy", document.Scanner.Name)
	r.Equal("1.2.3", document.Scanner.Version)
	r.Equal(time.Date(2026, 11, 27, 7, 6, 44, 0, time.UTC), document.Scanner.DBUpdatedAt.UTC())
	// Without a triage configuration the built-in policy is the one in force.
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	r.NoError(err)
	r.Equal(policy.Hash, document.TriagePolicy)

	r.Len(document.Results, 1)
	result := document.Results[0]
	r.Equal("succeeded", result.Status)
	r.Empty(result.Reason)
	r.Equal("file", result.Target)
	r.Equal([]string{}, result.Platforms)
	r.Equal("example.org/app", result.Resource.ComponentName)
	r.Equal("1.0.0", result.Resource.ComponentVersion)
	r.Equal("data", result.Resource.Name)
	r.Equal("blob", result.Resource.Type)
	r.Regexp(`^sha256:[0-9a-f]{64}$`, result.Resource.Digest)

	r.Len(result.Findings, 1)
	finding := result.Findings[0]
	r.Equal("finding/vulnerability", finding.Type)
	r.Equal([]string{}, finding.Platforms)
	r.Equal("openssl", finding.Data["package_name"])
	r.Equal("CVE-2024-0001", finding.Data["cve"])
	r.InDelta(9.8, finding.Data["cvss_score"], 0)
	r.Equal("CRITICAL", finding.Severity)
	r.Equal(8, finding.SeverityValue)
	r.Equal("CRITICAL", finding.EffectiveSeverity)
	r.Equal(8, finding.EffectiveSeverityValue)
	r.Equal(time.Now().UTC().AddDate(0, 0, 30).Format(time.DateOnly), *finding.DueDate)
	r.Nil(finding.Rescoring)
	r.Nil(finding.ExternalAssessment)

	// The YAML output is the same document.
	output, err := runOCMScan(t, ref, "--config", cfg, "-o", "yaml")
	r.NoError(err)
	var fromYAML scanDocument
	r.NoError(yaml.Unmarshal([]byte(output), &fromYAML))
	r.Equal(document, fromYAML)
}

func TestScanAppliesRescorings(t *testing.T) {
	r := require.New(t)
	_, cfg := serveTrivyStub(t)

	document, err := runOCMScanJSON(t, appReferenceInNewRepository(t), "--config", cfg, "--rescorings", writeFile(t, "rescorings.yaml", noneRescoring))
	r.NoError(err)
	r.Len(document.Results[0].Findings, 1)
	finding := document.Results[0].Findings[0]
	r.Equal("CRITICAL", finding.Severity)
	r.Equal("NONE", finding.EffectiveSeverity)
	r.Zero(finding.EffectiveSeverityValue)
	r.Nil(finding.DueDate, "what needs no attention has no deadline")
	r.NotNil(finding.Rescoring)
	r.Equal("NONE", finding.Rescoring.Severity)
	r.Equal("the vulnerable function is not linked", finding.Rescoring.Comment)
	r.Equal("global", finding.Rescoring.Scope)

	_, err = runOCMScan(t, appReferenceInNewRepository(t), "--config", cfg, "--rescorings", filepath.Join(t.TempDir(), "missing.yaml"))
	r.ErrorContains(err, "opening the rescorings file failed")

	// A rescoring to a severity the policy does not know is an error of the file, found
	// when it is read: before anything is scanned, and once instead of per resource. A
	// rescoring of a finding type the policy does not configure never applies and is
	// left alone.
	untouched, untouchedCfg := serveTrivyStub(t)
	path := writeFile(t, "rescorings.yaml", noneRescoring+
		"- {finding_type: finding/sast, subject: {key: a}, scope: global, severity: WHATEVER}\n"+
		"- {id: r-3, finding_type: finding/vulnerability, subject: {package_name: openssl, cve: CVE-2024-0001}, scope: global, severity: NEGLIGIBLE}\n")
	_, err = runOCMScan(t, appReferenceInNewRepository(t), "--config", untouchedCfg, "--rescorings", path)
	r.EqualError(err, `invalid rescorings file "`+path+`": entry 3 (id "r-3") has the severity "NEGLIGIBLE", `+
		`which is not a categorisation of finding/vulnerability in the triage policy; valid are NONE, postpone, LOW, MEDIUM, HIGH, CRITICAL`)
	r.Empty(untouched.scannedResourceNames(), "nothing is scanned")
}

func TestScanFailOn(t *testing.T) {
	_, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	t.Run("fails on a finding at the severity", func(t *testing.T) {
		output, err := runOCMScan(t, ref, "--config", cfg, "--fail-on", "HIGH")
		require.EqualError(t, err, "findings at or above HIGH found")
		require.Contains(t, output, "CVE-2024-0001", "the findings are written all the same")

		_, err = runOCMScan(t, ref, "--config", cfg, "--fail-on", "CRITICAL")
		require.EqualError(t, err, "findings at or above CRITICAL found")
	})

	t.Run("does not fail on a finding that is rescored below it", func(t *testing.T) {
		output, err := runOCMScan(t, ref, "--config", cfg, "--fail-on", "HIGH", "--rescorings", writeFile(t, "rescorings.yaml", noneRescoring))
		require.NoError(t, err)
		require.Equal(t, "NONE", findTableRow(t, output, "CVE-2024-0001")[9])
	})

	t.Run("a severity the policy does not know is a usage error", func(t *testing.T) {
		scanner, cfg := serveTrivyStub(t)
		_, err := runOCMScan(t, ref, "--config", cfg, "--fail-on", "SEVERE")
		require.EqualError(t, err, `invalid --fail-on "SEVERE": not a categorisation of the triage policy; `+
			`valid are finding/sarif: NONE, LOW, MEDIUM, HIGH, CRITICAL; finding/vulnerability: NONE, postpone, LOW, MEDIUM, HIGH, CRITICAL`)
		require.Empty(t, scanner.scannedResourceNames(), "nothing is scanned")
	})

	// twoTypes is a policy in which both finding types have a categorisation "BAD", of
	// different values, and only licences have a "BLOCKER". Licences come first.
	twoTypes := func(t *testing.T, scanner scan.Scanner) string {
		t.Helper()
		licenses := licenseFindingConfig()
		licenses["categorisations"] = append(licenses["categorisations"].([]any),
			map[string]any{"id": "BAD", "display_name": "Bad", "value": 32, "rescoring": "manual"})
		return writeConfigFile(t,
			serveScanners(t, map[string]scan.Scanner{"trivy": scanner}),
			map[string]any{"type": "triage.config.ocm.software/v1alpha1", "findings": []any{
				licenses,
				map[string]any{
					"type": "finding/vulnerability",
					"categorisations": []any{
						map[string]any{"id": "FINE", "display_name": "Fine", "value": 0},
						map[string]any{"id": "BAD", "display_name": "Bad", "value": 4, "selector": map[string]any{"cve_score_range": map[string]any{"min": 0, "max": 10}}},
					},
				},
			}},
		)
	}

	t.Run("a finding is compared with the value the severity has for its own type", func(t *testing.T) {
		// The vulnerability is BAD (4). For licences, the first type of the policy, BAD
		// is 32: compared with that, nothing would be found.
		_, err := runOCMScan(t, ref, "--config", twoTypes(t, newVulnerabilityScannerStub("trivy")), "--fail-on", "BAD")
		require.EqualError(t, err, "findings at or above BAD found")
	})

	t.Run("a severity its type does not have is compared by the value of the first type that has it", func(t *testing.T) {
		// Vulnerabilities have no BLOCKER; for licences it is 16, and BAD (4) is below.
		scanner := newVulnerabilityScannerStub("trivy")
		output, err := runOCMScan(t, ref, "--config", twoTypes(t, scanner), "--fail-on", "BLOCKER")
		require.NoError(t, err)
		require.Contains(t, output, "CVE-2024-0001")
		require.NotEmpty(t, scanner.scannedResourceNames())
	})
}

func TestScanSelectsResources(t *testing.T) {
	const constructor = `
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
      - name: tool
        version: 1.0.0
        type: executable
        extraIdentity: {architecture: amd64}
        input: {type: utf8/v1, text: "for amd64"}
      - name: tool
        version: 1.0.0
        type: executable
        extraIdentity: {architecture: arm64}
        input: {type: utf8/v1, text: "for arm64"}
      - name: notes
        version: 1.0.0
        type: releaseNotes
        input: {type: utf8/v1, text: "nothing to see"}
`
	ref := buildCTFRepository(t, constructor) + "//example.org/app:1.0.0"
	scanners := func(t *testing.T) (*stub, string) {
		t.Helper()
		scanner := newVulnerabilityScannerStub("trivy")
		scanner.capabilities.ResourceTypes = []string{"blob", "executable"}
		return scanner, writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	}

	t.Run("every resource of a type the scanner scans", func(t *testing.T) {
		scanner, cfg := scanners(t)
		document, err := runOCMScanJSON(t, ref, "--config", cfg)
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/app/data", "example.org/app/tool", "example.org/app/tool"}, scanner.scannedResourceNames())
		require.Len(t, document.Results, 3)
	})

	t.Run("an identity that matches nothing is an error", func(t *testing.T) {
		scanner, cfg := scanners(t)
		_, err := runOCMScan(t, ref, "--config", cfg, "--identity", "name=data", "--identity", "name=missing")
		require.EqualError(t, err, `no resource matches --identity "name=missing"`)
		require.Empty(t, scanner.scannedResourceNames())
	})

	t.Run("identities select resources", func(t *testing.T) {
		scanner, cfg := scanners(t)
		output, err := runOCMScan(t, ref, "--config", cfg, "--identity", "name=tool,architecture=arm64", "--identity", "name=data")
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/app/data", "example.org/app/tool"}, scanner.scannedResourceNames())
		require.Equal(t, "tool (architecture:arm64)", findTableRow(t, output, "architecture")[1])
		require.NotContains(t, output, "amd64")
	})

	t.Run("a resource that was asked for and is of no type the scanner scans is reported as skipped", func(t *testing.T) {
		scanner, cfg := scanners(t)
		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--identity", "name=notes")
		require.NoError(t, err)
		require.Empty(t, scanner.scannedResourceNames())
		require.Len(t, document.Results, 1)
		require.Equal(t, "skipped", document.Results[0].Status)
		require.Equal(t, `scanner "trivy" does not scan resources of type "releaseNotes"`, document.Results[0].Reason)
	})

	t.Run("types select resources, whatever the scanner declares", func(t *testing.T) {
		scanner, cfg := scanners(t)
		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--type", "releaseNotes", "--type", "blob")
		require.NoError(t, err)
		require.Len(t, document.Results, 2)
		require.Equal(t, "data", document.Results[0].Resource.Name)
		require.Equal(t, "succeeded", document.Results[0].Status)
		// The scanner is asked, and says what it thinks of the type.
		require.Equal(t, "notes", document.Results[1].Resource.Name)
		require.Equal(t, "skipped", document.Results[1].Status)
		require.Contains(t, document.Results[1].Reason, "unsupported by the scanner")
		require.Equal(t, []string{"example.org/app/data"}, scanner.scannedResourceNames())
	})
}

func TestScanWithoutTheTool(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-trivy-here")
	_, err := runOCMScan(t, appReferenceInNewRepository(t), "--scanner", "trivy", "--config", writeConfigFile(t, map[string]any{
		"type":   "trivy.scanner.config.ocm.software/v1alpha1",
		"binary": missing,
	}))
	require.ErrorContains(t, err, "trivy not found at "+missing+": install it or configure a scanner endpoint in scan.config")

	_, err = runOCMScan(t, appReferenceInNewRepository(t), "--scanner", "grype", "--config", writeConfigFile(t, map[string]any{
		"type":   "grype.scanner.config.ocm.software/v1alpha1",
		"binary": "no-grype-with-this-name-is-installed",
	}))
	require.ErrorContains(t, err, "grype not found on PATH: install it or configure a scanner endpoint in scan.config")

	_, err = runOCMScan(t, appReferenceInNewRepository(t), "--scanner", "nessus", "--config", writeConfigFile(t))
	require.ErrorContains(t, err, `unknown scanner "nessus"`)
}

func TestScanSkipsWhatTheScannerDoesNotSupport(t *testing.T) {
	r := require.New(t)
	scanner := newVulnerabilityScannerStub("trivy")
	scanner.report = func(scan.Request) (*scan.Report, error) { return nil, scan.ErrUnsupported }
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	ref := appReferenceInNewRepository(t)

	// The scanner service answers 422.
	document, err := runOCMScanJSON(t, ref, "--config", cfg)
	r.NoError(err, "a skipped resource is no failure")
	r.Len(document.Results, 1)
	r.Equal("skipped", document.Results[0].Status)
	r.Contains(document.Results[0].Reason, "unsupported by the scanner")
	r.Empty(document.Results[0].Findings)

	output, err := runOCMScan(t, ref, "--config", cfg)
	r.NoError(err)
	cells := findTableRow(t, output, "skipped")
	r.Equal([]string{"example.org/app:1.0.0", "data", "1.0.0", "-", "-", "-"}, cells[:6])
	r.Contains(cells[6], "skipped: unsupported by the scanner")
	r.Equal([]string{"-", "-", "-", "-"}, cells[7:])
}

func TestScanReportsAFailedResourceAndScansTheOthers(t *testing.T) {
	r := require.New(t)
	const constructor = `
components:
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    resources:
      - name: broken
        version: 1.0.0
        type: blob
        input: {type: utf8/v1, text: "cannot be scanned"}
      - name: data
        version: 1.0.0
        type: blob
        input: {type: utf8/v1, text: "some content"}
`
	scanner := newVulnerabilityScannerStub("trivy")
	scanner.report = func(req scan.Request) (*scan.Report, error) {
		if req.Resource.Name == "broken" {
			return nil, scan.NewToolError(nil, []byte("FATAL\tthe archive is damaged\n"))
		}
		return newReport(req, scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability()}}), nil
	}
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	ref := buildCTFRepository(t, constructor) + "//example.org/app:1.0.0"

	document, err := runOCMScanJSON(t, ref, "--config", cfg, "--fail-on", "CRITICAL")
	r.EqualError(err, "1 resource(s) failed to scan", "a failed scan comes before the findings")
	r.Len(document.Results, 2)
	r.Equal("failed", document.Results[0].Status)
	r.Contains(document.Results[0].Reason, "the archive is damaged")
	r.Equal("succeeded", document.Results[1].Status)
	r.Len(document.Results[1].Findings, 1)

	output, err := runOCMScan(t, ref, "--config", cfg)
	r.Error(err)
	r.Contains(findTableRow(t, output, "broken")[6], "failed: ")
	r.Contains(findTableRow(t, output, "broken")[6], "FATAL the archive is damaged", "the reason is one line")
	r.Equal("CVE-2024-0001", findTableRow(t, output, "openssl")[6])
}

func TestScanPlatforms(t *testing.T) {
	// A resource whose content is an OCI layout: what a multi-arch image is downloaded as.
	constructor := `
components:
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    resources:
      - name: image
        version: 1.0.0
        type: blob
        input:
          type: file/v1
          path: layout.tar
          mediaType: ` + ocilayoutspec.MediaTypeOCIImageLayoutTarV1 + `
`
	ref := buildCTFRepository(t, constructor, "layout.tar", writeOCILayoutTar(t)) + "//example.org/app:1.0.0"
	onArm := criticalVulnerability()
	onArm.CVE = "CVE-2024-0002"
	onArm.CVSSScore = new(5.5)

	t.Run("a finding lists the platforms it was found on", func(t *testing.T) {
		r := require.New(t)
		scanner := newVulnerabilityScannerStub("trivy")
		scanner.report = func(req scan.Request) (*scan.Report, error) {
			return newReport(req,
				scan.PlatformResult{Platform: "linux/arm64", Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability(), onArm}},
				scan.PlatformResult{Platform: "linux/amd64", Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability()}},
			), nil
		}
		cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))

		output, err := runOCMScan(t, ref, "--config", cfg)
		r.NoError(err)
		r.Equal("linux/amd64,linux/arm64", findTableRow(t, output, "CVE-2024-0001")[3])
		r.Equal("linux/arm64", findTableRow(t, output, "CVE-2024-0002")[3])
		r.Equal("MEDIUM", findTableRow(t, output, "CVE-2024-0002")[8])
		r.Less(strings.Index(output, "CVE-2024-0001"), strings.Index(output, "CVE-2024-0002"), "the more severe finding comes first")

		document, err := runOCMScanJSON(t, ref, "--config", cfg)
		r.NoError(err)
		r.Equal("oci_layout", document.Results[0].Target)
		r.Equal([]string{"linux/amd64", "linux/arm64"}, document.Results[0].Platforms)
		r.Len(document.Results[0].Findings, 2)
		r.Equal([]string{"linux/amd64", "linux/arm64"}, document.Results[0].Findings[0].Platforms)
		r.Equal([]string{"linux/arm64"}, document.Results[0].Findings[1].Platforms)
		r.Equal(scan.TargetKindOCILayout, scanner.requests[0].Target.Kind)
		r.Len(scanner.requests[0].Target.Parts, 1, "the scanner is given the whole artifact")
		r.Empty(scanner.requests[0].Target.Parts[0].Platform)
	})

	t.Run("a scanner that attributes its findings to no platform", func(t *testing.T) {
		r := require.New(t)
		_, cfg := serveTrivyStub(t)

		output, err := runOCMScan(t, ref, "--config", cfg)
		r.NoError(err)
		r.Equal("-", findTableRow(t, output, "CVE-2024-0001")[3])
	})
}

func TestScanShowsFindingsWithoutScore(t *testing.T) {
	r := require.New(t)
	scanner := newVulnerabilityScannerStub("trivy")
	scanner.report = func(req scan.Request) (*scan.Report, error) {
		unscored := criticalVulnerability()
		unscored.CVE = "CVE-2026-0002"
		unscored.CVSSScore, unscored.CVSSVector, unscored.Severity = nil, "", "HIGH"
		unknown := criticalVulnerability()
		unknown.CVE = "CVE-2026-0003"
		unknown.CVSSScore, unknown.CVSSVector, unknown.Severity = nil, "", "UNKNOWN"
		return newReport(req, scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{unscored, unknown, criticalVulnerability()}}), nil
	}
	cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"trivy": scanner}))
	ref := appReferenceInNewRepository(t)

	output, logged, err := runOCMScanWithLogs(t, ref, "--config", cfg)
	r.NoError(err)
	// Categorised by the severity the scanner gives it.
	r.Equal([]string{"openssl", "1.1.1", "CVE-2026-0002", "-", "HIGH", "HIGH"}, findTableRow(t, output, "CVE-2026-0002")[4:10])
	r.Less(strings.Index(output, "CVE-2024-0001"), strings.Index(output, "CVE-2026-0002"))
	// A severity the triage policy has no categorisation for cannot be assessed.
	r.NotContains(output, "CVE-2026-0003")
	r.Contains(logged, "resource was scanned component=example.org/app:1.0.0 findings=2 not_reported=1 resource=name=data,version=1.0.0 target=file unrated=0")

	document, err := runOCMScanJSON(t, ref, "--config", cfg)
	r.NoError(err)
	r.Len(document.Results[0].Findings, 2)
	for _, finding := range document.Results[0].Findings {
		if finding.Data["cve"] == "CVE-2026-0002" {
			r.Nil(finding.Data["cvss_score"])
			r.Equal("HIGH", finding.Data["severity"])
			r.Equal("HIGH", finding.EffectiveSeverity)
		}
	}
}

// licenseFindingConfig is a finding configuration that reports GPL licences and nothing
// else.
func licenseFindingConfig() map[string]any {
	return map[string]any{
		"type": "finding/license",
		"categorisations": []any{
			map[string]any{"id": "OK", "display_name": "OK", "value": 0, "rescoring": "manual"},
			map[string]any{
				"id": "BLOCKER", "display_name": "Blocker", "value": 16, "allowed_processing_time": "7d", "rescoring": "manual",
				"selector": map[string]any{"license_names": []any{"GPL-.*"}},
			},
		},
	}
}

// licenseTriageConfig is a triage configuration with licenseFindingConfig alone.
func licenseTriageConfig() map[string]any {
	return map[string]any{"type": "triage.config.ocm.software/v1alpha1", "findings": []any{licenseFindingConfig()}}
}

func TestScanLicensesOfTheInventoryAnotherScannerTakes(t *testing.T) {
	const inventoryDocument = `{
  "bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
  "components": [
    {"bom-ref": "a", "type": "library", "name": "readline", "version": "8.2", "licenses": [{"license": {"id": "GPL-3.0-or-later"}}]},
    {"bom-ref": "b", "type": "library", "name": "zlib", "version": "1.3", "licenses": [{"license": {"id": "Zlib"}}]}
  ]
}`
	inventory := newVulnerabilityScannerStub("inventory")
	inventory.report = func(req scan.Request) (*scan.Report, error) {
		return newReport(req, scan.PlatformResult{
			Vulnerabilities: []scan.VulnerabilityFinding{criticalVulnerability()},
			SBOM:            &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(inventoryDocument)},
		}), nil
	}
	ref := appReferenceInNewRepository(t)

	t.Run("the licences are reported, the findings of the other scanner are not", func(t *testing.T) {
		r := require.New(t)
		cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"inventory": inventory}), licenseTriageConfig())

		output, err := runOCMScan(t, ref, "--config", cfg, "--scanner", "license", "--sbom-from", "inventory")
		r.NoError(err)
		r.Equal([]string{"example.org/app/data"}, inventory.scannedResourceNames())
		// The licence is where a vulnerability has its id, and there is no score.
		due := time.Now().UTC().AddDate(0, 0, 7).Format(time.DateOnly)
		r.Equal([]string{"example.org/app:1.0.0", "data", "1.0.0", "-", "readline", "8.2", "GPL-3.0-or-later", "-", "BLOCKER", "BLOCKER", due},
			findTableRow(t, output, "readline"))
		r.NotContains(output, "CVE-2024-0001")
		r.NotContains(output, "zlib", "a licence the policy has no categorisation for is not reported")

		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--scanner", "license", "--sbom-from", "inventory", "--fail-on", "BLOCKER")
		r.EqualError(err, "findings at or above BLOCKER found")
		r.Equal("license", document.Scanner.Name)
		r.Nil(document.Scanner.DBUpdatedAt)
		r.Equal("sbom", document.Results[0].Target, "the licence scanner was given the inventory")
		r.Len(document.Results[0].Findings, 1)
		r.Equal("finding/license", document.Results[0].Findings[0].Type)
		r.Equal(map[string]any{"name": "GPL-3.0-or-later"}, document.Results[0].Findings[0].Data["license"])
	})

	t.Run("without an inventory there is nothing to read", func(t *testing.T) {
		r := require.New(t)
		blind := newVulnerabilityScannerStub("blind")
		cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"blind": blind}), licenseTriageConfig())

		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--scanner", "license", "--sbom-from", "blind")
		r.NoError(err)
		r.Equal("skipped", document.Results[0].Status)
		r.Equal(`no sbom available: scanner "blind": no sbom available for every platform of the resource: the scan returned none`, document.Results[0].Reason)
	})

	t.Run("a scanner that only reads SBOMs itself takes no inventory", func(t *testing.T) {
		r := require.New(t)
		reader := newVulnerabilityScannerStub("reader")
		reader.capabilities.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM}
		cfg := writeConfigFile(t, serveScanners(t, map[string]scan.Scanner{"reader": reader}), licenseTriageConfig())

		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--scanner", "license", "--sbom-from", "reader")
		r.NoError(err)
		r.Equal("skipped", document.Results[0].Status)
		r.Equal(`no sbom available: scanner "reader" only reads SBOMs itself`, document.Results[0].Reason)
		r.Empty(reader.scannedResourceNames())
	})

	t.Run("the scanner that takes the inventory must exist", func(t *testing.T) {
		_, err := runOCMScan(t, ref, "--config", writeConfigFile(t, licenseTriageConfig()), "--scanner", "license", "--sbom-from", "nessus")
		require.ErrorContains(t, err, `--sbom-from: unknown scanner "nessus"`)
	})
}

// A scanner service that only reads SBOMs and cannot say which platform a finding is
// on, as one that hands them to a system of its own.
func TestScanSBOMOnlyScannerService(t *testing.T) {
	r := require.New(t)
	constructor := `
components:
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    resources:
      - name: image
        version: 1.0.0
        type: blob
        input:
          type: file/v1
          path: layout.tar
          mediaType: ` + ocilayoutspec.MediaTypeOCIImageLayoutTarV1 + `
`
	ref := buildCTFRepository(t, constructor, "layout.tar", writeOCILayoutTar(t)) + "//example.org/app:1.0.0"

	inventory := newVulnerabilityScannerStub("inventory")
	inventory.report = func(req scan.Request) (*scan.Report, error) {
		sbom := func(component string) *scan.SBOM {
			return &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","components":[{"name":"` + component + `"}]}`)}
		}
		// Not in the order of the platforms.
		return newReport(req,
			scan.PlatformResult{Platform: "linux/arm64", SBOM: sbom("for-arm64")},
			scan.PlatformResult{Platform: "linux/amd64", SBOM: sbom("for-amd64")},
		), nil
	}
	reader := newVulnerabilityScannerStub("reader")
	reader.capabilities.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM}
	scanners := serveScanners(t, map[string]scan.Scanner{"inventory": inventory, "reader": reader})
	for _, entry := range scanners["scanners"].([]any) {
		if entry := entry.(map[string]any); entry["name"] == "reader" {
			entry["sbomFrom"] = "inventory"
		}
	}
	cfg := writeConfigFile(t, scanners)

	// The scan configuration says whose SBOMs the scanner reads: no --sbom-from is needed.
	document, err := runOCMScanJSON(t, ref, "--config", cfg, "--scanner", "reader")
	r.NoError(err)
	r.Equal("reader", document.Scanner.Name)
	r.Equal("succeeded", document.Results[0].Status)
	r.Equal("sbom", document.Results[0].Target)
	r.Equal([]string{"linux/amd64", "linux/arm64"}, document.Results[0].Platforms, "the platforms whose SBOMs were scanned")
	r.Len(document.Results[0].Findings, 1)
	r.Equal([]string{}, document.Results[0].Findings[0].Platforms, "the scanner attributes its finding to none")

	r.Len(inventory.requests, 1)
	r.Equal(scan.TargetKindOCILayout, inventory.requests[0].Target.Kind)
	r.Len(reader.requests, 1)
	target := reader.requests[0].Target
	r.Equal(scan.TargetKindSBOM, target.Kind)
	r.Len(target.Parts, 2)
	r.Equal("linux/amd64", target.Parts[0].Platform, "the parts are in the order of their platforms")
	r.Equal("linux/arm64", target.Parts[1].Platform)
	r.Equal("application/vnd.cyclonedx+json", target.Parts[0].MediaType)

	// The flag still decides when it is given.
	_, err = runOCMScan(t, ref, "--config", cfg, "--scanner", "reader", "--sbom-from", "nessus")
	r.ErrorContains(err, `--sbom-from: unknown scanner "nessus"`)
}

func TestScanModeSBOMFailsWithoutSBOMs(t *testing.T) {
	r := require.New(t)
	scanner, cfg := serveTrivyStub(t)
	ref := appReferenceInNewRepository(t)

	document, err := runOCMScanJSON(t, ref, "--config", cfg, "--mode", "sbom")
	r.EqualError(err, "1 resource(s) failed to scan")
	r.Len(document.Results, 1)
	r.Equal("failed", document.Results[0].Status)
	r.Contains(document.Results[0].Reason, "no sbom available for every platform of the resource")
	r.Empty(scanner.scannedResourceNames(), "the content is not scanned instead")

	// With the fallback the content is.
	document, err = runOCMScanJSON(t, ref, "--config", cfg, "--mode", "sbom_with_binary_fallback")
	r.NoError(err)
	r.Equal("succeeded", document.Results[0].Status)
	r.Equal("file", document.Results[0].Target)

	_, err = runOCMScan(t, ref, "--config", cfg, "--mode", "fastest")
	r.ErrorContains(err, `invalid argument "fastest" for "--mode" flag`)
}

func TestScanModeSBOMScansTheSBOMsOfAResource(t *testing.T) {
	// An SBOM published as a resource of its own that says which resource it describes.
	const constructor = `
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
      - name: data-sbom
        version: 1.0.0
        type: sbom
        labels:
          - name: ocm.software/artifact-references
            value:
              - identity: {name: data}
        input:
          type: utf8/v1
          text: '{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[]}'
`
	ref := buildCTFRepository(t, constructor) + "//example.org/app:1.0.0"

	for _, mode := range []string{"sbom", "sbom_with_binary_fallback"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			scanner, cfg := serveTrivyStub(t)

			document, err := runOCMScanJSON(t, ref, "--config", cfg, "--mode", mode, "--identity", "name=data")
			r.NoError(err)
			r.Equal("succeeded", document.Results[0].Status)
			r.Equal("sbom", document.Results[0].Target)
			r.Len(scanner.requests, 1)
			target := scanner.requests[0].Target
			r.Equal(scan.TargetKindSBOM, target.Kind)
			r.Len(target.Parts, 1)
			r.Equal("application/vnd.cyclonedx+json", target.Parts[0].MediaType)
			r.JSONEq(`{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[]}`, scanner.contents[0][0])
		})
	}

	t.Run("in the default mode the content is scanned whatever SBOMs there are", func(t *testing.T) {
		scanner, cfg := serveTrivyStub(t)
		_, err := runOCMScan(t, ref, "--config", cfg, "--identity", "name=data")
		require.NoError(t, err)
		require.Equal(t, scan.TargetKindFile, scanner.requests[0].Target.Kind)
	})
}

func TestScanRecursive(t *testing.T) {
	const constructor = `
components:
  - name: example.org/lib
    version: 2.0.0
    provider:
      name: example.org
    resources:
      - name: archive
        version: 2.0.0
        type: blob
        input: {type: utf8/v1, text: "the library"}
  - name: example.org/app
    version: 1.0.0
    provider:
      name: example.org
    componentReferences:
      - name: lib
        componentName: example.org/lib
        version: 2.0.0
    resources:
      - name: data
        version: 1.0.0
        type: blob
        input: {type: utf8/v1, text: "some content"}
`
	ref := buildCTFRepository(t, constructor) + "//example.org/app:1.0.0"

	t.Run("without the flag only the component version itself is scanned", func(t *testing.T) {
		scanner, cfg := serveTrivyStub(t)
		_, err := runOCMScan(t, ref, "--config", cfg)
		require.NoError(t, err)
		require.Equal(t, []string{"example.org/app/data"}, scanner.scannedResourceNames())
	})

	t.Run("with it the referenced component versions are scanned too", func(t *testing.T) {
		r := require.New(t)
		scanner, cfg := serveTrivyStub(t)
		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--recursive")
		r.NoError(err)
		r.Equal([]string{"example.org/app/data", "example.org/lib/archive"}, scanner.scannedResourceNames())
		r.Len(document.Results, 2)
		r.Equal("example.org/app", document.Results[0].Resource.ComponentName, "the component version that was asked for comes first")
		r.Equal("example.org/lib", document.Results[1].Resource.ComponentName)
		r.Equal("2.0.0", document.Results[1].Resource.ComponentVersion)

		output, err := runOCMScan(t, ref, "--config", cfg, "--recursive", "--identity", "name=archive")
		r.NoError(err)
		r.Equal("example.org/lib:2.0.0", findTableRow(t, output, "CVE-2024-0001")[0])
	})
}

func TestScanLatestVersionWithoutVersion(t *testing.T) {
	r := require.New(t)
	archive := filepath.Join(t.TempDir(), "transport-archive")
	for _, version := range []string{"1.0.0", "1.2.0", "1.1.0"} {
		constructor := `
components:
  - name: example.org/app
    version: ` + version + `
    provider:
      name: example.org
    resources:
      - name: data
        version: ` + version + `
        type: blob
        input: {type: utf8/v1, text: "content of ` + version + `"}
`
		_, err := test.OCM(t, test.WithArgs("add", "cv", "--constructor", writeFile(t, "constructor.yaml", constructor), "--repository", archive))
		r.NoError(err)
	}
	_, cfg := serveTrivyStub(t)

	document, err := runOCMScanJSON(t, archive+"//example.org/app", "--config", cfg)
	r.NoError(err)
	r.Len(document.Results, 1)
	r.Equal("1.2.0", document.Results[0].Resource.ComponentVersion)
}

func TestScanHasNoPlatformFlag(t *testing.T) {
	for _, args := range [][]string{{"scan", "--help"}, {"scan", "component-version", "--help"}} {
		var output bytes.Buffer
		_, err := test.OCM(t, test.WithArgs(args...), test.WithOutput(&output))
		require.NoError(t, err)
		require.Contains(t, output.String(), "Scan ")
		require.NotContains(t, output.String(), "--platform", "every platform is scanned: there is nothing to select")
	}

	_, err := runOCMScan(t, appReferenceInNewRepository(t), "--platform", "linux/amd64")
	require.ErrorContains(t, err, "unknown flag: --platform")
}

// writeLocalTrivyConfig returns the configuration of a local trivy scanner that runs the fake on
// an empty cache directory, with further configuration entries, and that directory.
func writeLocalTrivyConfig(t *testing.T, more ...map[string]any) (cfg, cacheDir string) {
	t.Helper()
	t.Setenv(fakeTrivy, "1")
	cacheDir = filepath.Join(t.TempDir(), "trivy-cache")
	return writeConfigFile(t, append([]map[string]any{{
		"type":     "trivy.scanner.config.ocm.software/v1alpha1",
		"binary":   os.Args[0],
		"cacheDir": cacheDir,
	}}, more...)...), cacheDir
}

func TestScanWithLocalTrivy(t *testing.T) {
	const downloading = "downloading scanner databases, this can take a few minutes databases=vulnerability database scanner=trivy"
	ref := appReferenceInNewRepository(t)

	t.Run("the first run downloads the vulnerability database only, later runs none", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t)

		document, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg)
		r.NoError(err)
		r.Equal("trivy", document.Scanner.Name)
		r.Equal("0.76.2", document.Scanner.Version)
		r.NotNil(document.Scanner.DBUpdatedAt)
		r.Equal("succeeded", document.Results[0].Status)
		r.Equal("CVE-2024-0001", document.Results[0].Findings[0].Data["cve"])
		r.Contains(logged, downloading)
		r.DirExists(filepath.Join(cacheDir, "db"))
		r.NoDirExists(filepath.Join(cacheDir, "java-db"))

		_, logged, err = runOCMScanJSONWithLogs(t, ref, "--config", cfg)
		r.NoError(err)
		r.NotContains(logged, downloading, "a database that was just downloaded is not downloaded again")
	})

	t.Run("without a database --skip-db-update is an error that says so", func(t *testing.T) {
		cfg, cacheDir := writeLocalTrivyConfig(t)

		_, err := runOCMScan(t, ref, "--config", cfg, "--skip-db-update")
		require.ErrorContains(t, err, "--skip-db-update keeps it from downloading them")
		require.ErrorContains(t, err, "there is no vulnerability database in "+cacheDir)
		require.NoDirExists(t, cacheDir)

		// With one it scans without looking for a newer one.
		_, err = runOCMScan(t, ref, "--config", cfg)
		require.NoError(t, err)
		_, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg, "--skip-db-update")
		require.NoError(t, err)
		require.NotContains(t, logged, downloading)
	})

	t.Run("a resource with Java archives fails until the Java index database is asked for", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t)
		t.Setenv(fakeTrivyJavaArchive, "1")

		document, err := runOCMScanJSON(t, ref, "--config", cfg)
		r.EqualError(err, "1 resource(s) failed to scan")
		r.Equal("failed", document.Results[0].Status)
		r.Equal("trivy needs its Java index database to scan this resource: run the command with --java-db to download it (about 1 GiB)",
			document.Results[0].Reason)

		document, logged, err := runOCMScanJSONWithLogs(t, ref, "--config", cfg, "--java-db")
		r.NoError(err)
		r.Equal("succeeded", document.Results[0].Status)
		r.Contains(logged, "downloading scanner databases, this can take a few minutes databases=vulnerability and Java index databases (about 1 GiB) scanner=trivy")
		r.DirExists(filepath.Join(cacheDir, "java-db"))

		// Once it is there it is used, with or without the flag.
		document, err = runOCMScanJSON(t, ref, "--config", cfg)
		r.NoError(err)
		r.Equal("succeeded", document.Results[0].Status)
	})

	t.Run("the SBOMs of the local trivy are what the licence scanner reads", func(t *testing.T) {
		r := require.New(t)
		cfg, cacheDir := writeLocalTrivyConfig(t, licenseTriageConfig())

		document, err := runOCMScanJSON(t, ref, "--config", cfg, "--scanner", "license")
		r.NoError(err)
		r.Equal("license", document.Scanner.Name)
		r.Equal("succeeded", document.Results[0].Status)
		r.Equal("sbom", document.Results[0].Target)
		r.DirExists(filepath.Join(cacheDir, "db"), "the default --sbom-from is the local trivy")
	})
}

// runOCMScanJSONWithLogs is runOCMScanJSON that also returns what the command logged.
func runOCMScanJSONWithLogs(t *testing.T, args ...string) (scanDocument, []string, error) {
	t.Helper()
	output, logged, err := runOCMScanWithLogs(t, append(args, "-o", "json")...)
	return decodeScanDocument(t, output), logged, err
}
