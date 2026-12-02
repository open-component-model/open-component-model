package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	"ocm.software/open-component-model/bindings/go/scan"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// writerScanner is a stubScanner that writes assessments back, and declares it unless
// silent.
type writerScanner struct {
	stubScanner
	silent bool
	write  func(resource scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error)
	writes int
}

func (s *writerScanner) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	declared, err := s.stubScanner.Capabilities(ctx)
	declared.Writeback = !s.silent
	return declared, err
}

func (s *writerScanner) WriteAssessments(_ context.Context, resource scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
	s.writes++
	return s.write(resource, decisions)
}

const testDigest = "sha256:5ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57"

func testDecisions() []scan.AssessmentDecision {
	return []scan.AssessmentDecision{
		{
			Type:    scan.FindingTypeVulnerability,
			Data:    jsontext.Value(`{"cve":"CVE-2024-0001","package_name":"openssl","package_version":"1.1.1"}`),
			Status:  "NOT_AFFECTED",
			Comment: scan.WrittenAssessmentPrefix + " rescoring 7: not reachable",
		},
		{
			Type: scan.FindingTypeLicense,
			Data: jsontext.Value(`{"license":{"name":"Zlib"},"package_name":"zlib","package_version":"1.3"}`),
		},
	}
}

// put sends a hand-made request to write assessments and returns the status and the
// decoded error (zero for a success).
func put(t *testing.T, url string, body io.Reader) (int, servicev1.ErrorDetail, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url+"/v1/assessments", body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	rsp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer rsp.Body.Close()
	data, err := io.ReadAll(rsp.Body)
	require.NoError(t, err)
	require.Equal(t, "application/json", rsp.Header.Get("Content-Type"), "body: %s", data)
	if rsp.StatusCode == http.StatusOK {
		return rsp.StatusCode, servicev1.ErrorDetail{}, data
	}
	var wireError servicev1.Error
	require.NoError(t, json.Unmarshal(data, &wireError, json.RejectUnknownMembers(true)), "body: %s", data)
	return rsp.StatusCode, wireError.Error, data
}

func TestWriteAssessments(t *testing.T) {
	t.Run("a scanner that writes nothing back answers 404", func(t *testing.T) {
		for name, scanner := range map[string]scan.Scanner{
			"it has no writer":                   &stubScanner{},
			"it has one and does not declare it": &writerScanner{silent: true},
		} {
			t.Run(name, func(t *testing.T) {
				_, client, _ := serve(t, scanner, 1)
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
				require.ErrorIs(t, err, scan.ErrUnsupported)
				var answer *Error
				require.ErrorAs(t, err, &answer)
				require.Equal(t, http.StatusNotFound, answer.Status)
				require.Equal(t, CodeNotFound, answer.Code)
			})
		}
	})

	t.Run("capabilities say whether the scanner writes back", func(t *testing.T) {
		for _, silent := range []bool{false, true} {
			_, client, _ := serve(t, &writerScanner{silent: silent}, 1)
			declared, err := client.Capabilities(t.Context())
			require.NoError(t, err)
			require.Equal(t, !silent, declared.Writeback)
		}
		_, client, _ := serve(t, &stubScanner{}, 1)
		declared, err := client.Capabilities(t.Context())
		require.NoError(t, err)
		require.False(t, declared.Writeback)
	})

	usage := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64"}, Digest: testDigest, Kind: scan.KindSource,
	}
	for name, resource := range map[string]scan.Resource{
		"with a usage of the artifact": usage,
		"with nothing but the digest":  {Digest: testDigest},
	} {
		t.Run("decisions reach the scanner and its results the caller, "+name, func(t *testing.T) {
			var (
				gotResource  scan.Resource
				gotDecisions []scan.AssessmentDecision
			)
			results := []scan.AssessmentResult{
				{Outcome: scan.AssessmentWritten},
				{Outcome: scan.AssessmentNotFound, Message: "the source holds no such licence"},
			}
			scanner := &writerScanner{write: func(resource scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
				gotResource, gotDecisions = resource, decisions
				return results, nil
			}}
			_, client, _ := serve(t, scanner, 1)
			got, err := client.WriteAssessments(t.Context(), resource, testDecisions())
			require.NoError(t, err)
			require.Equal(t, results, got)
			require.Equal(t, resource, gotResource)
			require.Equal(t, testDecisions(), gotDecisions)
		})
	}

	t.Run("writing takes no place of a scan", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		scanner := &writerScanner{write: func(_ scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
			return make([]scan.AssessmentResult, len(decisions)), nil
		}}
		scanner.scan = func(_ context.Context, req scan.Request) (*scan.Report, error) {
			close(started)
			<-release
			return minimalReport(req.Target.Kind), nil
		}
		_, client, _ := serve(t, scanner, 1)
		done := make(chan error, 1)
		go func() {
			_, _, err := client.Scan(t.Context(), fileRequest([]byte("content")))
			done <- err
		}()
		t.Cleanup(func() {
			close(release)
			<-done
		})
		<-started
		_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
		// The zero outcome is none the contract knows: the scanner did run.
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusInternalServerError, answer.Status)
		require.Equal(t, 1, scanner.writes)
	})

	t.Run("errors of the scanner are answered as those of a scan", func(t *testing.T) {
		for status, writeErr := range map[int]error{
			http.StatusUnprocessableEntity: fmt.Errorf("no project for the digest: %w", scan.ErrUnsupported),
			http.StatusTooManyRequests:     fmt.Errorf("source: %w", scan.ErrBusy),
			http.StatusServiceUnavailable:  fmt.Errorf("source: %w", scan.ErrNotReady),
			http.StatusGatewayTimeout:      fmt.Errorf("source: %w", context.DeadlineExceeded),
			http.StatusInternalServerError: errors.New("source broke"),
		} {
			scanner := &writerScanner{write: func(scan.Resource, []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
				return nil, writeErr
			}}
			_, client, _ := serve(t, scanner, 1)
			_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, status, answer.Status)
			require.NotErrorIs(t, err, scan.ErrUnsupported, "only 404 says that the scanner writes nothing back")
			if status == http.StatusTooManyRequests {
				require.NotZero(t, answer.RetryAfter)
			}
		}
	})

	t.Run("a scanner that is not ready answers 503", func(t *testing.T) {
		scanner := &writerScanner{}
		scanner.capabilities = func() (scan.Capabilities, error) { return scan.Capabilities{}, errors.New("no connection yet") }
		_, client, _ := serve(t, scanner, 1)
		_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusServiceUnavailable, answer.Status)
		require.Equal(t, CodeNotReady, answer.Code)
		require.Zero(t, scanner.writes)
	})
}

// TestAssessmentResultsFollowTheDecisions: results that do not answer the decisions one
// by one would be recorded for the wrong findings. They are a failure where the scanner
// runs, and a broken answer where a scanner service of another making sends them.
func TestAssessmentResultsFollowTheDecisions(t *testing.T) {
	tests := []struct {
		name        string
		results     []scan.AssessmentResult
		wantMessage string
	}{
		{"fewer results than decisions", []scan.AssessmentResult{{Outcome: scan.AssessmentWritten}}, "1 results for 2 assessments"},
		{"more results than decisions", make([]scan.AssessmentResult, 3), "3 results for 2 assessments"},
		{"an outcome that does not exist", []scan.AssessmentResult{{Outcome: scan.AssessmentWritten}, {Outcome: "skipped"}}, `result 1: unknown outcome "skipped"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &writerScanner{write: func(scan.Resource, []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
				return tt.results, nil
			}}
			_, client, _ := serve(t, scanner, 1)
			_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, http.StatusInternalServerError, answer.Status)
			require.Contains(t, answer.Message, tt.wantMessage)

			body, err := plugins.MarshalJSON(toWireAssessmentResults(tt.results))
			require.NoError(t, err)
			_, err = answering(t, http.StatusOK, "application/json", string(body)).
				WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, testDecisions())
			require.ErrorContains(t, err, "the scanner answered with invalid results")
			require.ErrorContains(t, err, tt.wantMessage)
			require.NotErrorAs(t, err, &answer)
		})
	}

	t.Run("no results are an empty array on the wire, never null", func(t *testing.T) {
		body, err := plugins.MarshalJSON(toWireAssessmentResults(nil))
		require.NoError(t, err)
		require.JSONEq(t, `{"results":[]}`, string(body))
	})
}

func TestInvalidAssessmentRequests(t *testing.T) {
	scanner := &writerScanner{write: func(_ scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
		results := make([]scan.AssessmentResult, len(decisions))
		for i := range results {
			results[i].Outcome = scan.AssessmentUnchanged
		}
		return results, nil
	}}
	server, client, _ := serve(t, scanner, 1)

	const finding = `{"type":"finding/vulnerability","data":{"package_name":"a","package_version":"1","cve":"CVE-1"}}`
	one := `[{"finding":` + finding + `,"status":"NOT_AFFECTED"}]`
	many := "[" + strings.Repeat(`{"finding":`+finding+`,"status":""},`, MaxAssessments) + `{"finding":` + finding + `,"status":""}]`
	tests := []struct {
		name        string
		body        string
		wantMessage string
	}{
		{"not JSON", `digest=sha256:aa`, ""},
		{"no digest", `{"assessments":` + one + `}`, "the digest of the artifact is required"},
		{"no assessments", `{"digest":"sha256:aa"}`, "the request has no assessments"},
		{"an empty list of assessments", `{"digest":"sha256:aa","assessments":[]}`, "the request has no assessments"},
		{"more assessments than allowed", `{"digest":"sha256:aa","assessments":` + many + `}`, "at most 1000 are allowed"},
		{"a finding without type", `{"digest":"sha256:aa","assessments":[{"finding":{"data":{}},"status":""}]}`, "assessment 0: the finding has no type"},
		{"a finding without data", `{"digest":"sha256:aa","assessments":[{"finding":{"type":"finding/vulnerability"},"status":""}]}`, "is not a JSON object"},
		{"data that is no object", `{"digest":"sha256:aa","assessments":[{"finding":{"type":"finding/vulnerability","data":[1]},"status":""}]}`, "is not a JSON object"},
		{"a usage without a name", `{"digest":"sha256:aa","resource":{"type":"blob"},"assessments":` + one + `}`, "resource name and type are required"},
		{"a usage of a kind that does not exist", `{"digest":"sha256:aa","resource":{"name":"a","type":"blob","kind":"image"},"assessments":` + one + `}`, "unknown resource kind"},
		{"a usage of another artifact", `{"digest":"sha256:aa","resource":{"name":"a","type":"blob","digest":"sha256:bb"},"assessments":` + one + `}`, `the resource has the digest "sha256:bb", the request is for "sha256:aa"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, wireError, _ := put(t, server.URL, strings.NewReader(tt.body))
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, CodeInvalidArgument, wireError.Code)
			require.Contains(t, wireError.Message, tt.wantMessage)
		})
	}
	require.Zero(t, scanner.writes, "nothing of an invalid request reaches the scanner")

	t.Run("a request that is larger than allowed", func(t *testing.T) {
		body := io.MultiReader(strings.NewReader(`{"digest":"`), bytes.NewReader(bytes.Repeat([]byte("a"), MaxAssessmentsRequestSize)), strings.NewReader(`"}`))
		status, wireError, _ := put(t, server.URL, body)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, wireError.Message, "the request is larger than 8388608 bytes")
	})

	t.Run("members the scanner does not know are ignored", func(t *testing.T) {
		status, _, body := put(t, server.URL, strings.NewReader(
			`{"digest":"sha256:aa","reason":"x","assessments":[{"finding":`+finding+`,"status":"","author":"somebody"}]}`))
		require.Equal(t, http.StatusOK, status, "body: %s", body)
		require.JSONEq(t, `{"results":[{"result":"unchanged"}]}`, string(body))
	})

	t.Run("the client refuses what the scanner would refuse", func(t *testing.T) {
		writes := scanner.writes
		for want, call := range map[string]func() error{
			"the digest of the artifact is required": func() error {
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Name: "a", Type: "blob"}, testDecisions())
				return err
			},
			"the request has no assessments": func() error {
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, nil)
				return err
			},
			"at most 1000 are allowed": func() error {
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, make([]scan.AssessmentDecision, MaxAssessments+1))
				return err
			},
			"assessment 0: the finding has no type": func() error {
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest}, []scan.AssessmentDecision{{Data: jsontext.Value(`{}`)}})
				return err
			},
			"resource name and type are required": func() error {
				_, err := client.WriteAssessments(t.Context(), scan.Resource{Digest: testDigest, Name: "a"}, testDecisions())
				return err
			},
		} {
			err := call()
			require.ErrorContains(t, err, want)
			var answer *Error
			require.NotErrorAs(t, err, &answer, "the request was not sent")
		}
		require.Equal(t, writes, scanner.writes)
	})
}
