package service

import (
	"fmt"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
)

// exportedAssessment is the n-th assessment of a synthetic export: a vulnerability with
// the texts a scanner reports, every tenth one rescored.
func exportedAssessment(n int) store.Assessment {
	cve := fmt.Sprintf("CVE-2024-%05d", n)
	data := fmt.Sprintf(`{"package_name":"package-%d","package_version":"1.%d.0","purl":"pkg:apk/alpine/package-%d@1.%d.0?arch=x86_64",
		"cve":%q,"aliases":["GHSA-%04d-abcd-efgh"],"cvss_score":7.5,"cvss":{"AV":"N","AC":"L","PR":"N","UI":"N","S":"U","C":"H","I":"N","A":"N"},
		"rating_source":"nvd","summary":"A flaw was found in package-%d: a crafted request makes the parser read past the end of its buffer, which discloses memory of the process to a remote attacker without authentication.",
		"recommendation":"Upgrade package-%d to version 1.%d.1 or later.","urls":["https://nvd.nist.gov/vuln/detail/%s","https://security.example.org/advisories/%d"]}`,
		n%500, n%7, n%500, n%7, cve, n%10000, n%500, n%500, n%7, cve, n)
	due := time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)
	assessment := store.Assessment{
		ResourceID: int64(n % 100),
		Finding: store.Finding{
			ID: int64(n), Type: scan.FindingTypeVulnerability, Datasource: "trivy", Key: fmt.Sprintf("package-%d|1.%d.0|%s", n%500, n%7, cve),
			Platforms: []string{"linux/amd64", "linux/arm64"}, Data: []byte(data),
		},
		State: store.AssessmentOpen, Severity: "HIGH", SeverityValue: 4, EffectiveSeverity: "HIGH", EffectiveValue: 4, DueDate: &due,
	}
	if n%10 == 0 {
		assessment.RescoringID = fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
		assessment.EffectiveSeverity, assessment.EffectiveValue, assessment.DueDate = "NONE", 0, nil
		assessment.Justification = triage.JustificationVulnerableCodeNotPresent
	}
	return assessment
}

// TestExportHoldsItsFindingsOnce measures what an export holds: the findings as the
// input of the library that writes the format, the document the library builds from
// them, and its encoding. It pins that the part the service adds, the input, stays
// within a few kilobytes per finding, and logs the rest, which the libraries decide.
func TestExportHoldsItsFindingsOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("measures memory")
	}
	const findings = 20000
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	heap := func() int64 {
		// Twice: what the first collection finds unreachable is swept by the second.
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}

	before := heap()
	results := make([]exchange.Result, 100)
	for i := range results {
		results[i].Resource = scan.Resource{
			ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: fmt.Sprintf("image-%d", i), Version: "1.0.0", Type: "ociImage",
			Digest: fmt.Sprintf("sha256:%064x", i),
		}
		results[i].Scanners = []exchange.Scanner{{Name: "trivy", Version: "0.76.2"}}
	}
	rescorings := map[string]*triage.Rescoring{}
	for n := range findings {
		assessment := exportedAssessment(n)
		if assessment.RescoringID != "" {
			rescorings[assessment.RescoringID] = &triage.Rescoring{ID: assessment.RescoringID, Comment: "the vulnerable function is not linked", CreatedAt: time.Now()}
		}
		finding, err := exportFinding(&assessment, policy, rescorings)
		require.NoError(t, err)
		results[assessment.ResourceID].Findings = append(results[assessment.ResourceID].Findings, finding)
	}
	input := heap() - before
	t.Logf("input of %d findings: %d bytes, %d per finding", findings, input, input/findings)
	require.Less(t, input/findings, int64(6<<10), "the input holds a finding once")

	options := exchange.Options{TriagePolicy: policy.Hash, Timestamp: time.Now().UTC(), ComponentName: "example.org/app", ComponentVersion: "1.0.0"}
	for _, format := range []struct {
		name  string
		build func() (func(io.Writer) error, error)
	}{
		{"cyclonedx", func() (func(io.Writer) error, error) {
			document, _, err := exchange.CycloneDX(results, options)
			if err != nil {
				return nil, err
			}
			return document.Write, nil
		}},
		{"openvex", func() (func(io.Writer) error, error) {
			document, _, err := exchange.OpenVEX(results, options)
			if err != nil {
				return nil, err
			}
			return document.Write, nil
		}},
		{"sarif", func() (func(io.Writer) error, error) {
			document, err := exchange.SARIF(results, options)
			if err != nil {
				return nil, err
			}
			return document.Write, nil
		}},
	} {
		base := heap()
		write, err := format.build()
		require.NoError(t, err)
		document := heap() - base
		var written counter
		require.NoError(t, write(&written))
		t.Logf("%s: document %d bytes beside the input (%d per finding), encoded %d bytes (%d per finding)",
			format.name, document, document/findings, written, int64(written)/findings)
		runtime.KeepAlive(write)
	}
	runtime.KeepAlive(results)
}

// counter counts what is written to it.
type counter uint64

func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}
