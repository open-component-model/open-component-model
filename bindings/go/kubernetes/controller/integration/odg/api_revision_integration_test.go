package odg_test

import (
	"net/http"
	"testing"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// apiOtherCVE is a second vulnerability of the tests, critical like apiCVE.
const apiOtherCVE = "CVE-2024-0002"

// twoCritical is the report of a scan that found apiCVE and apiOtherCVE; summary is the
// text the scanner has for the second.
func (e *apiEnv) twoCritical(summary string) *scan.Report {
	other := apiVulnerability(apiOtherCVE, 9.1)
	other.Summary = summary
	return e.apiReport(scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability(apiCVE, 9.8), other}})
}

// decide creates one rescoring of a vulnerability of openssl for a resource through the
// API, with scope single, and answers what the service said.
func (e *apiEnv) decide(resource odgv2.RescoringResource, cve, severity string, change func(*odgv2.NewRescoring)) *odgv2.CreateRescoringsResponse {
	e.t.Helper()
	rescoring := odgv2.NewRescoring{
		FindingType: string(scan.FindingTypeVulnerability),
		Subject:     []byte(`{"package_name":"openssl","cve":"` + cve + `"}`),
		Scope:       odgv2.RescoringScopeSingle,
		Resource:    resource,
		Severity:    severity,
		Comment:     "decided in a test",
	}
	if change != nil {
		change(&rescoring)
	}
	resp, err := e.admin.CreateRescoringsWithResponse(e.t.Context(), odgv2.CreateRescoringsRequest{Rescorings: []odgv2.NewRescoring{rescoring}})
	require.NoError(e.t, err)
	return resp
}

// decided is decide for a rescoring the service must accept.
func (e *apiEnv) decided(resource odgv2.RescoringResource, cve, severity string, change func(*odgv2.NewRescoring)) odgv2.Rescoring {
	e.t.Helper()
	resp := e.decide(resource, cve, severity, change)
	require.Equal(e.t, http.StatusCreated, resp.StatusCode(), "%s", resp.Body)
	require.Len(e.t, resp.JSON201.Rescorings, 1)
	return resp.JSON201.Rescorings[0]
}

// report reads the report of one resource of a policy.
func (e *apiEnv) report(policyID string, resourceID int64) odgv2.ResourceReport {
	e.t.Helper()
	resp, err := e.admin.GetResourceReportWithResponse(e.t.Context(), policyID, resourceID)
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusOK, resp.StatusCode(), "%s", resp.Body)
	return resp.JSON200.Report
}

// Test_Integration_ReportRevision pins what the revision of a resource report follows:
// every change a reader of the resource and its findings can see moves it, also one
// that leaves the counts and the worst severity of the report alone; a scan that
// reports what the scan before it reported, and work that is merely waiting, do not; and
// nothing that happens to another resource does.
func Test_Integration_ReportRevision(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	ids := env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1), apiResource(component, "1.0.0", "other", "1.0.0", 2))
	img, other := ids[0], ids[1]
	imgResource := odgv2.RescoringResource{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}
	artifact, err := env.store.GetArtifact(ctx, apiDigest(1))
	require.NoError(t, err)

	env.commit("trivy", 2, store.ScanKindContent, env.critical())
	untouched := env.report("app", other).Revision
	require.NotEmpty(t, untouched)

	// moved reads the report of img and requires that its revision is another one than
	// the one read before, and that the counts say what the step expects.
	last := env.report("app", img)
	require.NotEmpty(t, last.Revision)
	moved := func(t *testing.T, what string) odgv2.ResourceReport {
		t.Helper()
		now := env.report("app", img)
		require.NotEqual(t, last.Revision, now.Revision, "%s moves the revision", what)
		last = now
		return now
	}
	same := func(t *testing.T, what string) odgv2.ResourceReport {
		t.Helper()
		now := env.report("app", img)
		require.Equal(t, last.Revision, now.Revision, "%s leaves the revision as it is", what)
		return now
	}

	t.Run("a first scan and its findings", func(t *testing.T) {
		env.commit("trivy", 1, store.ScanKindContent, env.twoCritical("as first reported"))
		report := moved(t, "a first scan")
		assert.Equal(t, 2, report.Open)
		assert.Equal(t, "CRITICAL", report.WorstSeverity)
	})

	t.Run("a scan that reports the same", func(t *testing.T) {
		result := env.commit("trivy", 1, store.ScanKindMatch, env.twoCritical("as first reported"))
		require.True(t, result.Unchanged)
		report := same(t, "an unchanged re-match")
		// The scan is there to be read all the same.
		require.Len(t, report.Resource.LastScans, 1)
		assert.False(t, report.Resource.LastScans[0].FinishedAt.Before(last.Resource.LastScans[0].FinishedAt))
	})

	t.Run("a finding whose data changes and whose assessment does not", func(t *testing.T) {
		result := env.commit("trivy", 1, store.ScanKindMatch, env.twoCritical("the advisory says more now"))
		require.False(t, result.Unchanged)
		report := moved(t, "another text of a finding")
		assert.Equal(t, 2, report.Open)
		assert.Equal(t, "CRITICAL", report.WorstSeverity)
	})

	var high, deciding odgv2.Rescoring
	t.Run("a rescoring that changes neither the count nor the worst severity", func(t *testing.T) {
		before := last
		high = env.decided(imgResource, apiOtherCVE, "HIGH", nil)
		report := moved(t, "a rescoring")
		assert.Equal(t, before.Open, report.Open)
		assert.Equal(t, before.WorstSeverity, report.WorstSeverity)
		assert.Equal(t, before.EarliestDueDate, report.EarliestDueDate)
	})

	t.Run("another due date behind the earliest", func(t *testing.T) {
		before := last
		later := openapi_types.Date{Time: env.db.Now(t).AddDate(1, 0, 0)}
		env.decided(imgResource, apiOtherCVE, "HIGH", func(r *odgv2.NewRescoring) { r.DueDate = &later })
		report := moved(t, "a due date")
		assert.Equal(t, before.Open, report.Open)
		assert.Equal(t, before.EarliestDueDate, report.EarliestDueDate)
	})

	t.Run("a justification", func(t *testing.T) {
		env.decided(imgResource, apiOtherCVE, "NONE", nil)
		without := moved(t, "a rescoring to nothing")
		assert.Equal(t, 1, without.Open)

		deciding = env.decided(imgResource, apiOtherCVE, "NONE", func(r *odgv2.NewRescoring) {
			r.Justification = odgv2.JustificationVulnerableCodeNotPresent
		})
		with := moved(t, "a justification")
		assert.Equal(t, without.Open, with.Open)
		assert.Equal(t, without.WorstSeverity, with.WorstSeverity)
	})

	t.Run("a rescoring that is revoked moves it when it decided", func(t *testing.T) {
		env.revoke(high.ID)
		// The rescoring to HIGH was not the one in force: no assessment follows it, and
		// nothing a reader of the findings sees is another.
		same(t, "revoking a rescoring that decides nothing")

		env.revoke(deciding.ID)
		report := moved(t, "revoking the rescoring that decides")
		assert.Equal(t, 1, report.Open, "the rescoring to nothing without justification decides again")
	})

	t.Run("a finding changed without a report", func(t *testing.T) {
		_, _, err := env.store.UpsertFindings(ctx, []store.FindingUpload{{
			ArtifactID: artifact.ID, Datasource: "trivy", Type: scan.FindingTypeVulnerability,
			Data: map[string]any{
				"package_name": "openssl", "package_version": "1.1.1", "cve": apiCVE, "cvss_score": 9.8,
				"summary": "uploaded with another text",
			},
		}}, store.UpsertFindingsOptions{})
		require.NoError(t, err)
		report := moved(t, "an upload")
		assert.Equal(t, 1, report.Open)
	})

	t.Run("a task that waits and a task that failed", func(t *testing.T) {
		task, err := env.store.Enqueue(ctx, store.NewTask{
			Kind: store.TaskMatch, Scanner: "trivy", ArtifactID: artifact.ID, Priority: store.PriorityLow, Cause: store.CauseTrigger,
		})
		require.NoError(t, err)
		waiting := same(t, "a pending task")
		require.Len(t, waiting.Tasks, 1)

		claimed, err := env.store.Claim(ctx, "trivy", "worker", time.Minute, false)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, task.ID, claimed.ID)
		same(t, "a running task")

		require.NoError(t, env.store.Fail(ctx, task.ID, "worker", "the scanner gave up"))
		failed := moved(t, "a task that failed for good")
		require.Len(t, failed.Tasks, 1)
		assert.Equal(t, odgv2.TaskStateFailed, failed.Tasks[0].State)
	})

	t.Run("the outcome of a scan", func(t *testing.T) {
		_, err := env.store.RecordScan(ctx, store.ScanRecord{
			ArtifactID: artifact.ID, Scanner: "trivy", Kind: store.ScanKindMatch, Status: store.ScanFailed, Error: "the scanner gave up",
		})
		require.NoError(t, err)
		report := moved(t, "a failed scan")
		require.Len(t, report.Resource.LastScans, 1)
		assert.Equal(t, odgv2.ScanStatusFailed, report.Resource.LastScans[0].Status)
	})

	t.Run("a list answers the revisions a read answers", func(t *testing.T) {
		listed, err := env.admin.ListResourceReportsWithResponse(ctx, &odgv2.ListResourceReportsParams{PolicyID: new("app")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
		revisions := map[int64]string{}
		for _, report := range listed.JSON200.Reports {
			revisions[report.ResourceID] = report.Revision
		}
		assert.Equal(t, map[int64]string{img: last.Revision, other: untouched}, revisions,
			"and nothing that happened to one resource moved the revision of the other")
	})
}

// Test_Integration_Justification pins the justification of a rescoring from the request
// to the finding: it is accepted with a severity of value 0 only, kept with the
// rescoring, and answered with every finding the rescoring decides.
func Test_Integration_Justification(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()
	const component = "example.org/app"
	env.putPolicy("app", "", component, odgv2.Origin{})
	env.expand("app", "", apiResource(component, "1.0.0", "img", "1.0.0", 1))
	env.commit("trivy", 1, store.ScanKindContent, env.twoCritical("a vulnerability of the tests"))
	resource := odgv2.RescoringResource{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}
	justified := func(j odgv2.Justification) func(*odgv2.NewRescoring) {
		return func(r *odgv2.NewRescoring) { r.Justification = j }
	}

	t.Run("refused with a severity something is to be done about", func(t *testing.T) {
		for _, severity := range []string{"LOW", "CRITICAL"} {
			resp := env.decide(resource, apiCVE, severity, justified(odgv2.JustificationComponentNotPresent))
			require.Equal(t, http.StatusBadRequest, resp.StatusCode(), "%s", resp.Body)
			assert.Contains(t, resp.JSON400.Error.Message, "goes with a severity of value 0 only")
		}
		assert.Zero(t, env.count("rescorings"))
	})

	t.Run("refused when it is none of the five", func(t *testing.T) {
		resp := env.decide(resource, apiCVE, "NONE", justified("not_my_problem"))
		require.Equal(t, http.StatusBadRequest, resp.StatusCode(), "%s", resp.Body)
		assert.Contains(t, resp.JSON400.Error.Message, "justification")
		assert.Zero(t, env.count("rescorings"))
	})

	t.Run("kept and answered with the finding it decides", func(t *testing.T) {
		created := env.decided(resource, apiCVE, "NONE", justified(odgv2.JustificationVulnerableCodeNotInExecutePath))
		assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, created.Justification)
		assert.Equal(t, odgv2.RescoringOriginManual, created.Origin)

		listed, err := env.admin.ListRescoringsWithResponse(ctx, &odgv2.ListRescoringsParams{})
		require.NoError(t, err)
		require.Len(t, listed.JSON200.Rescorings, 1)
		assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, listed.JSON200.Rescorings[0].Justification)

		byCVE := map[string]odgv2.Finding{}
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			byCVE[finding.Key] = finding
		}
		require.Len(t, byCVE, 2)
		decided := byCVE["openssl|1.1.1|"+apiCVE]
		require.NotNil(t, decided.RescoringID)
		assert.Equal(t, created.ID, *decided.RescoringID)
		assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, decided.Justification)
		assert.Zero(t, decided.EffectiveSeverityValue)
		assert.Empty(t, byCVE["openssl|1.1.1|"+apiOtherCVE].Justification, "a finding no rescoring decides has none")

		// A rescoring without one says nothing, and the finding with it.
		plain := env.decided(resource, apiCVE, "NONE", nil)
		assert.Empty(t, plain.Justification)
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			assert.Empty(t, finding.Justification, finding.Key)
		}
		// Revoked, the one before it decides again, and its reason is back.
		env.revoke(plain.ID)
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app"}) {
			if finding.Key == decided.Key {
				assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, finding.Justification)
			}
		}
	})

	t.Run("answered for a past instant as well", func(t *testing.T) {
		at := env.db.Now(t).Add(time.Hour)
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: "app", AsOf: &at}) {
			if finding.Key == "openssl|1.1.1|"+apiCVE {
				assert.Equal(t, odgv2.JustificationVulnerableCodeNotInExecutePath, finding.Justification)
			}
		}
	})
}
