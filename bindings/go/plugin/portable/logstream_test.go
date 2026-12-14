package portable_test

import (
	"bytes"
	"log/slog"
	"sync"
	"testing"
)

// captureSlog installs a JSON slog handler capturing records into a buffer as
// the default logger for the duration of the test, restoring the previous
// default on cleanup. The portable log streamer re-emits plugin log lines
// through the default slog logger, so this lets tests assert on what the user
// would see. The returned function returns the captured output so far.
func captureSlog(t *testing.T) func() string {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf.String
}

// lockedBuffer is a concurrency-safe bytes.Buffer: the streamer writes from its
// reader goroutine while the test reads from the test goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
