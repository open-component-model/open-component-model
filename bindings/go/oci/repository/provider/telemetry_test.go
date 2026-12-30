package provider_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/cache"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ctfrepospecv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ocirepospecv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
)

// memRegistry is an in-memory OCI distribution registry: enough of the API for
// the provider to push a component version and read it back.
type memRegistry struct {
	mu        sync.Mutex
	blobs     map[digest.Digest][]byte
	manifests map[digest.Digest]storedManifest
	tags      map[string]digest.Digest // "<name>:<tag>" to digest
	uploads   map[string][]byte
	nextID    int
}

type storedManifest struct {
	mediaType string
	content   []byte
}

func newMemRegistry(t *testing.T) *httptest.Server {
	t.Helper()
	reg := &memRegistry{
		blobs:     map[digest.Digest][]byte{},
		manifests: map[digest.Digest]storedManifest{},
		tags:      map[string]digest.Digest{},
		uploads:   map[string][]byte{},
	}
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return srv
}

func (reg *memRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case p == "":
		w.WriteHeader(http.StatusOK)
	case strings.Contains(p, "/blobs/uploads/"):
		i := strings.Index(p, "/blobs/uploads/")
		reg.serveUpload(w, r, p[:i], p[i+len("/blobs/uploads/"):])
	case strings.Contains(p, "/blobs/"):
		i := strings.LastIndex(p, "/blobs/")
		dgst := digest.Digest(p[i+len("/blobs/"):])
		content, ok := reg.blobs[dgst]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeContent(w, r, "application/octet-stream", dgst, content)
	case strings.Contains(p, "/manifests/"):
		i := strings.LastIndex(p, "/manifests/")
		reg.serveManifest(w, r, p[:i], p[i+len("/manifests/"):])
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (reg *memRegistry) serveUpload(w http.ResponseWriter, r *http.Request, name, id string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPost:
		reg.nextID++
		id = strconv.Itoa(reg.nextID)
		reg.uploads[id] = body
		w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPatch:
		reg.uploads[id] = append(reg.uploads[id], body...)
		w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
		w.Header().Set("Range", "0-"+strconv.Itoa(len(reg.uploads[id])-1))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		content := slices.Concat(reg.uploads[id], body)
		delete(reg.uploads, id)
		dgst := digest.Digest(r.URL.Query().Get("digest"))
		if dgst != digest.FromBytes(content) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reg.blobs[dgst] = content
		w.Header().Set("Location", "/v2/"+name+"/blobs/"+dgst.String())
		w.Header().Set("Docker-Content-Digest", dgst.String())
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (reg *memRegistry) serveManifest(w http.ResponseWriter, r *http.Request, name, ref string) {
	if r.Method == http.MethodPut {
		content, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dgst := digest.FromBytes(content)
		reg.manifests[dgst] = storedManifest{mediaType: r.Header.Get("Content-Type"), content: content}
		if _, err := digest.Parse(ref); err != nil {
			reg.tags[name+":"+ref] = dgst
		}
		w.Header().Set("Docker-Content-Digest", dgst.String())
		w.WriteHeader(http.StatusCreated)
		return
	}
	dgst, err := digest.Parse(ref)
	if err != nil {
		dgst = reg.tags[name+":"+ref]
	}
	m, ok := reg.manifests[dgst]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeContent(w, r, m.mediaType, dgst, m.content)
}

func writeContent(w http.ResponseWriter, r *http.Request, mediaType string, dgst digest.Digest, content []byte) {
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Docker-Content-Digest", dgst.String())
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, bytes.NewReader(content))
	}
}

func testDescriptor() *descriptor.Descriptor {
	desc := &descriptor.Descriptor{}
	desc.Meta.Version = "v2"
	desc.Component.Name = "ocm.software/test-component"
	desc.Component.Version = "v1.0.0"
	desc.Component.Provider.Name = "ocm.software"
	return desc
}

// registrySpec returns a plain HTTP repository spec for srv and the HTTP
// config the provider needs to reach it.
func registrySpec(srv *httptest.Server) (*ocirepospecv1.Repository, provider.Option) {
	cfg := &httpv1alpha1.Config{}
	cfg.PlainHTTP = new(true) // the httptest server has no TLS
	return &ocirepospecv1.Repository{BaseUrl: strings.TrimPrefix(srv.URL, "http://"), SubPath: "test"},
		provider.WithHTTPConfig(cfg)
}

// pushAndRead adds the test component version through prov and reads it back
// through a second repository, so the read goes through the caches.
func pushAndRead(t *testing.T, prov *provider.CachingComponentVersionRepositoryProvider, spec *ocirepospecv1.Repository) {
	t.Helper()
	r := require.New(t)
	desc := testDescriptor()
	repo, err := prov.GetComponentVersionRepository(t.Context(), spec, nil)
	r.NoError(err)
	r.NoError(repo.AddComponentVersion(t.Context(), desc))

	repo, err = prov.GetComponentVersionRepository(t.Context(), spec, nil)
	r.NoError(err)
	got, err := repo.GetComponentVersion(t.Context(), desc.Component.Name, desc.Component.Version)
	r.NoError(err)
	r.Equal(desc.Component.Version, got.Component.Version)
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

func spanNames(rec *tracetest.SpanRecorder) map[string]bool {
	names := map[string]bool{}
	for _, s := range rec.Ended() {
		names[s.Name()] = true
	}
	return names
}

func TestProvider_SpansReachCachesAndRequests(t *testing.T) {
	r := require.New(t)
	srv := newMemRegistry(t)
	spec, httpOpt := registrySpec(srv)
	rec := recordSpans(t)

	prov := provider.NewComponentVersionRepositoryProvider(
		httpOpt,
		provider.WithTempDir(t.TempDir()),
		provider.WithBlobCacheOptions(&cache.Options{Dir: t.TempDir()}),
		provider.WithReferenceCacheOptions(&cache.Options{Dir: t.TempDir()}),
	)
	pushAndRead(t, prov, spec)

	names := spanNames(rec)
	r.True(names[cache.SpanBlobFetch], "missing span %s in %v", cache.SpanBlobFetch, names)
	r.True(names[cache.SpanReferenceResolve], "missing span %s in %v", cache.SpanReferenceResolve, names)
	r.True(names[oci.SpanGetComponentVersion], "missing span %s in %v", oci.SpanGetComponentVersion, names)
	r.True(names["GET"], "missing span GET in %v", names)
}

func TestProvider_RepositorySpans(t *testing.T) {
	r := require.New(t)
	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	rec := recordSpans(t)

	prov := provider.NewComponentVersionRepositoryProvider()
	spec := &ctfrepospecv1.Repository{FilePath: fs.String(), AccessMode: ctfrepospecv1.AccessModeReadWrite}
	repo, err := prov.GetComponentVersionRepository(t.Context(), spec, nil)
	r.NoError(err)
	desc := testDescriptor()
	r.NoError(repo.AddComponentVersion(t.Context(), desc))
	_, err = repo.GetComponentVersion(t.Context(), desc.Component.Name, desc.Component.Version)
	r.NoError(err)

	r.True(spanNames(rec)[oci.SpanGetComponentVersion])
}
