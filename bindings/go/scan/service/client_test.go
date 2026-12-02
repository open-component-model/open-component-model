package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/scan"
)

// answering returns a client for a scanner service that gives one answer to everything.
func answering(t *testing.T, status int, contentType, body string, header ...string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return clientFor(t, server.URL)
}

func TestClientSendsTheContract(t *testing.T) {
	type seen struct {
		userAgent, path, query string
	}
	var got []seen
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, seen{r.UserAgent(), r.Method + " " + r.URL.Path, r.URL.RawQuery})
		http.Error(w, "no", http.StatusTeapot)
	}))
	t.Cleanup(server.Close)
	// A base URL with a path: the scanner may sit behind a prefix.
	client := clientFor(t, server.URL+"/scanners/trivy")

	_, _ = client.Capabilities(t.Context())
	_, _, _ = client.Scan(t.Context(), fileRequest([]byte("content")))
	_, _, _ = client.Poll(t.Context(), "a/b")
	_, _, _ = client.Changes(t.Context(), "2026-11-27T10:30:00Z|x")
	_, _, _ = client.Changes(t.Context(), "")
	_, _ = client.WriteAssessments(t.Context(), scan.Resource{Digest: "sha256:aa"}, []scan.AssessmentDecision{{Type: "finding/x", Data: []byte(`{}`)}})
	require.Equal(t, []seen{
		{"ocm-odg-test", "GET /scanners/trivy/v1/capabilities", ""},
		{"ocm-odg-test", "POST /scanners/trivy/v1/scans", ""},
		{"ocm-odg-test", "GET /scanners/trivy/v1/scans/a/b", ""},
		{"ocm-odg-test", "GET /scanners/trivy/v1/changes", "cursor=2026-11-27T10%3A30%3A00Z%7Cx"},
		{"ocm-odg-test", "GET /scanners/trivy/v1/changes", ""},
		{"ocm-odg-test", "PUT /scanners/trivy/v1/assessments", ""},
	}, got)
}

func TestClientErrors(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		header      []string
		want        *Error
	}{
		{
			name:        "contract error",
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"busy","message":"later"}}`,
			header:      []string{"Retry-After", "7"},
			want:        &Error{Status: http.StatusTooManyRequests, Code: CodeBusy, Message: "later", RetryAfter: 7 * time.Second},
		},
		{
			name:        "contract error with charset and unknown members",
			status:      http.StatusInternalServerError,
			contentType: "application/json; charset=utf-8",
			body:        `{"error":{"code":"internal","message":"boom","trace":"x"},"extra":1}`,
			want:        &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "boom"},
		},
		{
			name:        "a proxy answers",
			status:      http.StatusBadGateway,
			contentType: "text/html",
			body:        " <h1>Bad Gateway</h1>\n",
			want:        &Error{Status: http.StatusBadGateway, Message: "<h1>Bad Gateway</h1>"},
		},
		{
			name:        "JSON of another shape",
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"message":"forbidden"}`,
			want:        &Error{Status: http.StatusForbidden, Message: `{"message":"forbidden"}`},
		},
		{
			name:   "no body, date as Retry-After",
			status: http.StatusServiceUnavailable,
			header: []string{"Retry-After", "Fri, 27 Nov 2026 10:30:00 GMT"},
			want:   &Error{Status: http.StatusServiceUnavailable},
		},
		{
			name:        "a success the contract does not know",
			status:      http.StatusNoContent,
			contentType: "application/json",
			want:        &Error{Status: http.StatusNoContent},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := answering(t, tt.status, tt.contentType, tt.body, tt.header...)
			var answer *Error

			_, err := client.Capabilities(t.Context())
			require.ErrorAs(t, err, &answer)
			require.Equal(t, tt.want, answer)

			_, _, err = client.Scan(t.Context(), fileRequest([]byte("content")))
			require.ErrorAs(t, err, &answer)
			require.Equal(t, tt.want, answer)

			_, _, err = client.Poll(t.Context(), "1")
			require.ErrorAs(t, err, &answer)
			require.Equal(t, tt.want, answer)

			_, _, err = client.Changes(t.Context(), "")
			require.ErrorAs(t, err, &answer)
			require.Equal(t, tt.want, answer)
		})
	}
}

func TestErrorText(t *testing.T) {
	require.Equal(t, "scanner answered 429 busy: later", (&Error{Status: 429, Code: CodeBusy, Message: "later"}).Error())
	require.Equal(t, "scanner answered 502: Bad Gateway", (&Error{Status: 502, Message: "Bad Gateway"}).Error())
	require.Equal(t, "scanner answered 503", (&Error{Status: 503}).Error())
}

func TestClientRejectsBrokenAnswers(t *testing.T) {
	const times = `"started_at":"2026-11-27T10:30:00Z","finished_at":"2026-11-27T10:30:01Z"`
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantMessage string
	}{
		{
			name:        "report that is not JSON",
			status:      http.StatusOK,
			contentType: "text/plain",
			body:        "ok",
			wantMessage: `content type "text/plain", not JSON`,
		},
		{
			name:        "truncated report",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[`,
			wantMessage: "decode the scanner's answer",
		},
		{
			name:        "unknown target kind",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"directory","results":[{"findings":[]}],` + times + `}`,
			wantMessage: `invalid report: unknown target kind "directory"`,
		},
		{
			name:        "no results",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[],` + times + `}`,
			wantMessage: "invalid report: report has no results",
		},
		{
			name:        "vulnerability without id",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"type":"finding/vulnerability","data":{"package_name":"openssl","package_version":"1"}}]}],` + times + `}`,
			wantMessage: "result 0: vulnerability 0: a vulnerability needs package_name, package_version and cve",
		},
		{
			name:        "vulnerability without package version",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"type":"finding/vulnerability","data":{"package_name":"openssl","cve":"CVE-1"}}]}],` + times + `}`,
			wantMessage: "result 0: vulnerability 0: a vulnerability needs package_name, package_version and cve",
		},
		{
			name:        "vulnerability without package name",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"type":"finding/vulnerability","data":{"package_version":"1","cve":"CVE-1"}}]}],` + times + `}`,
			wantMessage: "result 0: vulnerability 0: a vulnerability needs package_name, package_version and cve",
		},
		{
			name:        "vulnerability whose score is a string",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"type":"finding/vulnerability","data":{"package_name":"openssl","package_version":"1","cve":"CVE-1","cvss_score":"9.8"}}]}],` + times + `}`,
			wantMessage: "result 0: finding 0:",
		},
		{
			name:        "finding without type",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"data":{}}]}],` + times + `}`,
			wantMessage: "result 0: finding 0: finding has no type",
		},
		{
			name:        "finding data that is not an object",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[{"type":"finding/license","data":["MIT"]}]}],` + times + `}`,
			wantMessage: `data of a finding of type "finding/license" is not a JSON object`,
		},
		{
			name:        "unknown sbom format",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[],"sbom":{"format":"syft","document":{}}}],` + times + `}`,
			wantMessage: `result 0: unknown sbom format "syft"`,
		},
		{
			name:        "sbom without document",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"target":"file","results":[{"findings":[],"sbom":{"format":"spdx"}}],` + times + `}`,
			wantMessage: "result 0: sbom document is not a JSON object",
		},
		{
			name:        "accepted without id",
			status:      http.StatusAccepted,
			contentType: "application/json",
			body:        `{"retry_after_seconds":5}`,
			wantMessage: "accepted the scan without an id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := answering(t, tt.status, tt.contentType, tt.body)

			report, accepted, err := client.Scan(t.Context(), fileRequest([]byte("content")))
			require.ErrorContains(t, err, tt.wantMessage)
			require.Nil(t, report)
			require.Nil(t, accepted)
			var answer *Error
			require.NotErrorAs(t, err, &answer, "a broken answer is not an answer of the contract")
			require.NotErrorIs(t, err, ErrNoAnswer, "a complete answer that is broken stays broken when asked again")

			_, _, err = client.Poll(t.Context(), "1")
			require.ErrorContains(t, err, tt.wantMessage)
			require.NotErrorIs(t, err, ErrNoAnswer)
		})
	}

	t.Run("capabilities without name", func(t *testing.T) {
		client := answering(t, http.StatusOK, "application/json", `{"version":"1","finding_types":[]}`)
		_, err := client.Capabilities(t.Context())
		require.ErrorContains(t, err, "capabilities have no name")
	})
}

func TestClientToleratesUnknownMembers(t *testing.T) {
	client := answering(t, http.StatusOK, "application/json", `{
		"target": "file",
		"new_member": {"a": 1},
		"results": [{
			"platform": "linux/amd64",
			"new_member": true,
			"findings": [{
				"type": "finding/vulnerability",
				"data": {"package_name": "openssl", "package_version": "1.1.1", "cve": "CVE-2024-0001", "cvss_score": 0, "epss": 0.5}
			}]
		}],
		"started_at": "2026-11-27T11:30:00+01:00",
		"finished_at": "2026-11-27T11:30:01+01:00"
	}`)
	report, _, err := client.Scan(t.Context(), fileRequest([]byte("content")))
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Len(t, report.Results[0].Vulnerabilities, 1)
	vulnerability := report.Results[0].Vulnerabilities[0]
	require.NotNil(t, vulnerability.CVSSScore, "a score of 0 is a score")
	require.Zero(t, *vulnerability.CVSSScore)
	require.True(t, report.StartedAt.Equal(testTime))
	require.True(t, report.DBUpdatedAt.IsZero())
}

func TestClientAccepted(t *testing.T) {
	client := answering(t, http.StatusAccepted, "application/json", `{"id":"scan-7","retry_after_seconds":15}`)

	report, accepted, err := client.Scan(t.Context(), fileRequest([]byte("content")))
	require.NoError(t, err)
	require.Nil(t, report)
	require.Equal(t, &Accepted{ID: "scan-7", RetryAfter: 15 * time.Second}, accepted)

	report, accepted, err = client.Poll(t.Context(), "scan-7")
	require.NoError(t, err)
	require.Nil(t, report)
	require.Equal(t, &Accepted{ID: "scan-7", RetryAfter: 15 * time.Second}, accepted)
}

func TestClientValidatesTheRequest(t *testing.T) {
	// A server that fails the test when it is reached.
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("an invalid request must not be sent")
	}))
	t.Cleanup(server.Close)
	client := clientFor(t, server.URL)
	content := fileRequest([]byte("content")).Target.Parts[0]

	tests := []struct {
		name        string
		request     scan.Request
		wantMessage string
	}{
		{
			name:        "no resource name",
			request:     scan.Request{Resource: scan.Resource{Type: "blob"}, Target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{content}}},
			wantMessage: "resource name and type are required",
		},
		{
			name:        "unknown resource kind",
			request:     scan.Request{Resource: scan.Resource{Name: "app", Type: "blob", Kind: "binary"}, Target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{content}}},
			wantMessage: `unknown resource kind "binary"`,
		},
		{
			name:        "unknown kind",
			request:     scan.Request{Resource: scan.Resource{Name: "app", Type: "blob"}, Target: scan.Target{Kind: "directory", Parts: []scan.Part{content}}},
			wantMessage: `unknown target kind "directory"`,
		},
		{
			name:        "no parts",
			request:     scan.Request{Resource: scan.Resource{Name: "app", Type: "blob"}, Target: scan.Target{Kind: scan.TargetKindSBOM}},
			wantMessage: "target has no parts",
		},
		{
			name:        "two parts for a layout",
			request:     scan.Request{Resource: scan.Resource{Name: "app", Type: "blob"}, Target: scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{content, content}}},
			wantMessage: `a target of kind "oci_layout" has exactly one part, got 2`,
		},
		{
			name:        "part without content",
			request:     scan.Request{Resource: scan.Resource{Name: "app", Type: "blob"}, Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{content, {Platform: "linux/arm64"}}}},
			wantMessage: "target part 1 has no content",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := client.Scan(t.Context(), tt.request)
			require.ErrorContains(t, err, tt.wantMessage)
		})
	}
}

func TestClientReportsContentThatCannotBeRead(t *testing.T) {
	scanner := &stubScanner{}
	// More slots than scans: the handler notices a broken upload on its own time and
	// holds the slot until then.
	_, client, dir := serve(t, scanner, 4)
	broken := errors.New("registry connection lost")

	t.Run("on open", func(t *testing.T) {
		request := fileRequest(nil)
		request.Target.Parts[0].Content = blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return nil, broken })
		_, _, err := client.Scan(t.Context(), request)
		require.ErrorIs(t, err, broken)
		require.ErrorIs(t, err, ErrContent)
		require.NotErrorIs(t, err, ErrNoAnswer, "the scanner is not what failed")
		require.ErrorContains(t, err, "target part 0")
	})
	t.Run("half way", func(t *testing.T) {
		request := fileRequest(nil)
		request.Target.Parts[0].Content = blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(io.LimitReader(&repeatReader{block: []byte("0123456789")}, 1<<20), &failingReader{broken})), nil
		})
		_, _, err := client.Scan(t.Context(), request)
		require.ErrorIs(t, err, broken)
		require.ErrorIs(t, err, ErrContent)
		require.NotErrorIs(t, err, ErrNoAnswer)
	})
	t.Run("breaks off", func(t *testing.T) {
		// A download that ends early says so with io.ErrUnexpectedEOF. It must not be
		// uploaded as if it were complete.
		request := fileRequest(nil)
		request.Target.Parts[0].Content = blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(strings.NewReader("half of the content"), &failingReader{io.ErrUnexpectedEOF})), nil
		})
		_, _, err := client.Scan(t.Context(), request)
		require.ErrorIs(t, err, ErrContent)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})
	t.Run("on close", func(t *testing.T) {
		request := fileRequest(nil)
		request.Target.Parts[0].Content = blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
			return closeFails{strings.NewReader("content"), broken}, nil
		})
		_, _, err := client.Scan(t.Context(), request)
		require.ErrorIs(t, err, ErrContent)
		require.ErrorIs(t, err, broken)
	})

	require.Zero(t, scanner.scans.Load(), "a broken upload never reaches the scanner")
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(dir)
		return err == nil && len(entries) == 0
	}, 10*time.Second, 10*time.Millisecond, "the upload directory of a broken upload is removed")
}

type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

type closeFails struct {
	io.Reader
	err error
}

func (c closeFails) Close() error { return c.err }

// TestNoAnswer covers what ErrNoAnswer stands for: nothing came back, asking again is safe.
func TestNoAnswer(t *testing.T) {
	// call runs each of the four requests of a client.
	calls := map[string]func(ctx context.Context, client *Client) error{
		"capabilities": func(ctx context.Context, client *Client) error {
			_, err := client.Capabilities(ctx)
			return err
		},
		"scan": func(ctx context.Context, client *Client) error {
			_, _, err := client.Scan(ctx, fileRequest(bytes.Repeat([]byte("content"), 100_000)))
			return err
		},
		"poll": func(ctx context.Context, client *Client) error {
			_, _, err := client.Poll(ctx, "1")
			return err
		},
		"changes": func(ctx context.Context, client *Client) error {
			_, _, err := client.Changes(ctx, "cursor")
			return err
		},
	}
	requireNoAnswer := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorIs(t, err, ErrNoAnswer)
		var answer *Error
		require.NotErrorAs(t, err, &answer)
		require.NotErrorIs(t, err, ErrContent)
		var transport *url.Error
		require.ErrorAs(t, err, &transport, "the cause stays in the chain")
	}

	t.Run("nobody listens", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		client := clientFor(t, server.URL)
		server.Close()
		for name, call := range calls {
			t.Run(name, func(t *testing.T) { requireNoAnswer(t, call(t.Context(), client)) })
		}
	})
	t.Run("connection closed in the middle of the request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Some of the upload is read, then the connection is dropped without an answer.
			_, _ = io.CopyN(io.Discard, r.Body, 1000)
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = connection.Close()
		}))
		t.Cleanup(server.Close)
		client := clientFor(t, server.URL)
		for name, call := range calls {
			t.Run(name, func(t *testing.T) { requireNoAnswer(t, call(t.Context(), client)) })
		}
	})
	t.Run("answer breaks off", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			connection, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			// A complete header and the start of a body that promises more.
			_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n" + `{"target":"file","results":[{"findings":[`)
			_ = buffered.Flush()
			_ = connection.Close()
		}))
		t.Cleanup(server.Close)
		client := clientFor(t, server.URL)
		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				err := call(t.Context(), client)
				require.ErrorIs(t, err, ErrNoAnswer)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			})
		}
	})
	t.Run("the client's own timeout", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		client, err := NewClient(server.URL, &http.Client{Timeout: 100 * time.Millisecond})
		require.NoError(t, err)
		// The caller's context is alive: the request can be repeated.
		requireNoAnswer(t, calls["capabilities"](t.Context(), client))
	})

	// What is not "no answer".
	t.Run("the caller's deadline", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-release
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		client := clientFor(t, server.URL)
		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				err := call(ctx, client)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, ErrNoAnswer, "the caller gave up; whether to ask again is the caller's call")
			})
		}
	})
	t.Run("the caller's deadline while the answer arrives", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"target":"file","results":[`)
			w.(http.Flusher).Flush()
			<-release
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		client := clientFor(t, server.URL)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		err := calls["scan"](ctx, client)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrNoAnswer)
	})
	t.Run("an answer of the scanner", func(t *testing.T) {
		client := answering(t, http.StatusTooManyRequests, "application/json", `{"error":{"code":"busy","message":"later"}}`)
		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				err := call(t.Context(), client)
				var answer *Error
				require.ErrorAs(t, err, &answer)
				require.Equal(t, http.StatusTooManyRequests, answer.Status)
				require.NotErrorIs(t, err, ErrNoAnswer)
			})
		}
	})
}

func TestAnswerSizeIsBounded(t *testing.T) {
	report := `{"target":"file","results":[{"findings":[],"sbom":{"format":"spdx","document":{"padding":"` + strings.Repeat("x", 4000) + `"}}}],` +
		`"started_at":"2026-11-27T10:30:00Z","finished_at":"2026-11-27T10:30:01Z"}`
	client := answering(t, http.StatusOK, "application/json", report)

	for _, limit := range []int64{int64(len(report)), int64(len(report)) + 1, MaxAnswerSize} {
		client.maxAnswerSize = limit
		_, _, err := client.Poll(t.Context(), "1")
		require.NoError(t, err, limit)
	}
	for _, limit := range []int64{int64(len(report)) - 1, 1000, 1} {
		client.maxAnswerSize = limit
		_, _, err := client.Poll(t.Context(), "1")
		require.ErrorContains(t, err, fmt.Sprintf("the scanner's answer is larger than %d bytes", limit))
		require.NotErrorIs(t, err, ErrNoAnswer)
		var answer *Error
		require.NotErrorAs(t, err, &answer)
	}

	fresh, err := NewClient("http://scanner:8080", http.DefaultClient)
	require.NoError(t, err)
	require.EqualValues(t, 1<<30, fresh.maxAnswerSize)
}

// stalledBlob is content whose reader delivers a little and then nothing until released.
type stalledBlob struct {
	reading chan struct{} // closed when the reader stalls
	release chan struct{} // closed to let the reader go on
	closed  chan struct{} // closed when the reader is closed
}

func newStalledBlob() *stalledBlob {
	return &stalledBlob{reading: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
}

func (b *stalledBlob) ReadCloser() (io.ReadCloser, error) { return &stalledReader{blob: b}, nil }

type stalledReader struct {
	blob  *stalledBlob
	reads int
}

func (r *stalledReader) Read(p []byte) (int, error) {
	r.reads++
	switch r.reads {
	case 1:
		return copy(p, "the first bytes"), nil
	case 2:
		close(r.blob.reading)
		<-r.blob.release
		return 0, io.EOF
	default:
		return 0, io.EOF
	}
}

func (r *stalledReader) Close() error {
	close(r.blob.closed)
	return nil
}

// TestScanEndsWhileContentStalls: content that stops delivering must not hold a scan the
// caller has given up, nor one the scanner has answered.
func TestScanEndsWhileContentStalls(t *testing.T) {
	requireReturns := func(t *testing.T, done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("Scan did not return while the content stalled")
			return nil
		}
	}
	requireClosed := func(t *testing.T, content *stalledBlob) {
		t.Helper()
		close(content.release)
		select {
		case <-content.closed:
		case <-time.After(10 * time.Second):
			t.Fatal("the content was not closed once its read returned")
		}
	}
	// requireStalled waits until the content has stalled. A scan that ends before it
	// got that far fails the test instead of leaving it waiting.
	requireStalled := func(t *testing.T, content *stalledBlob, done <-chan error) {
		t.Helper()
		select {
		case <-content.reading:
		case err := <-done:
			t.Fatalf("Scan returned before the content stalled: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the content was never read")
		}
	}

	t.Run("caller cancels", func(t *testing.T) {
		scanner := &stubScanner{}
		_, client, _ := serve(t, scanner, 4)
		content := newStalledBlob()
		request := fileRequest(nil)
		request.Target.Parts[0].Content = content

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, _, err := client.Scan(ctx, request)
			done <- err
		}()
		requireStalled(t, content, done)
		cancel()

		err := requireReturns(t, done)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrNoAnswer)
		require.NotErrorIs(t, err, ErrContent)
		require.Zero(t, scanner.scans.Load())
		requireClosed(t, content)
	})
	t.Run("scanner answers first", func(t *testing.T) {
		// The scanner is not ready and says so without reading the upload, at the moment
		// the content has stalled: answered any earlier, the client may end the upload
		// before it has asked the content for anything, and nothing would have stalled.
		content := newStalledBlob()
		scanner := &stubScanner{capabilities: func() (scan.Capabilities, error) {
			select {
			case <-content.reading:
			case <-time.After(10 * time.Second):
			}
			return scan.Capabilities{}, errors.New("starting")
		}}
		_, client, _ := serve(t, scanner, 4)
		request := fileRequest(nil)
		request.Target.Parts[0].Content = content

		done := make(chan error, 1)
		go func() {
			_, _, err := client.Scan(t.Context(), request)
			done <- err
		}()
		requireStalled(t, content, done)

		err := requireReturns(t, done)
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusServiceUnavailable, answer.Status)
		requireClosed(t, content)
	})
}

func TestNewClientRejectsABrokenURL(t *testing.T) {
	for _, baseURL := range []string{"", "://", "scanner:8080", "ftp://scanner", "http://", "http://scanner:8080/%zz", "/v1"} {
		client, err := NewClient(baseURL, http.DefaultClient)
		require.Error(t, err, baseURL)
		require.Nil(t, client)
		require.NotErrorIs(t, err, ErrNoAnswer, "asking again would not help")
	}
	for _, baseURL := range []string{"http://scanner:8080", "https://scanner.example.org/prefix/", "http://[::1]:8080"} {
		_, err := NewClient(baseURL, nil)
		require.NoError(t, err, baseURL)
	}
}
