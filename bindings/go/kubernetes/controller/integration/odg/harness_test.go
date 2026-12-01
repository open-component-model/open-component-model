// Package odg_test holds the integration tests of the Open Delivery Gear service: the
// service runs in the test process, with exactly the code of the odg binary, against a
// PostgreSQL in a container.
//
// The helpers of this file are the harness every test of the package uses:
//
//   - [configFile] and the …Entry functions write the OCM configuration files a process
//     is started with; [serviceEntries] is the configuration of a process for a
//     database of the test server.
//   - [startService] runs the service ([server.Run]) until the test ends, with the
//     components of the binary ([app.Components]) or with components of the test, and
//     [odg] runs a command of the binary.
//   - [captureLogs] gives a test what the process logged.
//
// Tests are named Test_Integration_*, skip under -short (they need Docker) and do not
// run in parallel: a process sets process-wide state (the default logger of a test, the
// OpenTelemetry providers).
package odg_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

// wait bounds every wait of the tests of this package.
const wait = 60 * time.Second

// shutdownGrace is the shutdown grace of the processes the tests start.
const shutdownGrace = 5 * time.Second

func TestMain(m *testing.M) {
	storetest.Main(m)
}

// entry is one entry of an OCM configuration file.
type entry = map[string]any

// configFile writes a configuration file with the given entries and returns its path.
func configFile(t *testing.T, entries ...entry) string {
	t.Helper()
	document, err := json.Marshal(entry{"type": "generic.config.ocm.software/v1", "configurations": entries}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, document, 0o600))
	return path
}

// odgEntry is the odg.config.ocm.software of a process that runs the given roles on a
// database of the test server. It listens on a port of its own choosing and has
// authentication turned off.
func odgEntry(db store.ConnConfig, roles ...string) entry {
	return entry{
		"type":  "odg.config.ocm.software/v1alpha1",
		"roles": roles,
		"server": entry{
			"bindAddress":   "127.0.0.1:0",
			"baseURL":       "http://localhost:8082",
			"shutdownGrace": shutdownGrace.String(),
		},
		"database": entry{"host": db.Host, "port": db.Port, "name": db.Database, "sslMode": db.SSLMode, "maxConns": 8},
		"auth":     entry{"disabled": true},
	}
}

// credentialsEntry is the credentials.config.ocm.software with the login of a database
// of the test server, under the consumer identity the service resolves it by.
func credentialsEntry(db store.ConnConfig) entry {
	return entry{
		"type": "credentials.config.ocm.software/v1",
		"consumers": []entry{{
			"identity": entry{"type": "PostgreSQL/v1", "hostname": db.Host, "port": strconv.Itoa(db.Port), "path": db.Database},
			"credentials": []entry{{
				"type":       "Credentials/v1",
				"properties": entry{"username": db.User, "password": db.Password},
			}},
		}},
	}
}

// filesystemEntry gives a process a temporary folder of the test.
func filesystemEntry(t *testing.T) entry {
	t.Helper()
	return entry{"type": "filesystem.config.ocm.software/v1alpha1", "tempFolder": t.TempDir()}
}

// triageEntry is a triage.config.ocm.software that proposes the built-in policy with a
// change.
func triageEntry(t *testing.T, change func(findings []triage.FindingConfig)) entry {
	t.Helper()
	findings := triage.DefaultConfig()
	change(findings)
	// The JSON form of a finding configuration is a configuration: processing times
	// carry their unit.
	raw, err := json.Marshal(findings, ocmruntime.JSONOptions)
	require.NoError(t, err)
	var list []any
	require.NoError(t, json.Unmarshal(raw, &list))
	return entry{"type": "triage.config.ocm.software/v1alpha1", "findings": list}
}

// serviceEntries is the configuration of a process that runs the given roles on a
// database of the test server.
func serviceEntries(t *testing.T, db store.ConnConfig, roles ...string) []entry {
	t.Helper()
	return []entry{odgEntry(db, roles...), credentialsEntry(db), filesystemEntry(t)}
}

// loadConfig reads configuration files the way the binary does.
func loadConfig(t *testing.T, paths ...string) *genericv1.Config {
	t.Helper()
	cfg, err := server.LoadConfig(paths...)
	require.NoError(t, err)
	return cfg
}

// proposedHash returns the hash of the triage policy a configuration proposes.
func proposedHash(t *testing.T, paths ...string) string {
	t.Helper()
	policy, err := server.ProposedTriagePolicy(loadConfig(t, paths...))
	require.NoError(t, err)
	return policy.Hash
}

// service is a service process that runs in the test.
type service struct {
	t *testing.T
	// URL is the base URL of its listener.
	URL    string
	stop   context.CancelFunc
	result chan error
	once   sync.Once
	err    error
}

// startService runs the service with the given configuration files until the test ends
// or the service is stopped, and waits until it listens. components are the parts it is
// built with; without any it is built as the odg binary is.
func startService(t *testing.T, components []server.Registration, configPaths ...string) *service {
	t.Helper()
	if components == nil {
		components = app.Components()
	}
	config := loadConfig(t, configPaths...)
	ctx, stop := context.WithCancel(context.WithoutCancel(t.Context()))
	s := &service{t: t, stop: stop, result: make(chan error, 1)}
	listening := make(chan net.Addr, 1)
	go func() {
		s.result <- server.Run(ctx, config, server.Options{
			Version:    "test",
			Components: components,
			Listening:  func(addr net.Addr) { listening <- addr },
		})
	}()
	t.Cleanup(func() { _ = s.shutdown() })

	select {
	case addr := <-listening:
		s.URL = "http://" + addr.String()
	case err := <-s.result:
		s.result <- err
		require.FailNow(t, "the service did not start", "%v", err)
	case <-time.After(wait):
		require.FailNow(t, "the service did not open its listener")
	}
	return s
}

// shutdown tells the service to stop, as a signal does, and returns what it ended with.
func (s *service) shutdown() error {
	s.once.Do(func() {
		s.stop()
		select {
		case s.err = <-s.result:
		case <-time.After(wait):
			s.err = errors.New("the service did not stop")
		}
	})
	return s.err
}

// get requests a path of the service and returns the status and the body of the answer.
func (s *service) get(path string, header ...string) (int, string, http.Header) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.t.Context()), wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+path, nil)
	require.NoError(s.t, err)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(s.t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(s.t, err)
	return resp.StatusCode, string(body), resp.Header
}

// waitReady waits until the service answers its readiness probe with 200. A service
// that ends before it is ready fails the test with what it ended with.
func (s *service) waitReady() {
	s.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		select {
		case err := <-s.result:
			s.result <- err
			require.FailNow(s.t, "the service ended before it was ready", "%v", err)
		default:
		}
		if status, _, _ := s.get(server.PathReady); status == http.StatusOK {
			return
		}
		require.True(s.t, time.Now().Before(deadline), "the service did not become ready")
		time.Sleep(20 * time.Millisecond)
	}
}

// ended waits for the service to end by itself and returns what it ended with.
func (s *service) ended() error {
	s.t.Helper()
	s.once.Do(func() {
		select {
		case s.err = <-s.result:
		case <-time.After(wait):
			s.stop()
			s.err = errors.New("the service did not end")
		}
	})
	return s.err
}

// odg runs a command of the odg binary and returns what it wrote to its output.
func odg(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	var out bytes.Buffer
	root := app.New()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.ExecuteContext(ctx)
	return out.String(), err
}

// syncBuffer is a buffer several goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs makes the default logger write to a buffer until the test ends, and
// returns the buffer.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// eventually waits until condition holds.
func eventually(t *testing.T, condition func(c *assert.CollectT), what string) {
	t.Helper()
	require.EventuallyWithT(t, condition, wait, 20*time.Millisecond, what)
}
