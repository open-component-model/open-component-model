package odg_test

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Test_Integration_TriagePolicy pins what the API does about triage policies: it lists
// them, and an activation creates the operation and nothing else. Assessments change
// only when the operation is run, which the scheduler does in a service and the test
// does here through the store; the state as of before stays readable.
func Test_Integration_TriagePolicy(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1), apiResource(component, "1.1.0", "img", "1.1.0", 2))
	env.commit("trivy", 1, store.ScanKindContent, env.critical())
	env.commit("trivy", 2, store.ScanKindContent, env.critical())

	listed, err := env.admin.ListTriagePoliciesWithResponse(ctx)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
	require.Len(t, listed.JSON200.Policies, 1)
	inForce := listed.JSON200.Policies[0]
	require.True(t, inForce.Active)
	require.NotNil(t, inForce.ActivatedAt)

	// Another policy is proposed, as a process with another triage.config does.
	findings := triage.DefaultConfig()
	stricter(findings)
	proposed, err := triage.NewPolicy(findings, nil)
	require.NoError(t, err)
	created, err := env.store.ProposeTriagePolicy(ctx, proposed)
	require.NoError(t, err)
	require.True(t, created)

	// dueAfter returns the days the findings of the policy are given, and the triage
	// policy they are assessed under.
	dueAfter := func(findings []odgv2.Finding) (days []int, hashes map[string]bool) {
		hashes = map[string]bool{}
		for _, finding := range findings {
			require.NotNil(t, finding.DueDate)
			days = append(days, int(finding.DueDate.Sub(finding.DiscoveredAt.Time)/(24*time.Hour)))
			hashes[finding.TriagePolicy] = true
		}
		return days, hashes
	}
	query := odgv2.QueryFindingsRequest{PolicyID: "app"}

	t.Run("a proposed policy is listed and changes nothing", func(t *testing.T) {
		listed, err := env.admin.ListTriagePoliciesWithResponse(ctx)
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Policies, 2)
		assert.Equal(t, inForce, listed.JSON200.Policies[0], "oldest first")
		assert.Equal(t, proposed.Hash, listed.JSON200.Policies[1].Hash)
		assert.False(t, listed.JSON200.Policies[1].Active)
		assert.Nil(t, listed.JSON200.Policies[1].ActivatedAt)

		days, hashes := dueAfter(env.query(env.admin, query))
		assert.Equal(t, []int{30, 30}, days)
		assert.Equal(t, map[string]bool{inForce.Hash: true}, hashes)
	})

	before := env.backdate()
	var operation odgv2.Operation

	t.Run("an activation is an operation, and the API does not run it", func(t *testing.T) {
		unknown, err := env.admin.ActivateTriagePolicyWithResponse(ctx, strings.Repeat("0", 64))
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, unknown.StatusCode(), "%s", unknown.Body)
		assert.Equal(t, odgv2.ErrorCodeNotFound, unknown.JSON404.Error.Code)

		accepted, err := env.admin.ActivateTriagePolicyWithResponse(ctx, proposed.Hash)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, accepted.StatusCode(), "%s", accepted.Body)
		operation = accepted.JSON202.Operation
		assert.Equal(t, odgv2.OperationKindTriagePolicyActivation, operation.Kind)
		assert.Equal(t, proposed.Hash, operation.Subject)
		assert.Equal(t, odgv2.OperationStatePending, operation.State)
		assert.Equal(t, "anonymous", operation.Actor)
		assert.Zero(t, operation.Processed)
		assert.Nil(t, operation.StartedAt)
		assert.Nil(t, operation.FinishedAt)

		second, err := env.admin.ActivateTriagePolicyWithResponse(ctx, proposed.Hash)
		require.NoError(t, err)
		require.Equal(t, http.StatusConflict, second.StatusCode(), "%s", second.Body)
		assert.Equal(t, odgv2.ErrorCodeConflict, second.JSON409.Error.Code)

		read, err := env.admin.GetOperationWithResponse(ctx, operation.ID)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, read.StatusCode(), "%s", read.Body)
		assert.Equal(t, operation, read.JSON200.Operation)

		pending, err := env.admin.ListOperationsWithResponse(ctx, &odgv2.ListOperationsParams{
			Kind:  &[]odgv2.OperationKind{odgv2.OperationKindTriagePolicyActivation},
			State: &[]odgv2.OperationState{odgv2.OperationStatePending},
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, pending.StatusCode(), "%s", pending.Body)
		require.Len(t, pending.JSON200.Operations, 1)
		assert.Equal(t, operation, pending.JSON200.Operations[0])
		waves, err := env.admin.ListOperationsWithResponse(ctx, &odgv2.ListOperationsParams{
			Kind: &[]odgv2.OperationKind{odgv2.OperationKindRematchWave},
		})
		require.NoError(t, err)
		assert.Empty(t, waves.JSON200.Operations)

		days, hashes := dueAfter(env.query(env.admin, query))
		assert.Equal(t, []int{30, 30}, days, "nothing is assessed before the operation runs")
		assert.Equal(t, map[string]bool{inForce.Hash: true}, hashes)
		listed, err := env.admin.ListTriagePoliciesWithResponse(ctx)
		require.NoError(t, err)
		assert.True(t, listed.JSON200.Policies[0].Active, "the old policy is still in force")
	})

	t.Run("once the operation ran, everything is assessed under the new policy", func(t *testing.T) {
		claimed, err := env.store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "test", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, operation.ID, claimed.ID)
		require.NoError(t, env.store.RunActivation(ctx, claimed, store.ActivationOptions{}))

		read, err := env.admin.GetOperationWithResponse(ctx, operation.ID)
		require.NoError(t, err)
		done := read.JSON200.Operation
		assert.Equal(t, odgv2.OperationStateSucceeded, done.State)
		require.NotNil(t, done.Total)
		assert.EqualValues(t, 2, *done.Total)
		assert.EqualValues(t, 2, done.Processed)
		assert.NotNil(t, done.StartedAt)
		assert.NotNil(t, done.FinishedAt)

		days, hashes := dueAfter(env.query(env.admin, query))
		assert.Equal(t, []int{10, 10}, days)
		assert.Equal(t, map[string]bool{proposed.Hash: true}, hashes)

		listed, err := env.admin.ListTriagePoliciesWithResponse(ctx)
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Policies, 2)
		assert.False(t, listed.JSON200.Policies[0].Active)
		assert.True(t, listed.JSON200.Policies[1].Active)

		changes, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventAssessmentChanged}})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, changes.StatusCode(), "%s", changes.Body)
		byPolicy := 0
		for _, event := range changes.JSON200.Events {
			var data struct {
				Cause string `json:"cause"`
			}
			require.NoError(t, json.Unmarshal(event.Data, &data))
			if data.Cause == string(store.AssessPolicy) {
				byPolicy++
			}
		}
		assert.Equal(t, 2, byPolicy)
		// What happened since the instant before: the first policy was put in force when
		// the service started, an hour ago by now.
		activated, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{
			Kind: &[]string{store.EventTriagePolicyActivated, store.EventOperationCreated, store.EventOperationFinished},
			From: &before,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, activated.StatusCode(), "%s", activated.Body)
		assert.Len(t, activated.JSON200.Events, 3)

		days, hashes = dueAfter(env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", AsOf: &before}))
		assert.Equal(t, []int{30, 30}, days, "as of before the activation the old due dates stand")
		assert.Equal(t, map[string]bool{inForce.Hash: true}, hashes)

		again, err := env.admin.ActivateTriagePolicyWithResponse(ctx, proposed.Hash)
		require.NoError(t, err)
		assert.Equal(t, http.StatusAccepted, again.StatusCode(), "the policy in force may be activated again: %s", again.Body)
		all, err := env.admin.ListOperationsWithResponse(ctx, &odgv2.ListOperationsParams{})
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(all.JSON200.Operations), 2)
		assert.Equal(t, again.JSON202.Operation.ID, all.JSON200.Operations[0].ID, "newest first")
	})
}

// Test_Integration_APIExternalAssessment pins how a finding shows what its own source
// says about it: the status, what the triage policy takes it to mean, and whether it
// decides the effective severity. A rescoring wins over it, and it never reaches the
// finding another scanner reports for the same vulnerability.
func Test_Integration_APIExternalAssessment(t *testing.T) {
	vulnerabilities := []scan.FindingType{scan.FindingTypeVulnerability}
	env := startAPI(t, apiWithScanners(
		apiScanner{name: "trivy", types: vulnerabilities},
		apiScanner{name: "blackduck", types: vulnerabilities, sbomFrom: "trivy", feed: true},
	))
	ctx := t.Context()
	const component, second = "example.org/app", "CVE-2024-0002"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	env.commit("trivy", 1, store.ScanKindContent, env.apiReport(scan.PlatformResult{
		Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8), apiVulnerability(second, 9.8)},
	}))

	// Black Duck reads the stored SBOM and reports both vulnerabilities with what it
	// holds about them: a person said the first does not affect the artifact, its
	// automation ignored the second.
	decided := env.db.Now(t).Add(-24 * time.Hour).Truncate(time.Second)
	notAffected, ignored := apiVulnerability(apiCVE, 9.8), apiVulnerability(second, 9.8)
	notAffected.Assessment = &scan.SourceAssessment{Status: "NOT_AFFECTED", Comment: "not reachable", UpdatedAt: decided, Raw: []byte(`{"remediationStatus":"NOT_AFFECTED"}`)}
	ignored.Assessment = &scan.SourceAssessment{Status: "IGNORED", Comment: "BDSA Auto-remediated: fixed upstream", Automated: true}
	env.commit("blackduck", 1, store.ScanKindMatch, env.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{notAffected, ignored}}))

	// find returns the finding of a datasource for a vulnerability.
	find := func(datasource, cve string) odgv2.Finding {
		t.Helper()
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{datasource}}) {
			if strings.HasSuffix(finding.Key, cve) {
				return finding
			}
		}
		require.FailNow(t, "no finding of "+datasource+" for "+cve)
		return odgv2.Finding{}
	}

	t.Run("an accepted assessment of the source decides, an automated suppression is only shown", func(t *testing.T) {
		accepted := find("blackduck", apiCVE)
		require.NotNil(t, accepted.ExternalAssessment)
		external := *accepted.ExternalAssessment
		assert.Equal(t, "blackduck", external.Source)
		assert.Equal(t, "NOT_AFFECTED", external.Status)
		assert.Equal(t, odgv2.ExternalMeaningNotAffected, external.Meaning)
		assert.Equal(t, "not reachable", external.Comment)
		assert.False(t, external.Automated)
		assert.True(t, external.Applied)
		require.NotNil(t, external.SourceUpdatedAt)
		assert.True(t, decided.Equal(*external.SourceUpdatedAt))
		assert.False(t, external.ObservedAt.IsZero())
		assert.Equal(t, 0, accepted.EffectiveSeverityValue)
		assert.Equal(t, "CRITICAL", accepted.Severity)
		assert.Nil(t, accepted.DueDate)
		assert.Nil(t, accepted.RescoringID)

		shown := find("blackduck", second)
		require.NotNil(t, shown.ExternalAssessment)
		assert.Equal(t, "IGNORED", shown.ExternalAssessment.Status)
		assert.Equal(t, odgv2.ExternalMeaningSuppressed, shown.ExternalAssessment.Meaning)
		assert.True(t, shown.ExternalAssessment.Automated)
		assert.False(t, shown.ExternalAssessment.Applied)
		assert.Nil(t, shown.ExternalAssessment.SourceUpdatedAt)
		assert.Equal(t, 8, shown.EffectiveSeverityValue)

		other := find("trivy", apiCVE)
		assert.Nil(t, other.ExternalAssessment, "what Black Duck says is about its own finding")
		assert.Equal(t, 8, other.EffectiveSeverityValue)

		raw := env.do("", http.MethodPost, "/api/v2/findings/query", `{"policy_id":"app","datasources":["trivy"]}`)
		require.Equal(t, http.StatusOK, raw.Status)
		assert.Contains(t, string(raw.Body), `"external_assessment":null`, "a required member that is absent is null")

		changes, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventExternalAssessmentChanged}})
		require.NoError(t, err)
		assert.Len(t, changes.JSON200.Events, 2)
	})

	t.Run("a rescoring wins over what the source says", func(t *testing.T) {
		rescoring := env.rescore(env.admin, "", odgv2.RescoringScopeGlobal, odgv2.RescoringResource{}, "MEDIUM")
		rescored := find("blackduck", apiCVE)
		assert.Equal(t, "MEDIUM", rescored.EffectiveSeverity)
		require.NotNil(t, rescored.RescoringID)
		assert.Equal(t, rescoring.ID, *rescored.RescoringID)
		require.NotNil(t, rescored.ExternalAssessment)
		assert.False(t, rescored.ExternalAssessment.Applied, "it is still shown, and no longer decides")
		assert.Equal(t, odgv2.ExternalMeaningNotAffected, rescored.ExternalAssessment.Meaning)
		assert.Equal(t, "MEDIUM", find("trivy", apiCVE).EffectiveSeverity, "one rescoring is about the finding of every scanner")
	})

	t.Run("the scanners say who announces changes and when the feed was read", func(t *testing.T) {
		scanners := func() map[string]odgv2.Scanner {
			listed, err := env.admin.ListScannersWithResponse(ctx)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
			require.Len(t, listed.JSON200.Scanners, 2)
			assert.Equal(t, "trivy", listed.JSON200.Scanners[0].Name, "in the order of the configuration")
			return map[string]odgv2.Scanner{"trivy": listed.JSON200.Scanners[0], "blackduck": listed.JSON200.Scanners[1]}
		}
		before := scanners()
		assert.True(t, before["blackduck"].Healthy)
		assert.True(t, before["blackduck"].ChangeFeed)
		assert.Equal(t, "trivy", before["blackduck"].SbomFrom)
		assert.Equal(t, []string{"sbom"}, before["blackduck"].TargetKinds)
		assert.Equal(t, []string{"finding/vulnerability"}, before["blackduck"].FindingTypes)
		assert.Equal(t, "1.0.0", before["blackduck"].Version)
		assert.NotNil(t, before["blackduck"].CheckedAt)
		assert.NotNil(t, before["blackduck"].SucceededAt)
		assert.Nil(t, before["blackduck"].ChangeFeedCheckedAt, "the feed was never read")
		assert.False(t, before["trivy"].ChangeFeed)
		assert.Empty(t, before["trivy"].SbomFrom)

		_, err := env.store.SetScannerCursor(ctx, "blackduck", "", "cursor-1")
		require.NoError(t, err)
		_, err = env.store.SetScannerCursor(ctx, "trivy", "", "cursor-1")
		require.NoError(t, err)
		after := scanners()
		assert.NotNil(t, after["blackduck"].ChangeFeedCheckedAt)
		assert.Nil(t, after["trivy"].ChangeFeedCheckedAt, "a scanner without a feed has no time it was read")
	})
}

// Test_Integration_APIPlatforms pins what the API shows of an artifact of several
// platforms: a finding names the platforms it was reported for, a scan the platforms it
// covered, and an SBOM is read per platform.
func Test_Integration_APIPlatforms(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component, onArm = "example.org/app", "CVE-2024-0002"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	both := func(amd, arm []scan.VulnerabilityFinding) *scan.Report {
		return env.apiReport(
			scan.PlatformResult{Platform: "linux/amd64", Vulnerabilities: amd, SBOM: &scan.SBOM{Format: "cyclonedx", Document: []byte(`{"bomFormat":"CycloneDX","serialNumber":"amd64"}`)}},
			scan.PlatformResult{Platform: "linux/arm64", Vulnerabilities: arm, SBOM: &scan.SBOM{Format: "cyclonedx", Document: []byte(`{"bomFormat":"CycloneDX","serialNumber":"arm64"}`)}},
		)
	}
	everywhere, armOnly := apiVulnerability(apiCVE, 9.8), apiVulnerability(onArm, 7.5)
	env.commit("trivy", 1, store.ScanKindContent, both([]scan.VulnerabilityFinding{everywhere}, []scan.VulnerabilityFinding{everywhere, armOnly}))

	platforms := func() map[string][]string {
		result := map[string][]string{}
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			result[finding.Key] = finding.Platforms
		}
		return result
	}
	assert.Equal(t, map[string][]string{
		"openssl|1.1.1|" + apiCVE: {"linux/amd64", "linux/arm64"},
		"openssl|1.1.1|" + onArm:  {"linux/arm64"},
	}, platforms())

	resources, err := env.admin.ListResourcesWithResponse(ctx, &odgv2.ListResourcesParams{PolicyID: new("app")})
	require.NoError(t, err)
	require.Len(t, resources.JSON200.Resources, 1)
	require.Len(t, resources.JSON200.Resources[0].LastScans, 1)
	assert.Equal(t, []string{"linux/amd64", "linux/arm64"}, resources.JSON200.Resources[0].LastScans[0].Platforms)

	t.Run("an SBOM is read per platform", func(t *testing.T) {
		path := "/api/v2/artifacts/" + apiDigest(1) + "/sbom"
		ambiguous := env.do("", http.MethodGet, path, "")
		require.Equal(t, http.StatusBadRequest, ambiguous.Status, "%s", ambiguous.Body)
		assert.Equal(t, odgv2.ErrorCodeInvalidArgument, ambiguous.code(t))
		assert.Contains(t, string(ambiguous.Body), "linux/amd64, linux/arm64", "the answer names the platforms there are")

		arm := env.do("", http.MethodGet, path+"?platform=linux/arm64&source=trivy", "")
		require.Equal(t, http.StatusOK, arm.Status, "%s", arm.Body)
		assert.JSONEq(t, `{"bomFormat":"CycloneDX","serialNumber":"arm64"}`, string(arm.Body))

		for _, missing := range []string{"?platform=linux/s390x", "?source=grype", "?source=ocm&platform=linux/arm64"} {
			answer := env.do("", http.MethodGet, path+missing, "")
			require.Equal(t, http.StatusNotFound, answer.Status, "%s: %s", missing, answer.Body)
			assert.Equal(t, odgv2.ErrorCodeNotFound, answer.code(t))
		}
	})

	t.Run("the same report again writes a scan and nothing else", func(t *testing.T) {
		events, findings := env.count("events"), env.count("findings")
		result := env.commit("trivy", 1, store.ScanKindContent, both([]scan.VulnerabilityFinding{everywhere}, []scan.VulnerabilityFinding{everywhere, armOnly}))
		require.True(t, result.Unchanged)
		assert.Equal(t, events, env.count("events"))
		assert.Equal(t, findings, env.count("findings"))
		scans, err := env.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Scanner: new("trivy")})
		require.NoError(t, err)
		require.Len(t, scans.JSON200.Scans, 2)
		assert.Equal(t, []string{"linux/amd64", "linux/arm64"}, scans.JSON200.Scans[0].Platforms)
		assert.Equal(t, apiDigest(1), scans.JSON200.Scans[0].Digest)
		assert.Equal(t, "oci_layout", scans.JSON200.Scans[0].Target)
		assert.Equal(t, "1.0.0", scans.JSON200.Scans[0].ScannerVersion)
		assert.NotNil(t, scans.JSON200.Scans[0].DBUpdatedAt)
	})

	t.Run("a platform that no longer reports a finding leaves it open for the others", func(t *testing.T) {
		env.commit("trivy", 1, store.ScanKindContent, both([]scan.VulnerabilityFinding{everywhere}, []scan.VulnerabilityFinding{armOnly}))
		assert.Equal(t, map[string][]string{
			"openssl|1.1.1|" + apiCVE: {"linux/amd64"},
			"openssl|1.1.1|" + onArm:  {"linux/arm64"},
		}, platforms())
		changed, err := env.admin.ListEventsWithResponse(ctx, &odgv2.ListEventsParams{Kind: &[]string{store.EventFindingChanged}})
		require.NoError(t, err)
		require.Len(t, changed.JSON200.Events, 1)
		assert.Contains(t, string(changed.JSON200.Events[0].Data), "linux/arm64", "the event keeps the platforms it had")
	})
}

// Test_Integration_APIScanners pins what several scanners on one inventory look like
// through the API: the same vulnerability is one finding per datasource, one rescoring
// is about all of them, findings of another type are assessed by the configuration of
// that type, and a scan that is asked for goes to every scanner that scans the resource.
func Test_Integration_APIScanners(t *testing.T) {
	vulnerabilities, licences := []scan.FindingType{scan.FindingTypeVulnerability}, []scan.FindingType{scan.FindingTypeLicense}
	env := startAPI(t,
		apiWithScanners(
			apiScanner{name: "trivy", types: vulnerabilities},
			apiScanner{name: "grype", types: vulnerabilities},
			apiScanner{name: "license", types: licences, sbomFrom: "trivy"},
		),
		apiWithEntries(apiTriageEntry(t, `
- type: finding/license
  categorisations:
    - {id: NONE, display_name: None, value: 0, rescoring: manual}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 0, rescoring: manual, selector: {license_names: ["GPL-.*"]}}
`)))
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	env.commit("trivy", 1, store.ScanKindContent, env.critical())
	env.commit("grype", 1, store.ScanKindContent, env.critical())

	t.Run("a scan that is asked for goes to every scanner that scans the resource", func(t *testing.T) {
		triggered, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{
			Resources: []odgv2.UsageSelector{{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Type: "ociImage"}},
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, triggered.StatusCode(), "%s", triggered.Body)
		kinds := map[string]odgv2.TaskKind{}
		for _, task := range triggered.JSON201.Tasks {
			kinds[task.Scanner] = task.Kind
			assert.Equal(t, odgv2.PriorityCritical, task.Priority, "the default priority")
			assert.Equal(t, odgv2.TaskCauseTrigger, task.Cause)
			assert.Equal(t, odgv2.TaskStatePending, task.State)
			assert.Equal(t, apiDigest(1), task.Digest)
			assert.Equal(t, odgv2.ScanModeBinary, task.Mode)
			// A task of an artifact shows a resource of the caller that is the artifact.
			require.NotNil(t, task.Resource)
			require.NotNil(t, task.ResourceID)
			assert.Equal(t, "img", task.Resource.Name)
			assert.Equal(t, apiDigest(1), task.Resource.Digest)
		}
		assert.Equal(t, map[string]odgv2.TaskKind{
			"trivy": odgv2.TaskKindMatch, "grype": odgv2.TaskKindMatch, "license": odgv2.TaskKindContent,
		}, kinds, "a scanner that scanned the artifact matches again, one that never did scans the content")

		// Asking again asks for nothing new.
		again, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{
			Resources: []odgv2.UsageSelector{{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Type: "ociImage"}},
			Scanners:  []string{"grype"},
			Priority:  odgv2.PriorityLow,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, again.StatusCode(), "%s", again.Body)
		require.Len(t, again.JSON201.Tasks, 1)
		assert.Equal(t, odgv2.PriorityCritical, again.JSON201.Tasks[0].Priority, "the higher priority wins")
		assert.EqualValues(t, 3, env.count("scan_tasks"))

		listed, err := env.admin.ListScannersWithResponse(ctx)
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Scanners, 3)
		for _, scanner := range listed.JSON200.Scanners {
			assert.EqualValues(t, 1, scanner.Pending, scanner.Name)
			assert.Zero(t, scanner.Running+scanner.Waiting+scanner.Failed, scanner.Name)
		}
		reports, err := env.admin.ListResourceReportsWithResponse(ctx, &odgv2.ListResourceReportsParams{PolicyID: new("app")})
		require.NoError(t, err)
		require.Len(t, reports.JSON200.Reports, 1)
		assert.Len(t, reports.JSON200.Reports[0].Tasks, 3)
		assert.Len(t, reports.JSON200.Reports[0].Resource.LastScans, 2)
	})

	t.Run("the same vulnerability is one finding per scanner, and one rescoring is about both", func(t *testing.T) {
		findings := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"})
		require.Len(t, findings, 2)
		datasources := map[string]string{}
		for _, finding := range findings {
			datasources[finding.Datasource] = finding.EffectiveSeverity
			assert.Equal(t, "openssl|1.1.1|"+apiCVE, finding.Key)
		}
		assert.Equal(t, map[string]string{"trivy": "CRITICAL", "grype": "CRITICAL"}, datasources)
		assert.NotEqual(t, findings[0].ID, findings[1].ID)

		env.rescore(env.admin, "", odgv2.RescoringScopeArtefact, odgv2.RescoringResource{ComponentName: component, Name: "img"}, "MEDIUM")
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			assert.Equal(t, "MEDIUM", finding.EffectiveSeverity, finding.Datasource)
		}

		// Both findings are what one rescoring would be about: one proposal.
		proposals, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{
			Resources: []odgv2.UsageSelector{{Name: "img", Type: "ociImage"}},
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, proposals.StatusCode(), "%s", proposals.Body)
		require.Len(t, proposals.JSON200.Proposals, 1)
		assert.Equal(t, "MEDIUM", proposals.JSON200.Proposals[0].ProposedSeverity)
	})

	t.Run("licences are stored as facts and assessed by the configuration of their type", func(t *testing.T) {
		licence := func(name string) scan.Finding {
			return scan.Finding{Type: scan.FindingTypeLicense, Data: []byte(`{"package_name":"busybox","package_version":"1.36","license":{"name":"` + name + `"}}`)}
		}
		report := env.apiReport(scan.PlatformResult{Other: []scan.Finding{licence("GPL-2.0-only"), licence("MIT")}})
		env.commit("license", 1, store.ScanKindMatch, report, licences...)
		assert.EqualValues(t, 2, env.count("findings WHERE type = 'finding/license'"), "both licences are facts of the artifact")

		found := env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Types: []string{string(scan.FindingTypeLicense)}})
		require.Len(t, found, 1, "only the licence the policy has a categorisation for is reported")
		assert.Equal(t, "license", found[0].Datasource)
		assert.Equal(t, "BLOCKER", found[0].EffectiveSeverity)
		assert.Equal(t, 16, found[0].EffectiveSeverityValue)
		assert.Contains(t, string(found[0].Data), "GPL-2.0-only")

		assert.Len(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}), 3)
		proposals, err := env.admin.ProposeRescoringsWithResponse(ctx, odgv2.ProposeRescoringsRequest{
			Resources: []odgv2.UsageSelector{{Name: "img", Type: "ociImage"}},
			Types:     []string{string(scan.FindingTypeLicense)},
		})
		require.NoError(t, err)
		require.Len(t, proposals.JSON200.Proposals, 1)
		assert.Equal(t, string(scan.FindingTypeLicense), proposals.JSON200.Proposals[0].FindingType)
		assert.Equal(t, []string{"1.36"}, proposals.JSON200.Proposals[0].PackageVersions)
	})

	t.Run("a scanner pushes a report for an artifact it knows", func(t *testing.T) {
		// The scan finished after everything that was committed before, whatever the
		// clock of the database does meanwhile.
		finished := env.db.Now(t).Add(time.Minute)
		wire := `{"target":"sbom","started_at":"` + finished.Add(-time.Second).Format(time.RFC3339) + `","finished_at":"` +
			finished.Format(time.RFC3339) + `","results":[{"platform":"","findings":[` +
			`{"type":"finding/vulnerability","data":{"package_name":"zlib","package_version":"1.3","cve":"CVE-2024-0009","cvss_score":7.5}}]}]}`
		pushed := env.do("", http.MethodPost, "/api/v2/scan-reports", `{"scanner":"grype","digest":"`+apiDigest(1)+`","partial":true,"report":`+wire+`}`)
		require.Equal(t, http.StatusAccepted, pushed.Status, "%s", pushed.Body)
		assert.Empty(t, pushed.Body)

		keys := map[string]bool{}
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{"grype"}}) {
			keys[finding.Key] = true
		}
		assert.Equal(t, map[string]bool{"openssl|1.1.1|" + apiCVE: true, "zlib|1.3|CVE-2024-0009": true}, keys,
			"a partial report adds and resolves nothing")
		scans, err := env.admin.ListScansWithResponse(ctx, &odgv2.ListScansParams{Scanner: new("grype")})
		require.NoError(t, err)
		require.Len(t, scans.JSON200.Scans, 2)
		assert.Equal(t, odgv2.ScanKindPush, scans.JSON200.Scans[0].Kind)
		assert.Empty(t, scans.JSON200.Scans[0].Cause)

		// A report that is not partial says everything the scanner knows.
		complete := env.do("", http.MethodPost, "/api/v2/scan-reports", `{"scanner":"grype","digest":"`+apiDigest(1)+`","report":`+wire+`}`)
		require.Equal(t, http.StatusAccepted, complete.Status, "%s", complete.Body)
		assert.Len(t, env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", Datasources: []string{"grype"}}), 1)

		for name, c := range map[string]struct {
			body   string
			status int
		}{
			"a scanner nobody configured":            {`{"scanner":"mallory","digest":"` + apiDigest(1) + `","report":` + wire + `}`, http.StatusBadRequest},
			"an artifact nobody tracks":              {`{"scanner":"grype","digest":"` + apiDigest(99) + `","report":` + wire + `}`, http.StatusNotFound},
			"a finding type the scanner never named": {`{"scanner":"license","digest":"` + apiDigest(1) + `","report":` + wire + `}`, http.StatusBadRequest},
			"a report that breaks the contract":      {`{"scanner":"grype","digest":"` + apiDigest(1) + `","report":{"target":"sbom","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:00:01Z","results":[]}}`, http.StatusBadRequest},
		} {
			answer := env.do("", http.MethodPost, "/api/v2/scan-reports", c.body)
			assert.Equal(t, c.status, answer.Status, "%s: %s", name, answer.Body)
		}
	})
}
