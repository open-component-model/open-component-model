package odg_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// apiOpenVEX writes an OpenVEX document with the given statements.
func apiOpenVEX(t *testing.T, statements ...vex.Statement) string {
	t.Helper()
	document := vex.Document{
		Context: vex.Context, ID: "https://example.org/vex/2026-0001", Author: "Example Product Security",
		Timestamp: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), Version: 1, Statements: statements,
	}
	var out bytes.Buffer
	require.NoError(t, document.Write(&out))
	return out.String()
}

// importVEX imports a document for a policy as the named principal.
func (e *apiEnv) importVEX(principal, policyID, query, document string) apiAnswer {
	e.t.Helper()
	path := "/api/v2/scan-policies/" + policyID + "/vex"
	if query != "" {
		path += "?" + query
	}
	return e.do(principal, http.MethodPost, path, document)
}

// imported is importVEX for a document the service must take.
func (e *apiEnv) imported(principal, policyID, query, document string) odgv2.VEXImportResult {
	e.t.Helper()
	answer := e.importVEX(principal, policyID, query, document)
	require.Equal(e.t, http.StatusOK, answer.Status, "%s", answer.Body)
	return apiDecoded[odgv2.VEXImportResult](e.t, answer.Body)
}

// Test_Integration_ImportVEX pins the import of VEX documents as rescorings: which
// statements become rescorings of which findings, that tenant and scope are the
// caller's, what the answer says about every statement, that a document imported twice
// creates nothing new, that the CycloneDX the service exports reads back as the
// decisions it was written from, and what is refused.
func Test_Integration_ImportVEX(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	img := apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 1)
	s.commit("trivy", 1, store.ScanKindMatch, s.twoCritical("a vulnerability of the tests"))

	openssl := vex.PackageComponent("openssl", "1.1.1", "pkg:apk/alpine/openssl@1.1.1")
	product := vex.ProductFor(img)
	product.Subcomponents = []vex.Component{openssl}
	elsewhere := vex.ProductFor(apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 99))
	elsewhere.Subcomponents = []vex.Component{openssl}
	about := func(cve string, status vex.Status, of vex.Product, change func(*vex.Statement)) vex.Statement {
		statement := vex.Statement{Vulnerability: vex.Vulnerability{Name: cve}, Products: []vex.Product{of}, Status: status}
		switch status {
		case vex.StatusNotAffected:
			statement.Justification = triage.JustificationVulnerableCodeNotInExecutePath
			statement.ImpactStatement = "the handshake code is never called"
		case vex.StatusAffected:
			statement.ActionStatement = "upgrade to 1.1.2"
		}
		if change != nil {
			change(&statement)
		}
		return statement
	}
	document := apiOpenVEX(t,
		about(apiCVE, vex.StatusNotAffected, product, nil),
		about(apiOtherCVE, vex.StatusAffected, product, nil),
		about("CVE-2024-9999", vex.StatusNotAffected, product, nil),
		about(apiOtherCVE, vex.StatusFixed, elsewhere, nil),
		about(apiOtherCVE, vex.StatusUnderInvestigation, product, nil),
	)
	effective := func(policyID string) map[string]string {
		result := map[string]string{}
		for _, finding := range s.query(s.admin, odgv2.QueryFindingsRequest{PolicyID: policyID}) {
			result[finding.Key] = finding.EffectiveSeverity + "/" + string(finding.Justification)
		}
		return result
	}
	first, second := "openssl|1.1.1|"+apiCVE, "openssl|1.1.1|"+apiOtherCVE

	var created odgv2.VEXRescoring
	t.Run("statements become rescorings of the findings they are about", func(t *testing.T) {
		result := s.imported("writer-a", apiPolicyA, "", document)
		assert.Equal(t, apiPolicyA, result.PolicyID)
		assert.Equal(t, apiTenantA, result.Tenant)
		assert.Equal(t, odgv2.RescoringScopeSingle, result.Scope, "the default")
		assert.Equal(t, "https://example.org/vex/2026-0001", result.DocumentID)
		assert.Equal(t, 1, result.Created)
		assert.Zero(t, result.Existing)
		require.Len(t, result.Statements, 5)
		outcomes := make([]odgv2.VEXOutcome, len(result.Statements))
		for i, statement := range result.Statements {
			assert.Equal(t, i, statement.Index)
			outcomes[i] = statement.Outcome
			if statement.Outcome != odgv2.VEXOutcomeApplied {
				assert.Empty(t, statement.Rescorings)
				assert.NotEmpty(t, statement.Reason, "statement %d says why", i)
			}
		}
		assert.Equal(t, []odgv2.VEXOutcome{
			odgv2.VEXOutcomeApplied, odgv2.VEXOutcomeSkipped, odgv2.VEXOutcomeUnmatched, odgv2.VEXOutcomeUnmatched, odgv2.VEXOutcomeSkipped,
		}, outcomes)
		assert.Contains(t, result.Statements[1].Reason, "affected")
		assert.Equal(t, "not_affected", result.Statements[0].Status)
		assert.Equal(t, apiCVE, result.Statements[0].Vulnerability)
		require.Len(t, result.Statements[0].Rescorings, 1)
		created = result.Statements[0].Rescorings[0]
		assert.True(t, created.Created)
		assert.Equal(t, []int64{s.usageA}, created.ResourceIds)

		assert.Equal(t, map[string]string{first: "NONE/vulnerable_code_not_in_execute_path", second: "CRITICAL/"}, effective(apiPolicyA))
		assert.Equal(t, map[string]string{first: "CRITICAL/", second: "CRITICAL/"}, effective(apiPolicyB),
			"the other tenant has the same artifact and its own assessment")
	})

	t.Run("an imported rescoring is a rescoring, and says where it comes from", func(t *testing.T) {
		listed, err := s.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Rescorings, 1)
		rescoring := listed.JSON200.Rescorings[0]
		assert.Equal(t, created.ID, rescoring.ID)
		assert.Equal(t, odgv2.RescoringOriginVex, rescoring.Origin)
		assert.Equal(t, apiTenantA, rescoring.Tenant)
		assert.Equal(t, odgv2.RescoringScopeSingle, rescoring.Scope)
		assert.Equal(t, "1.0.0", rescoring.Resource.Version)
		assert.Equal(t, "NONE", rescoring.Severity)
		assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, rescoring.Justification)
		assert.Equal(t, []string{vex.MatchingRule}, rescoring.MatchingRules)
		assert.Equal(t, "VEX not_affected: the handshake code is never called (Example Product Security)", rescoring.Comment)
		assert.JSONEq(t, `{"id":"writer-a","subject":"writer-a","display_name":"writer-a"}`, string(rescoring.Author), "the author is who imported")
		assert.Equal(t, time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), rescoring.CreatedAt.UTC(), "the decision is as old as its statement")

		// It is revoked like any other, and the finding is what it was.
		revoked := s.revoke(created.ID)
		require.NotNil(t, revoked.RevokedAt)
		assert.Equal(t, "CRITICAL/", effective(apiPolicyA)[first])
		// What is revoked is no longer in force: the document applies again.
		again := s.imported("writer-a", apiPolicyA, "", document)
		assert.Equal(t, 1, again.Created)
		created = again.Statements[0].Rescorings[0]
	})

	t.Run("the same document twice creates nothing new", func(t *testing.T) {
		before := s.count("rescorings")
		result := s.imported("writer-a", apiPolicyA, "", document)
		assert.Zero(t, result.Created)
		assert.Equal(t, 1, result.Existing)
		require.Len(t, result.Statements[0].Rescorings, 1)
		assert.Equal(t, odgv2.VEXRescoring{ID: created.ID, Created: false, ResourceIds: []int64{s.usageA}}, result.Statements[0].Rescorings[0])
		assert.Equal(t, before, s.count("rescorings"))
	})

	t.Run("the scope is the caller's", func(t *testing.T) {
		result := s.imported("writer-a", apiPolicyA, "scope=artefact", document)
		assert.Equal(t, odgv2.RescoringScopeArtefact, result.Scope)
		assert.Equal(t, 1, result.Created, "the same decision with another reach is another rescoring")
		listed, err := s.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		scopes := map[odgv2.RescoringScope]int{}
		for _, rescoring := range listed.JSON200.Rescorings {
			scopes[rescoring.Scope]++
			assert.Equal(t, apiTenantA, rescoring.Tenant, "whatever the scope, the tenant is the one of the policy")
		}
		assert.Equal(t, map[odgv2.RescoringScope]int{odgv2.RescoringScopeSingle: 1, odgv2.RescoringScopeArtefact: 1}, scopes)
	})

	t.Run("a statement about the product as a whole is about its findings", func(t *testing.T) {
		whole := apiOpenVEX(t, about(apiOtherCVE, vex.StatusFixed, vex.ProductFor(img), nil))
		result := s.imported("writer-b", apiPolicyB, fmt.Sprintf("resource_id=%d", s.usageB), whole)
		assert.Equal(t, 1, result.Created)
		require.Len(t, result.Statements, 1)
		assert.Equal(t, odgv2.VEXOutcomeApplied, result.Statements[0].Outcome)
		assert.Equal(t, map[string]string{first: "CRITICAL/", second: "NONE/"}, effective(apiPolicyB), "fixed keeps no justification")
	})

	t.Run("the CycloneDX the service exports reads back as its decisions", func(t *testing.T) {
		exported := s.exported(apiPolicyA, "format=cyclonedx", "application/vnd.cyclonedx+json")
		result := s.imported("writer-b", apiPolicyB, "", string(exported))
		assert.Equal(t, 1, result.Created, "tenant a decided one finding, and tenant b takes that decision over")
		assert.Equal(t, map[string]string{first: "NONE/vulnerable_code_not_in_execute_path", second: "NONE/"}, effective(apiPolicyB))
	})

	t.Run("who may import", func(t *testing.T) {
		reader := s.importVEX("reader-a", apiPolicyA, "", document)
		require.Equal(t, http.StatusForbidden, reader.Status, "%s", reader.Body)
		foreign := s.importVEX("writer-b", apiPolicyA, "", document)
		require.Equal(t, http.StatusNotFound, foreign.Status, "%s", foreign.Body)
		other := s.importVEX("writer-a", apiPolicyA, fmt.Sprintf("resource_id=%d", s.usageB), document)
		require.Equal(t, http.StatusNotFound, other.Status, "the usage of another policy: %s", other.Body)
	})

	t.Run("what is refused", func(t *testing.T) {
		before := s.count("rescorings")
		broken := strings.Replace(document, `"status": "affected"`, `"status": "maybe"`, 1)
		require.NotEqual(t, document, broken)
		many := make([]vex.Statement, 10001)
		for i := range many {
			many[i] = about(fmt.Sprintf("CVE-2020-%05d", i), vex.StatusFixed, product, nil)
		}
		for name, tt := range map[string]struct {
			query, body, says string
		}{
			"no document":             {body: `{}`, says: "neither an OpenVEX nor a CycloneDX document"},
			"no JSON":                 {body: `VEX`, says: "not a JSON object"},
			"another format":          {body: `{"version":"2.1.0","runs":[]}`, says: "neither an OpenVEX nor a CycloneDX document"},
			"a statement that breaks": {body: broken, says: "statements[1]"},
			"an unknown scope":        {query: "scope=everywhere", body: document, says: "scope"},
			"too many statements":     {body: apiOpenVEX(t, many...), says: "at most 10000"},
			"too large a body":        {body: `{"@context":"` + strings.Repeat("x", 16<<20) + `"}`, says: "larger than"},
		} {
			answer := s.importVEX("writer-a", apiPolicyA, tt.query, tt.body)
			require.Equal(t, http.StatusBadRequest, answer.Status, "%s: %s", name, answer.Body)
			assert.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.code(t), name)
			assert.Contains(t, string(answer.Body), tt.says, name)
		}
		assert.Equal(t, before, s.count("rescorings"))
	})
}

// Test_Integration_VEXRoundTrip pins that importing a VEX document creates nothing for
// findings that are decided that way already, whoever decided them: the documents the
// service exports for a policy, in both VEX formats, are imported for that policy and
// create nothing, although the rescoring in force was made by hand, with other words and
// by the name of the package. A statement that says something else than the rescoring
// in force still becomes a rescoring. And what the answer says about every statement
// adds up to what it counts.
func Test_Integration_VEXRoundTrip(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	img := apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 1)
	s.commit("trivy", 1, store.ScanKindMatch, s.twoCritical("a vulnerability of the tests"))
	usage := odgv2.RescoringResource{ComponentName: apiSharedComponent, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}
	byHand := s.decided(usage, apiCVE, "NONE", func(r *odgv2.NewRescoring) {
		r.Tenant, r.Comment = apiTenantA, "the handshake code is never called"
		r.Justification = odgv2.JustificationVulnerableCodeNotInExecutePath
	})
	require.Equal(t, odgv2.RescoringOriginManual, byHand.Origin)
	require.JSONEq(t, `{"package_name":"openssl","cve":"`+apiCVE+`"}`, string(byHand.Subject), "as the dashboard names what it rescores")

	openssl := vex.PackageComponent("openssl", "1.1.1", "pkg:apk/alpine/openssl@1.1.1")
	product := vex.ProductFor(img)
	product.Subcomponents = []vex.Component{openssl}
	notAffected := func(cve string, justification triage.Justification, of vex.Product, impact string) vex.Statement {
		return vex.Statement{
			Vulnerability: vex.Vulnerability{Name: cve}, Products: []vex.Product{of}, Status: vex.StatusNotAffected,
			Justification: justification, ImpactStatement: impact,
		}
	}
	// inForce lists the rescorings in force of tenant a, by id.
	inForce := func() map[string]odgv2.Rescoring {
		t.Helper()
		listed, err := s.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
		out := map[string]odgv2.Rescoring{}
		for _, rescoring := range listed.JSON200.Rescorings {
			if rescoring.Tenant == apiTenantA {
				out[rescoring.ID] = rescoring
			}
		}
		return out
	}
	// adds checks that the rows of an answer add up to what it counts: every rescoring
	// the request created is said to be created by exactly one statement, and the
	// rescorings that are named and were not created are as many as were in force.
	adds := func(t *testing.T, result odgv2.VEXImportResult) {
		t.Helper()
		created, named := map[string]int{}, map[string]struct{}{}
		for _, statement := range result.Statements {
			for _, rescoring := range statement.Rescorings {
				named[rescoring.ID] = struct{}{}
				if rescoring.Created {
					created[rescoring.ID]++
				}
			}
		}
		assert.Len(t, created, result.Created, "one statement says of every rescoring the request created that it did")
		for id, times := range created {
			assert.Equal(t, 1, times, "rescoring %s is said to be created by %d statements", id, times)
		}
		assert.Len(t, named, result.Created+result.Existing)
	}

	for format, mediaType := range map[string]string{"openvex": "application/vex+json", "cyclonedx": "application/vnd.cyclonedx+json"} {
		t.Run("what the service exports as "+format+" creates nothing when it is imported", func(t *testing.T) {
			exported := s.exported(apiPolicyA, "format="+format, mediaType)
			before, events := s.count("rescorings"), s.count("events")
			result := s.imported("writer-a", apiPolicyA, "", string(exported))
			assert.Zero(t, result.Created)
			assert.Equal(t, 1, result.Existing)
			applied := 0
			for _, statement := range result.Statements {
				if statement.Outcome != odgv2.VEXOutcomeApplied {
					assert.Empty(t, statement.Rescorings)
					continue
				}
				applied++
				assert.Equal(t, apiCVE, statement.Vulnerability)
				assert.Equal(t, []odgv2.VEXRescoring{{ID: byHand.ID, Created: false, ResourceIds: []int64{s.usageA}}}, statement.Rescorings,
					"the statement is in force already, by the rescoring that was made by hand")
			}
			assert.Equal(t, 1, applied, "one statement decides something: the other finding is not decided")
			adds(t, result)
			assert.Equal(t, before, s.count("rescorings"))
			assert.Equal(t, events, s.count("events"), "nothing happened")
			still := inForce()
			assert.Len(t, still, 1)
			assert.Contains(t, still, byHand.ID)
		})
	}

	t.Run("a statement that says something else than the rescoring in force becomes a rescoring", func(t *testing.T) {
		low := s.decided(usage, apiOtherCVE, "LOW", func(r *odgv2.NewRescoring) { r.Tenant, r.Comment = apiTenantA, "only reachable from the inside" })
		fixed := vex.Statement{Vulnerability: vex.Vulnerability{Name: apiCVE}, Products: []vex.Product{product}, Status: vex.StatusFixed}
		for name, tt := range map[string]struct {
			statement     vex.Statement
			justification odgv2.Justification
		}{
			"another justification": {
				notAffected(apiCVE, triage.JustificationComponentNotPresent, product, "the library is not in the image"),
				odgv2.JustificationComponentNotPresent,
			},
			"no justification": {fixed, ""},
			"another severity": {
				notAffected(apiOtherCVE, triage.JustificationVulnerableCodeNotInExecutePath, product, "never called"),
				odgv2.JustificationVulnerableCodeNotInExecutePath,
			},
		} {
			before := s.count("rescorings")
			result := s.imported("writer-a", apiPolicyA, "", apiOpenVEX(t, tt.statement))
			require.Equal(t, 1, result.Created, name)
			assert.Zero(t, result.Existing, name)
			require.Len(t, result.Statements[0].Rescorings, 1, name)
			made := result.Statements[0].Rescorings[0]
			assert.True(t, made.Created, name)
			adds(t, result)
			assert.Equal(t, before+1, s.count("rescorings"), name)
			stored, ok := inForce()[made.ID]
			require.True(t, ok, name)
			assert.Equal(t, odgv2.RescoringOriginVex, stored.Origin, name)
			assert.Equal(t, "NONE", stored.Severity, name)
			assert.Equal(t, tt.justification, stored.Justification, name)
			// The same statement again is in force by the rescoring it led to.
			again := s.imported("writer-a", apiPolicyA, "", apiOpenVEX(t, tt.statement))
			assert.Zero(t, again.Created, name)
			assert.Equal(t, []odgv2.VEXRescoring{{ID: made.ID, Created: false, ResourceIds: []int64{s.usageA}}}, again.Statements[0].Rescorings, name)
			s.revoke(made.ID)
		}
		assert.Contains(t, inForce(), low.ID, "the rescoring made by hand stays as it is")
		s.revoke(low.ID)
	})

	t.Run("of the statements that lead to one rescoring, the first says that it was created", func(t *testing.T) {
		// Two statements about the same vulnerability in the same package, in other
		// words and with another reach of the product; a third one decides the other
		// finding. With the scope artefact nothing is in force for any of them.
		whole := vex.ProductFor(img)
		document := apiOpenVEX(t,
			notAffected(apiCVE, triage.JustificationVulnerableCodeNotInExecutePath, product, "the handshake code is never called"),
			notAffected(apiCVE, triage.JustificationVulnerableCodeNotInExecutePath, whole, "nothing in the image calls it"),
			notAffected(apiOtherCVE, triage.JustificationVulnerableCodeNotInExecutePath, product, "never called either"),
		)
		before := s.count("rescorings")
		result := s.imported("writer-a", apiPolicyA, "scope=artefact", document)
		assert.Equal(t, 2, result.Created, "two findings are decided, by two rescorings")
		assert.Zero(t, result.Existing)
		require.Len(t, result.Statements, 3)
		for i, statement := range result.Statements {
			assert.Equal(t, odgv2.VEXOutcomeApplied, statement.Outcome, "statement %d", i)
			require.Len(t, statement.Rescorings, 1, "statement %d", i)
		}
		first, second, third := result.Statements[0].Rescorings[0], result.Statements[1].Rescorings[0], result.Statements[2].Rescorings[0]
		assert.True(t, first.Created)
		assert.Equal(t, odgv2.VEXRescoring{ID: first.ID, Created: false, ResourceIds: []int64{s.usageA}}, second,
			"the second statement leads to the rescoring of the first: it is in force by then")
		assert.True(t, third.Created)
		assert.NotEqual(t, first.ID, third.ID)
		adds(t, result)
		assert.Equal(t, before+2, s.count("rescorings"))
		assert.Equal(t, "VEX not_affected: the handshake code is never called (Example Product Security)", inForce()[first.ID].Comment,
			"the rescoring has the words of the statement that came first")

		again := s.imported("writer-a", apiPolicyA, "scope=artefact", document)
		assert.Zero(t, again.Created)
		assert.Equal(t, 2, again.Existing, "each rescoring is counted once, however many statements lead to it")
		for i, statement := range again.Statements {
			require.Len(t, statement.Rescorings, 1, "statement %d", i)
			assert.False(t, statement.Rescorings[0].Created, "statement %d", i)
		}
		adds(t, again)
		assert.Equal(t, before+2, s.count("rescorings"))
	})
}

// apiSARIF writes a SARIF log of a code scanner with the given results.
func apiSARIF(t *testing.T, results ...sarif.Result) string {
	t.Helper()
	log := sarif.Log{Runs: []sarif.Run{{
		Tool:    sarif.Tool{Driver: sarif.ToolComponent{Name: "semgrep", Version: "1.2.3"}},
		Results: results,
	}}}
	var out bytes.Buffer
	require.NoError(t, log.Write(&out))
	return out.String()
}

// apiSARIFResult is a result of a rule at a line of a file.
func apiSARIFResult(rule, level, file string, line int) sarif.Result {
	return sarif.Result{
		RuleID: rule, Level: level, Message: sarif.Message{Text: "found by " + rule},
		Locations: []sarif.Location{{PhysicalLocation: &sarif.PhysicalLocation{
			ArtifactLocation: sarif.ArtifactLocation{URI: file}, Region: &sarif.Region{StartLine: line},
		}}},
	}
}

// Test_Integration_IngestSARIF pins what becomes of a SARIF log an external tool
// pushes: it is accepted under the name of a scanner that only pushes, its results are
// findings of their own type that the built-in triage policy assesses and a person can
// rescore, the scan has the report the log was turned into as its evidence, a later log
// resolves what it no longer holds, and what is refused.
func Test_Integration_IngestSARIF(t *testing.T) {
	env := startAPI(t, apiWithScanners(
		apiScanner{name: "trivy", types: []scan.FindingType{scan.FindingTypeVulnerability}},
		apiScanner{name: "codescan", pushOnly: true},
	))
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	ids := env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	env.as("scanner", "scanner:.*")
	env.as("writer", "writer:.*")
	push := func(principal, scanner string, artifact int, extra, log string) apiAnswer {
		query := url.Values{"scanner": {scanner}, "digest": {apiDigest(artifact)}}.Encode()
		return env.do(principal, http.MethodPost, "/api/v2/scan-reports/sarif?"+query+extra, log)
	}
	suppressed := apiSARIFResult("no-eval", sarif.LevelWarning, "src/run.py", 7)
	suppressed.Suppressions = []sarif.Suppression{{Kind: "inSource", Justification: "input is a constant"}}
	passed := apiSARIFResult("no-shell", sarif.LevelNone, "src/run.py", 1)
	passed.Kind = sarif.KindPass
	log := apiSARIF(t,
		apiSARIFResult("sql-injection", sarif.LevelError, "src/db.py", 42),
		apiSARIFResult("weak-hash", sarif.LevelNote, "src/auth.py", 9),
		suppressed, passed,
	)
	findings := func() map[string]odgv2.Finding {
		result := map[string]odgv2.Finding{}
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			var data struct {
				RuleID string `json:"rule_id"`
			}
			require.NoError(t, json.Unmarshal(finding.Data, &data))
			result[data.RuleID] = finding
		}
		return result
	}

	t.Run("a scanner that only pushes is listed as that", func(t *testing.T) {
		listed, err := env.admin.ListScannersWithResponse(ctx)
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Scanners, 2)
		asked, pushing := listed.JSON200.Scanners[0], listed.JSON200.Scanners[1]
		assert.Equal(t, "trivy", asked.Name)
		assert.False(t, asked.PushOnly)
		assert.NotEmpty(t, asked.Endpoint)
		assert.Equal(t, odgv2.Scanner{Name: "codescan", PushOnly: true, Healthy: true, FindingTypes: []string{}}, pushing,
			"nothing is asked of it, and nothing is said that was not observed")
	})

	// The first log is pushed between these two instants, on the clock of this process,
	// which is the clock of the service under test.
	var pushedAfter, pushedBefore time.Time

	t.Run("the results of the log are findings of the artifact", func(t *testing.T) {
		pushedAfter = time.Now()
		answer := push("scanner", "codescan", 1, "", log)
		pushedBefore = time.Now()
		require.Equal(t, http.StatusAccepted, answer.Status, "%s", answer.Body)

		found := findings()
		require.Len(t, found, 3, "a rule that passed is no finding")
		severities := map[string]string{}
		for rule, finding := range found {
			assert.Equal(t, "finding/sarif", finding.Type)
			assert.Equal(t, "codescan", finding.Datasource)
			severities[rule] = finding.EffectiveSeverity
			assert.NotNil(t, finding.DueDate, "the built-in policy gives every finding of a log a deadline: %s", rule)
		}
		assert.Equal(t, map[string]string{"sql-injection": "HIGH", "weak-hash": "LOW", "no-eval": "MEDIUM"}, severities)
		require.NotNil(t, found["no-eval"].ExternalAssessment, "a suppression in the log is what the source says about the finding")
		assert.Equal(t, sarif.AssessmentSuppressed, found["no-eval"].ExternalAssessment.Status)
		assert.Nil(t, found["sql-injection"].ExternalAssessment)

		report := env.report("app", ids[0])
		assert.Equal(t, 3, report.Open)
		assert.Equal(t, "HIGH", report.WorstSeverity)
		require.Len(t, report.Resource.LastScans, 1)
		assert.Equal(t, "codescan", report.Resource.LastScans[0].Scanner)

		// The scanner declares nothing: the finding types it is listed with are those
		// the service has findings of from it, at once on the replica it pushed to.
		listed, err := env.admin.ListScannersWithResponse(ctx)
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Scanners, 2)
		assert.Equal(t, odgv2.Scanner{Name: "codescan", PushOnly: true, Healthy: true, FindingTypes: []string{"finding/sarif"}},
			listed.JSON200.Scanners[1])
	})

	t.Run("the evidence of the scan is the report the log was turned into", func(t *testing.T) {
		scans, err := env.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Scanner: new("codescan")})
		require.NoError(t, err)
		require.Len(t, scans.JSON200.Scans, 1)
		pushed := scans.JSON200.Scans[0]
		assert.Equal(t, odgv2.ScanKindPush, pushed.Kind)
		assert.Equal(t, "1.2.3", pushed.ScannerVersion, "the version of the tool of the log")
		require.NotNil(t, pushed.EvidenceDigest)
		evidence, err := env.admin.GetScanEvidenceWithResponse(ctx, pushed.ID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, evidence.StatusCode())
		report := apiDecoded[servicev1.ScanReport](t, evidence.Body)
		require.Len(t, report.Results, 1)
		require.Len(t, report.Results[0].Findings, 3)
		assert.Equal(t, "finding/sarif", report.Results[0].Findings[0].Type)
		// The log says nothing of when its tool ran: the report says when it was pushed.
		assert.False(t, report.FinishedAt.IsZero(), "evidence without a time")
		assert.Equal(t, report.FinishedAt, report.StartedAt)
		assert.WithinRange(t, report.FinishedAt, pushedAfter.Truncate(time.Second), pushedBefore)
	})

	t.Run("a person can rescore such a finding", func(t *testing.T) {
		found := findings()["weak-hash"]
		var data struct {
			Key string `json:"key"`
		}
		require.NoError(t, json.Unmarshal(found.Data, &data))
		subject, err := json.Marshal(map[string]string{"key": data.Key})
		require.NoError(t, err)
		created, err := env.admin.CreateRescoringsWithResponse(ctx, odgv2.CreateRescoringsRequest{Rescorings: []odgv2.NewRescoring{{
			FindingType: "finding/sarif", Subject: subject, Scope: odgv2.RescoringScopeSingle,
			Resource: odgv2.RescoringResource{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"},
			Severity: "NONE", Comment: "only used for cache keys",
		}}})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, created.StatusCode(), "%s", created.Body)
		assert.Equal(t, "NONE", findings()["weak-hash"].EffectiveSeverity)
	})

	t.Run("a later log resolves what it no longer holds", func(t *testing.T) {
		// This log says when its tool ran: the report has the times of the log.
		started := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
		ended := started.Add(5 * time.Minute)
		timed := sarif.Log{Runs: []sarif.Run{{
			Tool:        sarif.Tool{Driver: sarif.ToolComponent{Name: "semgrep", Version: "1.2.3"}},
			Invocations: []sarif.Invocation{{ExecutionSuccessful: true, StartTimeUTC: started.Format(time.RFC3339), EndTimeUTC: ended.Format(time.RFC3339)}},
			Results:     []sarif.Result{apiSARIFResult("weak-hash", sarif.LevelNote, "src/auth.py", 9)},
		}}}
		var later bytes.Buffer
		require.NoError(t, timed.Write(&later))
		answer := push("scanner", "codescan", 1, "", later.String())
		require.Equal(t, http.StatusAccepted, answer.Status, "%s", answer.Body)
		found := findings()
		require.Len(t, found, 1)
		assert.Contains(t, found, "weak-hash")
		scans, err := env.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Scanner: new("codescan")})
		require.NoError(t, err)
		require.Len(t, scans.JSON200.Scans, 2)
		latest := apiLatestFirst(scans.JSON200.Scans, func(s odgv2.Scan) int64 { return s.ID })[0]
		evidence, err := env.admin.GetScanEvidenceWithResponse(ctx, latest.ID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, evidence.StatusCode())
		report := apiDecoded[servicev1.ScanReport](t, evidence.Body)
		assert.Equal(t, started, report.StartedAt.UTC())
		assert.Equal(t, ended, report.FinishedAt.UTC())

		partial := push("scanner", "codescan", 1, "&partial=true", apiSARIF(t, apiSARIFResult("sql-injection", sarif.LevelError, "src/db.py", 42)))
		require.Equal(t, http.StatusAccepted, partial.Status, "%s", partial.Body)
		assert.Len(t, findings(), 2, "a partial log only adds")
	})

	t.Run("a scanner that only pushes may push the form of the scanner contract too", func(t *testing.T) {
		finished := env.db.Now(t).Add(time.Minute)
		body := `{"scanner":"codescan","digest":"` + apiDigest(1) + `","partial":true,"report":{"target":"file","started_at":"` +
			finished.Add(-time.Second).Format(time.RFC3339) + `","finished_at":"` + finished.Format(time.RFC3339) +
			`","results":[{"findings":[{"type":"finding/sarif","data":{"key":"manual","rule_id":"by-hand","severity":"CRITICAL"}}]}]}}`
		answer := env.do("scanner", http.MethodPost, "/api/v2/scan-reports", body)
		require.Equal(t, http.StatusAccepted, answer.Status, "%s", answer.Body)
		assert.Equal(t, "CRITICAL", findings()["by-hand"].EffectiveSeverity)
	})

	t.Run("what is refused", func(t *testing.T) {
		for name, tt := range map[string]struct {
			principal, scanner string
			artifact           int
			body               string
			status             int
			says               string
		}{
			"a writer":                  {principal: "writer", scanner: "codescan", artifact: 1, body: log, status: http.StatusForbidden},
			"a name nobody configured":  {principal: "scanner", scanner: "nobody", artifact: 1, body: log, status: http.StatusBadRequest, says: "not configured"},
			"a scanner of another type": {principal: "scanner", scanner: "trivy", artifact: 1, body: log, status: http.StatusBadRequest, says: "does not declare"},
			"an unknown artifact":       {principal: "scanner", scanner: "codescan", artifact: 77, body: log, status: http.StatusNotFound},
			"another SARIF version":     {principal: "scanner", scanner: "codescan", artifact: 1, body: `{"version":"2.0.0","runs":[]}`, status: http.StatusBadRequest, says: "not a SARIF 2.1.0 log"},
			"no JSON":                   {principal: "scanner", scanner: "codescan", artifact: 1, body: `SARIF`, status: http.StatusBadRequest, says: "not a JSON object"},
			"a run without a tool":      {principal: "scanner", scanner: "codescan", artifact: 1, body: `{"version":"2.1.0","runs":[{"tool":{"driver":{}},"results":[]}]}`, status: http.StatusBadRequest, says: "runs[0]"},
		} {
			answer := push(tt.principal, tt.scanner, tt.artifact, "", tt.body)
			require.Equal(t, tt.status, answer.Status, "%s: %s", name, answer.Body)
			answer.code(t)
			assert.Contains(t, string(answer.Body), tt.says, name)
		}
		missing := env.do("scanner", http.MethodPost, "/api/v2/scan-reports/sarif?scanner=codescan", log)
		assert.Equal(t, http.StatusBadRequest, missing.Status, "without digest: %s", missing.Body)
	})
}

// The smallest documents the operations that take standard formats accept.
const (
	apiEmptyVEX   = `{"@context":"https://openvex.dev/ns/v0.2.0","@id":"https://example.org/vex/empty","author":"a test","timestamp":"2026-11-01T00:00:00Z","version":1,"statements":[]}`
	apiEmptySARIF = `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"semgrep"}},"results":[]}]}`
)
