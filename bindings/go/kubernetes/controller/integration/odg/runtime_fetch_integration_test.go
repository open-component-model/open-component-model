package odg_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	servicev1 "ocm.software/open-component-model/bindings/go/scan/service/v1"
)

// The component of the test and the scanners that scan it.
const (
	fetchComponent = "example.org/fetch"

	// fetchScraped is the counter of how content got to scanners, as it is scraped.
	fetchScraped = "ocm_system_ocm_k8s_toolkit_scan_fetches_total"
)

// fetchLogin is a login the configuration of the service holds: values a test
// recognises wherever they turn up. None of them may reach a scanner.
type fetchLogin struct{ user, secret string }

var (
	fetchTokenLogin  = fetchLogin{"marker-user-token-registry", "marker-login-at-the-registry-with-a-token-service"}
	fetchBasicLogin  = fetchLogin{"marker-user-basic-registry", "marker-login-at-the-registry-without-token-service"}
	fetchOpaqueLogin = fetchLogin{"marker-user-opaque-registry", "marker-login-at-the-registry-with-opaque-tokens"}
	fetchOpenLogin   = fetchLogin{"marker-user-open-registry", "marker-login-at-the-registry-anybody-reads"}
	// fetchConfiguredToken is a token somebody configured for a registry the test does
	// not use: one more secret of the configuration.
	fetchConfiguredToken = "marker-token-somebody-configured-for-another-registry"
)

// fetchSent is one scan request as a scanner service received it: everything that was
// on the wire.
type fetchSent struct {
	scanner string
	// wire is the request line, the headers and the body.
	wire []byte
	// parts are the names of the parts of the body.
	parts []string
}

// fetchWire keeps every scan request the scanners of a test were sent.
type fetchWire struct {
	mu   sync.Mutex
	sent []fetchSent
}

// record wraps the handler of a scanner service.
func (w *fetchWire) record(scanner string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(rw, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var wire bytes.Buffer
		fmt.Fprintf(&wire, "%s %s\n", r.Method, r.URL.String())
		_ = r.Header.Write(&wire)
		wire.Write(body)
		sent := fetchSent{scanner: scanner, wire: wire.Bytes()}
		if _, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil {
			reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			for {
				part, err := reader.NextPart()
				if err != nil {
					break
				}
				sent.parts = append(sent.parts, part.FormName())
			}
		}
		w.mu.Lock()
		w.sent = append(w.sent, sent)
		w.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(rw, r)
	})
}

func (w *fetchWire) all() []fetchSent {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]fetchSent(nil), w.sent...)
}

// fetchStub is a scanner that answers at once and keeps what it was asked with, the
// references included.
type fetchStub struct {
	name  string
	kinds []scan.TargetKind
	URL   string

	mu       sync.Mutex
	requests []scan.Request
	// refuse, when it returns an error, is the answer to a request; n counts the
	// requests about the resource from 1.
	refuse func(resource string, n int) error
}

var _ scan.Scanner = (*fetchStub)(nil)

func fetchNewStub(t *testing.T, wire *fetchWire, name string, kinds ...scan.TargetKind) *fetchStub {
	t.Helper()
	s := &fetchStub{name: name, kinds: kinds}
	served := httptest.NewServer(wire.record(name, scanservice.NewHandler(s, 64, t.TempDir())))
	t.Cleanup(served.Close)
	s.URL = served.URL
	return s
}

func (s *fetchStub) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{
		Name: s.name, Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, TargetKinds: s.kinds,
	}, nil
}

func (s *fetchStub) Scan(_ context.Context, req scan.Request) (*scan.Report, error) {
	seen := scan.Request{Resource: req.Resource, Target: scan.Target{Kind: req.Target.Kind}}
	for _, part := range req.Target.Parts {
		kept := scan.Part{Platform: part.Platform, MediaType: part.MediaType}
		if part.Reference != nil {
			reference := *part.Reference
			kept.Reference = &reference
		}
		seen.Target.Parts = append(seen.Target.Parts, kept)
	}
	s.mu.Lock()
	s.requests = append(s.requests, seen)
	n := 0
	for i := range s.requests {
		if s.requests[i].Resource.Name == req.Resource.Name {
			n++
		}
	}
	refuse := s.refuse
	s.mu.Unlock()
	if refuse != nil {
		if err := refuse(req.Resource.Name, n); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	return &scan.Report{
		Target: req.Target.Kind, ScannerVersion: "1.0.0", StartedAt: now, FinishedAt: now,
		Results: []scan.PlatformResult{{}},
	}, nil
}

// about returns the requests the scanner got about a resource, in their order.
func (s *fetchStub) about(resource string) []scan.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var requests []scan.Request
	for i := range s.requests {
		if s.requests[i].Resource.Name == resource {
			requests = append(requests, s.requests[i])
		}
	}
	return requests
}

// fetchLater is a scanner service that fetches and works on its own time: it accepts a
// scan, says once that it is still at it, and then hands out a report about the kind of
// target it was asked with.
type fetchLater struct {
	t    *testing.T
	name string
	URL  string

	mu     sync.Mutex
	kinds  map[string]scan.TargetKind // id of a scan -> the kind of its target
	polled map[string]int
}

var _ servicev1.ServerInterface = (*fetchLater)(nil)

func fetchNewLater(t *testing.T, wire *fetchWire, name string) *fetchLater {
	t.Helper()
	l := &fetchLater{t: t, name: name, kinds: map[string]scan.TargetKind{}, polled: map[string]int{}}
	served := httptest.NewServer(wire.record(name, servicev1.Handler(l)))
	t.Cleanup(served.Close)
	l.URL = served.URL
	return l
}

func (l *fetchLater) answer(w http.ResponseWriter, status int, body any) {
	raw, err := json.Marshal(body, ocmruntime.JSONOptions)
	if err != nil {
		l.t.Errorf("encoding the answer of the scanner: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (l *fetchLater) GetCapabilities(w http.ResponseWriter, _ *http.Request) {
	l.answer(w, http.StatusOK, servicev1.Capabilities{
		Name: l.name, Version: "2.0.0", FindingTypes: []string{string(scan.FindingTypeVulnerability)},
		TargetKinds: []string{string(scan.TargetKindOCILayout), string(scan.TargetKindArchive), string(scan.TargetKindFile), string(scan.TargetKindReference)},
	})
}

func (l *fetchLater) GetChanges(w http.ResponseWriter, _ *http.Request, _ servicev1.GetChangesParams) {
	l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no change feed"}})
}

func (l *fetchLater) PutAssessments(w http.ResponseWriter, _ *http.Request) {
	l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no write-back"}})
}

func (l *fetchLater) CreateScan(w http.ResponseWriter, r *http.Request) {
	invalid := func(err error) {
		l.answer(w, http.StatusBadRequest, servicev1.Error{Error: servicev1.ErrorDetail{Code: "invalid_argument", Message: err.Error()}})
	}
	parts, err := r.MultipartReader()
	if err != nil {
		invalid(err)
		return
	}
	first, err := parts.NextPart()
	if err != nil {
		invalid(err)
		return
	}
	var request servicev1.ScanRequest
	if err := json.UnmarshalRead(first, &request); err != nil {
		invalid(err)
		return
	}
	// The upload is read to its end before the answer, as the contract asks.
	_, _ = io.Copy(io.Discard, r.Body)
	l.mu.Lock()
	id := "scan-" + strconv.Itoa(len(l.kinds)+1)
	l.kinds[id] = scan.TargetKind(request.Target.Kind)
	l.mu.Unlock()
	l.answer(w, http.StatusAccepted, servicev1.ScanAccepted{ID: id, RetryAfterSeconds: 0})
}

func (l *fetchLater) GetScan(w http.ResponseWriter, _ *http.Request, id string) {
	l.mu.Lock()
	kind, known := l.kinds[id]
	l.polled[id]++
	polled := l.polled[id]
	l.mu.Unlock()
	switch {
	case !known:
		l.answer(w, http.StatusNotFound, servicev1.Error{Error: servicev1.ErrorDetail{Code: "not_found", Message: "no such scan"}})
		return
	case polled < 2:
		l.answer(w, http.StatusAccepted, servicev1.ScanAccepted{ID: id, RetryAfterSeconds: 0})
		return
	}
	now := time.Now().UTC()
	report, err := scanservice.ReportToWire(&scan.Report{
		Target: kind, ScannerVersion: "2.0.0", StartedAt: now, FinishedAt: now, Results: []scan.PlatformResult{{}},
	})
	if err != nil {
		l.t.Errorf("the report of the scanner: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	l.answer(w, http.StatusOK, report)
}

// fetchServeImage puts a one-platform image of its own into a registry of the test
// process under a repository, and returns its reference by digest and the descriptor
// of its manifest. seed makes the image another one than every other image.
func fetchServeImage(t *testing.T, registry *fetchtest.Registry, repository, seed string) (string, ociImageSpecV1.Descriptor) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "layout")
	writer, err := ocilayout.Create(dir)
	require.NoError(t, err)
	write := func(mediaType string, raw []byte) ociImageSpecV1.Descriptor {
		desc := ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(raw), Size: int64(len(raw))}
		require.NoError(t, writer.WriteBlob(desc, bytes.NewReader(raw)))
		return desc
	}
	document := func(mediaType string, value any) ociImageSpecV1.Descriptor {
		raw, err := json.Marshal(value, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return write(mediaType, raw)
	}
	layer := write(ociImageSpecV1.MediaTypeImageLayer, []byte("the layer of the image "+seed))
	config := document(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
		"architecture": "amd64", "os": "linux", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{layer.Digest.String()}},
	})
	manifest := document(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config: config, Layers: []ociImageSpecV1.Descriptor{layer},
	})
	require.NoError(t, writer.SetRoot(manifest))
	require.NoError(t, writer.Close())
	root := registry.AddLayout(repository, dir)
	require.Equal(t, manifest.Digest.String(), root)
	return registry.Host() + "/" + repository + "@" + root, manifest
}

// fetchCredentialsEntry is the credentials.config.ocm.software of a service with a
// login for each of the registries, and a token for a registry nobody asks.
func fetchCredentialsEntry(logins map[*fetchtest.Registry]fetchLogin) entry {
	consumers := []entry{{
		"identity":    entry{"type": "OCIRegistry", "hostname": "registry.unused.example.org"},
		"credentials": []entry{{"type": "OCICredentials/v1", "accessToken": fetchConfiguredToken}},
	}}
	for registry, login := range logins {
		host, port, _ := strings.Cut(registry.Host(), ":")
		consumers = append(consumers, entry{
			"identity": entry{"type": "OCIRegistry", "hostname": host, "port": port},
			"credentials": []entry{{
				"type":       "Credentials/v1",
				"properties": entry{"username": login.user, "password": login.secret},
			}},
		})
	}
	return entry{"type": "credentials.config.ocm.software/v1", "consumers": consumers}
}

// fetchClaims is what a token of a registry says about itself.
type fetchClaims struct {
	Expires int64 `json:"exp"`
	Access  []struct {
		Type    string   `json:"type"`
		Name    string   `json:"name"`
		Actions []string `json:"actions"`
	} `json:"access"`
}

func fetchClaimsOf(t *testing.T, token string) fetchClaims {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3, "a token a scanner is handed says what it is for")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims fetchClaims
	require.NoError(t, json.Unmarshal(payload, &claims))
	return claims
}

// Test_Integration_FetchByReference runs the service against registries that
// authenticate in different ways, with scanners that fetch content themselves beside
// scanners that are handed it. It pins who is told where content is and what they are
// given to fetch it, that every other case falls back to the content with its reason
// in the details of the scan and on the counter, that a failed fetch is tried again
// with another token, and that nothing the configuration holds as a secret is ever
// part of a request to a scanner.
func Test_Integration_FetchByReference(t *testing.T) {
	db := storetest.New(t)

	// The registries the images are in, by how they authenticate.
	tokens := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, fetchTokenLogin.user, fetchTokenLogin.secret))
	basic := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthBasic, fetchBasicLogin.user, fetchBasicLogin.secret))
	opaque := fetchtest.NewRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, fetchOpaqueLogin.user, fetchOpaqueLogin.secret),
		fetchtest.WithTokens(fetchtest.TokenOpaque, 5*time.Minute))
	open := fetchtest.NewRegistry(t)
	logins := map[*fetchtest.Registry]fetchLogin{tokens: fetchTokenLogin, basic: fetchBasicLogin, opaque: fetchOpaqueLogin, open: fetchOpenLogin}

	// One resource per outcome. What the resources are named is what the test reads
	// the requests and the scans by.
	const (
		byToken    = "by-token"   // a token service: a reference with a token for pulling the repository
		public     = "public"     // a registry anybody reads: a reference without credential
		basicOnly  = "basic-only" // a registry that wants the login itself: content
		opaqueOnly = "opaque"     // tokens that say nothing about themselves: content
		unrecorded = "unrecorded" // no digest recorded: the artifact is the hash of the download: content
		stored     = "stored"     // content stored with the component version: content
	)
	publisher, specification := rtNewArchivePublisher(t)
	version := publisher.component(fetchComponent, "1.0.0")
	references := map[string]string{}
	for name, registry := range map[string]*fetchtest.Registry{byToken: tokens, public: open, basicOnly: basic, opaqueOnly: opaque} {
		reference, manifest := fetchServeImage(t, registry, "team/"+name, name)
		references[name] = reference
		version.image(name, reference, manifest)
	}
	unrecordedReference, _ := fetchServeImage(t, tokens, "team/"+unrecorded, unrecorded)
	version.resources = append(version.resources, descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: unrecorded, Version: "1.0.0"}},
		Type:        "ociImage", Relation: descriptor.ExternalRelation,
		Access: &ociaccessv1.OCIImage{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), ImageReference: unrecordedReference},
	})
	version.blob(stored, "content that is stored with its component version", true)
	version.publish()
	resources := []string{byToken, public, basicOnly, opaqueOnly, unrecorded, stored}

	// The scanners: one that fetches and is configured to, one that is handed content
	// as scanners always were, one that is configured to fetch and does not declare
	// that it can, and one that fetches and answers later.
	wire := &fetchWire{}
	fetching := []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile, scan.TargetKindReference}
	fetcher := fetchNewStub(t, wire, "fetcher", fetching...)
	plain := fetchNewStub(t, wire, "plain")
	undeclaring := fetchNewStub(t, wire, "undeclaring", scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile)
	later := fetchNewLater(t, wire, "later")
	// The first fetch of the image behind the token service fails in the scanner, as it
	// does when the token ran out before the last layer.
	fetcher.refuse = func(resource string, n int) error {
		if resource == byToken && n == 1 {
			return fmt.Errorf("%w: fetch %s: the registry answered 401 to the token", scan.ErrFetch, references[byToken])
		}
		return nil
	}

	byReference := entry{"fetch": "reference"}
	started := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil,
			rtScannerEntry("fetcher", fetcher.URL, byReference),
			rtScannerEntry("plain", plain.URL, nil),
			rtScannerEntry("undeclaring", undeclaring.URL, byReference),
			rtScannerEntry("later", later.URL, byReference)),
		rtPlainHTTPEntry(tokens.Host(), basic.Host(), opaque.Host(), open.Host()),
		fetchCredentialsEntry(logins))

	rtPutPolicy(t, db, "team.fetch", "team", rtPolicySpec(specification, fetchComponent, nil), "")
	eventually(t, func(c *assert.CollectT) {
		done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`)
		require.NoError(c, err)
		assert.Equal(c, 4*len(resources), done)
	}, "not every scanner scanned every resource")
	rtQueueIsEmpty(t, db)

	// detail returns a detail of the scan of a scanner of a resource with a status.
	detail := func(t *testing.T, scanner, resource, status, key string) string {
		t.Helper()
		return storetest.Value[string](t, db, `
SELECT COALESCE(s.details->>$4, '') FROM scans s JOIN resources r ON r.artifact_id = s.artifact_id
WHERE s.scanner = $1 AND r.name = $2 AND s.status = $3 ORDER BY s.id DESC LIMIT 1`, scanner, resource, status, key)
	}
	counted := func(t *testing.T, scanner, mode, reason string) float64 {
		t.Helper()
		value, _ := started.rtMetric(fetchScraped, "scanner", scanner, "fetch", mode, "reason", reason)
		return value
	}
	// What each scanner that is configured to fetch gets per resource, and why.
	fallbacks := map[string]string{basicOnly: "static_credentials", opaqueOnly: "token", unrecorded: "digest", stored: "access"}
	kinds := map[string]scan.TargetKind{
		basicOnly: scan.TargetKindOCILayout, opaqueOnly: scan.TargetKindOCILayout, unrecorded: scan.TargetKindOCILayout, stored: scan.TargetKindFile,
	}

	t.Run("a scanner that fetches is told where the content is, and handed a token for pulling that repository and nothing else", func(t *testing.T) {
		requests := fetcher.about(byToken)
		require.Len(t, requests, 2, "the fetch that failed, and the one after it")
		for _, request := range requests {
			require.Equal(t, scan.TargetKindReference, request.Target.Kind)
			require.Len(t, request.Target.Parts, 1)
			reference := request.Target.Parts[0].Reference
			require.NotNil(t, reference)
			assert.Equal(t, references[byToken], reference.OCI)
			assert.Equal(t, version.digestOf(byToken), request.Resource.Digest, "what is fetched is the artifact the scan is about")
			require.NotNil(t, reference.Credential)

			claims := fetchClaimsOf(t, reference.Credential.BearerToken)
			require.Len(t, claims.Access, 1)
			assert.Equal(t, "repository", claims.Access[0].Type)
			assert.Equal(t, "team/"+byToken, claims.Access[0].Name)
			assert.Equal(t, []string{"pull"}, claims.Access[0].Actions)
			assert.WithinDuration(t, time.Now().Add(5*time.Minute), time.Unix(claims.Expires, 0), time.Minute, "the token is short-lived")
			assert.WithinDuration(t, time.Unix(claims.Expires, 0), reference.Credential.ExpiresAt, time.Minute, "the scanner is told when it runs out")
			assert.Contains(t, tokens.Tokens(), reference.Credential.BearerToken, "the token is one the registry issued")
		}

		// What a scanner does with it: it fetches the image, by digest.
		last := *requests[1].Target.Parts[0].Reference
		fetcherOfAScanner := fetch.New(fetch.WithHTTPClient(tokens.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))
		dir := filepath.Join(t.TempDir(), "layout")
		_, err := fetcherOfAScanner.Layout(t.Context(), last, dir)
		require.NoError(t, err)
		images, err := ocilayout.Images(dir)
		require.NoError(t, err)
		require.Len(t, images, 1)
		// And nothing else of that registry.
		other := last
		other.OCI = strings.Replace(last.OCI, "team/"+byToken, "team/"+unrecorded, 1)
		other.OCI = other.OCI[:strings.LastIndex(other.OCI, "@")] + unrecordedReference[strings.LastIndex(unrecordedReference, "@"):]
		_, err = fetcherOfAScanner.Layout(t.Context(), other, filepath.Join(t.TempDir(), "other"))
		require.ErrorIs(t, err, fetch.ErrCredentialRefused)

		assert.Equal(t, "reference", detail(t, "fetcher", byToken, "succeeded", "fetch"))
		assert.Empty(t, detail(t, "fetcher", byToken, "succeeded", "fetch_fallback"))
	})

	t.Run("a fetch that failed is tried again with another token", func(t *testing.T) {
		requests := fetcher.about(byToken)
		require.Len(t, requests, 2)
		first, second := requests[0].Target.Parts[0].Reference.Credential, requests[1].Target.Parts[0].Reference.Credential
		require.NotNil(t, first)
		require.NotNil(t, second)
		assert.NotEqual(t, first.BearerToken, second.BearerToken, "the attempt after a failed fetch is handed a token of its own")

		// The failed attempt is a failed scan that says what the scanner was given.
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scans WHERE scanner = 'fetcher' AND status = 'failed'`))
		assert.Equal(t, "reference", detail(t, "fetcher", byToken, "failed", "fetch"))
		failure := storetest.Value[string](t, db, `SELECT error FROM scans WHERE scanner = 'fetcher' AND status = 'failed'`)
		assert.Contains(t, failure, scanservice.CodeFetchFailed)
		assert.NotContains(t, failure, first.BearerToken)
	})

	t.Run("a public repository is fetched without credential, although the service has a login for its registry", func(t *testing.T) {
		requests := fetcher.about(public)
		require.Len(t, requests, 1)
		require.Equal(t, scan.TargetKindReference, requests[0].Target.Kind)
		reference := requests[0].Target.Parts[0].Reference
		require.NotNil(t, reference)
		assert.Equal(t, references[public], reference.OCI)
		assert.Nil(t, reference.Credential)
		assert.Equal(t, "reference", detail(t, "fetcher", public, "succeeded", "fetch"))
	})

	t.Run("where no reference may be given, the content is handed over and the scan says why", func(t *testing.T) {
		for resource, reason := range fallbacks {
			requests := fetcher.about(resource)
			require.Len(t, requests, 1, resource)
			assert.Equal(t, kinds[resource], requests[0].Target.Kind, resource)
			assert.Nil(t, requests[0].Target.Parts[0].Reference, resource)
			assert.Equal(t, "content", detail(t, "fetcher", resource, "succeeded", "fetch"), resource)
			assert.True(t, strings.HasPrefix(detail(t, "fetcher", resource, "succeeded", "fetch_fallback"), reason+": "),
				"%s: %s", resource, detail(t, "fetcher", resource, "succeeded", "fetch_fallback"))
			assert.InDelta(t, 1, counted(t, "fetcher", "content", reason), 0, resource)
		}
		// Two references that were scanned, and the one whose fetch failed.
		assert.InDelta(t, 3, counted(t, "fetcher", "reference", "eligible"), 0)
	})

	t.Run("a scanner that is not configured to fetch is handed content, and its scans say nothing about fetching", func(t *testing.T) {
		for _, resource := range resources {
			requests := plain.about(resource)
			require.Len(t, requests, 1, resource)
			assert.NotEqual(t, scan.TargetKindReference, requests[0].Target.Kind, resource)
			assert.Nil(t, requests[0].Target.Parts[0].Reference, resource)
			assert.Empty(t, detail(t, "plain", resource, "succeeded", "fetch"), resource)
		}
		assert.Equal(t, scan.TargetKindOCILayout, plain.about(byToken)[0].Target.Kind)
		_, known := started.rtMetric(fetchScraped, "scanner", "plain")
		assert.False(t, known, "nothing is decided, and nothing counted, for a scanner that is not configured to fetch")
	})

	t.Run("a scanner that is configured to fetch and does not declare it is handed content", func(t *testing.T) {
		for _, resource := range resources {
			requests := undeclaring.about(resource)
			require.Len(t, requests, 1, resource)
			assert.NotEqual(t, scan.TargetKindReference, requests[0].Target.Kind, resource)
			assert.Equal(t, "content", detail(t, "undeclaring", resource, "succeeded", "fetch"), resource)
			assert.True(t, strings.HasPrefix(detail(t, "undeclaring", resource, "succeeded", "fetch_fallback"), "scanner: "), resource)
		}
		assert.InDelta(t, len(resources), counted(t, "undeclaring", "content", "scanner"), 0)
	})

	t.Run("the report of a scanner that answers later says how its content got to it as well", func(t *testing.T) {
		for _, resource := range []string{byToken, public} {
			assert.Equal(t, "reference", detail(t, "later", resource, "succeeded", "fetch"), resource)
			assert.Empty(t, detail(t, "later", resource, "succeeded", "fetch_fallback"), resource)
		}
		// The reason content was handed over was decided when the scan was requested;
		// the task kept it while it waited, and the scan says it as the scan of a
		// scanner that answers at once says it, word for word.
		for resource, reason := range fallbacks {
			assert.Equal(t, "content", detail(t, "later", resource, "succeeded", "fetch"), resource)
			assert.True(t, strings.HasPrefix(detail(t, "later", resource, "succeeded", "fetch_fallback"), reason+": "),
				"%s: %s", resource, detail(t, "later", resource, "succeeded", "fetch_fallback"))
			assert.Equal(t, detail(t, "fetcher", resource, "succeeded", "fetch_fallback"), detail(t, "later", resource, "succeeded", "fetch_fallback"), resource)
		}
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE details IS NOT NULL`), "nothing is kept beyond the wait")
		// Why content was handed over is counted when the scan is asked for.
		for _, reason := range fallbacks {
			assert.InDelta(t, 1, counted(t, "later", "content", reason), 0, reason)
		}
		assert.InDelta(t, 2, counted(t, "later", "reference", "eligible"), 0)
	})

	t.Run("no secret of the configuration reaches a scanner", func(t *testing.T) {
		// Everything the configuration of the service holds as a secret: the logins at
		// the registries, plain and as they are sent with a request, the token
		// somebody configured, and the login at the database.
		secrets := []string{fetchConfiguredToken, db.Config.Password}
		for _, login := range logins {
			secrets = append(secrets, login.secret, login.user,
				base64.StdEncoding.EncodeToString([]byte(login.user+":"+login.secret)),
				base64.URLEncoding.EncodeToString([]byte(login.user+":"+login.secret)))
		}
		sent := wire.all()
		// A request per scan that was asked for: every scanner, every resource, and the
		// fetch that was tried again.
		require.Len(t, sent, 4*len(resources)+1)
		handed := map[string]int{}
		for _, request := range sent {
			for _, secret := range secrets {
				require.NotEmpty(t, secret)
				require.False(t, bytes.Contains(request.wire, []byte(secret)), "a request to the scanner %s holds a secret of the configuration", request.scanner)
			}
			if len(request.parts) == 1 {
				handed[request.scanner+"/reference"]++
			} else {
				handed[request.scanner+"/content"]++
			}
		}
		// Every outcome was among them: references with and without token, and content
		// for every reason there is to hand it over.
		assert.Equal(t, map[string]int{
			"fetcher/reference": 3, "fetcher/content": 4, "later/reference": 2, "later/content": 4,
			"plain/content": 6, "undeclaring/content": 6,
		}, handed)
		// The check has teeth: what a scanner is handed to fetch with is on the wire,
		// and it is a token of the registry.
		token := fetcher.about(byToken)[1].Target.Parts[0].Reference.Credential.BearerToken
		found := 0
		for _, request := range sent {
			if bytes.Contains(request.wire, []byte(token)) {
				found++
				assert.Equal(t, "fetcher", request.scanner)
				assert.Equal(t, []string{"request"}, request.parts, "a reference comes without content")
			}
		}
		assert.Equal(t, 1, found, "a token is sent to one scanner, once")
		// The tokens the registries issued for the downloads of the service itself are
		// not handed to anybody: only those that were asked for a scanner are.
		for _, issued := range opaque.Tokens() {
			for _, request := range sent {
				require.False(t, bytes.Contains(request.wire, []byte(issued)), "a token that says nothing about itself reached the scanner %s", request.scanner)
			}
		}
	})
}
