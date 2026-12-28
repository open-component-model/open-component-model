package url_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/internal/remotestore"
	"ocm.software/open-component-model/bindings/go/oci/resolver/url"
	"ocm.software/open-component-model/bindings/go/oci/spec"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	testRepository = "repo"
	testTag        = "v1"
)

// testRegistry serves /v2/, one image manifest by tag and by digest, and the
// one layer it references.
type testRegistry struct {
	server   *httptest.Server
	manifest []byte
	manDesc  ociImageSpecV1.Descriptor
	blob     []byte
	blobDesc ociImageSpecV1.Descriptor
}

// newTestRegistry starts the registry. A non-nil blobHandler answers the blob
// GET in place of the default handler.
func newTestRegistry(t *testing.T, blobHandler http.HandlerFunc) *testRegistry {
	t.Helper()
	reg := &testRegistry{blob: []byte("layer content")}
	reg.blobDesc = ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromBytes(reg.blob),
		Size:      int64(len(reg.blob)),
	}
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    ociImageSpecV1.DescriptorEmptyJSON,
		Layers:    []ociImageSpecV1.Descriptor{reg.blobDesc},
	}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	reg.manifest = manifest
	reg.manDesc = ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/" + testRepository + "/manifests/" + testTag,
			"/v2/" + testRepository + "/manifests/" + reg.manDesc.Digest.String():
			serveContent(w, r, reg.manDesc, reg.manifest)
		case "/v2/" + testRepository + "/blobs/" + reg.blobDesc.Digest.String():
			if blobHandler != nil {
				blobHandler(w, r)
				return
			}
			serveContent(w, r, reg.blobDesc, reg.blob)
		default:
			http.NotFound(w, r)
		}
	})
	reg.server = httptest.NewServer(mux)
	t.Cleanup(reg.server.Close)
	return reg
}

func serveContent(w http.ResponseWriter, r *http.Request, desc ociImageSpecV1.Descriptor, content []byte) {
	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(content)
	}
}

func (reg *testRegistry) host() string {
	return reg.server.Listener.Addr().String()
}

// recordSpans sets a global tracer provider that records into the returned
// recorder until the test ends.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return rec
}

// clientSpans returns the ended client spans, the spans of otelhttp.
func clientSpans(rec *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	var spans []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			spans = append(spans, s)
		}
	}
	return spans
}

// statusCode returns the http.response.status_code of span and whether it is
// set.
func statusCode(span sdktrace.ReadOnlySpan) (int64, bool) {
	for _, kv := range span.Attributes() {
		if kv.Key == "http.response.status_code" {
			return kv.Value.AsInt64(), true
		}
	}
	return 0, false
}

func newResolver(t *testing.T, reg *testRegistry, opts ...url.Option) *url.CachingResolver {
	t.Helper()
	opts = append([]url.Option{url.WithBaseURL(reg.host()), url.WithPlainHTTP(true)}, opts...)
	resolver, err := url.New(opts...)
	require.NoError(t, err)
	return resolver
}

func storeFor(t *testing.T, resolver *url.CachingResolver, reg *testRegistry) spec.Store {
	t.Helper()
	store, err := resolver.StoreForReference(t.Context(), reg.host()+"/"+testRepository+":"+testTag)
	require.NoError(t, err)
	return store
}

func fetchAll(t *testing.T, store spec.Store, desc ociImageSpecV1.Descriptor) []byte {
	t.Helper()
	rc, err := store.Fetch(t.Context(), desc)
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	return data
}

// readAll resolves the tag and fetches the manifest and the layer.
func readAll(t *testing.T, store spec.Store, reg *testRegistry) {
	t.Helper()
	r := require.New(t)
	desc, err := store.Resolve(t.Context(), testTag)
	r.NoError(err)
	r.Equal(reg.manDesc.Digest, desc.Digest)
	r.Equal(reg.manifest, fetchAll(t, store, desc))
	r.Equal(reg.blob, fetchAll(t, store, reg.blobDesc))
}

func storeClient(t *testing.T, store spec.Store) remote.Client {
	t.Helper()
	remoteStore, ok := store.(*remotestore.RemoteStore)
	require.True(t, ok, "expected a bare RemoteStore, got %T", store)
	return remoteStore.Registry.Client
}

func TestResolver_HTTPSpans(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	rec := recordSpans(t)
	resolver := newResolver(t, reg, url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	readAll(t, storeFor(t, resolver, reg), reg)

	var heads, gets int
	for _, s := range rec.Ended() {
		if s.SpanKind() != trace.SpanKindClient {
			continue
		}
		switch s.Name() {
		case "HEAD":
			heads++
		case "GET":
			gets++
		}
	}
	r.Equal(1, heads, "manifest resolve")
	r.Equal(2, gets, "manifest and blob fetch")
}

func TestResolver_RedirectSpansBothHops(t *testing.T) {
	r := require.New(t)
	blob := []byte("layer content")
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(blob)
	}))
	t.Cleanup(storage.Close)
	reg := newTestRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/some/storage/object", http.StatusTemporaryRedirect)
	})
	rec := recordSpans(t)
	client := &auth.Client{Client: &http.Client{}}
	resolver := newResolver(t, reg, url.WithBaseClient(client))
	store := storeFor(t, resolver, reg)

	r.Equal(blob, fetchAll(t, store, reg.blobDesc))
	r.IsType(&auth.Client{}, storeClient(t, store))

	var statuses []int64
	for _, s := range clientSpans(rec) {
		code, ok := statusCode(s)
		r.True(ok, "span %s has no status code", s.Name())
		statuses = append(statuses, code)
	}
	r.ElementsMatch([]int64{http.StatusTemporaryRedirect, http.StatusOK}, statuses)
}

// TestResolver_RetriedRequestOneSpan pins that the span sits outside the retry
// transport of the OCM HTTP client: a fetch that the client retries after a
// 503 gets one span, with the final status.
func TestResolver_RetriedRequestOneSpan(t *testing.T) {
	r := require.New(t)
	var attempts atomic.Int32
	var reg *testRegistry
	reg = newTestRegistry(t, func(w http.ResponseWriter, req *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serveContent(w, req, reg.blobDesc, reg.blob)
	})
	rec := recordSpans(t)
	retries := 2
	hc := ocmhttp.New(ocmhttp.WithConfig(&httpv1alpha1.Config{
		Retry: &httpv1alpha1.RetryConfig{
			MaxRetries: &retries,
			MinWait:    typesv1.NewDuration(time.Millisecond),
			MaxWait:    typesv1.NewDuration(5 * time.Millisecond),
		},
	}))
	resolver := newResolver(t, reg, url.WithBaseClient(&auth.Client{Client: hc}))

	r.Equal(reg.blob, fetchAll(t, storeFor(t, resolver, reg), reg.blobDesc))

	r.Equal(int32(2), attempts.Load(), "server attempts")
	spans := clientSpans(rec)
	r.Len(spans, 1)
	code, ok := statusCode(spans[0])
	r.True(ok, "status code missing")
	r.EqualValues(http.StatusOK, code)
}

func TestResolver_TransportError(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	reg.server.Close()
	rec := recordSpans(t)
	resolver := newResolver(t, reg, url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	_, err := storeFor(t, resolver, reg).Resolve(t.Context(), testTag)
	r.Error(err)

	spans := clientSpans(rec)
	r.Len(spans, 1)
	r.Equal(codes.Error, spans[0].Status().Code)
	_, ok := statusCode(spans[0])
	r.False(ok, "status code set without a response")
}

func TestResolver_ClientTypePreserved(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	transport := &http.Transport{}
	hc := &http.Client{Transport: transport}
	client := &auth.Client{Client: hc}
	resolver := newResolver(t, reg, url.WithBaseClient(client))

	got := storeClient(t, storeFor(t, resolver, reg))
	authClient, ok := got.(*auth.Client)
	r.True(ok, "expected *auth.Client, got %T", got)
	r.NotSame(client, authClient)
	r.NotSame(hc, authClient.Client)
	r.Same(hc, client.Client, "the caller's auth client changed")
	r.Same(transport, hc.Transport, "the caller's transport changed")
}

func TestResolver_PlainHTTPClientWrapped(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	rec := recordSpans(t)
	transport := &http.Transport{}
	hc := &http.Client{Transport: transport}
	resolver := newResolver(t, reg, url.WithBaseClient(hc))
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.IsType(&http.Client{}, storeClient(t, store))
	r.Same(transport, hc.Transport, "the caller's transport changed")
	r.Len(clientSpans(rec), 3, "total requests")
}

func TestResolver_SetClientInstruments(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	rec := recordSpans(t)
	resolver := newResolver(t, reg)
	client := &auth.Client{Client: &http.Client{}}
	resolver.SetClient(client)
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.NotSame(client, storeClient(t, store))
	r.Len(clientSpans(rec), 3, "total requests")
}

// TestResolver_NilInnerClient pins that a client without an *http.Client to
// wrap is passed through as is instead of making New panic. oras falls back
// to http.DefaultClient for an auth.Client without Client, so such a client
// stays valid but is not instrumented.
func TestResolver_NilInnerClient(t *testing.T) {
	tests := []struct {
		name   string
		client remote.Client
	}{
		{name: "auth client without http client", client: &auth.Client{}},
		{name: "nil http client", client: (*http.Client)(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			reg := newTestRegistry(t, nil)

			resolver := newResolver(t, reg, url.WithBaseClient(tt.client))

			r.Same(tt.client, storeClient(t, storeFor(t, resolver, reg)))
		})
	}
}

// customClient is a remote.Client whose transport the resolver cannot reach.
type customClient struct{ hc *http.Client }

func (c *customClient) Do(req *http.Request) (*http.Response, error) { return c.hc.Do(req) }

func TestResolver_UnknownClientTypeLeftAlone(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	rec := recordSpans(t)
	client := &customClient{hc: &http.Client{}}
	resolver := newResolver(t, reg, url.WithBaseClient(client))
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.Same(client, storeClient(t, store))
	r.Empty(clientSpans(rec))
}

// signedQuery is the query of a pre-signed storage URL, as a registry hands
// out in the redirect of a blob GET.
const signedQuery = "X-Amz-Credential=secret-credential&X-Amz-Security-Token=secret-token&X-Amz-Signature=secret-signature"

// requireNoSecretInSpans fails when any span attribute, event attribute or
// status text holds a value of [signedQuery].
func requireNoSecretInSpans(t *testing.T, spans []sdktrace.ReadOnlySpan) {
	t.Helper()
	r := require.New(t)
	r.NotEmpty(spans)
	for _, s := range spans {
		r.NotContains(s.Status().Description, "secret-", "status of span %s", s.Name())
		for _, kv := range s.Attributes() {
			r.NotContains(kv.Value.String(), "secret-", "attribute %s of span %s", kv.Key, s.Name())
		}
		for _, ev := range s.Events() {
			for _, kv := range ev.Attributes {
				r.NotContains(kv.Value.String(), "secret-", "attribute %s of event %s of span %s", kv.Key, ev.Name, s.Name())
			}
		}
	}
}

func TestResolver_SpansRedactSignedRedirectURL(t *testing.T) {
	r := require.New(t)
	blob := []byte("layer content")
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(blob)
	}))
	t.Cleanup(storage.Close)
	reg := newTestRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/bucket/object?"+signedQuery, http.StatusTemporaryRedirect)
	})
	rec := recordSpans(t)
	resolver := newResolver(t, reg, url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	r.Equal(blob, fetchAll(t, storeFor(t, resolver, reg), reg.blobDesc))

	spans := rec.Ended()
	requireNoSecretInSpans(t, spans)
	var storageHop bool
	for _, s := range spans {
		for _, kv := range s.Attributes() {
			if kv.Key == "url.full" && kv.Value.AsString() == storage.URL+"/bucket/object?X-Amz-Credential=REDACTED&X-Amz-Security-Token=REDACTED&X-Amz-Signature=REDACTED" {
				storageHop = true
			}
		}
	}
	r.True(storageHop, "no span with the redacted storage URL")
}

func TestResolver_SpansRedactSignedURLInTransportError(t *testing.T) {
	r := require.New(t)
	storage := httptest.NewServer(http.NotFoundHandler())
	storageURL := storage.URL
	storage.Close()
	reg := newTestRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storageURL+"/bucket/object?"+signedQuery, http.StatusTemporaryRedirect)
	})
	rec := recordSpans(t)
	resolver := newResolver(t, reg, url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	_, err := storeFor(t, resolver, reg).Fetch(t.Context(), reg.blobDesc)
	r.Error(err)

	spans := rec.Ended()
	requireNoSecretInSpans(t, spans)
	var failed bool
	for _, s := range spans {
		if s.Status().Code == codes.Error {
			failed = true
		}
	}
	r.True(failed, "no failed span for the transport error")
}
