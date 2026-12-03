package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
)

// fetchMarker stands for the token of a credential in these tests.
const fetchMarker = "marker-of-the-token-a-scanner-fetches-with"

const (
	referenceDigest = "sha256:" + "3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a"
	referenceImage  = "registry.example.org/team/app@" + referenceDigest
)

// fetching returns a scanner that declares that it fetches content itself, beside the
// content it is handed.
func fetching(scanned func(ctx context.Context, req scan.Request) (*scan.Report, error)) *stubScanner {
	return &stubScanner{
		capabilities: func() (scan.Capabilities, error) {
			return scan.Capabilities{
				Name: "fetching", Version: "2.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
				TargetKinds: []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile, scan.TargetKindReference},
			}, nil
		},
		scan: scanned,
	}
}

func referenceRequest(reference scan.Reference) scan.Request {
	return scan.Request{
		Resource: scan.Resource{Name: "image", Type: "ociImage", Digest: referenceDigest},
		Target:   scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &reference}}},
	}
}

// recording serves a handler and keeps the body of every request it was sent.
type recording struct {
	mu     sync.Mutex
	bodies [][]byte
	types  []string
}

func (r *recording) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.types = append(r.types, req.Header.Get("Content-Type"))
		r.mu.Unlock()
		req.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, req)
	})
}

// partsOf returns the names of the parts of the multipart body of request i.
func (r *recording) partsOf(t *testing.T, i int) []string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Greater(t, len(r.bodies), i)
	_, params, err := mime.ParseMediaType(r.types[i])
	require.NoError(t, err)
	reader := multipart.NewReader(bytes.NewReader(r.bodies[i]), params["boundary"])
	var names []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return names
		}
		require.NoError(t, err)
		names = append(names, part.FormName())
	}
}

// TestReferenceRoundTrip: a reference target reaches the scanner as it was sent, the
// credential included, and nothing is uploaded for it.
func TestReferenceRoundTrip(t *testing.T) {
	expires := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	tests := []struct {
		name      string
		reference scan.Reference
		mediaType string
	}{
		{name: "image with a credential", reference: scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker, ExpiresAt: expires}}},
		{name: "image read anonymously", reference: scan.Reference{OCI: referenceImage}},
		{name: "credential without expiry", reference: scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker}}},
		{name: "URL with the digest of its content", reference: scan.Reference{URL: "https://downloads.example.org/release.tar.gz", Digest: referenceDigest}, mediaType: "application/x-tar+gzip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got scan.Request
			scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
				got = req
				return minimalReport(req.Target.Kind), nil
			})
			dir := t.TempDir()
			sent := &recording{}
			server := httptest.NewServer(sent.wrap(NewHandler(scanner, 1, dir)))
			t.Cleanup(server.Close)

			request := referenceRequest(tt.reference)
			request.Target.Parts[0].MediaType = tt.mediaType
			report, accepted, err := clientFor(t, server.URL).Scan(t.Context(), request)
			require.NoError(t, err)
			require.Nil(t, accepted)
			require.Equal(t, scan.TargetKindReference, report.Target)

			require.Equal(t, scan.TargetKindReference, got.Target.Kind)
			require.Len(t, got.Target.Parts, 1)
			part := got.Target.Parts[0]
			require.Nil(t, part.Content, "nothing is uploaded for a reference")
			require.Equal(t, tt.mediaType, part.MediaType)
			require.NotNil(t, part.Reference)
			require.Equal(t, tt.reference.OCI, part.Reference.OCI)
			require.Equal(t, tt.reference.URL, part.Reference.URL)
			require.Equal(t, tt.reference.Digest, part.Reference.Digest)
			if tt.reference.Credential == nil {
				require.Nil(t, part.Reference.Credential)
			} else {
				require.NotNil(t, part.Reference.Credential)
				require.Equal(t, tt.reference.Credential.BearerToken, part.Reference.Credential.BearerToken)
				require.True(t, tt.reference.Credential.ExpiresAt.Equal(part.Reference.Credential.ExpiresAt))
			}
			require.Equal(t, []string{partRequest}, sent.partsOf(t, 0), "the upload is the request part alone")
			requireEmptyDir(t, dir)
		})
	}
}

// TestReferenceReports: the report of a reference scan is checked like any other, and a
// reference by URL is one document with one result.
func TestReferenceReports(t *testing.T) {
	platforms := func(kind scan.TargetKind) *scan.Report {
		report := minimalReport(kind)
		report.Results = []scan.PlatformResult{{Platform: "linux/amd64"}, {Platform: "linux/arm64"}}
		return report
	}
	t.Run("an image has a result per platform", func(t *testing.T) {
		scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
			return platforms(req.Target.Kind), nil
		})
		_, client, _ := serve(t, scanner, 1)
		report, _, err := client.Scan(t.Context(), referenceRequest(scan.Reference{OCI: referenceImage}))
		require.NoError(t, err)
		require.Len(t, report.Results, 2)
	})
	t.Run("a URL has one result", func(t *testing.T) {
		scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
			return platforms(req.Target.Kind), nil
		})
		_, client, _ := serve(t, scanner, 1)
		_, _, err := client.Scan(t.Context(), referenceRequest(scan.Reference{URL: "https://downloads.example.org/x", Digest: referenceDigest}))
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusInternalServerError, answer.Status, "the scanner service notices the report it would be refused for")
	})
	t.Run("a report about another kind of target", func(t *testing.T) {
		scanner := fetching(func(context.Context, scan.Request) (*scan.Report, error) {
			return minimalReport(scan.TargetKindOCILayout), nil
		})
		_, client, _ := serve(t, scanner, 1)
		_, _, err := client.Scan(t.Context(), referenceRequest(scan.Reference{OCI: referenceImage}))
		require.Error(t, err)
	})
	require.NoError(t, ValidateReport(platforms(scan.TargetKindReference), nil, nil), "a report on a reference is one the contract knows, also without its request")
}

// TestFetchFailure: a scanner that could not fetch answers 502 fetch_failed, which is
// the fetch error again for a caller of the remote scanner. The answer names where
// the content was to be fetched from, and no credential.
func TestFetchFailure(t *testing.T) {
	scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
		reference := req.Target.Parts[0].Reference
		return nil, fmt.Errorf("%w: fetch %s with %v: the credential was refused", scan.ErrFetch, reference, reference.Credential)
	})
	server, client, dir := serve(t, scanner, 1)
	request := referenceRequest(scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker}})

	_, _, err := client.Scan(t.Context(), request)
	var answer *Error
	require.ErrorAs(t, err, &answer)
	require.Equal(t, http.StatusBadGateway, answer.Status)
	require.Equal(t, CodeFetchFailed, answer.Code)
	require.Contains(t, answer.Message, referenceImage)
	require.NotContains(t, err.Error(), fetchMarker)
	requireEmptyDir(t, dir)

	_, err = NewRemote(clientFor(t, server.URL)).Scan(t.Context(), request)
	require.ErrorIs(t, err, scan.ErrFetch)
	require.NotContains(t, err.Error(), fetchMarker)

	t.Run("502 with another code is no fetch failure", func(t *testing.T) {
		gateway := answering(t, http.StatusBadGateway, "application/json", `{"error":{"code":"internal","message":"a proxy in between"}}`)
		_, err := NewRemote(gateway).Scan(t.Context(), request)
		require.Error(t, err)
		require.NotErrorIs(t, err, scan.ErrFetch)
	})
}

// TestOldClientAgainstAScannerThatFetches: a caller of the contract before references
// knows nothing of the target kind and of the member reference. It sends content as it
// always did, and a scanner that can also fetch scans it as it always did.
func TestOldClientAgainstAScannerThatFetches(t *testing.T) {
	var got scan.Request
	var content []byte
	scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
		got = req
		content = readContent(t, req.Target.Parts[0].Content)
		return minimalReport(req.Target.Kind), nil
	})
	server, _, dir := serve(t, scanner, 1)

	// The request as a caller of the earlier contract writes it.
	status, _, _ := upload(t, server.URL,
		rawPart{partRequest, []byte(`{"resource":{"name":"app","type":"blob","digest":"` + referenceDigest + `"},"target":{"kind":"file","parts":[{"platform":"","media_type":"application/octet-stream"}]}}`)},
		rawPart{partContent, []byte("content")})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, scan.TargetKindFile, got.Target.Kind)
	require.Nil(t, got.Target.Parts[0].Reference)
	require.Equal(t, "content", string(content))
	requireEmptyDir(t, dir)

	// What the scanner declares has one more target kind than that caller knows. A
	// caller keeps kinds it does not know (they only ever compare unequal), as this
	// client does with a kind of a later contract.
	status, _, body := get(t, server.URL+"/v1/capabilities")
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, string(body), `"reference"`)
	later := answering(t, http.StatusOK, "application/json", `{"name":"next","version":"9","finding_types":["finding/vulnerability"],"target_kinds":["oci_layout","reference","stream"]}`)
	capabilities, err := later.Capabilities(t.Context())
	require.NoError(t, err)
	require.True(t, capabilities.AcceptsTarget(scan.TargetKindOCILayout))
	require.True(t, capabilities.FetchesByReference())
	require.False(t, capabilities.AcceptsTarget(scan.TargetKindFile))
}

// TestNewClientAgainstAScannerThatDoesNotFetch: a scanner that does not declare the
// target kind reference is not one that fetches, whatever else it declares, and it is
// not asked to. Asked all the same, it says that it does not support the target, before
// it does anything.
func TestNewClientAgainstAScannerThatDoesNotFetch(t *testing.T) {
	tests := []struct {
		name  string
		kinds []scan.TargetKind
	}{
		{name: "a scanner that lists no target kinds, as scanners of the earlier contract do", kinds: nil},
		{name: "a scanner that lists the kinds of content it takes", kinds: []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scanner := &stubScanner{capabilities: func() (scan.Capabilities, error) {
				return scan.Capabilities{Name: "earlier", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, TargetKinds: tt.kinds}, nil
			}}
			server, client, dir := serve(t, scanner, 1)

			declared, err := client.Capabilities(t.Context())
			require.NoError(t, err)
			require.False(t, declared.FetchesByReference(), "the caller does not hand such a scanner a reference")
			require.True(t, declared.AcceptsTarget(scan.TargetKindOCILayout), "and hands it content as before")

			request := referenceRequest(scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker}})
			_, _, err = client.Scan(t.Context(), request)
			var answer *Error
			require.ErrorAs(t, err, &answer)
			require.Equal(t, http.StatusUnprocessableEntity, answer.Status)
			require.Equal(t, CodeUnsupported, answer.Code)
			require.NotContains(t, err.Error(), fetchMarker)
			require.Zero(t, scanner.scans.Load(), "the scanner is not asked to scan")
			requireEmptyDir(t, dir)

			_, err = NewRemote(clientFor(t, server.URL)).Scan(t.Context(), request)
			require.ErrorIs(t, err, scan.ErrUnsupported)

			// Content still reaches it.
			_, _, err = client.Scan(t.Context(), fileRequest([]byte("content")))
			require.NoError(t, err)
			require.EqualValues(t, 1, scanner.scans.Load())
		})
	}

	t.Run("a scanner service of the earlier contract refuses the kind it does not know", func(t *testing.T) {
		// What a scanner service built before references answers to a target kind it
		// does not know: 400. It is an answer like any other for the caller.
		earlier := answering(t, http.StatusBadRequest, "application/json", `{"error":{"code":"invalid_argument","message":"unknown target kind \"reference\""}}`)
		_, _, err := earlier.Scan(t.Context(), referenceRequest(scan.Reference{OCI: referenceImage}))
		var answer *Error
		require.ErrorAs(t, err, &answer)
		require.Equal(t, http.StatusBadRequest, answer.Status)
		require.Equal(t, CodeInvalidArgument, answer.Code)
	})
	t.Run("capabilities of the earlier contract", func(t *testing.T) {
		earlier := answering(t, http.StatusOK, "application/json", `{"name":"earlier","version":"1","finding_types":["finding/vulnerability"]}`)
		declared, err := earlier.Capabilities(t.Context())
		require.NoError(t, err)
		require.False(t, declared.FetchesByReference())
		require.True(t, declared.AcceptsTarget(scan.TargetKindFile))
	})
}

// TestUnknownReferenceMembersAreIgnored: a caller of a later version of the contract
// may say more about a reference than this scanner knows.
func TestUnknownReferenceMembersAreIgnored(t *testing.T) {
	var got scan.Request
	scanner := fetching(func(_ context.Context, req scan.Request) (*scan.Report, error) {
		got = req
		return minimalReport(req.Target.Kind), nil
	})
	server, _, dir := serve(t, scanner, 1)
	const resource = `"resource":{"name":"image","type":"ociImage"}`
	tests := []struct {
		name    string
		request string
	}{
		{"in the reference", `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `","mirrors":["mirror.example.org"],"size":7}}]}}`},
		{"in the credential", `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `","credential":{"bearer_token":"` + fetchMarker + `","scheme":"Bearer","scope":"pull"}}}]}}`},
		{"in the part", `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `"},"size":7}]}}`},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, _ := upload(t, server.URL, rawPart{partRequest, []byte(tt.request)})
			require.Equal(t, http.StatusOK, status)
			require.EqualValues(t, i+1, scanner.scans.Load(), "the scan reaches the scanner")
			require.Equal(t, referenceImage, got.Target.Parts[0].Reference.OCI)
			requireEmptyDir(t, dir)
		})
	}
}

// TestInvalidReferenceUploads: what the scanner service refuses of a reference target
// before the scanner sees it, and that no answer repeats a credential.
func TestInvalidReferenceUploads(t *testing.T) {
	scanner := fetching(nil)
	server, _, dir := serve(t, scanner, 1)
	const resource = `"resource":{"name":"image","type":"ociImage"}`
	credential := `"credential":{"bearer_token":"` + fetchMarker + `"}`
	tests := []struct {
		name    string
		request string
		content bool
		want    string
	}{
		{name: "no reference", request: `{` + resource + `,"target":{"kind":"reference","parts":[{}]}}`, want: "names no reference"},
		{name: "image by tag", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"registry.example.org/team/app:latest",` + credential + `}}]}}`, want: "names no digest"},
		{name: "URL without digest", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"url":"https://downloads.example.org/x",` + credential + `}}]}}`, want: "digest"},
		{name: "URL that is not https", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"url":"http://downloads.example.org/x","digest":"` + referenceDigest + `"}}]}}`, want: "https"},
		{name: "image and URL", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `","url":"https://downloads.example.org/x"}}]}}`, want: "not both"},
		{name: "credential without token", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `","credential":{"bearer_token":""}}}]}}`, want: "no bearer token"},
		{name: "two parts", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `"}},{"reference":{"oci":"` + referenceImage + `"}}]}}`, want: "exactly one part"},
		{name: "content beside the reference", request: `{` + resource + `,"target":{"kind":"reference","parts":[{"reference":{"oci":"` + referenceImage + `",` + credential + `}}]}}`, content: true, want: "unexpected part"},
		{name: "a reference in a target of content", request: `{` + resource + `,"target":{"kind":"file","parts":[{"reference":{"oci":"` + referenceImage + `",` + credential + `}}]}}`, content: true, want: "names a reference"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts := []rawPart{{partRequest, []byte(tt.request)}}
			if tt.content {
				parts = append(parts, rawPart{partContent, []byte("content")})
			}
			status, _, detail := upload(t, server.URL, parts...)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, CodeInvalidArgument, detail.Code)
			require.Contains(t, detail.Message, tt.want)
			require.NotContains(t, detail.Message, fetchMarker)
			require.Zero(t, scanner.scans.Load())
			requireEmptyDir(t, dir)
		})
	}
}

// TestClientValidatesAReferenceTarget: what the client refuses to send.
func TestClientValidatesAReferenceTarget(t *testing.T) {
	client := answering(t, http.StatusOK, "application/json", `{}`)
	valid := scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker}}
	tests := []struct {
		name   string
		target scan.Target
		want   string
	}{
		{name: "no reference", target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{}}}, want: "names no reference"},
		{name: "content beside the reference", target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &valid, Content: direct.NewFromBytes([]byte("x"))}}}, want: "has content as well"},
		{name: "a reference by tag", target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &scan.Reference{OCI: "registry.example.org/app:1"}}}}, want: "names no digest"},
		{name: "two parts", target: scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &valid}, {Reference: &valid}}}, want: "exactly one part"},
		{name: "a reference in a target of content", target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Reference: &valid, Content: direct.NewFromBytes([]byte("x"))}}}, want: "names a reference"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := client.Scan(t.Context(), scan.Request{Resource: scan.Resource{Name: "image", Type: "ociImage"}, Target: tt.target})
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), fetchMarker)
		})
	}
}

// TestReferenceOnTheWire: the members of a reference as the contract names them.
func TestReferenceOnTheWire(t *testing.T) {
	sent := &recording{}
	server := httptest.NewServer(sent.wrap(NewHandler(fetching(nil), 1, t.TempDir())))
	t.Cleanup(server.Close)
	expires := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	_, _, err := clientFor(t, server.URL).Scan(t.Context(), referenceRequest(scan.Reference{OCI: referenceImage, Credential: &scan.Credential{BearerToken: fetchMarker, ExpiresAt: expires}}))
	require.NoError(t, err)
	sent.mu.Lock()
	body := string(sent.bodies[0])
	sent.mu.Unlock()
	for _, member := range []string{`"kind":"reference"`, `"oci":"` + referenceImage + `"`, `"bearer_token":"` + fetchMarker + `"`, `"expires_at":"2026-12-03T12:05:00Z"`} {
		require.Contains(t, body, member)
	}
	require.Equal(t, 1, strings.Count(body, fetchMarker), "the token is sent once, where the contract has it")
}
