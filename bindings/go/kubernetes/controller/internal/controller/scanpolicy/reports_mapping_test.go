package scanpolicy

import (
	"strconv"
	"strings"
	"testing"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

const testTenant = "envtest/team-a"

func TestFindingResult(t *testing.T) {
	discovered := metav1.Timestamp{Seconds: day(2).Unix()}
	// What every result of a finding of the test data says.
	properties := func(id, severity, effective string, more map[string]string) map[string]string {
		out := map[string]string{
			"id": id, "severity": severity, "effective_severity": effective,
			"digest": testDigest, "triage_policy": testTriagePolicy, "tenant": testTenant,
		}
		for key, value := range more {
			out[key] = value
		}
		return out
	}

	tests := []struct {
		name    string
		finding func() odgv2.Finding
		want    openreportsv1alpha1.ReportResult
	}{
		{
			name: "an open vulnerability fails, with its due date and platforms",
			finding: func() odgv2.Finding {
				f := vulnerability(testTenant, 7, "HIGH", 4)
				f.Platforms = []string{"linux/amd64", "linux/arm64"}
				return f
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "trivy", Policy: "CVE-2026-0007", Rule: "lib7@1.0.0", Category: "finding/vulnerability",
				Severity: severityHigh, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "an overflow in lib7",
				Properties:  properties("7", "HIGH", "HIGH", map[string]string{"due_date": "2026-12-03", "platforms": "linux/amd64,linux/arm64"}),
			},
		},
		{
			name: "a vulnerability that was triaged to nothing is skipped, and says by which rescoring",
			finding: func() odgv2.Finding {
				f := vulnerability(testTenant, 8, "CRITICAL", 8)
				triaged(&f)
				return f
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "trivy", Policy: "CVE-2026-0008", Rule: "lib8@1.0.0", Category: "finding/vulnerability",
				Severity: severityInfo, Result: resultSkip, Scored: true, Timestamp: discovered,
				Description: "an overflow in lib8",
				Properties:  properties("8", "CRITICAL", "NONE", map[string]string{"rescoring_id": testRescoring}),
			},
		},
		{
			name: "a vulnerability that was rescored down still fails, with the severity that counts",
			finding: func() odgv2.Finding {
				f := vulnerability(testTenant, 9, "CRITICAL", 8)
				f.EffectiveSeverity, f.EffectiveSeverityValue = "LOW", 1
				f.RescoringID = new("a-rescoring")
				return f
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "trivy", Policy: "CVE-2026-0009", Rule: "lib9@1.0.0", Category: "finding/vulnerability",
				Severity: severityLow, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "an overflow in lib9",
				Properties:  properties("9", "CRITICAL", "LOW", map[string]string{"due_date": "2026-12-03", "rescoring_id": "a-rescoring"}),
			},
		},
		{
			name: "a vulnerability without summary and without package version",
			finding: func() odgv2.Finding {
				return finding(testTenant, 10, "finding/vulnerability", "grype", "busybox||GHSA-1", "MEDIUM", 2,
					map[string]any{"package_name": "busybox", "package_version": nil, "cve": "GHSA-1", "summary": nil})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "grype", Policy: "GHSA-1", Rule: "busybox", Category: "finding/vulnerability",
				Severity: severityMedium, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "GHSA-1 in busybox",
				Properties:  properties("10", "MEDIUM", "MEDIUM", nil),
			},
		},
		{
			name: "a licence",
			finding: func() odgv2.Finding {
				return finding(testTenant, 11, "finding/license", "license", "zlib|1.3|GPL-3.0-only", "BLOCKER", 16,
					map[string]any{"package_name": "zlib", "package_version": "1.3", "license": map[string]any{"name": "GPL-3.0-only"}})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "license", Policy: "GPL-3.0-only", Rule: "zlib@1.3", Category: "finding/license",
				Severity: severityCritical, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "zlib@1.3 has the licence GPL-3.0-only",
				Properties:  properties("11", "BLOCKER", "BLOCKER", nil),
			},
		},
		{
			name: "malware",
			finding: func() odgv2.Finding {
				return finding(testTenant, 12, "finding/malware", "clamav", "sha256:aa|usr/bin/tool|Win.Test.EICAR_HDB-1", "found", 8,
					map[string]any{
						"finding": map[string]any{
							"filename": "usr/bin/tool", "content_digest": "sha256:aa", "malware": "Win.Test.EICAR_HDB-1", "context": "sha256:bb",
						},
						"octets_count": 68, "severity": "found",
					})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "clamav", Policy: "Win.Test.EICAR_HDB-1", Rule: "usr/bin/tool", Category: "finding/malware",
				Severity: severityCritical, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "Win.Test.EICAR_HDB-1 in usr/bin/tool",
				Properties:  properties("12", "found", "found", nil),
			},
		},
		{
			name: "a finding of a type the mapping does not know is named by its key",
			finding: func() odgv2.Finding {
				return finding(testTenant, 13, "finding/sast", "codescan", "missing-linter|local", "MEDIUM", 2,
					map[string]any{"sast_status": "missing-linter", "sub_type": "local", "severity": "MEDIUM"})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "codescan", Policy: "missing-linter|local", Category: "finding/sast",
				Severity: severityMedium, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "sast missing-linter|local",
				Properties:  properties("13", "MEDIUM", "MEDIUM", nil),
			},
		},
		{
			name: "data of another shape than expected is no reason to fail",
			finding: func() odgv2.Finding {
				return finding(testTenant, 14, "finding/other", "pushed", "the-key", "LOW", 1, map[string]any{"finding": "a text", "license": 3})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "pushed", Policy: "the-key", Category: "finding/other",
				Severity: severityLow, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "other the-key",
				Properties:  properties("14", "LOW", "LOW", nil),
			},
		},
		{
			name: "a result of a SARIF log reads as the tool wrote it: its rule, where, and what the tool said",
			finding: func() odgv2.Finding {
				return finding(testTenant, 18, "finding/sarif", "ci-sarif", "DEMO002|pkg/api/http/server.go:121", "HIGH", 4,
					map[string]any{
						"key": "DEMO002|pkg/api/http/server.go:121", "rule_id": "DEMO002", "level": "error",
						"message":    "The HTTP server sets no read header timeout.",
						"locations":  []any{map[string]any{"uri": "pkg/api/http/server.go", "start_line": 121, "end_line": 124}, map[string]any{"uri": "other.go"}},
						"tool":       map[string]any{"name": "demo-image-lint", "version": "1.0.0"},
						"properties": map[string]any{}, "severity": "HIGH",
					})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "ci-sarif", Policy: "DEMO002", Rule: "pkg/api/http/server.go:121", Category: "finding/sarif",
				Severity: severityHigh, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "The HTTP server sets no read header timeout.",
				Properties:  properties("18", "HIGH", "HIGH", nil),
			},
		},
		{
			name: "a result of a SARIF log at a logical location, identified by a fingerprint",
			finding: func() odgv2.Finding {
				return finding(testTenant, 19, "finding/sarif", "ci-sarif", "primaryLocationLineHash=39fa2ee980eb94b0:1", "MEDIUM", 2,
					map[string]any{
						"key": "primaryLocationLineHash=39fa2ee980eb94b0:1", "rule_id": "go/unsafe-quoting", "level": "warning",
						"message":   "The value is quoted by hand.",
						"locations": []any{map[string]any{}, map[string]any{"logical": "main.render"}},
						"tool":      map[string]any{"name": "codeql"}, "properties": map[string]any{}, "severity": "MEDIUM",
					})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "ci-sarif", Policy: "go/unsafe-quoting", Rule: "main.render", Category: "finding/sarif",
				Severity: severityMedium, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "The value is quoted by hand.",
				Properties:  properties("19", "MEDIUM", "MEDIUM", nil),
			},
		},
		{
			name: "a result of a SARIF log that names no rule and no place is named by its key",
			finding: func() odgv2.Finding {
				return finding(testTenant, 20, "finding/sarif", "ci-sarif", "|the build is not reproducible", "LOW", 1,
					map[string]any{
						"key": "|the build is not reproducible", "rule_id": "", "level": "note", "message": "the build is not reproducible",
						"locations": []any{}, "tool": map[string]any{"name": "lint"}, "properties": map[string]any{}, "severity": "LOW",
					})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "ci-sarif", Policy: "|the build is not reproducible", Category: "finding/sarif",
				Severity: severityLow, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "the build is not reproducible",
				Properties:  properties("20", "LOW", "LOW", nil),
			},
		},
		{
			name: "a finding of that type that was pushed by hand with less says what it can",
			finding: func() odgv2.Finding {
				return finding(testTenant, 21, "finding/sarif", "ci-sarif", "manual", "CRITICAL", 8,
					map[string]any{"key": "manual", "rule_id": "by-hand", "severity": "CRITICAL"})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "ci-sarif", Policy: "by-hand", Category: "finding/sarif",
				Severity: severityCritical, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "sarif manual",
				Properties:  properties("21", "CRITICAL", "CRITICAL", nil),
			},
		},
		{
			name: "a finding of that type with data of another shape is named by its key",
			finding: func() odgv2.Finding {
				return finding(testTenant, 22, "finding/sarif", "ci-sarif", "the-key", "LOW", 1, map[string]any{"message": 3, "locations": "nowhere"})
			},
			want: openreportsv1alpha1.ReportResult{
				Source: "ci-sarif", Policy: "the-key", Category: "finding/sarif",
				Severity: severityLow, Result: resultFail, Scored: true, Timestamp: discovered,
				Description: "sarif the-key",
				Properties:  properties("22", "LOW", "LOW", nil),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.finding()
			require.Equal(t, tc.want, findingResult(&f))
		})
	}

	t.Run("what a scanner wrote at length is cut", func(t *testing.T) {
		r := require.New(t)
		f := finding(testTenant, 15, "finding/malware", "clamav", "k", "found", 8, map[string]any{
			"finding": map[string]any{"filename": strings.Repeat("d/", 200), "malware": strings.Repeat("S", 300)},
			"summary": strings.Repeat("ä", 400),
		})
		got := findingResult(&f)
		r.Len(got.Policy, maxResultName)
		r.LessOrEqual(len(got.Rule), maxResultName)
		r.LessOrEqual(len(got.Description), maxResultMessage)
		r.True(strings.HasSuffix(got.Description, "ä…"), "cut at a character boundary")
		r.True(strings.HasSuffix(got.Policy, "S…"))
	})

	t.Run("a resource without digest and a tenant-less one", func(t *testing.T) {
		r := require.New(t)
		f := vulnerability("", 16, "LOW", 1)
		f.Resource.Digest = ""
		got := findingResult(&f)
		r.NotContains(got.Properties, "digest")
		r.Empty(got.Properties["tenant"])
		r.NotContains(got.Properties, "justification", "nothing decides the finding")
	})

	t.Run("a finding that was triaged to nothing says why, when the rescoring does", func(t *testing.T) {
		r := require.New(t)
		f := vulnerability(testTenant, 17, "HIGH", 4)
		triaged(&f)
		got := findingResult(&f)
		r.Equal(testRescoring, got.Properties["rescoring_id"])
		r.NotContains(got.Properties, "justification", "a rescoring need not give one")

		f.Justification = odgv2.JustificationVulnerableCodeNotInExecutePath
		justified := findingResult(&f)
		r.Equal("vulnerable_code_not_in_execute_path", justified.Properties["justification"])
		r.Equal(resultSkip, justified.Result)
		r.NotEqual(resultDigest(&got), resultDigest(&justified), "a justification is part of what a result says")
	})
}

func TestSeverityOf(t *testing.T) {
	for value, want := range map[int]openreportsv1alpha1.ResultSeverity{
		-1: severityInfo, 0: severityInfo, 1: severityLow, 2: severityMedium, 3: severityMedium,
		4: severityHigh, 7: severityHigh, 8: severityCritical, 16: severityCritical,
	} {
		require.Equal(t, want, severityOf(value), "value %d", value)
	}
}

func TestScanStateResults(t *testing.T) {
	failedAt := time.Date(2026, time.November, 20, 10, 0, 0, 0, time.UTC)
	retryAt := failedAt.Add(time.Hour)
	failure := func(source, id, message string, at time.Time) openreportsv1alpha1.ReportResult {
		return openreportsv1alpha1.ReportResult{
			Source: source, Policy: policyScan, Category: categoryScan, Severity: severityHigh,
			Result: resultError, Scored: true, Timestamp: metav1.Timestamp{Seconds: at.Unix()}, Description: message,
			Properties: map[string]string{"id": id, "tenant": testTenant, "digest": testDigest},
		}
	}
	scan := func(scanner string, status odgv2.ScanStatus) odgv2.ArtifactScanState {
		return odgv2.ArtifactScanState{Scanner: scanner, Status: status, FinishedAt: failedAt, Platforms: []string{}}
	}
	task := func(kind odgv2.TaskKind, scanner string, state odgv2.TaskState, reason string) odgv2.ReportTask {
		return odgv2.ReportTask{ID: 1, Kind: kind, Scanner: scanner, State: state, LastError: reason, NotBefore: retryAt}
	}

	tests := []struct {
		name   string
		report func(report *odgv2.ResourceReport)
		want   []openreportsv1alpha1.ReportResult
		// wantPassed is the number of scanners that pass, given no finding.
		wantPassed int
	}{
		{
			name:       "scanned by two scanners: nothing to say, and two that pass",
			report:     func(*odgv2.ResourceReport) {},
			wantPassed: 2,
		},
		{
			name: "the last scan of a scanner failed: the reason of its failed task",
			report: func(report *odgv2.ResourceReport) {
				report.Resource.LastScans[1] = scan("trivy", odgv2.ScanStatusFailed)
				report.Tasks = []odgv2.ReportTask{task(odgv2.TaskKindContent, "trivy", odgv2.TaskStateFailed, "trivy: the image has no layers")}
			},
			want:       []openreportsv1alpha1.ReportResult{failure("trivy", "scan:trivy", "trivy: the image has no layers", failedAt)},
			wantPassed: 1,
		},
		{
			name: "the last scan failed and is tried again: no reason is known",
			report: func(report *odgv2.ResourceReport) {
				report.Resource.LastScans[1] = scan("trivy", odgv2.ScanStatusFailed)
				report.Tasks = []odgv2.ReportTask{task(odgv2.TaskKindContent, "trivy", odgv2.TaskStatePending, "connection refused")}
			},
			want:       []openreportsv1alpha1.ReportResult{failure("trivy", "scan:trivy", "the last scan by trivy failed", failedAt)},
			wantPassed: 1,
		},
		{
			name: "a scanner that never scanned and whose task failed for good",
			report: func(report *odgv2.ResourceReport) {
				report.Tasks = []odgv2.ReportTask{task(odgv2.TaskKindContent, "clamav", odgv2.TaskStateFailed, "clamscan: out of memory")}
			},
			want:       []openreportsv1alpha1.ReportResult{failure("clamav", "scan:clamav", "clamscan: out of memory", retryAt)},
			wantPassed: 2,
		},
		{
			name: "the resource may not be read: one result of the service, whatever the tasks say",
			report: func(report *odgv2.ResourceReport) {
				report.Resource.LinkError = "the tenant may not read ghcr.io/acme"
				report.Resource.LastScans = []odgv2.ArtifactScanState{}
				report.Resource.Resource.Digest = ""
				report.Tasks = []odgv2.ReportTask{task(odgv2.TaskKindResolve, "", odgv2.TaskStateFailed, "not allowed")}
			},
			want: []openreportsv1alpha1.ReportResult{{
				Source: reportSource, Policy: policyScan, Category: categoryScan, Severity: severityHigh,
				Result: resultError, Scored: true, Timestamp: metav1.Timestamp{Seconds: day(1).Unix()},
				Description: "the tenant may not read ghcr.io/acme",
				Properties:  map[string]string{"id": "scan:", "tenant": testTenant},
			}},
		},
		{
			name: "the digest could not be found out",
			report: func(report *odgv2.ResourceReport) {
				report.Resource.LastScans = []odgv2.ArtifactScanState{}
				report.Tasks = []odgv2.ReportTask{task(odgv2.TaskKindResolve, "", odgv2.TaskStateFailed, "")}
			},
			want: []openreportsv1alpha1.ReportResult{failure(reportSource, "scan:", "the digest of the resource could not be found out", retryAt)},
		},
		{
			name: "what is queued, what was skipped and what is written back are no results",
			report: func(report *odgv2.ResourceReport) {
				report.Resource.LastScans = append(report.Resource.LastScans, scan("license", odgv2.ScanStatusSkipped))
				report.Tasks = []odgv2.ReportTask{
					task(odgv2.TaskKindMatch, "grype", odgv2.TaskStateRunning, ""),
					task(odgv2.TaskKindWriteback, "blackduck", odgv2.TaskStateFailed, "the source refused"),
				}
			},
			wantPassed: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			report := resourceReport(testTenant, 7, "image", "grype", "trivy")
			tc.report(&report)
			got := scanStateResults(&report)
			r.Equal(tc.want, got)
			r.Equal(tc.wantPassed, passed(&report, got))
		})
	}
}

func TestPassed(t *testing.T) {
	r := require.New(t)
	report := resourceReport(testTenant, 7, "image", "grype", "license", "trivy")
	open := findingResult(new(vulnerability(testTenant, 1, "HIGH", 4)))
	skipped := vulnerability(testTenant, 2, "HIGH", 4)
	skipped.Datasource = "grype"
	triaged(&skipped)

	r.Equal(3, passed(&report, nil))
	r.Equal(2, passed(&report, []openreportsv1alpha1.ReportResult{open}), "trivy has something open")
	r.Equal(2, passed(&report, []openreportsv1alpha1.ReportResult{open, findingResult(&skipped)}),
		"grype has nothing open: what it found was triaged away")
}

func TestReportFrame(t *testing.T) {
	policy := &v1alpha1.ScanPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "app-scan", UID: "0c7b3f8e-policy"},
		Spec:       v1alpha1.ScanPolicySpec{ComponentRef: &corev1.LocalObjectReference{Name: "app"}},
	}
	report := resourceReport(testTenant, 7, "image", "trivy")

	t.Run("names, labels, owner and scope", func(t *testing.T) {
		r := require.New(t)
		frame := reportFrame(policy, &report, testScope, 2, 137, 500)
		r.Equal(&openreportsv1alpha1.Report{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "team-a",
				Name:      "app-scan-7-2",
				Labels: map[string]string{
					"app.kubernetes.io/managed-by":              "ocm-k8s-toolkit",
					"reports.delivery.ocm.software/policy":      "app-scan",
					"reports.delivery.ocm.software/resource-id": "7",
					"reports.delivery.ocm.software/chunk":       "2",
				},
				Annotations: map[string]string{
					"reports.delivery.ocm.software/component":         componentName,
					"reports.delivery.ocm.software/component-version": "1.2.3",
					"reports.delivery.ocm.software/resource":          "image",
					"reports.delivery.ocm.software/resource-version":  "1.2.3",
					"reports.delivery.ocm.software/resource-type":     "ociImage",
					"reports.delivery.ocm.software/results":           "137",
					"reports.delivery.ocm.software/scope-uid":         string(testScope),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "delivery.ocm.software/v1alpha1", Kind: "ScanPolicy", Name: "app-scan", UID: "0c7b3f8e-policy",
					Controller: new(true), BlockOwnerDeletion: new(true),
				}},
			},
			Source: "odg",
			Scope: &corev1.ObjectReference{
				APIVersion: "delivery.ocm.software/v1alpha1", Kind: "Component", Namespace: "team-a", Name: "app", UID: testScope,
			},
			Configuration: &openreportsv1alpha1.ReportConfiguration{Limits: openreportsv1alpha1.Limits{MaxResults: 500}},
		}, frame)
	})

	t.Run("the scope of a resourceRef policy is the Resource", func(t *testing.T) {
		single := policy.DeepCopy()
		single.Spec.ComponentRef, single.Spec.ResourceRef = nil, &corev1.LocalObjectReference{Name: "image"}
		require.Equal(t,
			&corev1.ObjectReference{
				APIVersion: "delivery.ocm.software/v1alpha1", Kind: "Resource", Namespace: "team-a", Name: "image", UID: "0f6d-resource",
			},
			reportFrame(single, &report, "0f6d-resource", 0, 0, 500).Scope)
	})

	t.Run("a resource without versions has no annotation for them", func(t *testing.T) {
		bare := report
		bare.Resource.Resource.ComponentVersion, bare.Resource.Resource.Version = "", ""
		annotations := reportFrame(policy, &bare, testScope, 0, 0, 500).Annotations
		require.NotContains(t, annotations, annotationComponentVersion)
		require.NotContains(t, annotations, annotationResourceVersion)
	})

	t.Run("a scope that is not known by its UID names none", func(t *testing.T) {
		r := require.New(t)
		frame := reportFrame(policy, &report, "", 0, 0, 500)
		r.Empty(frame.Scope.UID)
		r.NotContains(frame.Annotations, annotationScope)
		r.NotEqual(frameDigest(frame), frameDigest(reportFrame(policy, &report, testScope, 0, 0, 500)),
			"the UID of the scope is part of what a report says")
	})
}

// Every result of a resource has an id of its own among all results of the cluster,
// which is made from where the result belongs and not from what it says.
func TestIdentify(t *testing.T) {
	r := require.New(t)
	policy := scanPolicyObject("team-a", "app")
	results := func(findings ...odgv2.Finding) []openreportsv1alpha1.ReportResult {
		out := make([]openreportsv1alpha1.ReportResult, 0, len(findings))
		for i := range findings {
			out = append(out, findingResult(&findings[i]))
		}
		return out
	}
	// Two scanners report one vulnerability in one package: everything Policy Reporter
	// would make an id from is the same.
	byTrivy, byGrype := vulnerability(testTenant, 1, "HIGH", 4), vulnerability(testTenant, 2, "HIGH", 4)
	byGrype.Datasource, byGrype.Data = "grype", byTrivy.Data
	first := results(byTrivy, byGrype)
	first = append(first, scanStateResults(new(func() odgv2.ResourceReport {
		report := resourceReport(testTenant, 7, "image", "trivy")
		report.Resource.LastScans[0].Status = odgv2.ScanStatusFailed
		return report
	}()))...)
	r.Len(first, 3)
	identify(policy, 7, first)
	ids := map[string]struct{}{}
	for i := range first {
		id := first[i].Properties[propertyResultID]
		r.Regexp(`^[0-9a-f]{32}$`, id)
		ids[id] = struct{}{}
	}
	r.Len(ids, 3, "every result has an id of its own, also one about a scan")
	r.Equal("resultID", propertyResultID, "the name Policy Reporter reads the id of a result from")

	// What a result says changes, its id does not.
	triaged(&byTrivy)
	byTrivy.Data = []byte(`{"package_name":"lib1","package_version":"1.0.0","cve":"CVE-2026-0001","summary":"said otherwise"}`)
	later := results(byTrivy)
	identify(policy, 7, later)
	r.NotEqual(first[0].Description, later[0].Description)
	r.Equal(first[0].Properties[propertyResultID], later[0].Properties[propertyResultID])

	// The same finding elsewhere is another result: in another resource of the policy
	// (the same artifact, used twice), in another ScanPolicy, in another namespace
	// (another tenant, whose reports have the same findings of a shared artifact).
	elsewhere := map[string]string{}
	for name, at := range map[string]struct {
		policy   *v1alpha1.ScanPolicy
		resource int64
	}{
		"another resource":   {policy, 8},
		"another ScanPolicy": {scanPolicyObject("team-a", "lib"), 7},
		"another namespace":  {scanPolicyObject("team-b", "app"), 7},
	} {
		same := results(vulnerability(testTenant, 1, "HIGH", 4))
		identify(at.policy, at.resource, same)
		id := same[0].Properties[propertyResultID]
		r.NotContains(ids, id, name)
		elsewhere[id] = name
	}
	r.Len(elsewhere, 3)
}

// TestReportName pins what the names of reports have to be: names an object may have,
// for the longest name a ScanPolicy may have and the largest id and chunk, and unique
// for every policy, resource and chunk of a namespace.
func TestReportName(t *testing.T) {
	r := require.New(t)
	longest := reportName(strings.Repeat("a", 63), 1<<63-1, 99999)
	r.Empty(validation.IsDNS1123Subdomain(longest), longest)
	r.Empty(validation.IsValidLabelValue(strings.Repeat("a", 63)), "the name of a ScanPolicy is a label value")

	seen := map[string]string{}
	for _, policy := range []string{"a", "a-1", "a-1-2", "a.b", "a-12", "a-1-23"} {
		for _, resourceID := range []int64{1, 2, 12, 23, 123} {
			for _, chunk := range []int{0, 1, 2, 3, 12, 23} {
				name := reportName(policy, resourceID, chunk)
				r.Empty(validation.IsDNS1123Subdomain(name), name)
				key := strings.Join([]string{policy, strconv.FormatInt(resourceID, 10), strconv.Itoa(chunk)}, "/")
				// A resource id and a chunk are numbers and the last two parts of a
				// name: no two policies, resources or chunks share one.
				if other, ok := seen[name]; ok {
					r.Failf("name used twice", "%s is the name of %s and of %s", name, other, key)
				}
				seen[name] = key
			}
		}
	}
}

func TestScannerResults(t *testing.T) {
	now := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	refreshed := time.Date(2026, time.December, 3, 6, 0, 0, 0, time.UTC)
	scanners := []odgv2.Scanner{
		{Name: "trivy", Healthy: true, Version: "0.76.2", DBUpdatedAt: &refreshed, FindingTypes: []string{"finding/vulnerability"}, Pending: 3, CheckedAt: &now},
		{Name: "grype", Healthy: false, LastError: "Get \"http://grype:8080/v1/capabilities\": connection refused", FindingTypes: []string{}},
		{Name: "license", Healthy: false, FindingTypes: []string{}},
		// What the service says of a scanner that only pushes: healthy, and never asked.
		{Name: "sast", Healthy: true, PushOnly: true, FindingTypes: []string{}},
	}

	r := require.New(t)
	first := scannerResults(scanners, nil, now)
	r.Equal([]openreportsv1alpha1.ReportResult{
		{
			Source: "odg", Policy: "scanner", Rule: "grype", Category: "scanner", Severity: severityHigh, Result: resultFail, Scored: true,
			Timestamp:   metav1.Timestamp{Seconds: now.Unix()},
			Description: "Get \"http://grype:8080/v1/capabilities\": connection refused",
			Properties:  map[string]string{},
		},
		{
			Source: "odg", Policy: "scanner", Rule: "license", Category: "scanner", Severity: severityHigh, Result: resultFail, Scored: true,
			Timestamp:   metav1.Timestamp{Seconds: now.Unix()},
			Description: "the scanner has not answered the service",
			Properties:  map[string]string{},
		},
		{
			Source: "odg", Policy: "scanner", Rule: "sast", Category: "scanner", Result: resultSkip,
			Timestamp:   metav1.Timestamp{Seconds: now.Unix()},
			Description: "the scanner pushes its reports: the service never asks it, and tells nothing about its health",
			Properties:  map[string]string{"push_only": "true"},
		},
		{
			Source: "odg", Policy: "scanner", Rule: "trivy", Category: "scanner", Result: resultPass, Scored: true,
			Timestamp:   metav1.Timestamp{Seconds: now.Unix()},
			Description: "the scanner answers the service",
			Properties:  map[string]string{"version": "0.76.2", "db_updated_at": "2026-12-03T06:00:00Z", "finding_types": "finding/vulnerability"},
		},
	}, first)
	r.Equal(openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 2, Skip: 1}, summarise(first, 0),
		"a scanner that is never asked neither passes nor fails")

	// What changes all the time (when the scanner was asked, what is queued) is no part
	// of a result: asked again later, the results are the ones from before.
	scanners[0].Pending, scanners[0].CheckedAt = 0, &later
	r.Equal(first, scannerResults(scanners, first, later))

	// A scanner that changed says since when; the others keep their time.
	scanners[1].Healthy, scanners[1].LastError, scanners[1].Version = true, "", "0.122.1"
	second := scannerResults(scanners, first, later)
	r.Equal(resultPass, second[0].Result)
	r.Equal(later.Unix(), second[0].Timestamp.Seconds)
	r.Equal(first[1:], second[1:])

	// A scanner that only pushes is skipped whatever the service says of its health.
	scanners[3].Healthy, scanners[3].LastError = false, "never asked"
	r.Equal(second, scannerResults(scanners, second, later))
}
