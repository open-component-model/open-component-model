package odg_test

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"slices"
	"testing"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// apiCVE is the vulnerability of the tests: critical under the built-in triage policy,
// which gives a critical finding thirty days.
const apiCVE = "CVE-2024-0001"

// thirtyDays is the processing time of a critical finding under the built-in policy.
const apiThirtyDays = 30 * 24 * time.Hour

// critical is the report of a scan that found apiCVE.
func (e *apiEnv) critical() *scan.Report {
	return e.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8)}})
}

// severities returns the effective severity of findings by "<resource name>:<component version>".
func apiSeverities(findings []odgv2.Finding) map[string]string {
	result := map[string]string{}
	for _, finding := range findings {
		result[finding.Resource.Name+":"+finding.Resource.ComponentVersion] = finding.EffectiveSeverity
	}
	return result
}

// rescore creates one rescoring of apiCVE through the API and returns it.
func (e *apiEnv) rescore(client *odgv2.ClientWithResponses, tenant string, scope odgv2.RescoringScope, resource odgv2.RescoringResource, severity string) odgv2.Rescoring {
	e.t.Helper()
	resp, err := client.CreateRescoringsWithResponse(e.t.Context(), odgv2.CreateRescoringsRequest{Rescorings: []odgv2.NewRescoring{{
		Tenant:      tenant,
		FindingType: string(scan.FindingTypeVulnerability),
		Subject:     []byte(`{"package_name":"openssl","cve":"` + apiCVE + `"}`),
		Scope:       scope,
		Resource:    resource,
		Severity:    severity,
		Comment:     "decided in a test",
	}}})
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusCreated, resp.StatusCode(), "%s", resp.Body)
	require.Len(e.t, resp.JSON201.Rescorings, 1)
	return resp.JSON201.Rescorings[0]
}

// revoke revokes a rescoring through the API and returns it.
func (e *apiEnv) revoke(id string) odgv2.Rescoring {
	e.t.Helper()
	resp, err := e.admin.RevokeRescoringWithResponse(e.t.Context(), id)
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusOK, resp.StatusCode(), "%s", resp.Body)
	return resp.JSON200.Rescoring
}

// Test_Integration_PolicyToTriage follows a scan policy through the API from the put to
// the triage of what was found for it: the policy and its history, the resources and
// their scans, the findings with paging and order, rescorings with their precedence and
// their revocation, findings that are resolved, and the state as of an earlier instant.
// The expansion of the policy and the scans are written through the store.
func Test_Integration_PolicyToTriage(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"

	t.Run("a policy is put once, however often it is sent", func(t *testing.T) {
		created := env.putPolicy("app", "", component, odgv2.Origin{})
		assert.Equal(t, "app", created.ID)
		assert.Empty(t, created.Tenant)
		assert.EqualValues(t, 1, created.Generation)
		assert.Equal(t, component, created.Spec.Component)
		assert.JSONEq(t, apiRepository, string(created.Spec.Repository))
		assert.Nil(t, created.Summary, "no summary was computed yet")
		assert.Nil(t, created.LastExpandedAt)
		assert.Nil(t, created.DeletedAt)

		again := env.putPolicy("app", "", component, odgv2.Origin{})
		assert.EqualValues(t, 1, again.Generation, "putting what is stored changes nothing")
		assert.Equal(t, created.UpdatedAt, again.UpdatedAt)

		// The generated client writes empty objects for what the spec leaves out; the
		// stored spec has one form whatever was sent.
		verbose := env.do("", http.MethodPut, "/api/v2/scan-policies/app",
			`{"tenant":"","origin":{},"spec":{"repository":`+apiRepository+`,"component":"`+component+`","versions":{},"resources":{},"scanners":[]}}`)
		require.Equal(t, http.StatusOK, verbose.Status, "%s", verbose.Body)
		var same odgv2.ScanPolicy
		require.NoError(t, json.Unmarshal(verbose.Body, &same))
		assert.EqualValues(t, 1, same.Generation)

		events, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventScanPolicyPut}, PolicyID: new("app")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, events.StatusCode(), "%s", events.Body)
		require.Len(t, events.JSON200.Events, 1, "one put changed something")
		assert.Equal(t, "anonymous", events.JSON200.Events[0].Actor)
		assert.Equal(t, "app", events.JSON200.Events[0].PolicyID)
		// The history says what the policy said, not only that it changed.
		assert.JSONEq(t, `{"generation":1,"origin":{},"spec":{"component":"`+component+`","repository":`+apiRepository+`}}`,
			string(events.JSON200.Events[0].Data))

		latest := 2
		changed, err := env.admin.PutScanPolicyWithResponse(ctx, "app", odgv2.PutScanPolicyRequest{Spec: odgv2.ScanPolicySpec{
			Repository: []byte(apiRepository), Component: component, Versions: odgv2.VersionSelector{Latest: &latest},
		}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, changed.StatusCode(), "%s", changed.Body)
		assert.EqualValues(t, 2, changed.JSON200.Generation, "another spec is a change")

		read, err := env.admin.GetScanPolicyWithResponse(ctx, "app")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, read.StatusCode(), "%s", read.Body)
		assert.Equal(t, changed.JSON200, read.JSON200)
		require.NotNil(t, read.JSON200.Spec.Versions.Latest)
		assert.Equal(t, 2, *read.JSON200.Spec.Versions.Latest)

		list, err := env.admin.ListScanPoliciesWithResponse(ctx, &odgv2.ListScanPoliciesParams{})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, list.StatusCode(), "%s", list.Body)
		require.Len(t, list.JSON200.Policies, 1)
		assert.Equal(t, *read.JSON200, list.JSON200.Policies[0])
		assert.Empty(t, list.JSON200.NextPageToken)
	})

	// The policy selects the image of two versions and a base image both versions share.
	ids := env.expand("app", "",
		apiResource(component, "1.0.0", "img", "1.0.0", 1),
		apiResource(component, "1.0.0", "base", "3.19", 3),
		apiResource(component, "1.1.0", "img", "1.1.0", 2),
		apiResource(component, "1.1.0", "base", "3.19", 3),
	)
	for artifact := 1; artifact <= 3; artifact++ {
		result := env.commit("trivy", artifact, store.ScanKindContent, env.critical())
		require.Equal(t, 1, result.Opened)
	}
	policyQuery := odgv2.QueryFindingsRequest{PolicyID: "app"}

	t.Run("the shared artifact is one artifact with one scan, and every resource says what was found", func(t *testing.T) {
		assert.EqualValues(t, 4, env.count("resources"))
		assert.EqualValues(t, 3, env.count("artifacts"))
		assert.EqualValues(t, 3, env.count("scans"))
		assert.EqualValues(t, 3, env.count("artifact_sboms"))

		list, err := env.admin.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{PolicyID: new("app")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, list.StatusCode(), "%s", list.Body)
		require.Len(t, list.JSON200.Resources, 4)
		for i, resource := range list.JSON200.Resources {
			assert.Equal(t, ids[i], resource.ID, "resources are ordered by id")
			assert.Equal(t, []string{"app"}, resource.Policies)
			assert.NotEmpty(t, resource.Resource.Digest)
			require.Len(t, resource.LastScans, 1)
			assert.Equal(t, "trivy", resource.LastScans[0].Scanner)
			assert.Equal(t, odgv2.ScanStatusSucceeded, resource.LastScans[0].Status)
			assert.NotNil(t, resource.LastScans[0].SucceededAt)
			assert.Equal(t, []odgv2.ResourceFindingSummary{{
				Type: string(scan.FindingTypeVulnerability), Datasource: "trivy", Severity: "CRITICAL", Open: 1,
			}}, resource.Summary)
		}

		byName, err := env.admin.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{
			ComponentName: new(component), ComponentVersion: new("1.1.0"), Name: new("base"),
		})
		require.NoError(t, err)
		require.Len(t, byName.JSON200.Resources, 1)
		assert.Equal(t, ids[3], byName.JSON200.Resources[0].ID)

		byDigest, err := env.admin.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{Digest: new(apiDigest(3))})
		require.NoError(t, err)
		assert.Len(t, byDigest.JSON200.Resources, 2, "two resources are the shared artifact")

		sbom := env.do("", http.MethodGet, "/api/v2/artifacts/"+apiDigest(1)+"/sbom", "")
		require.Equal(t, http.StatusOK, sbom.Status, "%s", sbom.Body)
		assert.JSONEq(t, apiSBOM, string(sbom.Body))

		reports, err := env.admin.ListResourceReportsWithResponse(ctx, &odgv2.ListResourceReportsParams{PolicyID: new("app")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, reports.StatusCode(), "%s", reports.Body)
		require.Len(t, reports.JSON200.Reports, 4)
		report := reports.JSON200.Reports[0]
		assert.Equal(t, "app", report.PolicyID)
		assert.Equal(t, ids[0], report.ResourceID)
		assert.Equal(t, 1, report.Open)
		assert.Equal(t, "CRITICAL", report.WorstSeverity)
		assert.Equal(t, 8, report.WorstSeverityValue)
		assert.NotNil(t, report.EarliestDueDate)
		assert.Empty(t, report.Tasks)
	})

	t.Run("the findings of the policy come page by page, in the order of the contract", func(t *testing.T) {
		size := 3
		first, err := env.admin.QueryFindingsWithResponse(ctx, odgv2.QueryFindingsRequest{PolicyID: "app", PageSize: &size})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, first.StatusCode(), "%s", first.Body)
		require.Len(t, first.JSON200.Findings, 3)
		require.NotEmpty(t, first.JSON200.NextPageToken)
		second, err := env.admin.QueryFindingsWithResponse(ctx, odgv2.QueryFindingsRequest{
			PolicyID: "app", PageSize: &size, PageToken: first.JSON200.NextPageToken,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, second.StatusCode(), "%s", second.Body)
		require.Len(t, second.JSON200.Findings, 1)
		assert.Empty(t, second.JSON200.NextPageToken)

		findings := slices.Concat(first.JSON200.Findings, second.JSON200.Findings)
		for i, finding := range findings {
			assert.Equal(t, ids[i], finding.ResourceID, "equal due dates and severities: ordered by resource")
			assert.Equal(t, string(scan.FindingTypeVulnerability), finding.Type)
			assert.Equal(t, "trivy", finding.Datasource)
			assert.Equal(t, "openssl|1.1.1|"+apiCVE, finding.Key)
			assert.Equal(t, odgv2.AssessmentStateOpen, finding.State)
			assert.Equal(t, "CRITICAL", finding.Severity)
			assert.Equal(t, 8, finding.SeverityValue)
			assert.Equal(t, "CRITICAL", finding.EffectiveSeverity)
			assert.Equal(t, 8, finding.EffectiveSeverityValue)
			require.NotNil(t, finding.DueDate)
			assert.Equal(t, apiThirtyDays, finding.DueDate.Sub(finding.DiscoveredAt.Time), "a critical finding is due after thirty days")
			assert.Nil(t, finding.RescoringID)
			assert.Nil(t, finding.ExternalAssessment)
			assert.Nil(t, finding.ResolvedAt)
			assert.Empty(t, finding.Platforms)
			assert.NotEmpty(t, finding.TriagePolicy)
			var data map[string]any
			require.NoError(t, json.Unmarshal(finding.Data, &data))
			assert.Equal(t, apiCVE, data["cve"])
			assert.InDelta(t, 9.8, data["cvss_score"], 0.001)
		}
		assert.Equal(t, findings[1].ID, findings[3].ID, "the finding of the shared artifact is one finding in two resources")

		// The other ways to say which resources are meant select the same findings.
		byComponent := env.query(env.admin, odgv2.QueryFindingsRequest{Components: []odgv2.ComponentVersion{{Name: component, Version: "1.0.0"}}})
		assert.Len(t, byComponent, 2)
		byResource := env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{{Name: "base", Type: "ociImage"}}})
		assert.Len(t, byResource, 2)
		both := env.query(env.admin, odgv2.QueryFindingsRequest{
			Components: []odgv2.ComponentVersion{{Name: component, Version: "1.0.0"}},
			Resources:  []odgv2.UsageSelector{{Name: "base", Type: "ociImage"}},
			PolicyID:   "app",
		})
		require.Len(t, both, 1, "several selectors select what all of them select")
		assert.Equal(t, ids[1], both[0].ResourceID)
		assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{{Name: "other", Type: "ociImage"}}, PolicyID: "app"}))

		minimum, tomorrow := 9, openapi_types.Date{Time: findings[0].DiscoveredAt.Add(24 * time.Hour)}
		assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", MinSeverityValue: &minimum}))
		assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", DueBefore: &tomorrow}))
		assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Types: []string{"finding/license"}}))
		assert.Len(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{"trivy"}}), 4)
	})

	t.Run("a rescoring decides where its scope reaches, and no longer once it is revoked", func(t *testing.T) {
		rescoring := env.rescore(env.admin, "", odgv2.RescoringScopeArtefact,
			odgv2.RescoringResource{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage"}, "NONE")
		assert.Len(t, rescoring.ID, 36, "the id is a UUID")
		assert.Equal(t, odgv2.RescoringScopeArtefact, rescoring.Scope)
		assert.Equal(t, odgv2.RescoringResource{ComponentName: component, Name: "img", Kind: odgv2.RescoringResourceKindResource}, rescoring.Resource,
			"what the scope binds is kept, nothing else")
		assert.Equal(t, []string{"custom-rescoring"}, rescoring.MatchingRules)
		assert.JSONEq(t, `{"package_name":"openssl","cve":"`+apiCVE+`"}`, string(rescoring.Subject))
		assert.Contains(t, string(rescoring.Evidence), apiCVE, "the finding the decision was made on is kept")
		assert.JSONEq(t, `{"id":"anonymous","subject":"anonymous","display_name":"anonymous"}`, string(rescoring.Author))
		assert.Nil(t, rescoring.RevokedAt)

		findings := env.query(env.admin, policyQuery)
		assert.Equal(t, map[string]string{"img:1.0.0": "NONE", "img:1.1.0": "NONE", "base:1.0.0": "CRITICAL", "base:1.1.0": "CRITICAL"}, apiSeverities(findings))
		for _, finding := range findings {
			if finding.Resource.Name != "img" {
				continue
			}
			assert.Equal(t, 0, finding.EffectiveSeverityValue)
			assert.Equal(t, "CRITICAL", finding.Severity, "what the scanner says stays")
			assert.Nil(t, finding.DueDate, "nothing is to be done")
			require.NotNil(t, finding.RescoringID)
			assert.Equal(t, rescoring.ID, *finding.RescoringID)
		}

		proposals, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{Resources: []odgv2.UsageSelector{
			{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Type: "ociImage"},
			{ComponentName: component, ComponentVersion: "1.0.0", Name: "base", Type: "ociImage"},
			{ComponentName: component, ComponentVersion: "9.9.9", Name: "img", Type: "ociImage"},
		}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, proposals.StatusCode(), "%s", proposals.Body)
		require.Len(t, proposals.JSON200.Proposals, 2, "a resource that matches nothing has no proposals")
		rescored, original := proposals.JSON200.Proposals[0], proposals.JSON200.Proposals[1]
		assert.Equal(t, "img", rescored.Resource.Name)
		assert.Equal(t, "NONE", rescored.CurrentSeverity)
		assert.Equal(t, "NONE", rescored.ProposedSeverity)
		assert.Equal(t, []string{"custom-rescoring"}, rescored.MatchingRules)
		require.Len(t, rescored.ApplicableRescorings, 1)
		assert.Equal(t, rescoring.ID, rescored.ApplicableRescorings[0].ID)
		assert.Equal(t, []string{"1.1.1"}, rescored.PackageVersions)
		assert.Equal(t, "base", original.Resource.Name)
		assert.Equal(t, "CRITICAL", original.CurrentSeverity)
		assert.Equal(t, "CRITICAL", original.ProposedSeverity)
		assert.Equal(t, []string{"original-severity"}, original.MatchingRules)
		assert.Empty(t, original.ApplicableRescorings)
		assert.Contains(t, string(original.Finding), apiCVE)

		listed, err := env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Rescorings, 1)
		assert.Equal(t, rescoring, listed.JSON200.Rescorings[0])

		revoked := env.revoke(rescoring.ID)
		require.NotNil(t, revoked.RevokedAt)
		assert.Equal(t, revoked, env.revoke(rescoring.ID), "revoking a revoked rescoring returns it unchanged")
		for name, severity := range apiSeverities(env.query(env.admin, policyQuery)) {
			assert.Equal(t, "CRITICAL", severity, name)
		}

		listed, err = env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		assert.Empty(t, listed.JSON200.Rescorings, "a revoked rescoring is not listed")
		listed, err = env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{IncludeRevoked: new(true)})
		require.NoError(t, err)
		assert.Len(t, listed.JSON200.Rescorings, 1, "unless it is asked for")
	})

	t.Run("the most specific scope decides, not the newest rescoring", func(t *testing.T) {
		medium := env.rescore(env.admin, "", odgv2.RescoringScopeComponent, odgv2.RescoringResource{ComponentName: component}, "MEDIUM")
		none := env.rescore(env.admin, "", odgv2.RescoringScopeGlobal, odgv2.RescoringResource{}, "NONE")
		assert.Equal(t, odgv2.RescoringResource{ComponentName: component}, medium.Resource)
		assert.Equal(t, odgv2.RescoringResource{}, none.Resource)

		findings := env.query(env.admin, policyQuery)
		require.Len(t, findings, 4)
		for _, finding := range findings {
			assert.Equal(t, "MEDIUM", finding.EffectiveSeverity)
			assert.Equal(t, 2, finding.EffectiveSeverityValue)
			require.NotNil(t, finding.RescoringID)
			assert.Equal(t, medium.ID, *finding.RescoringID)
		}
		byComponent, err := env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{ComponentName: new(component)})
		require.NoError(t, err)
		require.Len(t, byComponent.JSON200.Rescorings, 1)
		assert.Equal(t, medium.ID, byComponent.JSON200.Rescorings[0].ID)

		env.revoke(medium.ID)
		for name, severity := range apiSeverities(env.query(env.admin, policyQuery)) {
			assert.Equal(t, "NONE", severity, "%s: the global rescoring decides once the component's is revoked", name)
		}
		env.revoke(none.ID)
	})

	t.Run("a finding the scanner no longer reports is resolved, kept, and still open as of before", func(t *testing.T) {
		before := env.backdate()
		result := env.commit("trivy", 3, store.ScanKindMatch, env.apiReport(scan.PlatformResult{}))
		require.Equal(t, 1, result.Resolved)
		assert.EqualValues(t, 3, env.count("findings"), "nothing is deleted")

		open := env.query(env.admin, policyQuery)
		assert.Equal(t, map[string]string{"img:1.0.0": "CRITICAL", "img:1.1.0": "CRITICAL"}, apiSeverities(open))

		all := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", IncludeResolved: new(true)})
		require.Len(t, all, 4)
		resolved := 0
		for _, finding := range all {
			if finding.Resource.Name != "base" {
				continue
			}
			resolved++
			assert.Equal(t, odgv2.AssessmentStateResolved, finding.State)
			assert.NotNil(t, finding.ResolvedAt)
			assert.Equal(t, "CRITICAL", finding.EffectiveSeverity, "a resolved finding keeps what it was")
		}
		assert.Equal(t, 2, resolved)

		then := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", AsOf: &before})
		require.Len(t, then, 4, "as of before the scan every finding was open")
		for i, finding := range then {
			assert.Equal(t, ids[i], finding.ResourceID, "the state as of an instant is ordered by resource")
			assert.Equal(t, odgv2.AssessmentStateOpen, finding.State)
			assert.Equal(t, 8, finding.EffectiveSeverityValue)
			assert.Nil(t, finding.ResolvedAt)
			assert.Nil(t, finding.RescoringID, "the rescorings were revoked by then")
		}

		events, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventFindingResolved}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, events.StatusCode(), "%s", events.Body)
		require.Len(t, events.JSON200.Events, 1)
		event := events.JSON200.Events[0]
		assert.Equal(t, apiDigest(3), event.Digest)
		assert.Equal(t, "scanner/trivy", event.Actor)
		require.NotNil(t, event.FindingID)
		assert.JSONEq(t, `{"cause":"source_absent"}`, string(event.Data))

		// The history of a resource is that of its assessments and of the findings of
		// its artifact.
		history, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{ResourceID: &[]int64{ids[1]}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, history.StatusCode(), "%s", history.Body)
		kinds := map[string]int{}
		for _, event := range history.JSON200.Events {
			kinds[event.Kind]++
			if event.ResourceID != nil {
				assert.Equal(t, ids[1], *event.ResourceID)
				require.NotNil(t, event.Resource)
				assert.Equal(t, "base", event.Resource.Name)
			}
		}
		assert.Equal(t, 1, kinds[store.EventFindingOpened])
		assert.Equal(t, 1, kinds[store.EventFindingResolved])
		assert.GreaterOrEqual(t, kinds[store.EventAssessmentChanged], 2, "assessed, rescored and resolved")
		byName, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{
			ComponentName: new(component), ComponentVersion: new("1.0.0"), Name: new("base"), Kind: &[]string{store.EventFindingOpened},
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, byName.StatusCode(), "%s", byName.Body)
		assert.Len(t, byName.JSON200.Events, 1)

		scans, err := env.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Digest: new(apiDigest(3))})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, scans.StatusCode(), "%s", scans.Body)
		require.Len(t, scans.JSON200.Scans, 2)
		recorded := apiLatestFirst(scans.JSON200.Scans, func(s odgv2.Scan) int64 { return s.ID })
		assert.Equal(t, odgv2.ScanKindMatch, recorded[0].Kind, "the scan that resolved the finding came last")
		assert.Equal(t, odgv2.ScanKindContent, recorded[1].Kind)
		assert.Equal(t, "sbom", recorded[0].Target)
		assert.JSONEq(t, `{}`, string(recorded[0].Details))
	})
}

// Test_Integration_Retention pins that deleting a scan policy deletes nothing that was
// found: the policy stops selecting, everything stays readable, and putting the policy
// again brings it back with what it had. A version the policy no longer selects stays
// readable as well.
func Test_Integration_Retention(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	first, second := apiResource(component, "1.0.0", "img", "1.0.0", 1), apiResource(component, "1.1.0", "img", "1.1.0", 2)
	env.expand("app", "", first, second)
	env.commit("trivy", 1, store.ScanKindContent, env.critical())
	env.commit("trivy", 2, store.ScanKindContent, env.critical())
	env.rescore(env.admin, "", odgv2.RescoringScopeSingle,
		odgv2.RescoringResource{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}, "HIGH")

	before := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"})
	require.Len(t, before, 2)
	kept := []string{"findings", "assessments", "scans", "rescorings", "artifacts", "resources", "artifact_sboms", "policy_resources"}
	counts := map[string]int64{}
	for _, table := range kept {
		counts[table] = env.count(table)
	}
	events := env.count("events")

	t.Run("deleting the policy ends what it selects and deletes nothing", func(t *testing.T) {
		for range 2 {
			deleted, err := env.admin.DeleteScanPolicyWithResponse(ctx, "app")
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, deleted.StatusCode(), "%s", deleted.Body)
		}
		for _, table := range kept {
			assert.Equal(t, counts[table], env.count(table), table)
		}
		assert.Equal(t, events+1, env.count("events"), "one event: the policy was deleted once")
		assert.EqualValues(t, 0, env.count("policy_resources WHERE ended_at IS NULL"), "its references are ended")
		assert.EqualValues(t, 0, env.count("scan_tasks"), "nothing is scheduled")

		read, err := env.admin.GetScanPolicyWithResponse(ctx, "app")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, read.StatusCode(), "a deleted policy can be read: %s", read.Body)
		assert.NotNil(t, read.JSON200.DeletedAt)

		list, err := env.admin.ListScanPoliciesWithResponse(ctx, &odgv2.ListScanPoliciesParams{})
		require.NoError(t, err)
		assert.Empty(t, list.JSON200.Policies)
		list, err = env.admin.ListScanPoliciesWithResponse(ctx, &odgv2.ListScanPoliciesParams{IncludeDeleted: new(true)})
		require.NoError(t, err)
		assert.Len(t, list.JSON200.Policies, 1)

		reports, err := env.admin.ListResourceReportsWithResponse(ctx, &odgv2.ListResourceReportsParams{PolicyID: new("app")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, reports.StatusCode(), "%s", reports.Body)
		assert.Empty(t, reports.JSON200.Reports, "a deleted policy has no reports")

		assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}), "the policy selects nothing at present")
		found := env.query(env.admin, odgv2.QueryFindingsRequest{Components: []odgv2.ComponentVersion{{Name: component}}})
		assert.Equal(t, before, found, "what was found is read as before")
	})

	t.Run("putting the policy again brings it back with what was found", func(t *testing.T) {
		revived := env.putPolicy("app", "", component, odgv2.Origin{})
		assert.Nil(t, revived.DeletedAt)
		assert.EqualValues(t, 2, revived.Generation)
		env.expand("app", "", first, second)
		assert.Equal(t, before, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}),
			"the same findings, discovery dates, due dates and rescoring")
	})

	t.Run("a version the policy no longer selects stays readable", func(t *testing.T) {
		env.expand("app", "", second, apiResource(component, "1.2.0", "img", "1.2.0", 4))
		env.commit("trivy", 4, store.ScanKindContent, env.critical())

		selected := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"})
		versions := map[string]bool{}
		for _, finding := range selected {
			versions[finding.Resource.ComponentVersion] = true
		}
		assert.Equal(t, map[string]bool{"1.1.0": true, "1.2.0": true}, versions)

		old := env.query(env.admin, odgv2.QueryFindingsRequest{Components: []odgv2.ComponentVersion{{Name: component, Version: "1.0.0"}}})
		require.Len(t, old, 1)
		for _, finding := range before {
			if finding.Resource.ComponentVersion == "1.0.0" {
				assert.Equal(t, finding.ID, old[0].ID)
				assert.Equal(t, finding.DiscoveredAt, old[0].DiscoveredAt)
			}
		}
		assert.Equal(t, odgv2.AssessmentStateOpen, old[0].State)
		assert.Equal(t, "HIGH", old[0].EffectiveSeverity, "with its rescoring")
	})
}

// Test_Integration_APIProposals pins what is proposed for the findings of a resource
// nobody has decided about: for a resource with a risk profile what the rescoring rule
// set of the triage policy makes of the CVSS vector, and otherwise what the scanner says.
// Findings of one vulnerability in several versions of a package are one proposal.
func Test_Integration_APIProposals(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("internal", "", component, odgv2.Origin{})
	env.putPolicy("exposed", "", "example.org/edge", odgv2.Origin{})
	env.expand("internal", `[{"name":"security.ocm.software/risk-profile","value":{"network_exposure":"private"}}]`,
		apiResource(component, "1.0.0", "img", "1.0.0", 1))
	env.expand("exposed", "", apiResource("example.org/edge", "1.0.0", "img", "1.0.0", 1))
	other := apiVulnerability(apiCVE, 9.8)
	other.PackageVersion, other.PURL = "3.0.0", "pkg:apk/alpine/openssl@3.0.0"
	env.commit("trivy", 1, store.ScanKindContent, env.apiReport(scan.PlatformResult{
		Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8), other},
	}))

	proposals, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{Resources: []odgv2.UsageSelector{
		{ComponentName: "example.org/edge", Name: "img", Type: "ociImage"},
		{ComponentName: component, Name: "img", Type: "ociImage"},
	}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, proposals.StatusCode(), "%s", proposals.Body)
	require.Len(t, proposals.JSON200.Proposals, 2, "one proposal per resource: both findings are about one vulnerability of one package")
	exposed, internal := proposals.JSON200.Proposals[0], proposals.JSON200.Proposals[1]

	assert.Equal(t, "example.org/edge", exposed.Resource.ComponentName, "in the order of the request")
	assert.Equal(t, []string{"1.1.1", "3.0.0"}, exposed.PackageVersions)
	assert.Equal(t, "CRITICAL", exposed.CurrentSeverity)
	assert.Equal(t, "CRITICAL", exposed.ProposedSeverity, "without a risk profile the severity of the scanner is proposed")
	assert.Equal(t, []string{"original-severity"}, exposed.MatchingRules)

	assert.Equal(t, component, internal.Resource.ComponentName)
	assert.Equal(t, []string{"1.1.1", "3.0.0"}, internal.PackageVersions)
	assert.Equal(t, "CRITICAL", internal.CurrentSeverity, "a proposal changes nothing")
	assert.Equal(t, "NONE", internal.ProposedSeverity, "what needs the network does not reach what is not exposed")
	assert.Equal(t, []string{"network-exposure-private"}, internal.MatchingRules)
	assert.Empty(t, internal.ApplicableRescorings)
	require.NotNil(t, internal.DueDate)
	assert.Equal(t, apiThirtyDays, internal.DueDate.Sub(internal.DiscoveredAt.Time))
	assert.Contains(t, string(internal.Finding), `"cvss":`, "the finding a rescoring takes its subject from")

	// A rescoring made from the proposal decides, and is then what is proposed.
	env.rescore(env.admin, "", odgv2.RescoringScopeArtefact, odgv2.RescoringResource{ComponentName: component, Name: "img"}, internal.ProposedSeverity)
	again, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{
		Resources: []odgv2.UsageSelector{{ComponentName: component, Name: "img", Type: "ociImage"}},
	})
	require.NoError(t, err)
	require.Len(t, again.JSON200.Proposals, 1)
	assert.Equal(t, "NONE", again.JSON200.Proposals[0].CurrentSeverity)
	assert.Equal(t, []string{"custom-rescoring"}, again.JSON200.Proposals[0].MatchingRules)
	assert.Len(t, again.JSON200.Proposals[0].ApplicableRescorings, 1)
	assert.Nil(t, again.JSON200.Proposals[0].DueDate)
}

// Test_Integration_APIExtraIdentity pins that the extra identity of a resource tells
// usages apart wherever a resource is named: as a selector, by id, as what a rescoring
// is bound to, and in what a rescoring returns. A selector names the extra identity as a
// whole: without one it means the resource that has none, never its siblings.
func Test_Integration_APIExtraIdentity(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	amd, arm := apiResource(component, "1.0.0", "agent", "1.0.0", 1), apiResource(component, "1.0.0", "agent", "1.0.0", 2)
	amd.ExtraIdentity, arm.ExtraIdentity = map[string]string{"architecture": "amd64"}, map[string]string{"architecture": "arm64"}
	plain := apiResource(component, "1.0.0", "agent", "1.0.0", 3)
	ids := env.expand("app", "", amd, arm, plain)
	for artifact := 1; artifact <= 3; artifact++ {
		env.commit("trivy", artifact, store.ScanKindContent, env.critical())
	}

	named := odgv2.UsageSelector{ComponentName: component, Name: "agent", Type: "ociImage"}
	empty := named
	empty.ExtraIdentity = map[string]string{}
	exact := named
	exact.ExtraIdentity = map[string]string{"architecture": "arm64"}
	partial := named
	partial.ExtraIdentity = map[string]string{"architecture": "arm64", "os": "linux"}

	for name, c := range map[string]struct {
		selector odgv2.UsageSelector
		// want is the index of the resource the selector names, -1 for none.
		want int
	}{
		"no extra identity is the resource without one": {named, 2},
		"an empty one as well":                          {empty, 2},
		"an extra identity is the resource with it":     {exact, 1},
		"more than a resource has names none":           {partial, -1},
	} {
		selected := env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{c.selector}})
		triggered, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{Resources: []odgv2.UsageSelector{c.selector}})
		require.NoError(t, err)
		proposed, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{Resources: []odgv2.UsageSelector{c.selector}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, proposed.StatusCode(), "%s: %s", name, proposed.Body)
		if c.want < 0 {
			assert.Empty(t, selected, name)
			assert.Equal(t, http.StatusConflict, triggered.StatusCode(), "%s: %s", name, triggered.Body)
			assert.Empty(t, proposed.JSON200.Proposals, name)
			continue
		}
		require.Len(t, selected, 1, name)
		assert.Equal(t, ids[c.want], selected[0].ResourceID, name)
		require.Equal(t, http.StatusCreated, triggered.StatusCode(), "%s: %s", name, triggered.Body)
		require.Len(t, triggered.JSON201.Tasks, 1, name)
		assert.Equal(t, apiDigest(c.want+1), triggered.JSON201.Tasks[0].Digest, name)
		require.NotNil(t, triggered.JSON201.Tasks[0].ResourceID, name)
		assert.Equal(t, ids[c.want], *triggered.JSON201.Tasks[0].ResourceID, name)
		require.Len(t, proposed.JSON200.Proposals, 1, name)
		assert.Equal(t, ids[c.want], proposed.JSON200.Proposals[0].ResourceID, name)
	}
	selected := env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{exact}})
	require.Len(t, selected, 1)
	assert.Equal(t, map[string]string{"architecture": "arm64"}, selected[0].Resource.ExtraIdentity)

	// By id a sibling is named without knowing how it differs.
	byID := env.query(env.admin, odgv2.QueryFindingsRequest{ResourceIds: []int64{ids[0], ids[2]}})
	require.Len(t, byID, 2)
	assert.ElementsMatch(t, []int64{ids[0], ids[2]}, []int64{byID[0].ResourceID, byID[1].ResourceID})
	triggered, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: []int64{ids[0]}})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, triggered.StatusCode(), "%s", triggered.Body)
	require.Len(t, triggered.JSON201.Tasks, 1)
	assert.Equal(t, apiDigest(1), triggered.JSON201.Tasks[0].Digest)
	proposed, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{ResourceIds: []int64{ids[1], ids[0], 987654321}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, proposed.StatusCode(), "%s", proposed.Body)
	require.Len(t, proposed.JSON200.Proposals, 2, "an id that names nothing has no proposals")
	assert.Equal(t, []int64{ids[1], ids[0]}, []int64{proposed.JSON200.Proposals[0].ResourceID, proposed.JSON200.Proposals[1].ResourceID}, "in the order of the ids")
	unknown, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: []int64{987654321}})
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, unknown.StatusCode(), "%s", unknown.Body)
	// Selectors and ids of one request select what both select.
	assert.Empty(t, env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{exact}, ResourceIds: []int64{ids[0]}}))
	assert.Len(t, env.query(env.admin, odgv2.QueryFindingsRequest{Resources: []odgv2.UsageSelector{exact}, ResourceIds: []int64{ids[0], ids[1]}}), 1)

	rescoring := env.rescore(env.admin, "", odgv2.RescoringScopeArtefact, odgv2.RescoringResource{
		ComponentName: component, Name: "agent", ExtraIdentity: map[string]string{"architecture": "arm64", "version": "1.0.0"},
	}, "LOW")
	assert.Equal(t, odgv2.RescoringResource{
		ComponentName: component, Name: "agent", Kind: odgv2.RescoringResourceKindResource, ExtraIdentity: map[string]string{"architecture": "arm64"},
	}, rescoring.Resource, "the extra identity is kept without its version")
	byArchitecture := map[string]string{}
	for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
		byArchitecture[finding.Resource.ExtraIdentity["architecture"]] = finding.EffectiveSeverity
	}
	assert.Equal(t, map[string]string{"amd64": "CRITICAL", "arm64": "LOW", "": "CRITICAL"}, byArchitecture, "the rescoring is about the usage it names")

	listed, err := env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
	require.NoError(t, err)
	require.Len(t, listed.JSON200.Rescorings, 1)
	assert.Equal(t, rescoring, listed.JSON200.Rescorings[0])

	// What is listed can be given to `ocm scan --rescorings` as it is, and means the same
	// there.
	loaded, err := triage.LoadRescorings(bytes.NewReader(listed.Body))
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, rescoring.ID, loaded[0].ID)
	assert.Equal(t, "LOW", loaded[0].Severity)
	assert.Equal(t, triage.ScopeFor(arm, triage.ScopeArtefact), loaded[0].Scope)
	assert.True(t, loaded[0].Scope.Applies(arm))
	assert.False(t, loaded[0].Scope.Applies(amd))
}
