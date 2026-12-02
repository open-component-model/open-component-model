package odg_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// probe is a part of the service the tests plug in: it keeps what the process gave it,
// serves a route behind a middleware and works until it is stopped.
type probe struct {
	// buildErr makes the factory fail.
	buildErr error
	// mount, when set, replaces the routes of the probe.
	mount func(router server.Router) error
	// ignoreStop makes Run go on when its context is done, until release is closed.
	ignoreStop bool
	release    chan struct{}

	mu       sync.Mutex
	runtime  *server.Runtime
	notReady error

	running chan struct{}
	fail    chan error
	stopped chan struct{}
}

func newProbe() *probe {
	return &probe{
		release: make(chan struct{}),
		running: make(chan struct{}),
		fail:    make(chan error, 1),
		stopped: make(chan struct{}),
	}
}

// as registers the probe for a role.
func (p *probe) as(role odgv1alpha1.Role) []server.Registration {
	return []server.Registration{{Role: role, Name: "probe", New: p.build}}
}

func (p *probe) build(_ context.Context, rt *server.Runtime) (server.Component, error) {
	if p.buildErr != nil {
		return server.Component{}, p.buildErr
	}
	p.mu.Lock()
	p.runtime = rt
	p.mu.Unlock()
	return server.Component{Mount: p.routes, Run: p.run, Ready: p.ready}, nil
}

func (p *probe) routes(router server.Router) error {
	if p.mount != nil {
		return p.mount(router)
	}
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Guarded-By", "probe")
			next.ServeHTTP(w, r)
		})
	})
	router.HandleFunc("GET /probe/{name}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello "+r.PathValue("name"))
	})
	router.HandleUntraced("GET /static/probe.txt", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "static")
	}))
	return nil
}

func (p *probe) run(ctx context.Context) error {
	close(p.running)
	defer close(p.stopped)
	select {
	case err := <-p.fail:
		return err
	case <-ctx.Done():
	}
	if p.ignoreStop {
		<-p.release
	}
	return ctx.Err()
}

func (p *probe) ready(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.notReady
}

func (p *probe) setNotReady(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notReady = err
}

func (p *probe) rt() *server.Runtime {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runtime
}

// Test_Integration_Process runs what every role shares: the start of a process, its
// endpoints, how parts of the service plug into it, and its shutdown.
func Test_Integration_Process(t *testing.T) {
	logs := captureLogs(t)
	db := storetest.NewEmpty(t)
	config := configFile(t, serviceEntries(t, db, "scheduler")...)

	part := newProbe()
	service := startService(t, part.as(odgv1alpha1.RoleScheduler), config)

	t.Run("a process is alive as soon as it listens", func(t *testing.T) {
		status, body, _ := service.get(server.PathHealth)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "ok\n", body)
	})

	service.waitReady()

	t.Run("a ready process has migrated the database, put a triage policy in force and started its components", func(t *testing.T) {
		select {
		case <-part.running:
		case <-time.After(wait):
			require.FailNow(t, "the component was not run")
		}
		rt := part.rt()
		require.NotNil(t, rt)
		ctx := t.Context()

		require.NoError(t, rt.Store.Ping(ctx))
		applied, wanted, err := rt.Store.SchemaVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, wanted, applied)
		require.Positive(t, applied)

		policy, err := rt.TriagePolicy(ctx)
		require.NoError(t, err)
		require.Equal(t, proposedHash(t, config), policy.Hash, "on an empty database the proposed policy is put in force")
		active, err := rt.Store.ActiveTriagePolicy(ctx)
		require.NoError(t, err)
		require.Equal(t, policy.Hash, active.Hash)

		require.Equal(t, []odgv1alpha1.Role{odgv1alpha1.RoleScheduler}, rt.ODG.Roles)
		require.Equal(t, db.Database, rt.ODG.Database.Name)
		require.NotEmpty(t, rt.Owner)
		require.Equal(t, "test", rt.Version)
		require.DirExists(t, rt.TempDir)
		require.NotNil(t, rt.Credentials)
		require.NotNil(t, rt.Plugins)
		require.NotNil(t, rt.HTTPClient)
		require.NotNil(t, rt.OCM)
		require.Empty(t, rt.Scanners.Names(), "no scanner is configured")
		require.Equal(t, 5, rt.Scan.MaxAttempts, "the scan configuration has its defaults")
	})

	t.Run("the routes of a component are served, guarded, traced and logged", func(t *testing.T) {
		status, body, header := service.get("/probe/world")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "hello world", body)
		require.Equal(t, "probe", header.Get("X-Guarded-By"))
		eventually(t, func(c *assert.CollectT) {
			assert.Contains(c, logs.String(), `msg=request method=GET path=/probe/world route="GET /probe/{name}" status=200`)
		}, "the request is logged")

		status, body, header = service.get("/static/probe.txt")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "static", body)
		require.Equal(t, "probe", header.Get("X-Guarded-By"), "a middleware guards untraced routes as well")
		require.NotContains(t, logs.String(), "path=/static/probe.txt")

		status, _, _ = service.get("/nothing/here")
		require.Equal(t, http.StatusNotFound, status)
	})

	t.Run("the metrics of the process are exposed, with the routes by their pattern", func(t *testing.T) {
		status, body, _ := service.get(server.PathMetrics)
		require.Equal(t, http.StatusOK, status)
		require.Contains(t, body, `http_route="/probe/{name}"`)
		require.NotContains(t, body, "/probe/world", "a path is no label")
		require.NotContains(t, body, `http_route="/healthz"`, "the endpoints of the process are not traced")
	})

	t.Run("a component that is not ready makes the process not ready", func(t *testing.T) {
		part.setNotReady(errors.New("no work can be claimed"))
		status, body, _ := service.get(server.PathReady)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, "not ready: probe\n", body, "the answer names the check; why it failed is for the log")
		require.Contains(t, logs.String(), "check=probe")
		require.Contains(t, logs.String(), "no work can be claimed")
		status, _, _ = service.get(server.PathHealth)
		require.Equal(t, http.StatusOK, status)

		part.setNotReady(nil)
		status, _, _ = service.get(server.PathReady)
		require.Equal(t, http.StatusOK, status)
	})

	t.Run("another process cannot take the address", func(t *testing.T) {
		address, err := url.Parse(service.URL)
		require.NoError(t, err)
		entries := serviceEntries(t, db, "scheduler")
		entries[0]["server"].(entry)["bindAddress"] = address.Host
		err = server.Run(t.Context(), loadConfig(t, configFile(t, entries...)), server.Options{Components: newProbe().as(odgv1alpha1.RoleScheduler)})
		require.ErrorContains(t, err, "listen on")
	})

	t.Run("on shutdown the component is stopped, the listener closed and the temporary directory removed", func(t *testing.T) {
		tempDir := part.rt().TempDir
		require.NoError(t, service.shutdown())
		select {
		case <-part.stopped:
		default:
			require.FailNow(t, "the process ended before its component had stopped")
		}
		require.NoDirExists(t, tempDir)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, service.URL+server.PathHealth, nil)
		require.NoError(t, err)
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			require.NoError(t, response.Body.Close())
		}
		require.Error(t, err, "nothing listens any more")
		require.Contains(t, logs.String(), "odg is shutting down")
	})
}

// Test_Integration_ProcessFailures pins what makes a process end, and that it says why.
func Test_Integration_ProcessFailures(t *testing.T) {
	db := storetest.New(t)

	t.Run("a role the binary has no component for", func(t *testing.T) {
		config := loadConfig(t, configFile(t, serviceEntries(t, db.Config, "scheduler", "dispatcher")...))
		part := newProbe()
		err := server.Run(t.Context(), config, server.Options{Components: part.as(odgv1alpha1.RoleScheduler)})
		require.EqualError(t, err, `role "dispatcher" is configured in odg.config.ocm.software (roles) but this binary has no implementation of it`)
		require.Nil(t, part.rt(), "nothing is built when the process cannot do all it is asked to")
	})

	t.Run("a component that cannot be built", func(t *testing.T) {
		part := newProbe()
		part.buildErr = errors.New("the scheduler needs a scanner")
		service := startService(t, part.as(odgv1alpha1.RoleScheduler), configFile(t, serviceEntries(t, db.Config, "scheduler")...))
		require.EqualError(t, service.ended(), `component "probe" of role "scheduler": the scheduler needs a scanner`)
	})

	t.Run("a route that cannot be mounted", func(t *testing.T) {
		part := newProbe()
		part.mount = func(router server.Router) error {
			router.HandleFunc("GET /ready", func(http.ResponseWriter, *http.Request) {})
			return nil
		}
		service := startService(t, part.as(odgv1alpha1.RoleScheduler), configFile(t, serviceEntries(t, db.Config, "scheduler")...))
		require.EqualError(t, service.ended(), `component "probe" mounts "GET /ready", which belongs to the process`)
	})

	t.Run("a component that fails while it runs ends the process", func(t *testing.T) {
		part := newProbe()
		service := startService(t, part.as(odgv1alpha1.RoleScheduler), configFile(t, serviceEntries(t, db.Config, "scheduler")...))
		service.waitReady()
		part.fail <- errors.New("the queue is gone")
		require.EqualError(t, service.ended(), `component "probe" of role "scheduler" failed: the queue is gone`)
	})

	t.Run("a component that does not stop is waited for no longer than the shutdown grace", func(t *testing.T) {
		part := newProbe()
		part.ignoreStop = true
		// Released when the test ends, whatever happens before.
		t.Cleanup(func() { close(part.release) })
		entries := serviceEntries(t, db.Config, "scheduler")
		entries[0]["server"].(entry)["shutdownGrace"] = "300ms"
		service := startService(t, part.as(odgv1alpha1.RoleScheduler), configFile(t, entries...))
		service.waitReady()

		started := time.Now()
		err := service.shutdown()
		require.ErrorContains(t, err, "components were still running 300ms after they were told to stop")
		require.Less(t, time.Since(started), 5*time.Second)
	})

	t.Run("a database that cannot be reached", func(t *testing.T) {
		missing := db.Config
		missing.Database = "no_such_database"
		entries := serviceEntries(t, missing, "scheduler")
		service := startService(t, newProbe().as(odgv1alpha1.RoleScheduler), configFile(t, entries...))
		err := service.ended()
		require.ErrorContains(t, err, `connecting to the database "no_such_database"`)
	})

	t.Run("a temporary folder that does not exist", func(t *testing.T) {
		entries := serviceEntries(t, db.Config, "scheduler")
		entries[2]["tempFolder"] = strings.TrimSuffix(t.TempDir(), string(os.PathSeparator)) + "-missing"
		service := startService(t, newProbe().as(odgv1alpha1.RoleScheduler), configFile(t, entries...))
		require.ErrorContains(t, service.ended(), "temporary directory")
	})
}
