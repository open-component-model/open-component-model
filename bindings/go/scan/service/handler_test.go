package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
)

const validRequest = `{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{}]}}`

func TestScanRoundTrip(t *testing.T) {
	type received struct {
		resource  scan.Resource
		kind      scan.TargetKind
		platforms []string
		mediaType []string
		blobType  []string
		content   [][]byte
		inDir     bool
	}
	var (
		got received
		dir string
	)
	scanner := &stubScanner{scan: func(_ context.Context, req scan.Request) (*scan.Report, error) {
		got = received{resource: req.Resource, kind: req.Target.Kind, inDir: true}
		for _, part := range req.Target.Parts {
			got.platforms = append(got.platforms, part.Platform)
			got.mediaType = append(got.mediaType, part.MediaType)
			mediaType, _ := part.Content.(blob.MediaTypeAware).MediaType()
			got.blobType = append(got.blobType, mediaType)
			got.content = append(got.content, readContent(t, part.Content))
		}
		uploads, err := filepath.Glob(filepath.Join(dir, "scan-*", "part-*"))
		if err != nil || len(uploads) != len(req.Target.Parts) {
			got.inDir = false
		}
		return fullReport(), nil
	}}
	_, client, dir := serve(t, scanner, 1)

	amd64 := bytes.Repeat([]byte(`{"bomFormat":"CycloneDX"}`), 10_000)
	arm64 := []byte(`{"spdxVersion":"SPDX-2.3"}`)
	request := scan.Request{
		Resource: scan.Resource{
			ComponentName:    "example.org/app",
			ComponentVersion: "1.0.0",
			Name:             "image",
			Version:          "1.0.0",
			Type:             "ociImage",
			ExtraIdentity:    map[string]string{"flavour": "slim"},
			Digest:           "sha256:2222222222222222222222222222222222222222222222222222222222222222",
			Kind:             scan.KindSource,
		},
		Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{
			{Platform: "linux/amd64", MediaType: repository.MediaTypeCycloneDXJSON, Content: direct.NewFromBytes(amd64)},
			{Platform: "linux/arm64", MediaType: repository.MediaTypeSPDXJSON, Content: direct.NewFromBytes(arm64)},
		}},
	}

	report, accepted, err := client.Scan(t.Context(), request)
	require.NoError(t, err)
	require.Nil(t, accepted)

	// What the scanner was given.
	require.Equal(t, request.Resource, got.resource)
	require.Equal(t, scan.TargetKindSBOM, got.kind)
	require.Equal(t, []string{"linux/amd64", "linux/arm64"}, got.platforms)
	require.Equal(t, []string{repository.MediaTypeCycloneDXJSON, repository.MediaTypeSPDXJSON}, got.mediaType)
	require.Equal(t, got.mediaType, got.blobType, "the content blobs carry the media types of their parts")
	require.Equal(t, [][]byte{amd64, arm64}, got.content)
	require.True(t, got.inDir, "content parts are files in the upload directory while the scan runs")

	// What the caller gets back: the report, unchanged.
	require.Equal(t, fullReport(), report)
	requireEmptyDir(t, dir)
}

func TestScanBusy(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	scanner := &stubScanner{scan: func(_ context.Context, req scan.Request) (*scan.Report, error) {
		entered <- struct{}{}
		<-release
		return minimalReport(req.Target.Kind), nil
	}}
	server, client, dir := serve(t, scanner, 1)

	first := make(chan error, 1)
	go func() {
		_, _, err := client.Scan(context.WithoutCancel(t.Context()), fileRequest([]byte("first")))
		first <- err
	}()
	<-entered

	// The scanner is full: a second scan is refused without its 32 MiB being read.
	started := time.Now()
	_, _, err := client.Scan(t.Context(), scan.Request{
		Resource: scan.Resource{Name: "app", Type: "blob"},
		Target:   scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: generatedBlob(32 << 20)}}},
	})
	var answer *Error
	require.ErrorAs(t, err, &answer)
	require.Equal(t, http.StatusTooManyRequests, answer.Status)
	require.Equal(t, CodeBusy, answer.Code)
	require.Equal(t, RetryAfterSeconds*time.Second, answer.RetryAfter)
	require.Less(t, time.Since(started), 10*time.Second)

	status, header, wireError := upload(t, server.URL, rawPart{partRequest, []byte(validRequest)}, rawPart{partContent, []byte("x")})
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Equal(t, "30", header.Get("Retry-After"))
	require.Equal(t, CodeBusy, wireError.Code)

	close(release)
	require.NoError(t, <-first)
	require.EqualValues(t, 1, scanner.scans.Load(), "refused scans never reach the scanner")

	// The slot is free again.
	_, _, err = client.Scan(t.Context(), fileRequest([]byte("third")))
	require.NoError(t, err)
	require.EqualValues(t, 2, scanner.scans.Load())
	requireEmptyDir(t, dir)
}

// TestSlotIsFreeWhenTheAnswerArrives guards the order in which a scan ends: a caller
// that scans one target after the other must never be told the scanner is busy with the
// scan it just got the answer to.
func TestSlotIsFreeWhenTheAnswerArrives(t *testing.T) {
	// A report larger than any buffer on the way: its first bytes reach the caller while
	// the handler is still writing.
	large := fullReport()
	large.Results[0].SBOM.Document = []byte(`{"padding":"` + strings.Repeat("x", 1<<20) + `"}`)
	scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) { return large, nil }}
	_, client, dir := serve(t, scanner, 1)

	for i := range 50 {
		_, _, err := client.Scan(t.Context(), fileRequest([]byte("content")))
		require.NoError(t, err, "scan %d", i)
		requireEmptyDir(t, dir)
	}
}

func TestScanFailures(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		report      *scan.Report
		wantStatus  int
		wantCode    string
		wantMessage string
		wantRetry   time.Duration
	}{
		{
			name:        "unsupported",
			err:         fmt.Errorf("%w: no java", scan.ErrUnsupported),
			wantStatus:  http.StatusUnprocessableEntity,
			wantCode:    CodeUnsupported,
			wantMessage: "unsupported by the scanner: no java",
		},
		{
			name:        "busy",
			err:         fmt.Errorf("%w: rate limited upstream", scan.ErrBusy),
			wantStatus:  http.StatusTooManyRequests,
			wantCode:    CodeBusy,
			wantMessage: "scanner is busy: rate limited upstream",
			wantRetry:   RetryAfterSeconds * time.Second,
		},
		{
			name:        "deadline",
			err:         fmt.Errorf("trivy: %w", context.DeadlineExceeded),
			wantStatus:  http.StatusGatewayTimeout,
			wantCode:    CodeTimeout,
			wantMessage: "trivy: context deadline exceeded",
		},
		{
			name:        "tool killed at its deadline",
			err:         fmt.Errorf("unit 1: %w", &scan.ToolError{Stderr: "partial output", Err: context.DeadlineExceeded}),
			wantStatus:  http.StatusGatewayTimeout,
			wantCode:    CodeTimeout,
			wantMessage: "unit 1: scan tool failed: context deadline exceeded: partial output",
		},
		{
			name:        "tool error answers with what the tool wrote",
			err:         fmt.Errorf("unit 1: %w", scan.NewToolError(errors.New("exit status 1"), []byte("FATAL\tdb corrupted\n"))),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: "FATAL\tdb corrupted",
		},
		{
			name:        "tool error without output",
			err:         scan.NewToolError(errors.New("signal: killed"), nil),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: "scan tool failed: signal: killed",
		},
		{
			name:        "any other error",
			err:         errors.New("boom"),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: "boom",
		},
		{
			name:        "report without results",
			report:      &scan.Report{Target: scan.TargetKindFile},
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: "the scanner returned an invalid report: report has no results",
		},
		{
			name:        "no report",
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: "the scanner returned an invalid report: no report",
		},
		{
			name: "finding that is not an object",
			report: &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{{
				Other: []scan.Finding{{Type: "finding/license", Data: []byte(`"MIT"`)}},
			}}},
			wantStatus:  http.StatusInternalServerError,
			wantCode:    CodeInternal,
			wantMessage: `the scanner returned an invalid report: result 0: finding 0: data of a finding of type "finding/license" is not a JSON object`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &stubScanner{scan: func(context.Context, scan.Request) (*scan.Report, error) {
				return tt.report, tt.err
			}}
			_, client, dir := serve(t, scanner, 1)

			report, accepted, err := client.Scan(t.Context(), fileRequest([]byte("content")))
			require.Nil(t, report)
			require.Nil(t, accepted)
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, &Error{Status: tt.wantStatus, Code: tt.wantCode, Message: tt.wantMessage, RetryAfter: tt.wantRetry}, answer)
			requireEmptyDir(t, dir)
		})
	}
}

func TestNotReady(t *testing.T) {
	scanner := &feedScanner{
		stubScanner: stubScanner{capabilities: func() (scan.Capabilities, error) {
			return scan.Capabilities{}, errors.New("vulnerability database is not downloaded yet")
		}},
		changes: func(string) ([]string, string, error) { return nil, "", errors.New("must not be called") },
	}
	_, client, dir := serve(t, scanner, 1)
	want := &Error{Status: http.StatusServiceUnavailable, Code: CodeNotReady, Message: "vulnerability database is not downloaded yet"}

	var answer *Error
	_, err := client.Capabilities(t.Context())
	require.ErrorAs(t, err, &answer)
	require.Equal(t, want, answer)

	_, _, err = client.Scan(t.Context(), fileRequest([]byte("content")))
	require.ErrorAs(t, err, &answer)
	require.Equal(t, want, answer)

	_, _, err = client.Changes(t.Context(), "")
	require.ErrorAs(t, err, &answer)
	require.Equal(t, want, answer)

	require.Zero(t, scanner.scans.Load())
	requireEmptyDir(t, dir)
}

func TestScanOutsideCapabilities(t *testing.T) {
	scanner := &stubScanner{capabilities: func() (scan.Capabilities, error) {
		return scan.Capabilities{
			Name:          "sbom-only",
			FindingTypes:  []scan.FindingType{"finding/license"},
			ResourceTypes: []string{"ociImage"},
			TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM},
		}, nil
	}}
	_, client, dir := serve(t, scanner, 1)

	tests := []struct {
		name         string
		kind         scan.TargetKind
		resourceType string
		wantMessage  string
	}{
		{"target kind", scan.TargetKindOCILayout, "ociImage", `the scanner does not accept targets of kind "oci_layout"`},
		{"resource type", scan.TargetKindSBOM, "helmChart", `the scanner does not scan resources of type "helmChart"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := client.Scan(t.Context(), scan.Request{
				Resource: scan.Resource{Name: "app", Type: tt.resourceType},
				Target:   scan.Target{Kind: tt.kind, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("x"))}}},
			})
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, &Error{Status: http.StatusUnprocessableEntity, Code: CodeUnsupported, Message: tt.wantMessage}, answer)
		})
	}
	require.Zero(t, scanner.scans.Load())
	requireEmptyDir(t, dir)

	_, _, err := client.Scan(t.Context(), scan.Request{
		Resource: scan.Resource{Name: "app", Type: "ociImage"},
		Target:   scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("{}"))}}},
	})
	require.NoError(t, err)
}

func TestInvalidUploads(t *testing.T) {
	scanner := &stubScanner{}
	server, _, dir := serve(t, scanner, 1)

	content := rawPart{partContent, []byte("content")}
	request := func(body string) rawPart { return rawPart{partRequest, []byte(body)} }
	manyParts := `{"resource":{"name":"app","type":"blob"},"target":{"kind":"sbom","parts":[` +
		strings.TrimSuffix(strings.Repeat("{},", MaxParts+1), ",") + `]}}`

	tests := []struct {
		name        string
		parts       []rawPart
		wantMessage string
	}{
		{
			name:        "no parts",
			wantMessage: "read the first part",
		},
		{
			name:        "first part is content",
			parts:       []rawPart{content},
			wantMessage: `the first part must be "request", got "content"`,
		},
		{
			name:        "request is not JSON",
			parts:       []rawPart{request("kind: file"), content},
			wantMessage: `part "request"`,
		},
		{
			name:        "unknown member",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{}]},"platform":"linux/amd64"}`), content},
			wantMessage: `unknown object member name "platform"`,
		},
		{
			name:        "unknown nested member",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{"size":1}]}}`), content},
			wantMessage: `unknown object member name "size"`,
		},
		{
			name:        "request larger than 1 MiB",
			parts:       []rawPart{request(`{"resource":{"name":"` + strings.Repeat("a", MaxRequestPartSize) + `","type":"blob"},"target":{"kind":"file","parts":[{}]}}`), content},
			wantMessage: `part "request" is larger than 1048576 bytes`,
		},
		{
			name:        "resource without name",
			parts:       []rawPart{request(`{"resource":{"type":"blob"},"target":{"kind":"file","parts":[{}]}}`), content},
			wantMessage: "resource name and type are required",
		},
		{
			name:        "resource without type",
			parts:       []rawPart{request(`{"resource":{"name":"app"},"target":{"kind":"file","parts":[{}]}}`), content},
			wantMessage: "resource name and type are required",
		},
		{
			name:        "unknown resource kind",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob","kind":"binary"},"target":{"kind":"file","parts":[{}]}}`), content},
			wantMessage: `unknown resource kind "binary"`,
		},
		{
			name:        "unknown target kind",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"directory","parts":[{}]}}`), content},
			wantMessage: `unknown target kind "directory"`,
		},
		{
			name:        "no target",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"}}`), content},
			wantMessage: `unknown target kind ""`,
		},
		{
			name:        "target without parts",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[]}}`)},
			wantMessage: "target has no parts",
		},
		{
			name:        "two parts for a file",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"file","parts":[{},{}]}}`), content, content},
			wantMessage: `a target of kind "file" has exactly one part, got 2`,
		},
		{
			name:        "too many parts",
			parts:       []rawPart{request(manyParts)},
			wantMessage: "target has 65 parts, at most 64 are allowed",
		},
		{
			name:        "fewer content parts than target parts",
			parts:       []rawPart{request(`{"resource":{"name":"app","type":"blob"},"target":{"kind":"sbom","parts":[{},{}]}}`), content},
			wantMessage: "the target has 2 parts, the upload has 1 content parts",
		},
		{
			name:        "more content parts than target parts",
			parts:       []rawPart{request(validRequest), content, content},
			wantMessage: `unexpected part "content": the target has 1 parts`,
		},
		{
			name:        "part of another name",
			parts:       []rawPart{request(validRequest), {"file", []byte("content")}},
			wantMessage: `part 0 after "request" must be "content", got "file"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, wireError := upload(t, server.URL, tt.parts...)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, CodeInvalidArgument, wireError.Code)
			require.Contains(t, wireError.Message, tt.wantMessage)
			requireEmptyDir(t, dir)
		})
	}

	t.Run("not multipart", func(t *testing.T) {
		status, _, wireError := post(t, server.URL, "application/json", strings.NewReader(validRequest))
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, CodeInvalidArgument, wireError.Code)
	})
	require.Zero(t, scanner.scans.Load(), "an invalid upload never reaches the scanner")

	t.Run("valid", func(t *testing.T) {
		status, _, _ := upload(t, server.URL, rawPart{partRequest, []byte(validRequest)}, content)
		require.Equal(t, http.StatusOK, status)
		requireEmptyDir(t, dir)
	})
}

func TestGetScanIsNotFound(t *testing.T) {
	_, client, _ := serve(t, &stubScanner{}, 1)
	report, accepted, err := client.Poll(t.Context(), "42")
	require.Nil(t, report)
	require.Nil(t, accepted)
	var answer *Error
	require.ErrorAs(t, err, &answer)
	require.Equal(t, http.StatusNotFound, answer.Status)
	require.Equal(t, CodeNotFound, answer.Code)
}

func TestChanges(t *testing.T) {
	t.Run("scanner without a change feed", func(t *testing.T) {
		_, client, _ := serve(t, &stubScanner{}, 1)
		_, _, err := client.Changes(t.Context(), "cursor")
		require.ErrorIs(t, err, scan.ErrUnsupported)
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusNotFound, answer.Status)
	})

	var cursors []string
	scanner := &feedScanner{}
	scanner.changes = func(cursor string) ([]string, string, error) {
		cursors = append(cursors, cursor)
		switch cursor {
		case "":
			return nil, "c1", nil
		case "c1":
			return []string{"sha256:aa", "sha256:bb"}, "c2", nil
		case "gone":
			return nil, "", fmt.Errorf("%w: feed was switched off", scan.ErrUnsupported)
		default:
			return nil, "", errors.New("feed broke")
		}
	}
	server, client, _ := serve(t, scanner, 1)

	t.Run("empty cursor", func(t *testing.T) {
		digests, next, err := client.Changes(t.Context(), "")
		require.NoError(t, err)
		require.Empty(t, digests)
		require.Equal(t, "c1", next)

		// No digests is an empty array on the wire, never null.
		status, _, body := get(t, server.URL+"/v1/changes")
		require.Equal(t, http.StatusOK, status)
		require.JSONEq(t, `{"digests":[],"next_cursor":"c1"}`, string(body))
	})
	t.Run("cursor", func(t *testing.T) {
		digests, next, err := client.Changes(t.Context(), "c1")
		require.NoError(t, err)
		require.Equal(t, []string{"sha256:aa", "sha256:bb"}, digests)
		require.Equal(t, "c2", next)
	})
	t.Run("feed says unsupported", func(t *testing.T) {
		_, _, err := client.Changes(t.Context(), "gone")
		require.ErrorIs(t, err, scan.ErrUnsupported)
	})
	t.Run("feed fails", func(t *testing.T) {
		_, _, err := client.Changes(t.Context(), "c9")
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "feed broke"}, answer)
	})
	require.Equal(t, []string{"", "", "c1", "gone", "c9"}, cursors)
}

func TestCapabilities(t *testing.T) {
	want := scan.Capabilities{
		Name:          "trivy",
		Version:       "0.76.2",
		DBUpdatedAt:   testTime,
		FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability},
		ResourceTypes: []string{"ociImage", "sbom"},
		TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout},
		ChangeFeed:    true,
	}
	server, client, _ := serve(t, &stubScanner{capabilities: func() (scan.Capabilities, error) { return want, nil }}, 3)

	got, err := client.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, &want, got)

	status, header, body := get(t, server.URL+"/v1/capabilities")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "application/json", header.Get("Content-Type"))
	require.JSONEq(t, `{
		"name": "trivy",
		"version": "0.76.2",
		"db_updated_at": "2026-11-27T10:30:00Z",
		"finding_types": ["finding/vulnerability"],
		"resource_types": ["ociImage", "sbom"],
		"target_kinds": ["sbom", "oci_layout"],
		"change_feed": true,
		"max_concurrent_scans": 3
	}`, string(body))

	t.Run("minimal", func(t *testing.T) {
		server, client, _ := serve(t, &stubScanner{capabilities: func() (scan.Capabilities, error) {
			return scan.Capabilities{Name: "license"}, nil
		}}, 0)
		got, err := client.Capabilities(t.Context())
		require.NoError(t, err)
		require.Equal(t, &scan.Capabilities{Name: "license"}, got)

		// Required members are present and never null; a scanner always runs one scan.
		_, _, body := get(t, server.URL+"/v1/capabilities")
		require.JSONEq(t, `{"name":"license","version":"","finding_types":[],"change_feed":false,"max_concurrent_scans":1}`, string(body))
	})
}

func TestOpenAPIDocument(t *testing.T) {
	server, _, _ := serve(t, &stubScanner{}, 1)
	status, header, body := get(t, server.URL+"/v1/openapi.yaml")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "application/yaml", header.Get("Content-Type"))
	require.Equal(t, Spec, body, "the embedded document is served byte for byte")
	require.True(t, bytes.HasPrefix(Spec, []byte("openapi: 3.0.3\n")))
}

func TestRouteMiddleware(t *testing.T) {
	var (
		mu       sync.Mutex
		wrapped  []string
		patterns []string
	)
	_, client, _ := serve(t, &stubScanner{}, 1, WithRouteMiddleware(func(pattern string, next http.Handler) http.Handler {
		wrapped = append(wrapped, pattern)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			patterns = append(patterns, pattern+" = "+r.Pattern)
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	}))
	require.ElementsMatch(t, []string{"GET /v1/capabilities", "POST /v1/scans", "GET /v1/scans/{id}", "GET /v1/changes"}, wrapped,
		"exactly the contract routes are wrapped, each with its pattern")

	_, err := client.Capabilities(t.Context())
	require.NoError(t, err)
	_, _, err = client.Scan(t.Context(), fileRequest([]byte("content")))
	require.NoError(t, err)
	_, _, err = client.Poll(t.Context(), "42")
	require.Error(t, err)
	_, _, err = client.Changes(t.Context(), "")
	require.Error(t, err)

	// The middleware runs inside the matched route: the request carries its pattern.
	require.Equal(t, []string{
		"GET /v1/capabilities = GET /v1/capabilities",
		"POST /v1/scans = POST /v1/scans",
		"GET /v1/scans/{id} = GET /v1/scans/{id}",
		"GET /v1/changes = GET /v1/changes",
	}, patterns)
}

func TestUnknownRoute(t *testing.T) {
	server, _, _ := serve(t, &stubScanner{}, 1)
	status, _, _ := get(t, server.URL+"/v1/scans")
	require.Equal(t, http.StatusMethodNotAllowed, status)
	status, _, _ = get(t, server.URL+"/v2/capabilities")
	require.Equal(t, http.StatusNotFound, status)
}

// TestOverlappingStreamedScans runs many scans at once over a client that speaks HTTP/1.1
// only and opens a connection per request, which is how the service talks to a scanner.
func TestOverlappingStreamedScans(t *testing.T) {
	const workers, scansPerWorker = 8, 100

	scanner := &stubScanner{scan: func(_ context.Context, req scan.Request) (*scan.Report, error) {
		report := minimalReport(req.Target.Kind)
		report.Details = map[string]string{}
		for i, part := range req.Target.Parts {
			reader, err := part.Content.ReadCloser()
			if err != nil {
				return nil, err
			}
			hash := sha256.New()
			_, err = blob.CopyReader(hash, reader)
			if err := errors.Join(err, reader.Close()); err != nil {
				return nil, err
			}
			report.Details[strconv.Itoa(i)] = hex.EncodeToString(hash.Sum(nil))
		}
		return report, nil
	}}
	_, client, dir := serve(t, scanner, workers)

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := range scansPerWorker {
				// Parts of different sizes, the second larger than any buffer on the way.
				first := bytes.Repeat([]byte{byte(worker), byte(i)}, 1+i)
				second := bytes.Repeat([]byte{byte(i), byte(worker), 7}, 50_000+worker*1000+i)
				report, _, err := client.Scan(t.Context(), scan.Request{
					Resource: scan.Resource{Name: "app", Type: "ociImage"},
					Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{
						{Platform: "linux/amd64", Content: direct.NewFromBytes(first)},
						{Platform: "linux/arm64", Content: direct.NewFromBytes(second)},
					}},
				})
				if err != nil {
					t.Errorf("worker %d scan %d: %v", worker, i, err)
					return
				}
				for part, content := range [][]byte{first, second} {
					sum := sha256.Sum256(content)
					if !assert.Equal(t, hex.EncodeToString(sum[:]), report.Details[strconv.Itoa(part)], "worker %d scan %d part %d", worker, i, part) {
						return
					}
				}
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, workers*scansPerWorker, scanner.scans.Load())
	requireEmptyDir(t, dir)
}

func TestScanIsCancelledWithTheRequest(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	scanner := &stubScanner{scan: func(ctx context.Context, _ scan.Request) (*scan.Report, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}}
	_, client, dir := serve(t, scanner, 1)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-entered
		cancel()
	}()
	_, _, err := client.Scan(ctx, fileRequest([]byte("content")))
	require.ErrorIs(t, err, context.Canceled)

	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the scan was not cancelled in the scanner")
	}
	require.Eventually(t, func() bool {
		entries, err := filepath.Glob(filepath.Join(dir, "*"))
		return err == nil && len(entries) == 0
	}, 10*time.Second, 10*time.Millisecond, "the upload directory is removed after a cancelled scan")
}
