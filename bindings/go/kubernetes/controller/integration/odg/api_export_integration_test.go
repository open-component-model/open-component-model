package odg_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// apiVerdict is what a finding is said to be in the terms the formats share: the VEX
// status and the justification.
type apiVerdict struct {
	status        vex.Status
	justification triage.Justification
}

// verdicts returns what the API says about the findings of a policy, by the id of the
// vulnerability: the expectation every exported document is held to. A finding a
// rescoring decides is not affected when its effective value is 0 and affected
// otherwise; one nothing decides is under investigation.
func (e *apiEnv) verdicts(policyID string) map[string]apiVerdict {
	e.t.Helper()
	result := map[string]apiVerdict{}
	for _, finding := range e.query(e.admin, odgv2.QueryFindingsRequest{PolicyID: policyID}) {
		var data struct {
			CVE string `json:"cve"`
		}
		require.NoError(e.t, json.Unmarshal(finding.Data, &data))
		verdict := apiVerdict{status: vex.StatusUnderInvestigation}
		switch {
		case finding.RescoringID != nil && finding.EffectiveSeverityValue == 0:
			verdict = apiVerdict{status: vex.StatusNotAffected, justification: triage.Justification(finding.Justification)}
		case finding.RescoringID != nil:
			verdict.status = vex.StatusAffected
		}
		result[data.CVE] = verdict
	}
	return result
}

// export asks for an export as the named principal.
func (e *apiEnv) export(principal, policyID, query string) apiAnswer {
	e.t.Helper()
	return e.do(principal, http.MethodGet, "/api/v2/scan-policies/"+policyID+"/export?"+query, "")
}

// exported is export for a document the service must answer.
func (e *apiEnv) exported(policyID, query, mediaType string) []byte {
	e.t.Helper()
	answer := e.export("", policyID, query)
	require.Equal(e.t, http.StatusOK, answer.Status, "%s", answer.Body)
	require.Equal(e.t, mediaType, answer.Header.Get("Content-Type"))
	require.Equal(e.t, "0", answer.Header.Get("Odg-Omitted-Findings"))
	require.Contains(e.t, answer.Header.Get("Content-Disposition"), `attachment; filename="`+policyID)
	return answer.Body
}

// Test_Integration_Export pins the export of a scan policy in the three formats: each
// document reads back, with the readers of the libraries, as the findings and the
// assessments the API answers for that policy; two policies of two tenants that select
// the same artifact and assessed its findings differently export it differently, each
// in agreement with itself; a resource that was not scanned is in the document as its
// format has it; and nobody exports what they may not read.
func Test_Integration_Export(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	img := apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 1)
	late := apiResource(apiSharedComponent, "1.0.0", "late", "1.0.0", 0)
	broken := apiResource(apiSharedComponent, "1.0.0", "broken", "1.0.0", 3)
	usagesA := s.expand(apiPolicyA, "", img, late, broken)
	s.commit("trivy", 1, store.ScanKindMatch, s.twoCritical("a vulnerability of the tests"))
	failed, err := s.store.GetArtifact(ctx, apiDigest(3))
	require.NoError(t, err)
	_, err = s.store.RecordScan(ctx, store.ScanRecord{
		ArtifactID: failed.ID, Scanner: "trivy", Kind: store.ScanKindContent, Status: store.ScanFailed, Error: "the layers cannot be read",
	})
	require.NoError(t, err)

	// The tenants decide differently about the two findings of the artifact they share.
	usage := odgv2.RescoringResource{ComponentName: apiSharedComponent, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}
	notAffected := s.decided(usage, apiOtherCVE, "NONE", func(r *odgv2.NewRescoring) {
		r.Tenant, r.Justification, r.Comment = apiTenantA, odgv2.JustificationVulnerableCodeNotPresent, "the module is not built in"
	})
	s.decided(usage, apiCVE, "MEDIUM", func(r *odgv2.NewRescoring) { r.Tenant = apiTenantB })

	wantA, wantB := s.verdicts(apiPolicyA), s.verdicts(apiPolicyB)
	require.Equal(t, map[string]apiVerdict{
		apiCVE:      {status: vex.StatusUnderInvestigation},
		apiOtherCVE: {status: vex.StatusNotAffected, justification: triage.JustificationVulnerableCodeNotPresent},
	}, wantA)
	require.Equal(t, map[string]apiVerdict{
		apiCVE:      {status: vex.StatusAffected},
		apiOtherCVE: {status: vex.StatusUnderInvestigation},
	}, wantB)
	product := vex.ProductID(img)

	t.Run("CycloneDX", func(t *testing.T) {
		for policyID, want := range map[string]map[string]apiVerdict{apiPolicyA: wantA, apiPolicyB: wantB} {
			body := s.exported(policyID, "format=cyclonedx", "application/vnd.cyclonedx+json")
			findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(body))
			require.NoError(t, err, policyID)
			assert.Zero(t, skipped)
			got := map[string]apiVerdict{}
			for _, finding := range findings {
				assert.Equal(t, "openssl", finding.PackageName)
				assert.Equal(t, "1.1.1", finding.PackageVersion)
				require.NotNil(t, finding.Within, "a finding is of a package in a resource")
				assert.Equal(t, product, finding.Within.PURL)
				require.NotNil(t, finding.Analysis)
				status, justification, ok := vex.FromCycloneDXAnalysis(finding.Analysis.State, finding.Analysis.Justification)
				require.True(t, ok, finding.Analysis.State)
				got[finding.CVE] = apiVerdict{status: status, justification: justification}
			}
			assert.Equal(t, want, got, policyID)
		}
	})

	t.Run("CycloneDX names what was not scanned", func(t *testing.T) {
		var document struct {
			Metadata struct {
				Component struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"component"`
			} `json:"metadata"`
			Components []struct {
				Name       string `json:"name"`
				Properties []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"properties"`
			} `json:"components"`
		}
		require.NoError(t, json.Unmarshal(s.exported(apiPolicyA, "format=cyclonedx", "application/vnd.cyclonedx+json"), &document))
		assert.Equal(t, apiSharedComponent, document.Metadata.Component.Name)
		assert.Equal(t, "1.0.0", document.Metadata.Component.Version)
		states := map[string][2]string{}
		for _, component := range document.Components {
			var state [2]string
			for _, property := range component.Properties {
				switch property.Name {
				case exchange.PropertyScanStatus:
					state[0] = property.Value
				case exchange.PropertyScanReason:
					state[1] = property.Value
				}
			}
			states[component.Name] = state
		}
		assert.Equal(t, map[string][2]string{
			"img":    {exchange.StatusSucceeded, ""},
			"late":   {exchange.StatusSkipped, "the resource is not scanned yet"},
			"broken": {exchange.StatusFailed, "the last scan of trivy failed"},
		}, states)
	})

	t.Run("OpenVEX", func(t *testing.T) {
		policy, err := s.store.ActiveTriagePolicy(ctx)
		require.NoError(t, err)
		for policyID, want := range map[string]map[string]apiVerdict{apiPolicyA: wantA, apiPolicyB: wantB} {
			document, err := vex.Read(bytes.NewReader(s.exported(policyID, "format=openvex", "application/vex+json")))
			require.NoError(t, err, policyID)
			got := map[string]apiVerdict{}
			for _, statement := range document.Statements {
				require.Len(t, statement.Products, 1)
				assert.Equal(t, product, statement.Products[0].ID, "the product is the artifact")
				got[statement.Vulnerability.Name] = apiVerdict{status: statement.Status, justification: statement.Justification}
			}
			assert.Equal(t, want, got, policyID)

			// Read as decisions again, the document says what the tenant decided: the
			// rescoring to nothing with its justification, and nothing else.
			data := func(cve string) triage.Finding {
				return triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
					"package_name": "openssl", "package_version": "1.1.1", "purl": "pkg:apk/alpine/openssl@1.1.1", "cve": cve,
				}}
			}
			rescorings, skipped, err := document.RescoringsFor([]triage.Finding{data(apiCVE), data(apiOtherCVE)}, vex.Conversion{
				Policy: policy, Scope: triage.ScopeFor(img, triage.ScopeSingle), Resource: &img,
			})
			require.NoError(t, err)
			assert.Empty(t, skipped)
			if policyID == apiPolicyB {
				assert.Empty(t, rescorings, "tenant b decided nothing that says not affected")
				continue
			}
			require.Len(t, rescorings, 1)
			assert.Equal(t, "NONE", rescorings[0].Severity)
			assert.Equal(t, triage.JustificationVulnerableCodeNotPresent, rescorings[0].Justification)
			assert.Contains(t, rescorings[0].Subject.IDs, apiOtherCVE)
			assert.Contains(t, rescorings[0].Comment, "the module is not built in")
		}
	})

	t.Run("SARIF", func(t *testing.T) {
		for policyID, want := range map[string]map[string]apiVerdict{apiPolicyA: wantA, apiPolicyB: wantB} {
			log, err := sarif.Read(bytes.NewReader(s.exported(policyID, "format=sarif", "application/sarif+json")))
			require.NoError(t, err, policyID)
			// One run for the scanner, with what it scanned and what it failed on, and one
			// for the resource nobody has scanned yet, whose scanner is not known.
			require.Len(t, log.Runs, 2)
			run := log.Runs[0]
			assert.Equal(t, "trivy", run.Tool.Driver.Name)
			assert.Equal(t, "1.0.0", run.Tool.Driver.Version)
			assert.Empty(t, log.Runs[1].Results)
			suppressed := map[string]bool{}
			for _, result := range run.Results {
				suppressed[result.RuleID] = len(result.Suppressions) > 0
				assert.Equal(t, policyID == apiPolicyA && result.RuleID == apiOtherCVE,
					result.Properties[exchange.PropertyRescoringID] == notAffected.ID, "the rescoring of tenant a is named in its document only")
			}
			wanted := map[string]bool{}
			for cve, verdict := range want {
				wanted[cve] = verdict.status == vex.StatusNotAffected
			}
			assert.Equal(t, wanted, suppressed, policyID)

			// Read as the report of an external tool, the log holds the same findings.
			report, err := sarif.Report(log, sarif.ReportOptions{})
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			assert.Len(t, report.Results[0].Other, len(want))

			notes := map[string][]string{}
			for _, run := range log.Runs {
				for _, invocation := range run.Invocations {
					for _, notification := range invocation.ToolExecutionNotifications {
						notes[run.Tool.Driver.Name] = append(notes[run.Tool.Driver.Name], notification.Level+": "+notification.Message.Text)
					}
				}
			}
			require.Len(t, notes[log.Runs[1].Tool.Driver.Name], 1)
			assert.Contains(t, notes[log.Runs[1].Tool.Driver.Name][0], "the resource is not scanned yet")
			if policyID == apiPolicyB {
				// The policy of b selects img and late.
				assert.Empty(t, notes["trivy"])
				continue
			}
			require.Len(t, notes["trivy"], 1)
			assert.True(t, strings.HasPrefix(notes["trivy"][0], "error: "), "the failed resource is an error of the run: %v", notes)
			assert.Contains(t, notes["trivy"][0], "the last scan of trivy failed")
		}
	})

	t.Run("one resource of the policy", func(t *testing.T) {
		query := fmt.Sprintf("format=openvex&resource_id=%d", usagesA[2])
		document, err := vex.Read(bytes.NewReader(s.exported(apiPolicyA, query, "application/vex+json")))
		require.NoError(t, err)
		assert.Empty(t, document.Statements, "the resource whose scan failed has no findings")

		query = fmt.Sprintf("format=openvex&resource_id=%d", s.usageA)
		answer := s.export("", apiPolicyA, query)
		require.Equal(t, http.StatusOK, answer.Status)
		assert.Contains(t, answer.Header.Get("Content-Disposition"), fmt.Sprintf(`filename="%s.%d.openvex.json"`, apiPolicyA, s.usageA))
		document, err = vex.Read(bytes.NewReader(answer.Body))
		require.NoError(t, err)
		assert.Len(t, document.Statements, 2)

		other := s.export("", apiPolicyA, fmt.Sprintf("format=openvex&resource_id=%d", s.usageB))
		require.Equal(t, http.StatusNotFound, other.Status, "the usage of another policy: %s", other.Body)
		assert.Equal(t, odgv2.ErrorCodeNotFound, other.code(t))
	})

	t.Run("who may export what", func(t *testing.T) {
		own := s.export("reader-a", apiPolicyA, "format=sarif")
		assert.Equal(t, http.StatusOK, own.Status)
		foreign := s.export("reader-a", apiPolicyB, "format=sarif")
		require.Equal(t, http.StatusNotFound, foreign.Status, "%s", foreign.Body)
		assert.Equal(t, odgv2.ErrorCodeNotFound, foreign.code(t))
		pusher := s.export("scanner", apiPolicyA, "format=sarif")
		assert.Equal(t, http.StatusForbidden, pusher.Status, "a role that only pushes reads no findings: %s", pusher.Body)
	})

	t.Run("what is refused", func(t *testing.T) {
		for query, status := range map[string]int{
			"format=pdf":                         http.StatusBadRequest,
			"":                                   http.StatusBadRequest,
			"format=sarif&resource_id=first":     http.StatusBadRequest,
			"format=sarif&resource_id=987654321": http.StatusNotFound,
		} {
			answer := s.export("", apiPolicyA, query)
			assert.Equal(t, status, answer.Status, "%q: %s", query, answer.Body)
			answer.code(t)
		}
		unknown := s.export("", "a.x.nothing", "format=sarif")
		assert.Equal(t, http.StatusNotFound, unknown.Status)

		deleted, err := s.admin.DeleteScanPolicyWithResponse(ctx, apiPolicyB)
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, deleted.StatusCode())
		gone := s.export("", apiPolicyB, "format=sarif")
		assert.Equal(t, http.StatusNotFound, gone.Status, "a deleted policy selects nothing: %s", gone.Body)
	})
}
