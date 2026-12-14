package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// streamResetPayloadSize keeps the tests fast while leaving room to abort
	// well after the response headers.
	streamResetPayloadSize = 4 << 20
	// streamResetAfter is how many body bytes an aborted GET delivers before
	// its HTTP/2 stream is reset.
	streamResetAfter = 1 << 20

	// nexusImage is also pinned in transfer/integration and oci/integration;
	// update all three together.
	nexusImage = "sonatype/nexus3:3.96.3"
)

// Test_Integration_AddComponentVersion_WgetAccess_StreamResetRetried reproduces
// the customer failure of `ocm add cv` against Nexus behind CloudFront: the
// source sends no checksum header, so the wget digest processor downloads and
// hashes the resource, and the HTTP/2 stream is reset (RST_STREAM
// INTERNAL_ERROR) in the middle of the body. That happens after the response
// headers, so the transport retry does not cover it; the digest processor must
// download the resource again instead of failing with
//
//	error reading resource for digest processing: stream error: stream ID N; INTERNAL_ERROR; received from peer
func Test_Integration_AddComponentVersion_WgetAccess_StreamResetRetried(t *testing.T) {
	t.Parallel()
	payload := wgetTransientPayload(streamResetPayloadSize)

	// newServer starts a TLS HTTP/2 server without checksum headers whose GETs
	// for which abort returns true are reset mid-body.
	newServer := func(t *testing.T, abort func(get int32) bool) (srv *httptest.Server, heads, gets *atomic.Int32) {
		t.Helper()
		heads, gets = &atomic.Int32{}, &atomic.Int32{}
		srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			assert.Equal(t, 2, req.ProtoMajor, "the CLI must talk HTTP/2 to reproduce RST_STREAM")
			// No X-Checksum-* / Content-Digest: like Nexus, nothing to pin from a HEAD.
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			if req.Method == http.MethodHead {
				heads.Add(1)
				return
			}
			if abort(gets.Add(1)) {
				_, _ = w.Write(payload[:streamResetAfter])
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler) // HTTP/2 server answers with RST_STREAM INTERNAL_ERROR
			}
			_, _ = w.Write(payload)
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv, heads, gets
	}

	t.Run("a reset of the first GET is retried", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		srv, heads, gets := newServer(t, func(get int32) bool { return get == 1 })

		const componentName, componentVersion = "ocm.software/wget-stream-reset", "1.0.0"
		ctfDir := filepath.Join(t.TempDir(), "ctf")
		r.NoError(wgetTransientAddCV(t, wgetTransientConfig(t, srv, ""), ctfDir, componentName, componentVersion, srv.URL+"/large-artifact.tgz"),
			"add cv must survive a transient HTTP/2 stream reset")

		res := wgetTransientReadResource(t, ctfDir, componentName, componentVersion)
		r.NotNil(res.Digest, "the wget digest processor must set a digest")
		r.Equal("SHA-256", res.Digest.HashAlgorithm)
		r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)
		r.Equal(wgetTransientSHA256(payload), res.Digest.Value, "the digest must be the SHA-256 of the full payload")
		r.Equal(int32(2), gets.Load(), "the aborted GET must be followed by exactly one successful GET")
		r.Equal(int32(1), heads.Load(), "one HEAD peeks for an advertised checksum")
	})

	t.Run("a reset of every GET fails after the retries and reports the stream error once", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		srv, heads, gets := newServer(t, func(int32) bool { return true })

		ctfDir := filepath.Join(t.TempDir(), "ctf")
		err := wgetTransientAddCV(t, wgetTransientConfig(t, srv, ""), ctfDir, "ocm.software/wget-stream-reset-always", "1.0.0", srv.URL+"/large-artifact.tgz")
		r.ErrorContains(err, "with digest processor: error reading resource for digest processing: after 3 attempts: stream error: stream ID")
		msg := err.Error()
		r.Contains(msg, "INTERNAL_ERROR; received from peer")
		r.Equal(1, strings.Count(msg, "stream error: stream ID"), "the stream error must be reported once: %s", msg)
		r.Equal(int32(3), gets.Load(), "the digest processor makes 3 attempts")
		r.Equal(int32(1), heads.Load(), "one HEAD peeks for an advertised checksum")
	})
}

// Test_Integration_AddComponentVersion_WgetAccess_NexusBehindCDN is the end-to-end
// variant of the customer setup: a real Nexus Repository 3 serves a Maven artifact
// through a TLS HTTP/2 reverse proxy (standing in for CloudFront) that resets the
// stream of the first proxied GET in the middle of the body. Nexus advertises no
// SHA-256 the wget digest processor accepts, so it downloads and hashes; Wget
// credentials for the proxy host authenticate against Nexus.
func Test_Integration_AddComponentVersion_WgetAccess_NexusBehindCDN(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Nexus integration test in short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	t.Parallel()
	r := require.New(t)

	baseURL, adminPassword := startNexus(t)

	payload := wgetTransientPayload(streamResetPayloadSize)
	const artifactPath = "/repository/maven-releases/software/ocm/large-artifact/1.0.0/large-artifact-1.0.0.bin"
	status, body := nexusRequest(t, http.MethodPut, baseURL+artifactPath, adminPassword, "application/octet-stream", payload)
	r.Equal(http.StatusCreated, status, "uploading the artifact to maven-releases: %s", body)

	target, err := url.Parse(baseURL)
	r.NoError(err)
	var heads, gets atomic.Int32
	proxy := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}}
	cdn := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, 2, req.ProtoMajor, "the CLI must talk HTTP/2 to the CDN")
		switch req.Method {
		case http.MethodHead:
			heads.Add(1)
		case http.MethodGet:
			if gets.Add(1) == 1 {
				w = &wgetTransientAbortingWriter{ResponseWriter: w, after: streamResetAfter}
			}
		}
		proxy.ServeHTTP(w, req)
	}))
	cdn.EnableHTTP2 = true
	cdn.StartTLS()
	t.Cleanup(cdn.Close)

	cdnURL, err := url.Parse(cdn.URL)
	r.NoError(err)
	creds := fmt.Sprintf(`
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: Wget/v1
      hostname: %q
      port: %q
      scheme: https
    credentials:
    - type: WgetCredentials/v1
      username: admin
      password: %q`, cdnURL.Hostname(), cdnURL.Port(), adminPassword)
	cfgPath := wgetTransientConfig(t, cdn, creds)

	const componentName, componentVersion = "ocm.software/wget-nexus-cdn", "1.0.0"
	ctfDir := filepath.Join(t.TempDir(), "ctf")
	r.NoError(wgetTransientAddCV(t, cfgPath, ctfDir, componentName, componentVersion, cdn.URL+artifactPath),
		"add cv must survive a transient HTTP/2 stream reset")

	res := wgetTransientReadResource(t, ctfDir, componentName, componentVersion)
	r.NotNil(res.Digest, "the wget digest processor must set a digest")
	r.Equal("SHA-256", res.Digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", res.Digest.NormalisationAlgorithm)
	r.Equal(wgetTransientSHA256(payload), res.Digest.Value, "the digest must be the SHA-256 of the Nexus artifact")
	r.Equal(int32(2), gets.Load(), "the aborted GET must be followed by exactly one successful GET")
	r.Equal(int32(1), heads.Load(), "one HEAD peeks for an advertised checksum")
}

// wgetTransientAbortingWriter passes the first after body bytes through, flushes them and
// then resets the HTTP/2 stream by panicking with http.ErrAbortHandler, as a CDN
// edge that drops the origin connection mid-transfer does.
type wgetTransientAbortingWriter struct {
	http.ResponseWriter
	after   int
	written int
}

func (w *wgetTransientAbortingWriter) Write(p []byte) (int, error) {
	if left := w.after - w.written; len(p) >= left {
		n, _ := w.ResponseWriter.Write(p[:left])
		w.written += n
		_ = http.NewResponseController(w.ResponseWriter).Flush()
		panic(http.ErrAbortHandler)
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += n
	return n, err
}

func (w *wgetTransientAbortingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// wgetTransientConfig writes an OCM config that trusts srv's certificate via
// rootCAsPEMFile, followed by the extra configuration entries.
func wgetTransientConfig(t *testing.T, srv *httptest.Server, extra string) string {
	t.Helper()
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	cfg := fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: http.config.ocm.software/v1alpha1
  rootCAsPEMFile: %q%s
`, caPath, extra)
	cfgPath := filepath.Join(dir, "ocmconfig.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	return cfgPath
}

// wgetTransientAddCV runs `ocm add cv` for a component with one wget/v1
// resource into the CTF at ctfDir and returns the command error.
func wgetTransientAddCV(t *testing.T, cfgPath, ctfDir, name, version, resourceURL string) error {
	t.Helper()
	constructor := fmt.Sprintf(`components:
- name: %s
  version: %q
  provider:
    name: ocm.software
  resources:
  - name: large-artifact
    version: %q
    type: blob
    access:
      type: wget/v1
      url: %s
      mediaType: application/octet-stream
`, name, version, version, resourceURL)
	constructorPath := filepath.Join(t.TempDir(), "component-constructor.yaml")
	require.NoError(t, os.WriteFile(constructorPath, []byte(constructor), 0o600))

	addCMD := cmd.New()
	addCMD.SetArgs([]string{
		"add", "component-version",
		"--config", cfgPath,
		"--constructor", constructorPath,
		"--repository", ctfDir,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	return addCMD.ExecuteContext(ctx)
}

func wgetTransientReadResource(t *testing.T, ctfDir, name, version string) descriptor.Resource {
	t.Helper()
	r := require.New(t)
	fs, err := filesystem.NewFS(ctfDir, os.O_RDONLY)
	r.NoError(err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))))
	r.NoError(err)
	desc, err := repo.GetComponentVersion(t.Context(), name, version)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	return desc.Component.Resources[0]
}

func wgetTransientPayload(size int) []byte {
	p := make([]byte, size)
	for i := range p {
		p[i] = byte(i*31 + i>>8 + i>>16)
	}
	return p
}

func wgetTransientSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// startNexus starts a Nexus Repository 3 container, accepts the Community Edition
// EULA and disables anonymous access, so reads need the admin credentials. It
// returns the base URL and the admin password. The default maven-releases
// repository is used as is. Adapted from startNexus in transfer/integration,
// which also creates repositories this test does not need.
func startNexus(t *testing.T) (baseURL, adminPassword string) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()

	container, err := testcontainers.Run(ctx, nexusImage,
		testcontainers.WithExposedPorts("8081/tcp"),
		testcontainers.WithEnv(map[string]string{
			"INSTALL4J_ADD_VM_PARAMS": "-Xms1g -Xmx1g -XX:MaxDirectMemorySize=1g -Djava.util.prefs.userRoot=/nexus-data/javaprefs",
		}),
		// The Nexus JVM routinely needs more than the default 60s deadline.
		testcontainers.WithWaitStrategyAndDeadline(5*time.Minute, wait.ForHTTP("/service/rest/v1/status/writable").WithPort("8081/tcp").WithStartupTimeout(5*time.Minute)),
	)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(testcontainers.TerminateContainer(container)) })
	hostPort, err := container.PortEndpoint(ctx, "8081/tcp", "")
	r.NoError(err)
	baseURL = "http://" + hostPort

	rc, err := container.CopyFileFromContainer(ctx, "/nexus-data/admin.password")
	r.NoError(err)
	password, err := io.ReadAll(rc)
	r.NoError(err)
	r.NoError(rc.Close())
	adminPassword = string(bytes.TrimSpace(password))

	// Nexus Community Edition blocks uploads until the EULA is accepted.
	eulaURL := baseURL + "/service/rest/v1/system/eula"
	status, body := nexusRequest(t, http.MethodGet, eulaURL, adminPassword, "", nil)
	if status != http.StatusNotFound {
		r.Equal(http.StatusOK, status, string(body))
		var eula map[string]any
		r.NoError(json.Unmarshal(body, &eula))
		eula["accepted"] = true
		accepted, err := json.Marshal(eula, runtime.JSONOptions)
		r.NoError(err)
		status, body = nexusRequest(t, http.MethodPost, eulaURL, adminPassword, "application/json", accepted)
		r.Equal(http.StatusNoContent, status, string(body))
	}

	status, body = nexusRequest(t, http.MethodPut, baseURL+"/service/rest/v1/security/anonymous", adminPassword, "application/json",
		[]byte(`{"enabled":false,"userId":"anonymous","realmName":"NexusAuthorizingRealm"}`))
	r.Equal(http.StatusOK, status, string(body))
	return baseURL, adminPassword
}

// nexusClient bounds the setup requests to Nexus, which http.DefaultClient would not.
var nexusClient = &http.Client{Timeout: time.Minute}

// nexusRequest sends a request as the Nexus admin and returns status and body.
func nexusRequest(t *testing.T, method, target, password, contentType string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, bytes.NewReader(body))
	require.NoError(t, err)
	req.SetBasicAuth("admin", password)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := nexusClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, respBody
}
