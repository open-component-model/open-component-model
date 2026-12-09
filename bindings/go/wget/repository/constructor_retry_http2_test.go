package repository_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/blob"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/constructor"
	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	constructorv1 "ocm.software/open-component-model/bindings/go/constructor/spec/v1"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	wgetrepository "ocm.software/open-component-model/bindings/go/wget/repository"
)

// startResettingH2Server starts a raw HTTP/2 TLS server that sends 200 OK and
// partial body bytes followed by RST_STREAM(INTERNAL_ERROR) on the first
// failCount requests for any path matching failPath (or all paths when
// failPath is empty), and serves the full payload on subsequent requests.
func startResettingH2Server(t *testing.T, payload []byte, failPath string, failCount int32) (addr string, cert *x509.Certificate, hits *atomic.Int32) {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	tlsCfg, cert := ts.TLS.Clone(), ts.Certificate()
	ts.Close()
	tlsCfg.NextProtos = []string{"h2"}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	require.NoError(t, err)

	hits = &atomic.Int32{}
	failHits := &atomic.Int32{}
	var (
		wg       sync.WaitGroup
		connsMu  sync.Mutex
		accepted []net.Conn
	)
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			accepted = append(accepted, c)
			connsMu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				serveResettingH2Conn(c, payload, failPath, failCount, hits, failHits)
			}()
		}
	}()

	return ln.Addr().String(), cert, hits
}

func serveResettingH2Conn(c net.Conn, payload []byte, failPath string, failCount int32, hits, failHits *atomic.Int32) {
	defer func() { _ = c.Close() }()
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(c, preface); err != nil {
		return
	}
	fr := http2.NewFramer(c, c)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	if err := fr.WriteSettings(); err != nil {
		return
	}
	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	streamPaths := make(map[uint32]string)

	respond := func(streamID uint32, reqPath string) bool {
		hits.Add(1)
		shouldFail := false
		if failPath == "" || reqPath == failPath {
			shouldFail = failHits.Add(1) <= failCount
		}
		hbuf.Reset()
		_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
		_ = enc.WriteField(hpack.HeaderField{Name: "content-length", Value: strconv.Itoa(len(payload))})
		_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/gzip"})
		if err := fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      streamID,
			BlockFragment: hbuf.Bytes(),
			EndStream:     false,
			EndHeaders:    true,
		}); err != nil {
			return false
		}
		if shouldFail {
			half := len(payload) / 2
			if half == 0 {
				half = 1
			}
			_ = fr.WriteData(streamID, false, payload[:half])
			_ = fr.WriteRSTStream(streamID, http2.ErrCodeInternal)
		} else {
			_ = fr.WriteData(streamID, true, payload)
		}
		return true
	}

	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				_ = fr.WritePing(true, f.Data)
			}
		case *http2.MetaHeadersFrame:
			var reqPath string
			for _, hf := range f.Fields {
				if hf.Name == ":path" {
					reqPath = hf.Value
				}
			}
			if f.StreamEnded() {
				if !respond(f.StreamID, reqPath) {
					return
				}
			} else {
				streamPaths[f.StreamID] = reqPath
			}
		case *http2.DataFrame:
			if f.StreamEnded() {
				reqPath := streamPaths[f.StreamID]
				delete(streamPaths, f.StreamID)
				if !respond(f.StreamID, reqPath) {
					return
				}
			}
		}
	}
}

type memTargetRepo struct {
	mu    sync.Mutex
	descs []*descriptor.Descriptor
}

func (m *memTargetRepo) AddComponentVersion(_ context.Context, desc *descriptor.Descriptor) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.descs = append(m.descs, desc)
	return nil
}

func (m *memTargetRepo) GetComponentVersion(_ context.Context, _, _ string) (*descriptor.Descriptor, error) {
	return nil, repository.ErrNotFound
}

func (m *memTargetRepo) AddLocalResource(_ context.Context, _, _ string, res *descriptor.Resource, _ blob.ReadOnlyBlob) (*descriptor.Resource, error) {
	return res, nil
}

func (m *memTargetRepo) AddLocalSource(_ context.Context, _, _ string, src *descriptor.Source, _ blob.ReadOnlyBlob) (*descriptor.Source, error) {
	return src, nil
}

func (m *memTargetRepo) GetTargetRepository(_ context.Context, _ *constructorruntime.Component) (constructor.TargetRepository, error) {
	return m, nil
}

type staticDigestProvider struct {
	proc constructor.ResourceDigestProcessor
}

func (p *staticDigestProvider) GetDigestProcessor(_ context.Context, _ *descriptor.Resource) (constructor.ResourceDigestProcessor, error) {
	return p.proc, nil
}

func parseConstructorSpec(t *testing.T, resourcesYAML string) *constructorruntime.ComponentConstructor {
	t.Helper()
	raw := fmt.Sprintf(`
components:
  - name: ocm.software/test-component
    version: v1.0.0
    provider:
      name: test-provider
    resources:
      %s
`, resourcesYAML)
	var spec constructorv1.ComponentConstructor
	require.NoError(t, yaml.Unmarshal([]byte(raw), &spec))
	return constructorruntime.ConvertToRuntimeConstructor(&spec)
}

func newWgetRepoForCert(cert *x509.Certificate) *wgetrepository.ResourceRepository {
	httpCfg := &httpv1alpha1.Config{
		TLSConfig: httpv1alpha1.TLSConfig{
			RootCAsPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})),
		},
	}
	return wgetrepository.NewResourceRepository(
		wgetrepository.WithHTTPClient(ocmhttp.New(ocmhttp.WithConfig(httpCfg))),
		wgetrepository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}),
	)
}

func TestConstruct_RetriesWgetDigestOnHTTP2StreamInternalError(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("stemcell-data-"), 512)
	addr, cert, hits := startResettingH2Server(t, payload, "", 1)

	comp := parseConstructorSpec(t, fmt.Sprintf(`
      - name: ali-stemcell-jammy
        type: maven
        version: "1.1517"
        relation: external
        access:
          type: wget/v1
          url: "https://%s/ali-kvm-ubuntu-jammy-1.1517.tgz"
`, addr))

	target := &memTargetRepo{}
	c := constructor.NewDefaultConstructor(comp, constructor.Options{
		TargetRepositoryProvider:        target,
		ResourceDigestProcessorProvider: &staticDigestProvider{proc: newWgetRepoForCert(cert)},
		AccessSpecificationScheme:       runtime.NewScheme(),
	})

	require.NoError(t, c.Construct(t.Context()))
	require.Equal(t, int32(2), hits.Load(), "expected initial failed attempt + 1 successful retry")

	require.Len(t, target.descs, 1)
	require.Len(t, target.descs[0].Component.Resources, 1)
	require.NotNil(t, target.descs[0].Component.Resources[0].Digest)
	require.Equal(t, godigest.FromBytes(payload).Encoded(), target.descs[0].Component.Resources[0].Digest.Value)
}

func TestConstruct_ConcurrentWgetResourcesSurviveHTTP2StreamReset(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("multiplexed-payload-"), 256)
	addr, cert, hits := startResettingH2Server(t, payload, "/res-3.tgz", 1)

	var sb strings.Builder
	const total = 6
	for i := range total {
		fmt.Fprintf(&sb, `
      - name: res-%d
        type: maven
        version: "1.0.0"
        relation: external
        access:
          type: wget/v1
          url: "https://%s/res-%d.tgz"
`, i, addr, i)
	}
	comp := parseConstructorSpec(t, strings.TrimSpace(sb.String()))

	target := &memTargetRepo{}
	c := constructor.NewDefaultConstructor(comp, constructor.Options{
		TargetRepositoryProvider:        target,
		ResourceDigestProcessorProvider: &staticDigestProvider{proc: newWgetRepoForCert(cert)},
		AccessSpecificationScheme:       runtime.NewScheme(),
		ConcurrencyLimit:                4,
	})

	require.NoError(t, c.Construct(t.Context()))
	require.Equal(t, int32(total+1), hits.Load(), "expected 1 retry for the reset stream")

	require.Len(t, target.descs, 1)
	require.Len(t, target.descs[0].Component.Resources, total)
	wantDigest := godigest.FromBytes(payload).Encoded()
	for _, r := range target.descs[0].Component.Resources {
		require.NotNil(t, r.Digest)
		require.Equal(t, wantDigest, r.Digest.Value)
	}
}

func TestConstruct_DoesNotRetryNonRepeatableWgetPOST(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("post-response-"), 256)
	addr, cert, hits := startResettingH2Server(t, payload, "", 1)

	comp := parseConstructorSpec(t, fmt.Sprintf(`
      - name: post-resource
        type: blob
        version: "1.0.0"
        relation: external
        access:
          type: wget/v1
          url: "https://%s/trigger"
          verb: POST
`, addr))

	c := constructor.NewDefaultConstructor(comp, constructor.Options{
		TargetRepositoryProvider:        &memTargetRepo{},
		ResourceDigestProcessorProvider: &staticDigestProvider{proc: newWgetRepoForCert(cert)},
		AccessSpecificationScheme:       runtime.NewScheme(),
	})

	err := c.Construct(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, "INTERNAL_ERROR")
	require.Equal(t, int32(1), hits.Load(), "non-repeatable POST must never be retried")
}

func TestConstruct_ExhaustsRetriesOnPersistentHTTP2StreamError(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("failing-"), 256)
	addr, cert, hits := startResettingH2Server(t, payload, "", 10)

	comp := parseConstructorSpec(t, fmt.Sprintf(`
      - name: always-fails
        type: maven
        version: "1.0.0"
        relation: external
        access:
          type: wget/v1
          url: "https://%s/always-fails.tgz"
`, addr))

	c := constructor.NewDefaultConstructor(comp, constructor.Options{
		TargetRepositoryProvider:        &memTargetRepo{},
		ResourceDigestProcessorProvider: &staticDigestProvider{proc: newWgetRepoForCert(cert)},
		AccessSpecificationScheme:       runtime.NewScheme(),
	})

	err := c.Construct(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, "INTERNAL_ERROR")
	require.Equal(t, int32(3), hits.Load())
}

func TestConstruct_RetriesWgetDigestOnMidBodyConnectionClose(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("truncated-body-"), 256)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempt := hits.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if attempt == 1 {
			_, _ = w.Write(payload[:len(payload)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Hijack and close the TCP connection mid-body so the client sees io.ErrUnexpectedEOF.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	wgetRepo := wgetrepository.NewResourceRepository(
		wgetrepository.WithHTTPClient(ocmhttp.New()),
		wgetrepository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}),
	)

	comp := parseConstructorSpec(t, fmt.Sprintf(`
      - name: truncated-resource
        type: maven
        version: "1.0.0"
        relation: external
        access:
          type: wget/v1
          url: %q
`, srv.URL+"/file.tgz"))

	target := &memTargetRepo{}
	c := constructor.NewDefaultConstructor(comp, constructor.Options{
		TargetRepositoryProvider:        target,
		ResourceDigestProcessorProvider: &staticDigestProvider{proc: wgetRepo},
		AccessSpecificationScheme:       runtime.NewScheme(),
	})

	require.NoError(t, c.Construct(t.Context()))
	require.Equal(t, int32(2), hits.Load())

	require.Len(t, target.descs, 1)
	require.Equal(t, godigest.FromBytes(payload).Encoded(), target.descs[0].Component.Resources[0].Digest.Value)
}
