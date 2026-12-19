//go:build !wasip1

package portable_test

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hashicorp/go-set/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// netContract is the contract implemented by netguest.
var netContract = portable.Contract{
	Name:    "test.Net",
	Exports: set.TreeSetFrom([]string{"Fetch", "OpenTwice"}, cmp.Compare[string]),
}

const ngID = "netguest"

func loadNetGuest(t *testing.T) *portable.Plugin {
	t.Helper()
	wasm := buildReactor(t, "./internal/netguest")
	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })
	plugin, err := runner.Load(t.Context(), ngID, wasm, netContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })
	return plugin
}

// hostPort starts an HTTP test server and returns its host:port (the target the
// guest opens under /net/tcp).
func hostPort(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Host, srv
}

// TestNetOutboundGrantedWorks proves a plugin granted OutboundConnection can
// open a host-brokered /net/tcp connection and complete an HTTP/1.1 exchange
// (exercising the golang/go#84146 workaround in the guest).
func TestNetOutboundGrantedWorks(t *testing.T) {
	plugin := loadNetGuest(t)
	target, _ := hostPort(t)
	logs := captureSlog(t)

	// Type-only OutboundConnection grant permits any connection.
	en, err := privilege.Compile(t.Context(), ngID,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: privilege.Wildcard}})
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "Fetch",
		portable.Request{ResourceName: target, ResourceVersion: "close"},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Contains(t, res.Response.Digest, "ok:", "granted OutboundConnection -> connection + HTTP works")
	assert.Contains(t, res.Response.Digest, "200", "guest saw the 200 OK status line")
	assert.NotContains(t, logs(), "closed connections still open when the plugin finished",
		"a guest that closes its connection leaves nothing for the sweep")
}

// TestNetOutboundDeniedRefused proves the deny-by-default gate: a plugin granted
// OutboundConnection scoped to a DIFFERENT host has the networking filesystem
// mounted (it holds the kind) but the open of the actual target is refused at
// the filesystem, so the guest's connect fails.
func TestNetOutboundDeniedRefused(t *testing.T) {
	plugin := loadNetGuest(t)
	target, _ := hostPort(t)

	// Granted only for a different host; the per-open subset check refuses target.
	grant := runtime.Identity{
		runtime.IdentityAttributeType:     string(privilege.OutboundConnection),
		runtime.IdentityAttributeHostname: "example.invalid",
	}
	en, err := privilege.Compile(t.Context(), ngID,
		privilege.GrantsForTargets(privilege.OutboundConnection, grant.String()))
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "Fetch",
		portable.Request{ResourceName: target, ResourceVersion: "close"},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err, "a refused open surfaces as a guest-reported failure, not a host error")
	require.Nil(t, res.Err)
	assert.Contains(t, res.Response.Digest, "err:", "the guest could not open the refused connection")
	assert.NotContains(t, res.Response.Digest, "200", "no HTTP exchange happened")
}

// TestNetDoubleOpenIndependent proves that opening the same target twice without
// an intervening close yields two independent, usable connections (no dedup, no
// error).
func TestNetDoubleOpenIndependent(t *testing.T) {
	plugin := loadNetGuest(t)
	target, _ := hostPort(t)

	en, err := privilege.Compile(t.Context(), ngID,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: privilege.Wildcard}})
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "OpenTwice",
		portable.Request{ResourceName: target},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Equal(t, "first=ok;second=ok", res.Response.Digest,
		"a repeated open dials a fresh independent connection")
}

// TestNetLeakBackstopSweep proves the host closes connections the guest left
// open on return, and reports it as an informational (not alarming) message.
func TestNetLeakBackstopSweep(t *testing.T) {
	plugin := loadNetGuest(t)
	target, _ := hostPort(t)
	logs := captureSlog(t)

	en, err := privilege.Compile(t.Context(), ngID,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: privilege.Wildcard}})
	require.NoError(t, err)

	// mode "noclose": the guest deliberately leaves the connection open.
	res, err := plugin.InvokeWith(t.Context(), "Fetch",
		portable.Request{ResourceName: target, ResourceVersion: "noclose"},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err)
	require.Nil(t, res.Err)

	out := logs()
	assert.Contains(t, out, "closed connections still open when the plugin finished",
		"the host sweeps connections the guest left open")
	assert.Contains(t, out, `"level":"INFO"`)
	assert.False(t, strings.Contains(out, `"level":"WARN"`) && strings.Contains(out, "closed connections"),
		"the cleanup message is informational, not a warning")
}
