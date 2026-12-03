package exchange_test

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

var (
	issued     = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	discovered = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	decided    = time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)
	dbUpdated  = time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
)

const imageDigest = "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

// image is a usage whose artifact is an OCI image with a digest.
func image() scan.Resource {
	return scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.2.0",
		Name: "image", Version: "1.2.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64"},
		Digest:        imageDigest,
	}
}

// blob is a usage whose artifact is a file without a digest.
func blob() scan.Resource {
	return scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "data", Version: "0.9", Type: "blob"}
}

func defaultPolicy(t *testing.T) triage.Policy {
	t.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	return policy
}

// The vulnerabilities of the image: every state a finding can be in.
func imageVulnerabilities() []scan.VulnerabilityFinding {
	return []scan.VulnerabilityFinding{
		{
			// Nobody decided.
			PackageName: "openssl", PackageVersion: "3.0.1", PURL: "pkg:apk/alpine/openssl@3.0.1?arch=x86_64", CVE: "CVE-2024-0001",
			Aliases: []string{"GHSA-aaaa-bbbb-cccc"}, CVSSScore: new(9.8), CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
			Severity: "CRITICAL", RatingSource: "nvd", Summary: "Buffer overflow in the handshake.\nMore text.",
			Recommendation: "Upgrade openssl to 3.0.8", URLs: []string{"https://example.org/advisory/1", "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
		},
		{
			// The same vulnerability in another package, assessed alike: one entry.
			PackageName: "libssl3", PackageVersion: "3.0.1", PURL: "pkg:apk/alpine/libssl3@3.0.1?arch=x86_64", CVE: "CVE-2024-0001",
			Aliases: []string{"GHSA-aaaa-bbbb-cccc"}, CVSSScore: new(9.8), CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
			Severity: "CRITICAL", RatingSource: "nvd", Summary: "Buffer overflow in the handshake.\nMore text.",
			Recommendation: "Upgrade openssl to 3.0.8", URLs: []string{"https://example.org/advisory/1", "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
		},
		{
			// Rescored to nothing, with a justification.
			PackageName: "zlib", PackageVersion: "1.2.13", PURL: "pkg:apk/alpine/zlib@1.2.13", CVE: "CVE-2024-0002",
			CVSSScore: new(7.5), Severity: "HIGH", RatingSource: "nvd", URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0002"},
		},
		{
			// Rescored to nothing because the package is not there at all.
			PackageName: "busybox", PackageVersion: "1.36.0", CVE: "CVE-2024-0003",
			CVSSScore: new(5.3), Severity: "MEDIUM", RatingSource: "nvd", URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2024-0003"},
		},
		{
			// Rescored to something lower. No score: the literal of the scanner counts.
			PackageName: "golang.org/x/net", PackageVersion: "v0.20.0", PURL: "pkg:golang/golang.org/x/net@v0.20.0", CVE: "GHSA-dddd-eeee-ffff",
			Severity: "HIGH", RatingSource: "ghsa", Recommendation: "Upgrade to v0.23.0",
		},
	}
}

func imageRescorings(t *testing.T) []triage.Rescoring {
	t.Helper()
	rescoring := func(id, pkg, cve, severity, comment string, justification triage.Justification) triage.Rescoring {
		subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, map[string]any{"package_name": pkg, "cve": cve})
		require.NoError(t, err)
		return triage.Rescoring{
			ID: id, FindingType: scan.FindingTypeVulnerability, Subject: subject,
			Scope:    triage.ScopeFor(image(), triage.ScopeArtefact),
			Severity: severity, Comment: comment, Justification: justification, CreatedAt: decided,
		}
	}
	return []triage.Rescoring{
		rescoring("r-1", "zlib", "CVE-2024-0002", "NONE", "inflate is never called", triage.JustificationVulnerableCodeNotInExecutePath),
		rescoring("r-2", "busybox", "CVE-2024-0003", "NONE", "matched by name only, the image has no busybox", triage.JustificationComponentNotPresent),
		rescoring("r-3", "golang.org/x/net", "GHSA-dddd-eeee-ffff", "LOW", "only reachable from the admin port", ""),
	}
}

// assess runs what a scan runs: the findings of a report, assessed for a usage.
func assess(t *testing.T, policy triage.Policy, scanner exchange.Scanner, resource scan.Resource, result scan.PlatformResult, rescorings []triage.Rescoring) exchange.Result {
	t.Helper()
	observations, skipped, err := triage.Observations(&scan.Report{Target: scan.TargetKindOCILayout, Results: []scan.PlatformResult{result}})
	require.NoError(t, err)
	require.Zero(t, skipped)
	assessed := exchange.Result{Resource: resource, Target: scan.TargetKindOCILayout, Status: exchange.StatusSucceeded, Scanners: []exchange.Scanner{scanner}}
	if result.Platform != "" {
		assessed.Platforms = []string{result.Platform}
	}
	for i := range observations {
		external := policy.ExternalFor(scanner.Name, observations[i].Assessment)
		assessment, reported, err := policy.Assess(resource, observations[i].Finding, rescorings, external, discovered)
		require.NoError(t, err)
		if reported {
			assessed.Findings = append(assessed.Findings, exchange.Finding{Observation: observations[i], Assessment: assessment, Scanner: scanner.Name})
		}
	}
	return assessed
}

func trivy() exchange.Scanner {
	return exchange.Scanner{Name: "trivy", Version: "0.76.2", DBUpdatedAt: dbUpdated}
}

func imageResult(t *testing.T) exchange.Result {
	t.Helper()
	return assess(t, defaultPolicy(t), trivy(), image(),
		scan.PlatformResult{Platform: "linux/amd64", Vulnerabilities: imageVulnerabilities()}, imageRescorings(t))
}

func options(t *testing.T) exchange.Options {
	t.Helper()
	return exchange.Options{TriagePolicy: defaultPolicy(t).Hash, Timestamp: issued}
}

func decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var document map[string]any
	require.NoError(t, json.Unmarshal(data, &document), "%s", data)
	return document
}

// properties returns the properties of a CycloneDX object by name.
func properties(list []cyclonedx.Property) map[string]string {
	byName := map[string]string{}
	for _, p := range list {
		byName[p.Name] = p.Value
	}
	return byName
}

func TestCycloneDXDocument(t *testing.T) {
	r := require.New(t)
	skipped := exchange.Result{Resource: blob(), Status: exchange.StatusSkipped, Reason: "scanner \"trivy\" does not scan resources of type \"blob\"", Scanners: []exchange.Scanner{trivy()}}
	bom, omitted, err := exchange.CycloneDX([]exchange.Result{imageResult(t), skipped}, options(t))
	r.NoError(err)
	r.Zero(omitted)

	var out bytes.Buffer
	r.NoError(bom.Write(&out))
	document := decode(t, out.Bytes())
	r.Equal("CycloneDX", document["bomFormat"])
	r.Equal("1.6", document["specVersion"])
	r.Regexp(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, document["serialNumber"])
	r.InDelta(1, document["version"], 0)

	// The document is about the component version, the scanners are its tools.
	r.Equal(&cyclonedx.Component{Type: "application", BOMRef: "example.org/app:1.2.0", Name: "example.org/app", Version: "1.2.0"}, bom.Subject)
	r.Equal(issued, bom.Timestamp)
	r.Equal([]cyclonedx.Property{{Name: "ocm.software:odg:triage-policy", Value: defaultPolicy(t).Hash}}, bom.Properties)
	r.Equal([]cyclonedx.Component{{
		Type: "application", Name: "trivy", Version: "0.76.2",
		Properties: []cyclonedx.Property{{Name: "ocm.software:odg:db-updated-at", Value: "2026-12-02T06:00:00Z"}},
	}}, bom.Tools)

	// One component per resource, named by the usage and its content.
	r.Len(bom.Components, 2)
	resource := bom.Components[0]
	const ref = "example.org/app:1.2.0/image:1.2.0[architecture:amd64]@" + imageDigest
	r.Equal("container", resource.Type)
	r.Equal(ref, resource.BOMRef)
	r.Equal("image", resource.Name)
	r.Equal("1.2.0", resource.Version)
	r.Equal("pkg:oci/image@sha256%3A9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", resource.PURL)
	r.Equal([]cyclonedx.Hash{{Algorithm: "SHA-256", Content: strings.TrimPrefix(imageDigest, "sha256:")}}, resource.Hashes)
	r.Equal(map[string]string{
		"ocm.software:odg:component-name":          "example.org/app",
		"ocm.software:odg:component-version":       "1.2.0",
		"ocm.software:odg:resource-name":           "image",
		"ocm.software:odg:resource-version":        "1.2.0",
		"ocm.software:odg:resource-type":           "ociImage",
		"ocm.software:odg:resource-extra-identity": "architecture:amd64",
		"ocm.software:odg:digest":                  imageDigest,
		"ocm.software:odg:scanned-platforms":       "linux/amd64",
		"ocm.software:odg:scan-status":             "succeeded",
	}, properties(resource.Properties))

	// The packages are nested in their resource; the package URL is the package's own.
	var refs []string
	for _, pkg := range resource.Components {
		refs = append(refs, pkg.BOMRef)
		r.Equal("library", pkg.Type)
	}
	r.Equal([]string{
		ref + "#busybox@1.36.0",
		ref + "#pkg:apk/alpine/libssl3@3.0.1?arch=x86_64",
		ref + "#pkg:apk/alpine/openssl@3.0.1?arch=x86_64",
		ref + "#pkg:apk/alpine/zlib@1.2.13",
		ref + "#pkg:golang/golang.org/x/net@v0.20.0",
	}, refs)
	r.Equal("pkg:apk/alpine/openssl@3.0.1?arch=x86_64", resource.Components[2].PURL)
	r.Empty(resource.Components[0].PURL)

	// What was skipped is a component that says so, and has nothing in it.
	other := bom.Components[1]
	r.Equal("file", other.Type)
	r.Equal("example.org/app:1.2.0/data:0.9", other.BOMRef)
	r.Equal("pkg:generic/data@0.9", other.PURL)
	r.Empty(other.Components)
	r.Equal("skipped", properties(other.Properties)["ocm.software:odg:scan-status"])
	r.Equal(`scanner "trivy" does not scan resources of type "blob"`, properties(other.Properties)["ocm.software:odg:scan-reason"])

	// Four entries for five findings: the two packages CVE-2024-0001 was found in are
	// assessed alike.
	r.Len(bom.Vulnerabilities, 4)
	undecided, notReached, notThere, lowered := bom.Vulnerabilities[0], bom.Vulnerabilities[1], bom.Vulnerabilities[2], bom.Vulnerabilities[3]

	r.Equal("CVE-2024-0001", undecided.ID)
	r.Equal(&cyclonedx.Source{Name: "NVD", URL: "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"}, undecided.Source)
	r.Equal([]cyclonedx.Reference{{ID: "GHSA-aaaa-bbbb-cccc", Source: cyclonedx.Source{Name: "GITHUB", URL: "https://github.com/advisories/GHSA-aaaa-bbbb-cccc"}}}, undecided.References)
	r.Equal([]cyclonedx.Rating{{
		Source: &cyclonedx.Source{Name: "nvd"}, Score: new(9.8), Severity: "critical", Method: "CVSSv31", Vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
	}}, undecided.Ratings)
	r.Equal("Buffer overflow in the handshake.\nMore text.", undecided.Description)
	r.Equal("Upgrade openssl to 3.0.8", undecided.Recommendation)
	r.Equal([]cyclonedx.Advisory{{URL: "https://example.org/advisory/1"}, {URL: "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"}}, undecided.Advisories)
	r.Equal([]cyclonedx.Affect{
		{Ref: ref + "#pkg:apk/alpine/libssl3@3.0.1?arch=x86_64"},
		{Ref: ref + "#pkg:apk/alpine/openssl@3.0.1?arch=x86_64"},
	}, undecided.Affects)
	r.Equal(&cyclonedx.Analysis{State: "in_triage"}, undecided.Analysis)
	r.Equal(map[string]string{
		"ocm.software:odg:finding-type":             "finding/vulnerability",
		"ocm.software:odg:datasource":               "trivy",
		"ocm.software:odg:severity":                 "CRITICAL",
		"ocm.software:odg:effective-severity":       "CRITICAL",
		"ocm.software:odg:effective-severity-value": "8",
		"ocm.software:odg:due-date":                 "2026-12-31",
		"ocm.software:odg:platforms":                "linux/amd64",
	}, properties(undecided.Properties))

	r.Equal("CVE-2024-0002", notReached.ID)
	r.Equal(&cyclonedx.Analysis{
		State: "not_affected", Justification: "code_not_reachable", Detail: "inflate is never called", FirstIssued: decided, LastUpdated: decided,
	}, notReached.Analysis)
	r.Equal(map[string]string{
		"ocm.software:odg:finding-type":             "finding/vulnerability",
		"ocm.software:odg:datasource":               "trivy",
		"ocm.software:odg:severity":                 "HIGH",
		"ocm.software:odg:effective-severity":       "NONE",
		"ocm.software:odg:effective-severity-value": "0",
		"ocm.software:odg:platforms":                "linux/amd64",
		"ocm.software:odg:rescoring-scope":          "artefact",
		"ocm.software:odg:rescoring-id":             "r-1",
		"ocm.software:odg:justification":            "vulnerable_code_not_in_execute_path",
	}, properties(notReached.Properties))

	// A component that is not there: CycloneDX calls that a false positive, and has no
	// justification for it.
	r.Equal("CVE-2024-0003", notThere.ID)
	r.Equal(&cyclonedx.Analysis{
		State: "false_positive", Detail: "matched by name only, the image has no busybox", FirstIssued: decided, LastUpdated: decided,
	}, notThere.Analysis)
	r.Equal("component_not_present", properties(notThere.Properties)["ocm.software:odg:justification"])

	// Rescored and still to be dealt with: exploitable, and the fix is known.
	r.Equal("GHSA-dddd-eeee-ffff", lowered.ID)
	r.Equal(&cyclonedx.Source{Name: "GITHUB", URL: "https://github.com/advisories/GHSA-dddd-eeee-ffff"}, lowered.Source)
	r.Equal([]cyclonedx.Rating{{Source: &cyclonedx.Source{Name: "ghsa"}, Severity: "high"}}, lowered.Ratings)
	r.Equal(&cyclonedx.Analysis{
		State: "exploitable", Response: []string{"update"}, Detail: "only reachable from the admin port", FirstIssued: decided, LastUpdated: decided,
	}, lowered.Analysis)
	r.Equal("LOW", properties(lowered.Properties)["ocm.software:odg:effective-severity"])
	r.Equal("2027-03-31", properties(lowered.Properties)["ocm.software:odg:due-date"], "120 days from the discovery")

	// The same results give the same document, byte for byte.
	again, _, err := exchange.CycloneDX([]exchange.Result{imageResult(t), skipped}, options(t))
	r.NoError(err)
	var second bytes.Buffer
	r.NoError(again.Write(&second))
	r.Equal(out.String(), second.String())
}

// TestCycloneDXRoundTrip: what is written is read back as the findings and the analyses
// that were written.
func TestCycloneDXRoundTrip(t *testing.T) {
	r := require.New(t)
	result := imageResult(t)
	bom, _, err := exchange.CycloneDX([]exchange.Result{result}, options(t))
	r.NoError(err)
	var out bytes.Buffer
	r.NoError(bom.Write(&out))

	read, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(out.Bytes()))
	r.NoError(err)
	r.Zero(skipped)
	r.Len(read, len(result.Findings))

	// Read as a scan report, the findings are the observations that were written.
	report := &scan.Report{Target: scan.TargetKindOCILayout, Results: []scan.PlatformResult{{Platform: "linux/amd64"}}}
	analyses := map[string]*cyclonedx.Analysis{}
	for _, finding := range read {
		report.Results[0].Vulnerabilities = append(report.Results[0].Vulnerabilities, finding.VulnerabilityFinding)
		analyses[finding.Key()] = finding.Analysis
		r.NotNil(finding.Within)
		r.Equal("image", finding.Within.Name)
		r.Equal(bom.Components[0].PURL, finding.Within.PURL)
	}
	observations, _, err := triage.Observations(report)
	r.NoError(err)
	r.Len(observations, len(result.Findings))
	for i := range observations {
		written := result.Findings[i]
		r.Equal(written.Observation.Key, observations[i].Key)
		r.Equal(written.Observation.Data, observations[i].Data, written.Observation.Key)
		r.Equal(written.Observation.Platforms, observations[i].Platforms)
	}

	r.Equal(&cyclonedx.Analysis{State: "in_triage"}, analyses["openssl|3.0.1|CVE-2024-0001"])
	r.Equal(&cyclonedx.Analysis{State: "in_triage"}, analyses["libssl3|3.0.1|CVE-2024-0001"])
	r.Equal(&cyclonedx.Analysis{
		State: "not_affected", Justification: "code_not_reachable", Detail: "inflate is never called", FirstIssued: decided, LastUpdated: decided,
	}, analyses["zlib|1.2.13|CVE-2024-0002"])
	r.Equal("false_positive", analyses["busybox|1.36.0|CVE-2024-0003"].State)
	r.Equal("exploitable", analyses["golang.org/x/net|v0.20.0|GHSA-dddd-eeee-ffff"].State)

	// The reader that knows nothing of analyses leaves out what does not affect.
	plain, _, err := cyclonedx.ParseVulnerabilities(bytes.NewReader(out.Bytes()))
	r.NoError(err)
	r.Len(plain, 4, "not_affected is no finding; a false positive is told by its state only")
}

// TestCycloneDXKeepsResourcesApart: the same package in two resources is two components,
// and what is concluded about it in one says nothing about the other.
func TestCycloneDXKeepsResourcesApart(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	sidecar := image()
	sidecar.Name, sidecar.Digest = "sidecar", "sha256:"+strings.Repeat("ab", 32)
	zlib := scan.PlatformResult{Vulnerabilities: imageVulnerabilities()[2:3]}

	first := assess(t, policy, trivy(), image(), zlib, imageRescorings(t))
	second := assess(t, policy, trivy(), sidecar, zlib, imageRescorings(t))
	bom, _, err := exchange.CycloneDX([]exchange.Result{first, second}, options(t))
	r.NoError(err)

	r.Len(bom.Vulnerabilities, 2)
	r.Equal("not_affected", bom.Vulnerabilities[0].Analysis.State, "the rescoring is for the image")
	r.Equal("in_triage", bom.Vulnerabilities[1].Analysis.State)
	r.NotEqual(bom.Vulnerabilities[0].Affects, bom.Vulnerabilities[1].Affects)
	r.Equal(bom.Components[0].Components[0].PURL, bom.Components[1].Components[0].PURL)
	r.NotEqual(bom.Components[0].Components[0].BOMRef, bom.Components[1].Components[0].BOMRef)

	var out bytes.Buffer
	r.NoError(bom.Write(&out))
	read, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(out.Bytes()))
	r.NoError(err)
	r.Len(read, 2, "one finding per resource")
	r.Equal("image", read[0].Within.Name)
	r.Equal("sidecar", read[1].Within.Name)
}

func TestCycloneDXLicencesAndOtherFindings(t *testing.T) {
	r := require.New(t)
	policy, err := triage.NewPolicy(append(triage.DefaultConfig(), licenceConfig(t)), nil)
	r.NoError(err)
	result := assess(t, policy, exchange.Scanner{Name: "license"}, image(), scan.PlatformResult{
		Vulnerabilities: imageVulnerabilities()[2:3],
		Other: []scan.Finding{
			{Type: scan.FindingTypeLicense, Data: []byte(`{"package_name":"zlib","package_version":"1.2.13","license":{"name":"Zlib"}}`)},
			{Type: scan.FindingTypeLicense, Data: []byte(`{"package_name":"readline","package_version":"8.2","license":{"name":"GPL-3.0-or-later"}}`)},
			{Type: "finding/malware", Data: []byte(`{"severity":"BLOCKER","finding":{"content_digest":"sha256:1","filename":"a","malware":"Eicar"}}`)},
		},
	}, nil)
	r.Len(result.Findings, 3, "the policy has no configuration for malware")
	result.Findings = append(result.Findings, exchange.Finding{
		Observation: triage.Observation{Finding: triage.Finding{Type: "finding/malware", Data: map[string]any{}}, Key: "sha256:1|a|Eicar"},
	})

	bom, omitted, err := exchange.CycloneDX([]exchange.Result{result}, exchange.Options{})
	r.NoError(err)
	r.Equal(1, omitted, "a BOM has no place for malware")

	packages := bom.Components[0].Components
	r.Len(packages, 2)
	// The licence of a package a vulnerability named is a licence of that component.
	r.Equal("zlib", packages[0].Name)
	r.Equal("pkg:apk/alpine/zlib@1.2.13", packages[0].PURL)
	r.Len(packages[0].Licenses, 1)
	r.Equal("Zlib", packages[0].Licenses[0].Name)
	r.Equal("readline", packages[1].Name)
	r.Len(packages[1].Licenses, 1)
	r.Equal("GPL-3.0-or-later", packages[1].Licenses[0].Name)
	r.Equal(map[string]string{
		"ocm.software:odg:finding-type":             "finding/license",
		"ocm.software:odg:datasource":               "license",
		"ocm.software:odg:severity":                 "BLOCKER",
		"ocm.software:odg:effective-severity":       "BLOCKER",
		"ocm.software:odg:effective-severity-value": "4",
		"ocm.software:odg:due-date":                 "2026-12-31",
	}, properties(packages[1].Licenses[0].Properties))

	var out bytes.Buffer
	r.NoError(bom.Write(&out))
	r.Contains(out.String(), `"license": {`)
	r.Contains(out.String(), `"name": "GPL-3.0-or-later"`)
	r.Nil(bom.Tools[0].Properties, "a scanner without a database has no database time")
}

// licenceConfig categorises every licence: GPL as a blocker, anything else as fine.
func licenceConfig(t *testing.T) triage.FindingConfig {
	t.Helper()
	configs, err := triage.Load(strings.NewReader(`
- type: finding/license
  categorisations:
    - {id: BLOCKER, display_name: blocker, value: 4, allowed_processing_time: 30d, rescoring: manual, selector: {license_names: ["GPL-.*"]}}
    - {id: OK, display_name: ok, value: 0, selector: {license_names: [".*"]}}
`))
	require.NoError(t, err)
	require.Len(t, configs, 1)
	return configs[0]
}

func TestCycloneDXNeedsSomethingToBeAbout(t *testing.T) {
	_, _, err := exchange.CycloneDX(nil, exchange.Options{})
	require.ErrorContains(t, err, "needs a component version to be about")

	bom, _, err := exchange.CycloneDX(nil, exchange.Options{ComponentName: "example.org/app", ComponentVersion: "1.2.0"})
	require.NoError(t, err)
	assert.Equal(t, "example.org/app", bom.Subject.Name)
	assert.Empty(t, bom.Components)
	var out bytes.Buffer
	require.NoError(t, bom.Write(&out), "a component version in which nothing was scanned")
}

func TestOpenVEXDocument(t *testing.T) {
	r := require.New(t)
	failed := exchange.Result{Resource: blob(), Status: exchange.StatusFailed, Reason: "boom"}
	document, omitted, err := exchange.OpenVEX([]exchange.Result{imageResult(t), failed}, options(t))
	r.NoError(err)
	r.Zero(omitted)
	r.NoError(document.Validate())

	r.Equal("https://openvex.dev/ns/v0.2.0", document.Context)
	r.Regexp(`^https://openvex\.dev/docs/public/vex-[0-9a-f]{64}$`, document.ID)
	r.Equal("Open Delivery Gear", document.Author)
	r.Equal(issued, document.Timestamp)
	r.Equal(1, document.Version)
	r.Len(document.Statements, 4, "one statement for the two packages that are assessed alike; none for what failed")

	product := vex.Component{
		ID:          "pkg:oci/image@sha256%3A9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		Identifiers: map[string]string{"purl": "pkg:oci/image@sha256%3A9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"},
		Hashes:      map[string]string{"sha-256": strings.TrimPrefix(imageDigest, "sha256:")},
	}
	pkg := func(purl string) vex.Component {
		return vex.Component{ID: purl, Identifiers: map[string]string{"purl": purl}}
	}
	const policyNote = " triage-policy="

	undecided := document.Statements[0]
	r.Equal(vex.Vulnerability{Name: "CVE-2024-0001", Aliases: []string{"GHSA-aaaa-bbbb-cccc"}}, undecided.Vulnerability)
	r.Equal(vex.StatusUnderInvestigation, undecided.Status)
	r.Equal([]vex.Product{{Component: product, Subcomponents: []vex.Component{
		pkg("pkg:apk/alpine/libssl3@3.0.1?arch=x86_64"), pkg("pkg:apk/alpine/openssl@3.0.1?arch=x86_64"),
	}}}, undecided.Products)
	r.True(undecided.Timestamp.IsZero(), "nothing was decided: the statement is as old as the document")
	// OpenVEX takes no members of its own: what it has none for is said in words.
	r.Equal("odg: datasource=trivy severity=CRITICAL effective-severity=CRITICAL effective-severity-value=8 due-date=2026-12-31 platforms=linux/amd64"+
		policyNote+defaultPolicy(t).Hash, undecided.StatusNotes)

	notReached := document.Statements[1]
	r.Equal("CVE-2024-0002", notReached.Vulnerability.Name)
	r.Equal(vex.StatusNotAffected, notReached.Status)
	r.Equal(triage.JustificationVulnerableCodeNotInExecutePath, notReached.Justification)
	r.Equal("inflate is never called", notReached.ImpactStatement)
	r.Equal(decided, notReached.Timestamp)
	r.Contains(notReached.StatusNotes, "effective-severity=NONE")
	r.Contains(notReached.StatusNotes, "rescoring-scope=artefact")

	// A package without a package URL is named by a generic one.
	notThere := document.Statements[2]
	r.Equal(triage.JustificationComponentNotPresent, notThere.Justification)
	r.Equal([]vex.Component{pkg("pkg:generic/busybox@1.36.0")}, notThere.Products[0].Subcomponents)

	lowered := document.Statements[3]
	r.Equal("GHSA-dddd-eeee-ffff", lowered.Vulnerability.Name)
	r.Equal(vex.StatusAffected, lowered.Status)
	r.Empty(lowered.Justification)
	r.Equal("Upgrade to v0.23.0", lowered.ActionStatement)
	r.True(strings.HasPrefix(lowered.StatusNotes, "only reachable from the admin port | odg: "), lowered.StatusNotes)
	r.Contains(lowered.StatusNotes, "effective-severity=LOW")

	// The same results give the same document, and what is written is read back.
	var out bytes.Buffer
	r.NoError(document.Write(&out))
	again, _, err := exchange.OpenVEX([]exchange.Result{imageResult(t), failed}, options(t))
	r.NoError(err)
	var second bytes.Buffer
	r.NoError(again.Write(&second))
	r.Equal(out.String(), second.String())

	read, err := vex.Read(bytes.NewReader(out.Bytes()))
	r.NoError(err)
	r.Equal(document, read)

	written := decode(t, out.Bytes())
	r.ElementsMatch([]string{"@context", "@id", "author", "timestamp", "version", "tooling", "statements"}, keys(written))
}

func keys(object map[string]any) []string {
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	return names
}

// TestOpenVEXPackagesOfSeveralPlatforms: a finding of several platforms keeps the package
// URL of one of them; the statement about it is about the package on every platform.
func TestOpenVEXPackagesOfSeveralPlatforms(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	onBoth := imageVulnerabilities()[0]
	onBoth.PURL = "pkg:apk/alpine/openssl@3.0.1?arch=x86_64&distro=3.18.3#lib"
	onOne := imageVulnerabilities()[1]

	observations, _, err := triage.Observations(&scan.Report{Target: scan.TargetKindOCILayout, Results: []scan.PlatformResult{
		{Platform: "linux/amd64", Vulnerabilities: []scan.VulnerabilityFinding{onBoth, onOne}},
		{Platform: "linux/arm64", Vulnerabilities: []scan.VulnerabilityFinding{onBoth}},
	}})
	r.NoError(err)
	result := exchange.Result{Resource: image(), Platforms: []string{"linux/amd64", "linux/arm64"}}
	for i := range observations {
		assessment, _, err := policy.Assess(image(), observations[i].Finding, nil, nil, discovered)
		r.NoError(err)
		result.Findings = append(result.Findings, exchange.Finding{Observation: observations[i], Assessment: assessment})
	}

	document, _, err := exchange.OpenVEX([]exchange.Result{result}, options(t))
	r.NoError(err)
	var packages []string
	for _, statement := range document.Statements {
		for _, pkg := range statement.Products[0].Subcomponents {
			packages = append(packages, pkg.ID)
		}
	}
	r.Equal([]string{
		"pkg:apk/alpine/libssl3@3.0.1?arch=x86_64",       // found on one platform: the package of that platform
		"pkg:apk/alpine/openssl@3.0.1?distro=3.18.3#lib", // found on both: whatever the architecture
	}, packages)
}

func TestOpenVEXStatementsThatNeedWords(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	subject := func(pkg, cve string) triage.Subject {
		s, err := triage.RescoringSubject(scan.FindingTypeVulnerability, map[string]any{"package_name": pkg, "cve": cve})
		r.NoError(err)
		return s
	}
	rescorings := []triage.Rescoring{
		// Neither a comment nor a justification: OpenVEX wants one of the two.
		{FindingType: scan.FindingTypeVulnerability, Subject: subject("zlib", "CVE-2024-0002"), Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}, Severity: "NONE"},
		// Still to be dealt with, and the scanner knows no fix.
		{FindingType: scan.FindingTypeVulnerability, Subject: subject("busybox", "CVE-2024-0003"), Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}, Severity: "HIGH"},
	}
	result := assess(t, policy, trivy(), image(), scan.PlatformResult{Vulnerabilities: imageVulnerabilities()[2:4]}, rescorings)
	result.Findings = append(result.Findings, exchange.Finding{
		Observation: triage.Observation{Finding: triage.Finding{Type: scan.FindingTypeLicense, Data: map[string]any{}}, Key: "a|1|MIT"},
	})

	document, omitted, err := exchange.OpenVEX([]exchange.Result{result}, exchange.Options{Timestamp: issued, Author: "Example Inc.", ID: "https://example.org/vex/1"})
	r.NoError(err)
	r.Equal(1, omitted, "a licence is no vulnerability")
	r.Equal("Example Inc.", document.Author)
	r.Equal("https://example.org/vex/1", document.ID)
	r.Len(document.Statements, 2)
	r.Equal(vex.StatusNotAffected, document.Statements[0].Status)
	r.Equal("rescored to NONE", document.Statements[0].ImpactStatement)
	r.Equal(vex.StatusAffected, document.Statements[1].Status)
	r.Equal("Remediation is required by 2026-12-31.", document.Statements[1].ActionStatement)

	_, _, err = exchange.OpenVEX(nil, exchange.Options{})
	r.ErrorContains(err, "needs a timestamp")

	// Nothing to say is a document without statements.
	empty, _, err := exchange.OpenVEX(nil, exchange.Options{Timestamp: issued})
	r.NoError(err)
	var out bytes.Buffer
	r.NoError(empty.Write(&out))
	r.Contains(out.String(), `"statements": []`)
}

// TestExternalAssessments: what the source of a finding says is told only where triage
// took it over.
func TestExternalAssessments(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	blackduck := exchange.Scanner{Name: "blackduck", Version: "2025.1.0"}
	vulnerability := func(i int, assessment *scan.SourceAssessment) scan.VulnerabilityFinding {
		v := imageVulnerabilities()[i]
		v.Assessment = assessment
		return v
	}
	result := assess(t, policy, blackduck, image(), scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{
		vulnerability(0, &scan.SourceAssessment{Status: "NOT_AFFECTED", Comment: "checked by the security team", UpdatedAt: decided}),
		vulnerability(2, &scan.SourceAssessment{Status: "PATCHED", UpdatedAt: decided}),
		// Set by the automation of the source: recorded, and it decides nothing.
		vulnerability(3, &scan.SourceAssessment{Status: "IGNORED", Automated: true}),
	}}, nil)
	r.Len(result.Findings, 3)

	bom, _, err := exchange.CycloneDX([]exchange.Result{result}, options(t))
	r.NoError(err)
	r.Len(bom.Vulnerabilities, 3)
	r.Equal(&cyclonedx.Analysis{State: "not_affected", Detail: "blackduck: NOT_AFFECTED: checked by the security team", FirstIssued: decided, LastUpdated: decided},
		bom.Vulnerabilities[0].Analysis)
	r.Equal(map[string]string{
		"ocm.software:odg:finding-type":             "finding/vulnerability",
		"ocm.software:odg:datasource":               "blackduck",
		"ocm.software:odg:severity":                 "CRITICAL",
		"ocm.software:odg:effective-severity":       "NONE",
		"ocm.software:odg:effective-severity-value": "0",
		"ocm.software:odg:external-source":          "blackduck",
		"ocm.software:odg:external-status":          "NOT_AFFECTED",
		"ocm.software:odg:external-meaning":         "not_affected",
		"ocm.software:odg:external-automated":       "false",
		"ocm.software:odg:external-applied":         "true",
	}, properties(bom.Vulnerabilities[0].Properties))
	r.Equal("resolved", bom.Vulnerabilities[1].Analysis.State)
	r.Equal("blackduck: PATCHED", bom.Vulnerabilities[1].Analysis.Detail)
	r.Equal(&cyclonedx.Analysis{State: "in_triage"}, bom.Vulnerabilities[2].Analysis)
	r.Equal("false", properties(bom.Vulnerabilities[2].Properties)["ocm.software:odg:external-applied"])
	r.Equal("suppressed", properties(bom.Vulnerabilities[2].Properties)["ocm.software:odg:external-meaning"])

	document, _, err := exchange.OpenVEX([]exchange.Result{result}, options(t))
	r.NoError(err)
	r.Equal(vex.StatusNotAffected, document.Statements[0].Status)
	r.Equal("blackduck: NOT_AFFECTED: checked by the security team", document.Statements[0].ImpactStatement)
	r.Equal(vex.StatusFixed, document.Statements[1].Status)
	r.True(strings.HasPrefix(document.Statements[1].StatusNotes, "blackduck: PATCHED | odg: "))
	r.Equal(vex.StatusUnderInvestigation, document.Statements[2].Status)

	log, err := exchange.SARIF([]exchange.Result{result}, options(t))
	r.NoError(err)
	results := log.Runs[0].Results
	r.Equal([]sarif.Suppression{{Kind: "external", Status: "accepted", Justification: "blackduck: NOT_AFFECTED: checked by the security team"}}, results[0].Suppressions)
	r.Equal([]sarif.Suppression{{Kind: "external", Status: "accepted", Justification: "blackduck: PATCHED"}}, results[1].Suppressions)
	r.Empty(results[2].Suppressions)
	r.Equal(true, results[0].Properties["ocm.software:odg:external-applied"])
}

func TestSARIFLog(t *testing.T) {
	r := require.New(t)
	skipped := exchange.Result{Resource: blob(), Status: exchange.StatusSkipped, Reason: "not a type the scanner scans", Scanners: []exchange.Scanner{trivy()}}
	failed := exchange.Result{Resource: blob(), Status: exchange.StatusFailed, Reason: "the registry did not answer", Scanners: []exchange.Scanner{trivy()}}
	failed.Resource.Name = "other"
	result := imageResult(t)
	log, err := exchange.SARIF([]exchange.Result{result, skipped, failed}, options(t))
	r.NoError(err)

	r.Equal("2.1.0", log.Version)
	r.Len(log.Runs, 1, "one run per scanner")
	run := log.Runs[0]
	r.Equal("trivy", run.Tool.Driver.Name)
	r.Equal("0.76.2", run.Tool.Driver.Version)
	r.Equal(map[string]any{"ocm.software:odg:triage-policy": defaultPolicy(t).Hash}, run.Properties)

	// The rules are the vulnerabilities, in the order of their ids.
	var ids []string
	for _, rule := range run.Tool.Driver.Rules {
		ids = append(ids, rule.ID)
	}
	r.Equal([]string{"CVE-2024-0001", "CVE-2024-0002", "CVE-2024-0003", "GHSA-dddd-eeee-ffff"}, ids)
	rule := run.Tool.Driver.Rules[0]
	r.Equal("CVE-2024-0001: Buffer overflow in the handshake.", rule.ShortDescription.Text)
	r.Equal("Buffer overflow in the handshake.\nMore text.", rule.FullDescription.Text)
	r.Equal("https://nvd.nist.gov/vuln/detail/CVE-2024-0001", rule.HelpURI)
	r.Equal("Buffer overflow in the handshake.\nMore text.\nUpgrade openssl to 3.0.8\nhttps://example.org/advisory/1\nhttps://nvd.nist.gov/vuln/detail/CVE-2024-0001", rule.Help.Text)
	// What code scanning rates a security result by: the score, as a string.
	r.Equal(map[string]any{"security-severity": "9.8", "tags": []string{"security", "vulnerability"}}, rule.Properties)
	r.NotContains(run.Tool.Driver.Rules[3].Properties, "security-severity", "a vulnerability without a score has none")

	r.Len(run.Results, 5, "one result per finding")
	// Every result says which package of the resource it is about.
	byKey := map[string]sarif.Result{}
	for _, written := range run.Results {
		pkg := written.Locations[0].LogicalLocations[1].Name
		for _, finding := range result.Findings {
			if finding.Observation.Data["package_name"] == pkg && finding.Observation.Data["cve"] == written.RuleID {
				byKey[finding.Observation.Key] = written
			}
		}
	}
	r.Len(byKey, 5)

	undecided := byKey["openssl|3.0.1|CVE-2024-0001"]
	r.Equal(0, *undecided.RuleIndex)
	r.Empty(undecided.Kind, "a failure")
	r.Equal("error", undecided.Level)
	r.Equal("openssl 3.0.1: CVE-2024-0001 in example.org/app:1.2.0/image:1.2.0[architecture:amd64] (severity CRITICAL, effective CRITICAL)", undecided.Message.Text)
	r.Empty(undecided.Suppressions)
	r.Equal([]sarif.Location{{
		PhysicalLocation: &sarif.PhysicalLocation{
			// There is no file: the usage, as a path that stays the same across versions.
			ArtifactLocation: sarif.ArtifactLocation{
				URI:         "example.org/app/image/architecture:amd64",
				Description: &sarif.Message{Text: "pkg:oci/image@sha256%3A9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"},
			},
			Region: &sarif.Region{StartLine: 1},
		},
		LogicalLocations: []sarif.LogicalLocation{
			{Name: "image", FullyQualifiedName: "example.org/app:1.2.0/image:1.2.0[architecture:amd64]", Kind: "resource"},
			{Name: "openssl", FullyQualifiedName: "pkg:apk/alpine/openssl@3.0.1?arch=x86_64", Kind: "module"},
		},
	}}, undecided.Locations)
	r.Len(undecided.PartialFingerprints, 2)
	r.Regexp(`^[0-9a-f]{64}$`, undecided.PartialFingerprints["odgFinding/v1"])
	r.Equal(undecided.PartialFingerprints["odgFinding/v1"], undecided.PartialFingerprints["primaryLocationLineHash"])
	r.Equal(map[string]any{
		"ocm.software:odg:artifact":                 "pkg:oci/image@sha256%3A9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"ocm.software:odg:component-name":           "example.org/app",
		"ocm.software:odg:component-version":        "1.2.0",
		"ocm.software:odg:resource-name":            "image",
		"ocm.software:odg:resource-version":         "1.2.0",
		"ocm.software:odg:resource-type":            "ociImage",
		"ocm.software:odg:resource-extra-identity":  "architecture:amd64",
		"ocm.software:odg:digest":                   imageDigest,
		"ocm.software:odg:finding-type":             "finding/vulnerability",
		"ocm.software:odg:datasource":               "trivy",
		"ocm.software:odg:db-updated-at":            "2026-12-02T06:00:00Z",
		"ocm.software:odg:severity":                 "CRITICAL",
		"ocm.software:odg:effective-severity":       "CRITICAL",
		"ocm.software:odg:effective-severity-value": 8,
		"ocm.software:odg:due-date":                 "2026-12-31",
		"ocm.software:odg:platforms":                []string{"linux/amd64"},
	}, undecided.Properties)

	// Rescored to nothing: no failure any more, and suppressed with the reason.
	notReached := byKey["zlib|1.2.13|CVE-2024-0002"]
	r.Equal("informational", notReached.Kind)
	r.Equal("none", notReached.Level)
	r.Equal([]sarif.Suppression{{Kind: "external", Status: "accepted", Justification: "inflate is never called [vulnerable_code_not_in_execute_path]"}}, notReached.Suppressions)
	r.Equal("vulnerable_code_not_in_execute_path", notReached.Properties["ocm.software:odg:justification"])
	r.Equal("artefact", notReached.Properties["ocm.software:odg:rescoring-scope"])

	// Rescored to something lower: the level follows, and nothing is suppressed.
	lowered := byKey["golang.org/x/net|v0.20.0|GHSA-dddd-eeee-ffff"]
	r.Empty(lowered.Kind)
	r.Equal("note", lowered.Level)
	r.Empty(lowered.Suppressions)

	// What was not scanned is said by the run, not by a result.
	r.Len(run.Invocations, 1)
	r.False(run.Invocations[0].ExecutionSuccessful, "a resource failed")
	notifications := run.Invocations[0].ToolExecutionNotifications
	r.Len(notifications, 2)
	r.Equal("note", notifications[0].Level)
	r.Equal("example.org/app:1.2.0/data:0.9 was skipped: not a type the scanner scans", notifications[0].Message.Text)
	r.Equal("error", notifications[1].Level)
	r.Equal("example.org/app:1.2.0/other:0.9 failed to scan: the registry did not answer", notifications[1].Message.Text)
	r.Equal("resource", notifications[1].Locations[0].LogicalLocations[0].Kind)

	// The same results give the same log, and what is written is read back.
	var out bytes.Buffer
	r.NoError(log.Write(&out))
	again, err := exchange.SARIF([]exchange.Result{imageResult(t), skipped, failed}, options(t))
	r.NoError(err)
	var second bytes.Buffer
	r.NoError(again.Write(&second))
	r.Equal(out.String(), second.String())
	read, err := sarif.Read(bytes.NewReader(out.Bytes()))
	r.NoError(err)
	r.Len(read.Runs[0].Results, 5)
	r.Equal("9.8", read.Runs[0].Tool.Driver.Rules[0].Properties["security-severity"])
}

func TestSARIFLevels(t *testing.T) {
	policy := defaultPolicy(t)
	tests := []struct {
		score       float64
		kind, level string
	}{
		{score: 9.8, level: "error"},   // CRITICAL, value 8
		{score: 7.5, level: "error"},   // HIGH, value 4
		{score: 5.0, level: "warning"}, // MEDIUM, value 2
		{score: 2.0, level: "note"},    // LOW, value 1
		// A value of 0 is what a rescoring gives: TestSARIFLog.
	}
	for _, tt := range tests {
		vulnerability := imageVulnerabilities()[0]
		vulnerability.CVSSScore = new(tt.score)
		result := assess(t, policy, trivy(), image(), scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{vulnerability}}, nil)
		log, err := exchange.SARIF([]exchange.Result{result}, exchange.Options{})
		require.NoError(t, err)
		require.Len(t, log.Runs[0].Results, 1)
		assert.Equal(t, tt.kind, log.Runs[0].Results[0].Kind, tt.score)
		assert.Equal(t, tt.level, log.Runs[0].Results[0].Level, tt.score)
		assert.Empty(t, log.Runs[0].Results[0].Suppressions, "nobody decided")
	}
}

// TestSARIFFingerprintsFollowTheLineage: a finding keeps its fingerprint in the next
// version of its resource, and has another one in another resource.
func TestSARIFFingerprintsFollowTheLineage(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	fingerprintOf := func(resource scan.Resource) string {
		result := assess(t, policy, trivy(), resource, scan.PlatformResult{Vulnerabilities: imageVulnerabilities()[:1]}, nil)
		log, err := exchange.SARIF([]exchange.Result{result}, exchange.Options{})
		r.NoError(err)
		r.Equal("example.org/app/"+resource.Name+"/architecture:amd64", log.Runs[0].Results[0].Locations[0].PhysicalLocation.ArtifactLocation.URI)
		return log.Runs[0].Results[0].PartialFingerprints[exchange.FingerprintName]
	}
	next := image()
	next.ComponentVersion, next.Version, next.Digest = "1.3.0", "1.3.0", "sha256:"+strings.Repeat("cd", 32)
	sidecar := image()
	sidecar.Name = "sidecar"

	r.Equal(fingerprintOf(image()), fingerprintOf(next))
	r.NotEqual(fingerprintOf(image()), fingerprintOf(sidecar))
}

// TestSARIFRunsPerScanner: findings of several scanners for one resource are several
// runs, and a scanner that found nothing has a run that says so.
func TestSARIFRunsPerScanner(t *testing.T) {
	r := require.New(t)
	policy := defaultPolicy(t)
	result := assess(t, policy, trivy(), image(), scan.PlatformResult{Vulnerabilities: imageVulnerabilities()[:1]}, nil)
	grype := assess(t, policy, exchange.Scanner{Name: "grype", Version: "0.122.1"}, image(), scan.PlatformResult{Vulnerabilities: imageVulnerabilities()[2:3]}, nil)
	result.Scanners = append(result.Scanners, grype.Scanners...)
	result.Scanners = append(result.Scanners, exchange.Scanner{Name: "license"})
	result.Findings = append(result.Findings, grype.Findings...)

	log, err := exchange.SARIF([]exchange.Result{result}, exchange.Options{})
	r.NoError(err)
	r.Len(log.Runs, 3)
	r.Equal("grype", log.Runs[0].Tool.Driver.Name)
	r.Len(log.Runs[0].Results, 1)
	r.Equal("CVE-2024-0002", log.Runs[0].Results[0].RuleID)
	r.Equal("license", log.Runs[1].Tool.Driver.Name)
	r.Empty(log.Runs[1].Results)
	r.True(log.Runs[1].Invocations[0].ExecutionSuccessful)
	r.Equal("trivy", log.Runs[2].Tool.Driver.Name)
	r.Equal("CVE-2024-0001", log.Runs[2].Results[0].RuleID)

	var out bytes.Buffer
	r.NoError(log.Write(&out))
	written := decode(t, out.Bytes())
	runs := written["runs"].([]any)
	r.Equal([]any{}, runs[1].(map[string]any)["results"], "no results is an empty list, not a missing one")
}

func TestSARIFNeedsFindingsWithAKey(t *testing.T) {
	result := imageResult(t)
	result.Findings[1].Observation.Key = ""
	_, err := exchange.SARIF([]exchange.Result{result}, exchange.Options{})
	require.EqualError(t, err, "example.org/app:1.2.0/image:1.2.0[architecture:amd64]: a finding of type finding/vulnerability has no key")

	// Nothing was scanned: a log without runs.
	log, err := exchange.SARIF(nil, exchange.Options{})
	require.NoError(t, err)
	assert.Empty(t, log.Runs)
}

// TestSARIFRoundTrip: the log that is written is read as findings again, one per result,
// each with the key of its fingerprint and a severity triage can categorise.
func TestSARIFRoundTrip(t *testing.T) {
	r := require.New(t)
	log, err := exchange.SARIF([]exchange.Result{imageResult(t)}, options(t))
	r.NoError(err)
	var out bytes.Buffer
	r.NoError(log.Write(&out))
	read, err := sarif.Read(bytes.NewReader(out.Bytes()))
	r.NoError(err)

	report, err := exchange.SARIFReport(read, sarif.ReportOptions{})
	r.NoError(err)
	r.Len(report.Results, 1)
	r.Len(report.Results[0].Other, 5)
	observations, skipped, err := triage.Observations(report)
	r.NoError(err)
	r.Zero(skipped)
	r.Len(observations, 5, "every finding has a key of its own")
	severities := map[string]string{}
	for _, observation := range observations {
		r.Equal(sarif.DefaultFindingType, observation.Type)
		r.Regexp(`^odgFinding/v1=[0-9a-f]{64};primaryLocationLineHash=[0-9a-f]{64}$`, observation.Key)
		severities[observation.Data["rule_id"].(string)+"/"+observation.Data["level"].(string)] = observation.Data["severity"].(string)
	}
	r.Equal(map[string]string{
		"CVE-2024-0001/error":      "CRITICAL", // from the security severity of the rule, 9.8
		"CVE-2024-0002/none":       "HIGH",     // 7.5; that it was rescored is the suppression
		"CVE-2024-0003/none":       "MEDIUM",
		"GHSA-dddd-eeee-ffff/note": "LOW", // no score: from the level
	}, severities)
}

func TestSARIFReportRefusesTypesWithAKeyOfTheirOwn(t *testing.T) {
	log := &sarif.Log{Version: sarif.Version, Runs: []sarif.Run{{Tool: sarif.Tool{Driver: sarif.ToolComponent{Name: "tool"}}}}}
	for _, findingType := range []scan.FindingType{triage.FindingTypeSAST, triage.FindingTypeMalware, scan.FindingTypeLicense, scan.FindingTypeVulnerability} {
		_, err := exchange.SARIFReport(log, sarif.ReportOptions{FindingType: findingType})
		require.ErrorContains(t, err, "are not identified by the key of their data", findingType)
	}
	for _, findingType := range []scan.FindingType{"", sarif.DefaultFindingType, "finding/semgrep"} {
		_, err := exchange.SARIFReport(log, sarif.ReportOptions{FindingType: findingType})
		require.NoError(t, err, findingType)
	}
}

// TestVEXRoundTrip: the documents that are written say, read back as rescorings, what
// was decided, in both VEX formats.
func TestVEXRoundTrip(t *testing.T) {
	policy := defaultPolicy(t)
	result := imageResult(t)
	findings := make([]triage.Finding, len(result.Findings))
	for i := range result.Findings {
		findings[i] = result.Findings[i].Observation.Finding
	}

	documents := map[string]func(t *testing.T) []byte{
		"openvex": func(t *testing.T) []byte {
			t.Helper()
			document, _, err := exchange.OpenVEX([]exchange.Result{result}, options(t))
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, document.Write(&out))
			return out.Bytes()
		},
		"cyclonedx": func(t *testing.T) []byte {
			t.Helper()
			bom, _, err := exchange.CycloneDX([]exchange.Result{result}, options(t))
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, bom.Write(&out))
			return out.Bytes()
		},
	}
	for name, write := range documents {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			document, err := vex.Read(bytes.NewReader(write(t)))
			r.NoError(err)
			resource := image()
			rescorings, skipped, err := document.RescoringsFor(findings, vex.Conversion{
				Policy: policy, Scope: triage.ScopeFor(resource, triage.ScopeSingle), Resource: &resource,
			})
			r.NoError(err)
			r.Empty(skipped)
			r.Len(rescorings, 2, "the two findings that were decided not to count")

			effective := map[string]triage.Assessment{}
			for i := range result.Findings {
				assessment, reported, err := policy.Assess(resource, findings[i], rescorings, nil, discovered)
				r.NoError(err)
				r.True(reported)
				effective[result.Findings[i].Observation.Key] = assessment
			}
			zlib := effective["zlib|1.2.13|CVE-2024-0002"]
			r.Equal("NONE", zlib.EffectiveSeverity)
			r.Equal(triage.JustificationVulnerableCodeNotInExecutePath, zlib.Justification)
			r.Equal(triage.ScopeSingle, zlib.Rescoring.Scope.Scope)
			r.Equal([]string{"vex"}, zlib.Rescoring.MatchingRules)
			r.Equal(decided, zlib.Rescoring.CreatedAt)
			r.Contains(zlib.Rescoring.Comment, "VEX not_affected: inflate is never called")

			busybox := effective["busybox|1.36.0|CVE-2024-0003"]
			r.Equal("NONE", busybox.EffectiveSeverity)
			r.Equal(triage.JustificationComponentNotPresent, busybox.Justification)

			// What was not decided, or decided to count, makes no rescoring.
			r.Nil(effective["openssl|3.0.1|CVE-2024-0001"].Rescoring)
			r.Nil(effective["golang.org/x/net|v0.20.0|GHSA-dddd-eeee-ffff"].Rescoring)

			// The statements are about this artifact: another one is not rescored.
			other := image()
			other.Digest = "sha256:" + strings.Repeat("ef", 32)
			rescorings, _, err = document.RescoringsFor(findings, vex.Conversion{Policy: policy, Resource: &other})
			r.NoError(err)
			r.Empty(rescorings)
		})
	}
}
