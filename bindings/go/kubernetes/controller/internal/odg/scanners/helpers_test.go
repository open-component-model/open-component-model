package scanners_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
)

// wait bounds every wait of the tests of this package.
const wait = 20 * time.Second

// stub is a scanner whose capabilities a test can change and break.
type stub struct {
	mu           sync.Mutex
	capabilities scan.Capabilities
	err          error
	delay        time.Duration
}

func newStub(name string) *stub {
	return &stub{capabilities: scan.Capabilities{
		Name: name, Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	}}
}

func (s *stub) set(change func(*scan.Capabilities), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if change != nil {
		change(&s.capabilities)
	}
	s.err = err
}

func (s *stub) Capabilities(context.Context) (scan.Capabilities, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities, s.err
}

func (s *stub) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	started := time.Now()
	s.mu.Lock()
	delay := s.delay
	s.mu.Unlock()
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	score := 9.8
	return &scan.Report{
		Target: req.Target.Kind,
		Results: []scan.PlatformResult{{Vulnerabilities: []scan.VulnerabilityFinding{{
			PackageName: "openssl", PackageVersion: "1.1.1", CVE: "CVE-2024-0001", CVSSScore: &score,
		}}}},
		StartedAt:  started,
		FinishedAt: time.Now(),
	}, nil
}

// arrival is what the scanner service saw of one request.
type arrival struct {
	method, path, remoteAddr, userAgent string
	protoMajor                          int
}

// scannerService is a scanner service that serves the scanner contract over TLS, with
// HTTP/2 on offer, and notes the requests that arrive.
type scannerService struct {
	*httptest.Server

	mu       sync.Mutex
	arrivals []arrival
}

// serveScanner runs a scanner service for the test.
func serveScanner(t *testing.T, scanner scan.Scanner) *scannerService {
	t.Helper()
	s := &scannerService{}
	contract := service.NewHandler(scanner, 64, t.TempDir())
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.arrivals = append(s.arrivals, arrival{
			method: r.Method, path: r.URL.Path, remoteAddr: r.RemoteAddr, userAgent: r.UserAgent(), protoMajor: r.ProtoMajor,
		})
		s.mu.Unlock()
		contract.ServeHTTP(w, r)
	}))
	// What the client speaks is its choice: the service offers both.
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// arrived returns the requests for the given method and path that arrived so far.
func (s *scannerService) arrived(method, path string) []arrival {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matching []arrival
	for _, a := range s.arrivals {
		if a.method == method && a.path == path {
			matching = append(matching, a)
		}
	}
	return matching
}

// host returns the host:port of the service.
func (s *scannerService) host(t *testing.T) string {
	t.Helper()
	parsed, err := url.Parse(s.URL)
	require.NoError(t, err)
	return parsed.Host
}

// caFile writes the certificate of the service to a file and returns its path.
func (s *scannerService) caFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	require.NoError(t, os.WriteFile(path, encoded, 0o600))
	return path
}

// trusting returns the http.config.ocm.software entry that makes the certificate of the
// service trusted for its host, together with further settings of the entry.
func (s *scannerService) trusting(t *testing.T, settings ...string) string {
	t.Helper()
	return fmt.Sprintf("  - type: http.config.ocm.software/v1alpha1\n%s    hosts:\n      %q:\n        rootCAsPEMFile: %q\n",
		strings.Join(settings, ""), s.host(t), s.caFile(t))
}

// configuration decodes a generic configuration made of the given entries.
func configuration(t *testing.T, entries ...string) *genericv1.Config {
	t.Helper()
	var generic genericv1.Config
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n" + strings.Join(entries, "")
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(document), &generic), document)
	return &generic
}

// scanConfig returns the scan configuration with the given scanner entries.
func scanConfig(t *testing.T, scannerEntries ...string) *scanv1alpha1.Config {
	t.Helper()
	cfg, err := scanv1alpha1.LookupConfig(configuration(t,
		"  - type: scan.config.ocm.software/v1alpha1\n    scanners:\n"+strings.Join(scannerEntries, "")))
	require.NoError(t, err)
	return cfg
}

// request is a scan of a small file.
func request() scan.Request {
	return scan.Request{
		Resource: scan.Resource{Name: "tool", Type: "blob"},
		Target: scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{
			Content: direct.NewFromBytes([]byte(strings.Repeat("content of the file. ", 512))),
		}}},
	}
}

// errTest is what a stub fails with.
var errTest = errors.New("the stub is broken")

// serveHanging runs a server that answers nothing until release is closed, which
// happens at the latest when the test ends, and returns its URL.
func serveHanging(t *testing.T, release chan struct{}) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// Released before the server is closed: closing waits for the handlers.
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server.URL
}
