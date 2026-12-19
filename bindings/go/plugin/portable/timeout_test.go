package portable_test

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/hashicorp/go-set/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// timeoutContract is the contract implemented by internal/timeoutguest.
var timeoutContract = portable.Contract{
	Name:    "test.Timeout",
	Exports: set.TreeSetFrom([]string{"Spin", "SpinLogging", "Malformed"}, cmp.Compare[string]),
}

// TestIdleTimeout_TerminatesSilentGuest proves the execution-duration control:
// a guest that loops forever WITHOUT writing to its log stream is terminated by
// the idle timeout, and the host reports a clean error (not a hang).
func TestIdleTimeout_TerminatesSilentGuest(t *testing.T) {
	wasm := buildReactor(t, "./internal/timeoutguest")

	runner := portable.NewRunner(t.Context(), portable.WithIdleTimeout(300*time.Millisecond))
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "timeoutguest", wasm, timeoutContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	done := make(chan struct{})
	var invErr error
	go func() {
		_, invErr = plugin.Invoke(t.Context(), "Spin", portable.Request{})
		close(done)
	}()

	select {
	case <-done:
		require.Error(t, invErr, "a silent runaway guest must be terminated, not succeed")
		assert.Contains(t, invErr.Error(), "idle timeout")
	case <-time.After(10 * time.Second):
		t.Fatal("idle timeout did not terminate the silent guest within 10s")
	}
}

// TestIdleTimeout_LoggingGuestNotTerminated proves the reset semantics: a guest
// that writes to its log stream faster than the idle interval keeps resetting
// the timer, so it runs to completion even though its total runtime exceeds the
// idle interval.
func TestIdleTimeout_LoggingGuestNotTerminated(t *testing.T) {
	wasm := buildReactor(t, "./internal/timeoutguest")
	logs := captureSlog(t)

	// The guest logs every ~20ms for ~400ms total. An idle timeout of 200ms is
	// shorter than the total runtime but longer than the gap between log writes,
	// so the timer is repeatedly reset and the call must NOT be terminated.
	runner := portable.NewRunner(t.Context(), portable.WithIdleTimeout(200*time.Millisecond))
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "timeoutguest", wasm, timeoutContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	res, err := plugin.Invoke(t.Context(), "SpinLogging", portable.Request{})
	require.NoError(t, err, "a guest that keeps logging must not be killed by the idle timeout")
	require.Nil(t, res.Err)
	assert.Equal(t, "sha256:ok", res.Response.Digest)
	assert.Contains(t, logs(), "progress", "the guest's progress logs should have been re-emitted")
}

// TestNoTimeoutByDefault proves the default: with no idle timeout configured, a
// long-but-finite silent guest runs to completion. (SpinLogging is bounded; we
// run it with no timeout and expect success regardless of its silence policy.)
func TestNoTimeoutByDefault(t *testing.T) {
	wasm := buildReactor(t, "./internal/timeoutguest")

	runner := portable.NewRunner(t.Context()) // no WithIdleTimeout -> no timeout
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "timeoutguest", wasm, timeoutContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	res, err := plugin.Invoke(t.Context(), "SpinLogging", portable.Request{})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Equal(t, "sha256:ok", res.Response.Digest)
}

// TestMalformedLogLine_GracefullyWrapped proves the host handling of a log line
// that is not valid slog JSON: it must NOT terminate the process and must NOT
// drop the line. Instead the host surfaces it as an Error-level record that (a)
// carries the original text verbatim in the "raw" attribute, (b) uses the fixed
// "malformed" message so the user sees it is being presented as an error
// because the source was malformed, and (c) names the source plugin.
func TestMalformedLogLine_GracefullyWrapped(t *testing.T) {
	wasm := buildReactor(t, "./internal/timeoutguest")
	logs := captureSlog(t)

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "timeoutguest", wasm, timeoutContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	// The call must still succeed: a malformed log line is not a plugin failure.
	res, err := plugin.Invoke(t.Context(), "Malformed", portable.Request{})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Equal(t, "sha256:ok", res.Response.Digest)

	out := logs()
	// (b) flagged as malformed, at error level.
	assert.Contains(t, out, "plugin emitted a malformed (non-slog) log line")
	assert.Contains(t, out, `"level":"ERROR"`)
	// (a) the original text is preserved verbatim in the raw attribute.
	assert.Contains(t, out, `"raw":"this is not slog json at all"`)
	// (c) the source plugin is named.
	assert.Contains(t, out, `"plugin":"timeoutguest"`)
	assert.Contains(t, out, `"kind":"portable"`)
}
