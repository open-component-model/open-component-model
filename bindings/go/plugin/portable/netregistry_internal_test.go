//go:build !wasip1

package portable

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeConn is a net.Conn whose only observable behaviour is being closed. It
// lets the registry tests assert lifecycle without real sockets.
type fakeConn struct {
	net.Conn
	closed atomic.Int64
}

func (c *fakeConn) Close() error {
	c.closed.Add(1)
	return nil
}

// TestConnRegistryEagerClose proves the eager-close path: removing a connection
// from the registry (as connFile.Close does) means the sweep has nothing left to
// close, and the connection the guest closed is not touched again by the sweep.
func TestConnRegistryEagerClose(t *testing.T) {
	reg := newConnRegistry(slog.Default())
	c := &fakeConn{}
	id := reg.add(c)

	// Simulate connFile.Close: the file closes the conn itself and deregisters.
	require.NoError(t, c.Close())
	reg.remove(id)

	reg.closeAll(t.Context())
	assert.Equal(t, int64(1), c.closed.Load(), "eager close closes once; sweep must not close again")
}

// TestConnRegistrySweepClosesLeaked proves the leak backstop: a connection the
// guest never closed is closed by the sweep on return, and the sweep emits an
// informational (not warning/error) message with neutral wording.
func TestConnRegistrySweepClosesLeaked(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := newConnRegistry(logger)

	c1, c2 := &fakeConn{}, &fakeConn{}
	reg.add(c1)
	reg.add(c2)

	reg.closeAll(t.Context())
	assert.Equal(t, int64(1), c1.closed.Load(), "sweep closes leaked connection")
	assert.Equal(t, int64(1), c2.closed.Load(), "sweep closes leaked connection")

	out := string(buf.Bytes())
	assert.Contains(t, out, "closed connections still open when the plugin finished")
	assert.Contains(t, out, `"count":2`)
	assert.Contains(t, out, `"level":"INFO"`, "leaked-connection cleanup is informational, not a warning")
	assert.NotContains(t, out, `"level":"WARN"`)
	assert.NotContains(t, out, `"level":"ERROR"`)
	assert.NotContains(t, out, "leak", "message wording must not be alarming")
}

// TestConnRegistrySweepNoopWhenEmpty proves a clean invocation (every connection
// closed eagerly) produces no cleanup message at all.
func TestConnRegistrySweepNoopWhenEmpty(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := newConnRegistry(logger)

	reg.closeAll(t.Context())
	assert.Empty(t, string(buf.Bytes()), "an empty registry logs nothing on sweep")
}

// TestConnRegistryConcurrent proves the registry is race-clean under concurrent
// add/remove/closeAll, mirroring a guest whose net/http transport dials from
// several goroutines. Run with -race.
func TestConnRegistryConcurrent(t *testing.T) {
	reg := newConnRegistry(slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)))

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := reg.add(&fakeConn{})
			reg.remove(id)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 10 {
			reg.closeAll(context.Background())
		}
	}()
	wg.Wait()
	reg.closeAll(t.Context())
}
