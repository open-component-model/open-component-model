package odgv2_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// fakeService implements the operations the tests below call, the way a handler of the
// service does: bodies decoded strictly with encoding/json/v2, answers encoded with the
// options of the repository. An operation it does not implement panics.
type fakeService struct {
	odgv2.ServerInterface

	t *testing.T
	// route is the pattern of the last request, query its raw query.
	route string
	query url.Values
	// tasks is what ListScanTasks was asked for.
	tasks odgv2.ListScanTasksParams
	// events is what ListEvents was asked for.
	events odgv2.ListEventsParams
}

func (f *fakeService) answer(w http.ResponseWriter, r *http.Request, status int, value any) {
	f.route, f.query = r.Pattern, r.URL.Query()
	data, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		f.t.Errorf("encoding the answer: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		f.t.Errorf("writing the answer: %v", err)
	}
}

func (f *fakeService) fail(w http.ResponseWriter, r *http.Request, status int, code odgv2.ErrorCode, message string) {
	f.answer(w, r, status, odgv2.Error{Error: odgv2.ErrorDetail{Code: code, Message: message}})
}

func (f *fakeService) PutScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID) {
	var request odgv2.PutScanPolicyRequest
	if err := json.UnmarshalRead(r.Body, &request, json.RejectUnknownMembers(true)); err != nil {
		f.fail(w, r, http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, err.Error())
		return
	}
	policy := odgv2.ScanPolicy{
		ID: id, Tenant: request.Tenant, Origin: request.Origin, Spec: request.Spec, Generation: 1,
		CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}
	f.answer(w, r, http.StatusOK, policy)
}

func (f *fakeService) ListScanTasks(w http.ResponseWriter, r *http.Request, params odgv2.ListScanTasksParams) {
	f.tasks = params
	f.answer(w, r, http.StatusOK, odgv2.ScanTaskList{Tasks: []odgv2.ScanTask{}, NextPageToken: "next"})
}

func (f *fakeService) ListEvents(w http.ResponseWriter, r *http.Request, params odgv2.ListEventsParams) {
	f.events = params
	f.answer(w, r, http.StatusOK, odgv2.EventList{Events: []odgv2.Event{}})
}

func (f *fakeService) GetArtifactSbom(w http.ResponseWriter, r *http.Request, digest string, _ odgv2.GetArtifactSbomParams) {
	if digest != "sha256:ab12" {
		f.fail(w, r, http.StatusNotFound, odgv2.ErrorCodeNotFound, "no artifact "+digest)
		return
	}
	f.answer(w, r, http.StatusOK, jsontext.Value(`{"bomFormat":"CycloneDX","components":[{"name":"openssl","version":"1.1.1"}]}`))
}

func (f *fakeService) GetOperation(w http.ResponseWriter, r *http.Request, _ int64) {
	f.fail(w, r, http.StatusNotFound, odgv2.ErrorCodeNotFound, "no operation")
}

func (f *fakeService) DeleteScanTask(w http.ResponseWriter, r *http.Request, _ odgv2.ScanTaskID) {
	f.route = r.Pattern
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeService) ActivateTriagePolicy(w http.ResponseWriter, r *http.Request, hash string) {
	f.answer(w, r, http.StatusAccepted, odgv2.OperationResult{Operation: odgv2.Operation{
		ID: 1, Kind: odgv2.OperationKindTriagePolicyActivation, Subject: hash, State: odgv2.OperationStatePending,
		Actor: "system", CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}})
}

// serve mounts the fake the way the service mounts its handlers and returns a generated
// client for it.
func serve(t *testing.T) (*fakeService, *odgv2.ClientWithResponses, string) {
	t.Helper()
	fake := &fakeService{t: t}
	handler := odgv2.HandlerWithOptions(fake, odgv2.StdHTTPServerOptions{
		BaseRouter: http.NewServeMux(),
		// What the generated code cannot bind (a path or query parameter of the wrong
		// type) is the handler's to answer; the default is a text/plain 400.
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			fake.fail(w, r, http.StatusBadRequest, odgv2.ErrorCodeInvalidArgument, err.Error())
		},
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := odgv2.NewClientWithResponses(server.URL, odgv2.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	return fake, client, server.URL
}

// TestClientAndServer: what the generated client sends, a handler reads with strict
// encoding/json/v2, and what a handler answers, the generated client reads: bodies with
// raw JSON, repeated and typed query parameters, path parameters, answers without body
// and errors.
func TestClientAndServer(t *testing.T) {
	t.Run("a scan policy is put with its raw repository specification", func(t *testing.T) {
		fake, client, _ := serve(t)
		repository := jsontext.Value(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`)
		spec := odgv2.ScanPolicySpec{
			Repository:     repository,
			Component:      "example.org/app",
			Versions:       odgv2.VersionSelector{Exact: []string{"1.1.0"}},
			Resources:      odgv2.ResourceSelector{Identities: []map[string]string{{"name": "image", "architecture": "amd64"}}},
			Recursive:      new(false),
			Mode:           odgv2.ScanModeSbom,
			Interval:       "1h30m",
			RescanInterval: "24h",
		}
		answer, err := client.PutScanPolicyWithResponse(t.Context(), "prod-eu-1.team-a.app", odgv2.PutScanPolicyRequest{
			Tenant: "prod-eu-1/team-a",
			Origin: odgv2.Origin{Cluster: "prod-eu-1", Namespace: "team-a", Name: "app"},
			Spec:   spec,
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, answer.StatusCode(), string(answer.Body))
		require.Equal(t, "PUT /api/v2/scan-policies/{id}", fake.route)

		policy := answer.JSON200
		require.NotNil(t, policy)
		require.Equal(t, "prod-eu-1.team-a.app", policy.ID)
		require.Equal(t, "prod-eu-1/team-a", policy.Tenant)
		require.Equal(t, odgv2.Origin{Cluster: "prod-eu-1", Namespace: "team-a", Name: "app"}, policy.Origin)
		require.JSONEq(t, string(repository), string(policy.Spec.Repository))
		policy.Spec.Repository = repository
		require.Equal(t, spec, policy.Spec)
		require.Nil(t, policy.LastExpandedAt)
		require.Nil(t, policy.Summary, "no summary before the first was computed")
	})

	t.Run("a body with a member the contract does not have is refused", func(t *testing.T) {
		_, client, _ := serve(t)
		answer, err := client.PutScanPolicyWithBodyWithResponse(t.Context(), "app", "application/json",
			strings.NewReader(`{"spec":{"repository":{},"component":"c","platform":"linux/amd64"}}`))
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, answer.StatusCode())
		require.NotNil(t, answer.JSON400)
		require.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.JSON400.Error.Code)
		require.Contains(t, answer.JSON400.Error.Message, `"platform"`)
	})

	t.Run("repeated and typed query parameters", func(t *testing.T) {
		fake, client, _ := serve(t)
		answer, err := client.ListScanTasksWithResponse(t.Context(), &odgv2.ListScanTasksParams{
			Scanner:   new("trivy"),
			Kind:      new(odgv2.TaskKindMatch),
			State:     &[]odgv2.TaskState{odgv2.TaskStateFailed, odgv2.TaskStatePending},
			Digest:    new("sha256:ab12"),
			PageSize:  new(500),
			PageToken: new("a b&c"),
		})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, answer.StatusCode(), string(answer.Body))
		require.Equal(t, url.Values{
			"scanner": {"trivy"}, "kind": {"match"}, "state": {"failed", "pending"},
			"digest": {"sha256:ab12"}, "page_size": {"500"}, "page_token": {"a b&c"},
		}, fake.query)
		require.Equal(t, []odgv2.TaskState{odgv2.TaskStateFailed, odgv2.TaskStatePending}, *fake.tasks.State)
		require.Equal(t, odgv2.TaskKindMatch, *fake.tasks.Kind)
		require.Equal(t, 500, *fake.tasks.PageSize)
		require.Equal(t, "next", answer.JSON200.NextPageToken)
		require.NotNil(t, answer.JSON200.Tasks, "a required array is there")
	})

	t.Run("a default of the document is not applied by the generated code", func(t *testing.T) {
		fake, client, _ := serve(t)
		_, err := client.ListScanTasksWithResponse(t.Context(), nil)
		require.NoError(t, err)
		require.Nil(t, fake.tasks.PageSize, "the handler applies the default of 50")
		require.Nil(t, fake.tasks.State)
	})

	t.Run("times and ids in the query", func(t *testing.T) {
		fake, client, _ := serve(t)
		from := time.Date(2026, 11, 27, 13, 0, 0, 0, time.FixedZone("", 3600))
		_, err := client.ListEventsWithResponse(t.Context(), &odgv2.ListEventsParams{
			Kind:       &[]string{"finding.resolved", "assessment.changed"},
			ResourceID: &[]int64{17, 18},
			FindingID:  new(int64(4711)),
			From:       &from,
		})
		require.NoError(t, err)
		require.Equal(t, []string{"finding.resolved", "assessment.changed"}, *fake.events.Kind)
		require.Equal(t, []int64{17, 18}, *fake.events.ResourceID)
		require.Equal(t, int64(4711), *fake.events.FindingID)
		require.True(t, from.Equal(*fake.events.From))
		require.Nil(t, fake.events.To)
	})

	t.Run("a digest in the path and a raw document as the answer", func(t *testing.T) {
		fake, client, _ := serve(t)
		answer, err := client.GetArtifactSbomWithResponse(t.Context(), "sha256:ab12", &odgv2.GetArtifactSbomParams{Platform: new("linux/arm64")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, answer.StatusCode(), string(answer.Body))
		require.Equal(t, "GET /api/v2/artifacts/{digest}/sbom", fake.route)
		require.Equal(t, url.Values{"platform": {"linux/arm64"}}, fake.query)
		require.NotNil(t, answer.JSON200)
		require.JSONEq(t, `{"bomFormat":"CycloneDX","components":[{"name":"openssl","version":"1.1.1"}]}`, string(*answer.JSON200))
	})

	t.Run("an error is read by its status", func(t *testing.T) {
		_, client, _ := serve(t)
		answer, err := client.GetOperationWithResponse(t.Context(), 42)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, answer.StatusCode())
		require.Nil(t, answer.JSON200)
		require.Equal(t, &odgv2.Error{Error: odgv2.ErrorDetail{Code: odgv2.ErrorCodeNotFound, Message: "no operation"}}, answer.JSON404)
	})

	t.Run("a path parameter of the wrong type reaches the error handler", func(t *testing.T) {
		_, _, base := serve(t)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v2/operations/first", nil)
		require.NoError(t, err)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, errors.Join(err, response.Body.Close()))
		require.Equal(t, http.StatusBadRequest, response.StatusCode)

		var answer odgv2.Error
		require.NoError(t, json.Unmarshal(body, &answer, json.RejectUnknownMembers(true)))
		require.Equal(t, odgv2.ErrorCodeInvalidArgument, answer.Error.Code)
		require.Contains(t, answer.Error.Message, "id")
	})

	t.Run("an answer without body", func(t *testing.T) {
		fake, client, _ := serve(t)
		answer, err := client.DeleteScanTaskWithResponse(t.Context(), 99)
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, answer.StatusCode())
		require.Equal(t, "DELETE /api/v2/scan-tasks/{id}", fake.route)
	})

	t.Run("an accepted operation", func(t *testing.T) {
		_, client, _ := serve(t)
		answer, err := client.ActivateTriagePolicyWithResponse(t.Context(), "e747d12bc278")
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, answer.StatusCode())
		require.NotNil(t, answer.JSON202)
		operation := answer.JSON202.Operation
		require.Equal(t, odgv2.OperationKindTriagePolicyActivation, operation.Kind)
		require.Equal(t, "e747d12bc278", operation.Subject)
		require.Nil(t, operation.Total)
		require.Nil(t, operation.StartedAt)
	})
}

// TestScannerContractTypes: a pushed report is the generated type of the scanner
// contract, not a copy of it. A resource is not: the service says whose it is, which a
// scanner is never told.
func TestScannerContractTypes(t *testing.T) {
	report := servicev1.ScanReport{Target: servicev1.TargetKindSbom, Results: []servicev1.PlatformResult{{Findings: []servicev1.Finding{}}}}
	ingest := odgv2.IngestScanReportRequest{Scanner: "blackduck", Digest: "sha256:ab12", Partial: new(true), Report: report}
	require.Equal(t, report, ingest.Report)

	resource := odgv2.Resource{Tenant: "prod-eu-1/team-a", ComponentName: "example.org/app", Name: "image", Type: "ociImage", Kind: odgv2.ResourceKindResource}
	finding := odgv2.Finding{Resource: resource}
	require.Equal(t, "prod-eu-1/team-a", finding.Resource.Tenant)
	tracked := odgv2.TrackedResource{Resource: resource}
	require.Equal(t, "ociImage", tracked.Resource.Type)

	selector := odgv2.UsageSelector{ComponentName: "example.org/app", Name: "image", Type: "ociImage"}
	request := odgv2.TriggerScansRequest{Resources: []odgv2.UsageSelector{selector}, Priority: odgv2.PriorityHigh}
	require.Nil(t, request.Resources[0].Tenant, "a selector that names no tenant means every visible one, which is not the empty tenant")
}
