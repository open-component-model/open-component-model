package scannerapp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/httpserver"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// The tests of this package run whole scanner processes in the test process. A process
// sets process-wide state (the default logger, the OpenTelemetry providers), so the
// tests do not run in parallel.

const stubConfigType = "stub.scanner.config.ocm.software"

// stubScanner is a driver without a tool.
type stubScanner struct {
	mu         sync.Mutex
	ready      bool
	hold       bool
	arrived    chan struct{}
	release    chan struct{}
	cancelled  chan error
	downstream func(ctx context.Context) error
}

func newStubScanner() *stubScanner {
	return &stubScanner{ready: true, arrived: make(chan struct{}, 16), release: make(chan struct{}), cancelled: make(chan error, 16)}
}

func (s *stubScanner) setReady(ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ready = ready
}

func (s *stubScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return scan.Capabilities{}, errors.New("the stub is warming up")
	}
	return scan.Capabilities{Name: "stub", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}}, nil
}

func (s *stubScanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	started := time.Now()
	s.arrived <- struct{}{}
	if s.hold {
		select {
		case <-s.release:
		case <-ctx.Done():
			s.cancelled <- ctx.Err()
			return nil, ctx.Err()
		}
	}
	if s.downstream != nil {
		if err := s.downstream(ctx); err != nil {
			return nil, err
		}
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

func sbomRequest() scan.Request {
	return scan.Request{
		Resource: scan.Resource{Name: "image", Type: "ociImage"},
		Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{
			Content: direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX"}`)),
		}}},
	}
}

// app is a scanner process running in the test.
type app struct {
	t          *testing.T
	url        string
	tempFolder string
	stop       context.CancelFunc
	result     chan error
}

// configFile writes an OCM configuration file with the given entries, a filesystem
// configuration whose temporary folder is of the test, and returns its path and folder.
func configFile(t *testing.T, entries string) (path, tempFolder string) {
	t.Helper()
	tempFolder = t.TempDir()
	content := "type: generic.config.ocm.software/v1\nconfigurations:\n" +
		"  - type: filesystem.config.ocm.software/v1alpha1\n" +
		"    tempFolder: '" + tempFolder + "'\n" +
		"  - type: " + stubConfigType + "/v1alpha1\n" +
		"    answer: 42\n" + entries
	path = filepath.Join(t.TempDir(), "ocmconfig.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path, tempFolder
}

func stubOptions(build func(ctx context.Context, b BuildContext) (Built, error)) Options {
	return Options{
		Name:    "stub-scanner",
		Version: "1.2.3",
		ConfigTypes: []ocmruntime.Type{
			ocmruntime.NewVersionedType(stubConfigType, "v1alpha1"),
			ocmruntime.NewUnversionedType(stubConfigType),
		},
		Build: build,
	}
}

// restoreGlobals puts back the process-wide state a scanner process sets.
func restoreGlobals(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		otel.SetTracerProvider(noop.NewTracerProvider())
	})
}

// start runs a scanner process with the given driver and waits until it listens.
func start(t *testing.T, entries string, built Built) *app {
	t.Helper()
	restoreGlobals(t)
	path, tempFolder := configFile(t, entries)
	if built.Server.BindAddress == "" {
		built.Server.BindAddress = "127.0.0.1:0"
	}
	if built.Server.MaxConcurrentScans == 0 {
		built.Server.MaxConcurrentScans = 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := &app{t: t, tempFolder: tempFolder, stop: cancel, result: make(chan error, 1)}
	listening := make(chan net.Addr, 1)
	go func() {
		a.result <- run(ctx, stubOptions(func(context.Context, BuildContext) (Built, error) { return built, nil }),
			[]string{"--ocm-config", path}, func(addr net.Addr) { listening <- addr })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-a.result:
		case <-time.After(30 * time.Second):
			t.Error("the scanner process did not stop")
		}
	})
	select {
	case addr := <-listening:
		a.url = "http://" + addr.String()
	case err := <-a.result:
		a.result <- err
		require.NoError(t, err, "the scanner process ended before it listened")
	case <-time.After(30 * time.Second):
		require.Fail(t, "the scanner process did not start listening")
	}
	return a
}

// wait returns what the process returned.
func (a *app) wait() error {
	a.t.Helper()
	select {
	case err := <-a.result:
		a.result <- err
		return err
	case <-time.After(30 * time.Second):
		require.Fail(a.t, "the scanner process did not stop")
		return nil
	}
}

func (a *app) get(path string) (status int, body string) {
	a.t.Helper()
	request, err := http.NewRequestWithContext(a.t.Context(), http.MethodGet, a.url+path, http.NoBody)
	require.NoError(a.t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(a.t, err)
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	require.NoError(a.t, err)
	return response.StatusCode, string(data)
}

func (a *app) client() *service.Client {
	a.t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	a.t.Cleanup(transport.CloseIdleConnections)
	client, err := service.NewClient(a.url, &http.Client{Transport: transport})
	require.NoError(a.t, err)
	return client
}

// collector is an OTLP/HTTP receiver that keeps what was posted to it.
type collector struct {
	mu     sync.Mutex
	posted map[string][]byte
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.posted == nil {
		c.posted = map[string][]byte{}
	}
	c.posted[r.URL.Path] = append(c.posted[r.URL.Path], body...)
}

func (c *collector) body(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.posted[path])
}

func TestScannerProcess(t *testing.T) {
	r := require.New(t)
	received := &collector{}
	otlp := httptest.NewServer(received)
	t.Cleanup(otlp.Close)

	// Something the driver calls with the HTTP client it was given.
	var downstreamHeader http.Header
	downstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		downstreamHeader = req.Header.Clone()
	}))
	t.Cleanup(downstream.Close)

	scanner := newStubScanner()
	scanner.setReady(false)
	warm := make(chan struct{})
	backgroundStopped := make(chan struct{})

	restoreGlobals(t)
	path, tempFolder := configFile(t, ""+
		"  - type: telemetry.config.ocm.software/v1alpha1\n"+
		"    serviceName: stub-in-test\n"+
		"    otlp:\n"+
		"      endpoint: "+otlp.URL+"\n"+
		"  - type: http.config.ocm.software/v1alpha1\n"+
		"    timeout: 30s\n")
	var buildContext BuildContext
	build := func(_ context.Context, b BuildContext) (Built, error) {
		buildContext = b
		scanner.downstream = func(ctx context.Context) error {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, downstream.URL, http.NoBody)
			if err != nil {
				return err
			}
			response, err := b.HTTPClient.Do(request)
			if err != nil {
				return err
			}
			return response.Body.Close()
		}
		return Built{
			Scanner: scanner,
			Server:  ServerConfig{BindAddress: "127.0.0.1:0", MaxConcurrentScans: 1},
			Background: func(ctx context.Context) error {
				<-warm
				scanner.setReady(true)
				<-ctx.Done()
				close(backgroundStopped)
				return ctx.Err()
			},
		}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	listening := make(chan net.Addr, 1)
	go func() {
		result <- run(ctx, stubOptions(build), []string{"--ocm-config=" + path}, func(addr net.Addr) { listening <- addr })
	}()
	t.Cleanup(cancel)
	var a *app
	select {
	case addr := <-listening:
		a = &app{t: t, url: "http://" + addr.String()}
	case err := <-result:
		r.NoError(err, "the scanner process ended before it listened")
	}

	// What the driver was given.
	r.Len(buildContext.Config.Configurations, 4)
	r.NotNil(buildContext.HTTPClient)
	r.Equal(tempFolder, filepath.Dir(buildContext.TempDir))
	r.True(strings.HasPrefix(filepath.Base(buildContext.TempDir), "stub-scanner-"))
	r.DirExists(buildContext.TempDir)

	// Alive at once, ready when the scanner is.
	status, body := a.get("/healthz")
	r.Equal(http.StatusOK, status)
	r.Equal("ok\n", body)
	status, body = a.get("/readyz")
	r.Equal(http.StatusServiceUnavailable, status)
	r.Equal("not ready: scanner\n", body, "the answer names the check; why it failed is for the log")
	client := a.client()
	_, err := client.Capabilities(t.Context())
	var notReady *service.Error
	r.ErrorAs(err, &notReady)
	r.Equal(http.StatusServiceUnavailable, notReady.Status)

	close(warm)
	r.EventuallyWithT(func(c *assert.CollectT) {
		status, _ := a.get("/readyz")
		assert.Equal(c, http.StatusOK, status)
	}, 10*time.Second, 10*time.Millisecond)

	// The scanner contract.
	capabilities, err := client.Capabilities(t.Context())
	r.NoError(err)
	r.Equal("stub", capabilities.Name)
	report, accepted, err := client.Scan(t.Context(), sbomRequest())
	r.NoError(err)
	r.Nil(accepted)
	r.Len(report.Results, 1)
	r.Equal("CVE-2024-0001", report.Results[0].Vulnerabilities[0].CVE)
	status, body = a.get("/v1/openapi.yaml")
	r.Equal(http.StatusOK, status)
	r.Equal(string(service.Spec), body)
	// Uploads go below the temporary directory of the process and are gone afterwards.
	entries, err := os.ReadDir(buildContext.TempDir)
	r.NoError(err)
	r.Empty(entries)

	// The client of the driver carries the trace of the scan and names the binary.
	r.NotEmpty(downstreamHeader.Get("Traceparent"))
	r.Equal("ocm-stub-scanner", downstreamHeader.Get("User-Agent"))

	// Metrics: the contract routes are measured, the endpoints of the process are not.
	status, body = a.get("/metrics")
	r.Equal(http.StatusOK, status)
	r.Contains(body, "http_server_request_duration_seconds")
	r.Contains(body, `http_route="/v1/scans"`)
	r.Contains(body, `http_route="/v1/capabilities"`)
	r.NotContains(body, "healthz")
	r.NotContains(body, "readyz")
	r.NotContains(body, "openapi")
	r.NotContains(body, "otel_scope")
	r.NotContains(body, "target_info")

	// Shutdown: the background work is stopped, the directory removed, the telemetry flushed.
	cancel()
	r.NoError(<-result)
	select {
	case <-backgroundStopped:
	default:
		r.Fail("the background work was not stopped")
	}
	r.NoDirExists(buildContext.TempDir)
	traces := received.body("/v1/traces")
	r.Contains(traces, "stub-in-test", "the configured service name")
	r.Contains(traces, "1.2.3")
	r.Contains(traces, "POST /v1/scans")
	r.Contains(traces, "GET /v1/capabilities")
	r.NotContains(traces, "healthz")
	r.NotEmpty(received.body("/v1/metrics"))
}

func TestRunRejects(t *testing.T) {
	never := func(context.Context, BuildContext) (Built, error) {
		return Built{}, errors.New("the driver must not be built")
	}
	valid, _ := configFile(t, "")
	foreign, _ := configFile(t, "  - type: odg.config.ocm.software/v1alpha1\n")
	badTelemetry, _ := configFile(t, "  - type: telemetry.config.ocm.software/v1alpha1\n    otlp:\n      endpoint: collector:4318\n")
	malformed := filepath.Join(t.TempDir(), "malformed.yaml")
	require.NoError(t, os.WriteFile(malformed, []byte("configurations: ["), 0o600))
	taken, err := httpserver.Listen(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = taken.Close() })

	tests := []struct {
		name    string
		args    []string
		build   func(context.Context, BuildContext) (Built, error)
		wantErr string
	}{
		{name: "no configuration file", args: nil, build: never, wantErr: "--ocm-config <file> is required"},
		{name: "another flag", args: []string{"--ocm-config", valid, "--bind-address=:8080"}, build: never, wantErr: "flag provided but not defined"},
		{name: "an argument that is no flag", args: []string{"--ocm-config", valid, "serve"}, build: never, wantErr: "unexpected arguments"},
		{name: "a file that does not exist", args: []string{"--ocm-config", filepath.Join(t.TempDir(), "missing.yaml")}, build: never, wantErr: "failed to open ocm config"},
		{name: "a file that is no configuration", args: []string{"--ocm-config", malformed}, build: never, wantErr: "failed to decode ocm config"},
		{
			name: "a configuration type no scanner reads", args: []string{"--ocm-config", valid, "--ocm-config", foreign}, build: never,
			wantErr: "types [odg.config.ocm.software/v1alpha1] are not supported",
		},
		{name: "an OTLP endpoint that is no URL", args: []string{"--ocm-config", badTelemetry}, build: never, wantErr: `invalid otlp.endpoint "collector:4318"`},
		{
			name: "a driver that cannot be built", args: []string{"--ocm-config", valid},
			build: func(context.Context, BuildContext) (Built, error) {
				return Built{}, errors.New("no credentials for the stub")
			},
			wantErr: "stub-scanner: no credentials for the stub",
		},
		{
			name: "no scanner", args: []string{"--ocm-config", valid},
			build:   func(context.Context, BuildContext) (Built, error) { return Built{}, nil },
			wantErr: "no scanner was built",
		},
		{
			name: "no room for a scan", args: []string{"--ocm-config", valid},
			build: func(context.Context, BuildContext) (Built, error) {
				return Built{Scanner: newStubScanner(), Server: ServerConfig{BindAddress: "127.0.0.1:0"}}, nil
			},
			wantErr: "invalid number of concurrent scans 0",
		},
		{
			name: "an address that is taken", args: []string{"--ocm-config", valid},
			build: func(context.Context, BuildContext) (Built, error) {
				return Built{Scanner: newStubScanner(), Server: ServerConfig{BindAddress: taken.Addr().String(), MaxConcurrentScans: 1}}, nil
			},
			wantErr: "listen on",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			restoreGlobals(t)
			var tempDir string
			build := func(ctx context.Context, b BuildContext) (Built, error) {
				tempDir = b.TempDir
				return tc.build(ctx, b)
			}
			err := run(t.Context(), stubOptions(build), tc.args, nil)
			require.ErrorContains(t, err, tc.wantErr)
			if tempDir != "" {
				require.NoDirExists(t, tempDir, "the temporary directory is removed however the process ends")
			}
		})
	}

	t.Run("asked for help it does nothing", func(t *testing.T) {
		require.NoError(t, run(t.Context(), stubOptions(never), []string{"-h"}, nil))
	})
}

func TestShutdownWaitsForRunningScans(t *testing.T) {
	r := require.New(t)
	scanner := newStubScanner()
	scanner.hold = true
	a := start(t, "", Built{Scanner: scanner, Server: ServerConfig{ShutdownGrace: 30 * time.Second}})

	type scanned struct {
		report *scan.Report
		err    error
	}
	scans := make(chan scanned, 1)
	client := a.client()
	go func() {
		report, _, err := client.Scan(context.Background(), sbomRequest())
		scans <- scanned{report: report, err: err}
	}()
	<-scanner.arrived

	a.stop()
	// The process no longer accepts connections and waits for the scan.
	r.Eventually(func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(a.url, "http://"))
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	}, 10*time.Second, 10*time.Millisecond)
	select {
	case err := <-a.result:
		r.Failf("the process ended while a scan was running", "result: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(scanner.release)
	got := <-scans
	r.NoError(got.err)
	r.Len(got.report.Results, 1)
	r.NoError(a.wait())
}

func TestScansRunningAfterTheGraceAreCutOff(t *testing.T) {
	r := require.New(t)
	scanner := newStubScanner()
	scanner.hold = true
	a := start(t, "", Built{Scanner: scanner, Server: ServerConfig{ShutdownGrace: 50 * time.Millisecond}})

	failed := make(chan error, 1)
	client := a.client()
	go func() {
		_, _, err := client.Scan(context.Background(), sbomRequest())
		failed <- err
	}()
	<-scanner.arrived

	a.stop()
	err := a.wait()
	r.ErrorIs(err, context.DeadlineExceeded)
	r.ErrorContains(err, "cut off")
	r.ErrorIs(<-scanner.cancelled, context.Canceled, "the scan is cancelled")
	// The caller got no answer and may repeat the scan.
	r.ErrorIs(<-failed, service.ErrNoAnswer)
}

func TestBackgroundWork(t *testing.T) {
	t.Run("that fails ends the process", func(t *testing.T) {
		fail := make(chan struct{})
		a := start(t, "", Built{Scanner: newStubScanner(), Background: func(context.Context) error {
			<-fail
			return errors.New("the database is gone")
		}})
		status, _ := a.get("/readyz")
		require.Equal(t, http.StatusOK, status)

		close(fail)
		require.ErrorContains(t, a.wait(), "stub-scanner: background work failed: the database is gone")
	})

	t.Run("that ends does not end the process", func(t *testing.T) {
		done := make(chan struct{})
		a := start(t, "", Built{Scanner: newStubScanner(), Background: func(context.Context) error {
			close(done)
			return nil
		}})
		<-done
		// Still serving a moment later.
		time.Sleep(50 * time.Millisecond)
		_, _, err := a.client().Scan(t.Context(), sbomRequest())
		require.NoError(t, err)

		a.stop()
		require.NoError(t, a.wait())
	})

	t.Run("is not needed", func(t *testing.T) {
		a := start(t, "", Built{Scanner: newStubScanner()})
		_, _, err := a.client().Scan(t.Context(), sbomRequest())
		require.NoError(t, err)
		a.stop()
		require.NoError(t, a.wait())
	})
}

func TestBusyBeyondTheConfiguredScans(t *testing.T) {
	r := require.New(t)
	scanner := newStubScanner()
	scanner.hold = true
	a := start(t, "", Built{Scanner: scanner, Server: ServerConfig{MaxConcurrentScans: 1}})

	first := make(chan error, 1)
	client := a.client()
	go func() {
		_, _, err := client.Scan(context.Background(), sbomRequest())
		first <- err
	}()
	<-scanner.arrived

	_, _, err := a.client().Scan(t.Context(), sbomRequest())
	var busy *service.Error
	r.ErrorAs(err, &busy)
	r.Equal(http.StatusTooManyRequests, busy.Status)

	close(scanner.release)
	r.NoError(<-first)
}

func TestVersion(t *testing.T) {
	require.Equal(t, "1.2.3", version("1.2.3"))
	require.NotEmpty(t, version(""))
}

// lockedBuffer is a log sink several requests may write to.
type lockedBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// TestReadinessSaysTheCheckAndLogsTheReason pins what the readiness endpoint gives
// away: the name of the check, never the error of the driver, which goes to the log,
// and there once for as long as it stays the same.
func TestReadinessSaysTheCheckAndLogsTheReason(t *testing.T) {
	r := require.New(t)
	restoreGlobals(t)
	logged := &lockedBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))

	scanner := newStubScanner()
	scanner.setReady(false)
	served := handler(Built{Scanner: scanner, Server: ServerConfig{MaxConcurrentScans: 1}}, prometheus.NewRegistry(), t.TempDir())
	probe := func() (int, string) {
		recorder := httptest.NewRecorder()
		served.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		return recorder.Code, recorder.Body.String()
	}

	for range 3 {
		status, body := probe()
		r.Equal(http.StatusServiceUnavailable, status)
		r.Equal("not ready: scanner\n", body)
	}
	r.Equal(1, strings.Count(logged.String(), "the stub is warming up"), "the reason is logged, once while it stays the same")
	r.Contains(logged.String(), "check=scanner")

	scanner.setReady(true)
	status, body := probe()
	r.Equal(http.StatusOK, status)
	r.Equal("ok\n", body)
}
