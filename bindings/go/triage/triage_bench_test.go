package triage_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// benchPlatforms are the platforms of the report BenchmarkObservations merges.
var benchPlatforms = []string{"linux/amd64", "linux/arm/v7", "linux/arm64", "linux/s390x"}

// benchReport returns a report with perPlatform vulnerabilities on each of the
// platforms, shaped like what Trivy reports for an image. The first shared of them are
// the same on every platform; the others exist on one platform only. Every 50th has no
// score and carries a severity instead.
func benchReport(perPlatform, shared int) *scan.Report {
	summary := strings.Repeat("A flaw was found in the way the package handles its input. ", 9)
	report := &scan.Report{Target: scan.TargetKindOCILayout}
	for p, platform := range benchPlatforms {
		result := scan.PlatformResult{
			Platform:        platform,
			Digest:          fmt.Sprintf("sha256:%064x", p),
			Vulnerabilities: make([]scan.VulnerabilityFinding, 0, perPlatform),
		}
		for i := range perPlatform {
			suffix := strconv.Itoa(i)
			if i >= shared {
				suffix += "-" + strconv.Itoa(p)
			}
			name := "package-" + suffix
			id := "CVE-2024-" + suffix
			finding := scan.VulnerabilityFinding{
				PackageName:    name,
				PackageVersion: "1.2." + strconv.Itoa(i%17),
				PURL:           "pkg:deb/debian/" + name + "@1.2." + strconv.Itoa(i%17) + "?arch=amd64&distro=debian-12",
				CVE:            id,
				CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
				RatingSource:   "nvd",
				Summary:        summary,
				Recommendation: "Upgrade " + name + " to version 1.3.0",
				URLs: []string{
					"https://avd.aquasec.com/nvd/" + strings.ToLower(id),
					"https://access.redhat.com/security/cve/" + id,
					"https://security-tracker.debian.org/tracker/" + id,
					"https://ubuntu.com/security/" + id,
					"https://www.cve.org/CVERecord?id=" + id,
					"https://nvd.nist.gov/vuln/detail/" + id,
				},
			}
			if i%50 == 49 {
				finding.CVSSVector = ""
				finding.Severity = "MEDIUM"
			} else {
				finding.CVSSScore = new(float64(i%100) / 10)
			}
			result.Vulnerabilities = append(result.Vulnerabilities, finding)
		}
		report.Results = append(report.Results, result)
	}
	return report
}

// BenchmarkObservations is benchmark B3: a report of 4 platforms with 5 000 findings
// each, 90 % of them the same on every platform, becomes 6 500 observations.
func BenchmarkObservations(b *testing.B) {
	report := benchReport(5000, 4500)
	obs, skipped, err := triage.Observations(report)
	if err != nil || skipped != 0 || len(obs) != 4500+4*500 {
		b.Fatalf("unexpected result: %d observations, %d skipped, error %v", len(obs), skipped, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := triage.Observations(report); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReportHash hashes the observations of BenchmarkObservations. It has no budget
// of its own; it is part of what an unchanged scan costs.
func BenchmarkReportHash(b *testing.B) {
	obs, _, err := triage.Observations(benchReport(5000, 4500))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		triage.ReportHash(obs)
	}
}

// benchPolicy returns the built-in policy.
func benchPolicy(tb testing.TB) triage.Policy {
	tb.Helper()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	if err != nil {
		tb.Fatal(err)
	}
	return policy
}

// benchCandidates returns n rescorings as a store loads them for a batch of findings:
// all of the finding's type, one in every of them about the finding itself (with the
// scopes taking turns), the others about other packages and issues.
func benchCandidates(n, every int, res scan.Resource, data map[string]any) []triage.Rescoring {
	scopes := []triage.Scope{triage.ScopeGlobal, triage.ScopeComponent, triage.ScopeArtefact, triage.ScopeSingle}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	candidates := make([]triage.Rescoring, 0, n)
	for i := range n {
		selector := map[string]any{"package_name": "package-" + strconv.Itoa(i), "cve": "CVE-2023-" + strconv.Itoa(i)}
		if i%every == 0 {
			selector = data
		}
		subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, selector)
		if err != nil {
			panic(err)
		}
		candidates = append(candidates, triage.Rescoring{
			ID:          strconv.Itoa(i),
			FindingType: scan.FindingTypeVulnerability,
			Subject:     subject,
			Scope:       triage.ScopeFor(res, scopes[(i/every)%len(scopes)]),
			Severity:    "MEDIUM",
			Comment:     "accepted for now",
			CreatedAt:   created.Add(time.Duration(i) * time.Minute),
		})
	}
	return candidates
}

// BenchmarkAssess is benchmark B4: one finding is assessed against 0, 10 and 1 000
// candidate rescorings, one in a hundred of which is about the finding.
//
// The case "all-apply" is not part of B4. It is the worst a caller can do: 1 000
// rescorings that all apply to the finding, in a usage with an extra identity.
func BenchmarkAssess(b *testing.B) {
	policy := benchPolicy(b)
	res := scan.Resource{
		ComponentName:    "example.org/app",
		ComponentVersion: "1.0.0",
		Name:             "image",
		Version:          "1.0.0",
		Type:             "ociImage",
		Digest:           "sha256:" + strings.Repeat("ab", 32),
	}
	obs, _, err := triage.Observations(benchReport(1, 1))
	if err != nil {
		b.Fatal(err)
	}
	finding := obs[0].Finding
	discovered := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	run := func(name string, res scan.Resource, candidates []triage.Rescoring) {
		b.Run(name, func(b *testing.B) {
			assessment, ok, err := policy.Assess(res, finding, candidates, nil, discovered)
			if err != nil || !ok || (len(candidates) > 0) != (assessment.Rescoring != nil) {
				b.Fatalf("unexpected assessment %+v, %v, %v", assessment, ok, err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, _, err := policy.Assess(res, finding, candidates, nil, discovered); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	for _, n := range []int{0, 10, 1000} {
		run("candidates="+strconv.Itoa(n), res, benchCandidates(n, 100, res, finding.Data))
	}

	perPlatform := res
	perPlatform.ExtraIdentity = map[string]string{"architecture": "amd64", "os": "linux", "version": "1.0.0"}
	run("candidates=1000/all-apply", perPlatform, benchCandidates(1000, 1, perPlatform, finding.Data))
}

// BenchmarkRescore is benchmark B5: a CVSS vector is parsed and rescored with the
// built-in rule set, with a risk profile several rules of which match.
func BenchmarkRescore(b *testing.B) {
	policy := benchPolicy(b)
	cfg, _ := policy.Config(scan.FindingTypeVulnerability)
	ruleSet := cfg.RescoringRuleSet
	profile := triage.RiskProfile{
		NetworkExposure:            triage.NetworkExposurePublic,
		AuthenticationEnforced:     new(true),
		UserInteraction:            triage.UserInteractionOperator,
		ConfidentialityRequirement: triage.RequirementNone,
		IntegrityRequirement:       triage.RequirementHigh,
		AvailabilityRequirement:    triage.RequirementLow,
	}
	const vector = "CVSS:3.1/AV:A/AC:L/PR:L/UI:R/S:U/C:H/I:H/A:H"

	cvss, err := triage.ParseCVSSv3(vector)
	if err != nil {
		b.Fatal(err)
	}
	if severity, matched, err := ruleSet.Rescore(profile, cvss, "CRITICAL"); err != nil || severity != "NONE" || len(matched) != 4 {
		b.Fatalf("unexpected rescoring: %q, %v, %v", severity, matched, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cvss, err := triage.ParseCVSSv3(vector)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, err := ruleSet.Rescore(profile, cvss, "CRITICAL"); err != nil {
			b.Fatal(err)
		}
	}
}
