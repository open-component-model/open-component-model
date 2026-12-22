package logging

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DedupWindow is how long a logged record blocks equal ones.
	DedupWindow = time.Minute
	// DedupMaxEntries is how many records one handler remembers. Beyond it the
	// oldest is forgotten and may be logged again early.
	DedupMaxEntries = 1024
)

// NewDedupHandler returns a handler that passes records to next, but drops one
// when an equal record was logged less than DedupWindow ago. Records are equal
// when level, message, attributes and groups match, in order.
//
// Records above slog.LevelWarn always pass: a repeated error is a separate
// failure. WithDedupLevel sets another level. Handlers derived with WithAttrs
// and WithGroup share the memory and the level.
func NewDedupHandler(next slog.Handler, opts ...DedupOption) slog.Handler {
	h := &dedupHandler{next: next, recent: &window{loggedAt: map[recordKey]time.Time{}}}
	for _, opt := range opts {
		opt(h)
	}
	if h.level == nil {
		h.level = slog.LevelWarn
	}
	return h
}

// DedupOption configures a handler from NewDedupHandler.
type DedupOption func(*dedupHandler)

// WithDedupLevel sets the highest level that is deduplicated. Records above it
// always pass. The default is slog.LevelWarn.
func WithDedupLevel(level slog.Leveler) DedupOption {
	return func(h *dedupHandler) {
		h.level = level
	}
}

type dedupHandler struct {
	next   slog.Handler
	recent *window
	level  slog.Leveler
	// prefix encodes the WithAttrs and WithGroup calls, so a derived handler
	// shares no keys with its parent.
	prefix string
}

func (h *dedupHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *dedupHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level > h.level.Level() {
		return h.next.Handle(ctx, r)
	}
	now := r.Time
	if now.IsZero() {
		now = time.Now()
	}
	if h.recent.seen(h.key(r), now) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *dedupHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	var b strings.Builder
	b.WriteString(h.prefix)
	for _, a := range attrs {
		writeAttr(&b, a)
	}
	return &dedupHandler{next: h.next.WithAttrs(attrs), recent: h.recent, level: h.level, prefix: b.String()}
}

func (h *dedupHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &dedupHandler{next: h.next.WithGroup(name), recent: h.recent, level: h.level, prefix: h.prefix + "g" + strconv.Quote(name)}
}

// recordKey is a hash of the encoded record, so every entry has a fixed size.
type recordKey [sha256.Size]byte

func (h *dedupHandler) key(r slog.Record) recordKey {
	var b strings.Builder
	b.WriteString(h.prefix)
	b.WriteString("l")
	b.WriteString(strconv.Itoa(int(r.Level)))
	b.WriteString("m")
	b.WriteString(strconv.Quote(r.Message))
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&b, a)
		return true
	})
	return sha256.Sum256([]byte(b.String()))
}

// writeAttr quotes key and value, so two different records never get the
// same key.
func writeAttr(b *strings.Builder, a slog.Attr) {
	b.WriteString("a")
	b.WriteString(strconv.Quote(a.Key))
	b.WriteString(strconv.Quote(a.Value.Resolve().String()))
}

// window remembers the records logged within the last DedupWindow, at most
// DedupMaxEntries.
type window struct {
	mu       sync.Mutex
	loggedAt map[recordKey]time.Time
	// order holds the keys of loggedAt, oldest first.
	order []recordKey
}

// seen reports whether key was logged less than DedupWindow before now, and
// remembers it if not.
func (w *window) seen(key recordKey, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	for len(w.order) > 0 && now.Sub(w.loggedAt[w.order[0]]) >= DedupWindow {
		w.forgetOldest()
	}
	if _, ok := w.loggedAt[key]; ok {
		return true
	}
	if len(w.order) >= DedupMaxEntries {
		w.forgetOldest()
	}
	w.loggedAt[key] = now
	w.order = append(w.order, key)
	return false
}

func (w *window) forgetOldest() {
	delete(w.loggedAt, w.order[0])
	w.order = w.order[1:]
}
