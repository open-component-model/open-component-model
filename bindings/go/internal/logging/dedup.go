package logging

import (
	"context"
	"crypto/sha256"
	"hash"
	"log/slog"
	"slices"
	"strconv"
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
// Only warnings are deduplicated. Records above slog.LevelWarn always pass: a
// repeated error is a separate failure. Records below it pass and are not
// remembered, so many debug records cannot push a warning out of the memory.
// WithDedupLevel includes lower levels. Handlers derived with WithAttrs and
// WithGroup share the memory and the level.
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

// WithDedupLevel sets the lowest level that is deduplicated. The highest is
// always slog.LevelWarn. The default is slog.LevelWarn, so only warnings are
// deduplicated.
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
	prefix []byte
}

func (h *dedupHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *dedupHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.level.Level() || r.Level > slog.LevelWarn {
		return h.next.Handle(ctx, r)
	}
	now := r.Time
	if now.IsZero() {
		now = time.Now()
	}
	r = resolveValuers(r)
	if h.recent.seen(h.key(r), now) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *dedupHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	if slices.ContainsFunc(attrs, attrContainsValuer) {
		// The slice belongs to the caller, so change a copy.
		attrs = slices.Clone(attrs)
		for i := range attrs {
			attrs[i].Value = resolveValue(attrs[i].Value)
		}
	}
	var stack [keyBufferSize]byte
	b := append(stack[:0], h.prefix...)
	for _, a := range attrs {
		b = appendAttr(b, a)
	}
	return &dedupHandler{next: h.next.WithAttrs(attrs), recent: h.recent, level: h.level, prefix: slices.Clone(b)}
}

// resolveValuers returns r with each LogValuer, also inside groups, replaced by
// its value.
// The key and the next handler then see the same value, and LogValue, which may
// be costly or return a new value on each call, runs once. A record without a
// LogValuer is returned as it is, so the common case does not allocate.
func resolveValuers(r slog.Record) slog.Record {
	hasValuer := false
	r.Attrs(func(a slog.Attr) bool {
		hasValuer = attrContainsValuer(a)
		return !hasValuer
	})
	if !hasValuer {
		return r
	}
	resolved := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		a.Value = resolveValue(a.Value)
		resolved.AddAttrs(a)
		return true
	})
	return resolved
}

func attrContainsValuer(a slog.Attr) bool { return containsValuer(a.Value) }

func containsValuer(v slog.Value) bool {
	switch v.Kind() {
	case slog.KindLogValuer:
		return true
	case slog.KindGroup:
		return slices.ContainsFunc(v.Group(), attrContainsValuer)
	default:
		return false
	}
}

// resolveValue resolves v and, unlike slog.Value.Resolve, the members of a
// group too.
func resolveValue(v slog.Value) slog.Value {
	v = v.Resolve()
	if v.Kind() != slog.KindGroup || !containsValuer(v) {
		return v
	}
	// The group belongs to the caller, so change a copy.
	members := slices.Clone(v.Group())
	for i := range members {
		members[i].Value = resolveValue(members[i].Value)
	}
	return slog.GroupValue(members...)
}

func (h *dedupHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	// Clip makes append copy the prefix, which other derived handlers share.
	prefix := strconv.AppendQuote(append(slices.Clip(h.prefix), 'g'), name)
	return &dedupHandler{next: h.next.WithGroup(name), recent: h.recent, level: h.level, prefix: prefix}
}

// recordKey is a hash of the encoded record, so every entry has a fixed size.
type recordKey [sha256.Size]byte

// keyBufferSize is the size of the buffer that one part of a key is encoded in.
// It fits a usual message or attribute. A longer one moves to the heap.
const keyBufferSize = 256

// keyHasher holds the buffer next to the hash, because a buffer on the stack
// would move to the heap when it is passed to the hash.Hash interface.
type keyHasher struct {
	hash.Hash
	buf [keyBufferSize]byte
}

var keyHashers = sync.Pool{New: func() any { return &keyHasher{Hash: sha256.New()} }}

// key hashes the record part by part, so the buffer only has to fit the longest
// part and not the whole record.
func (h *dedupHandler) key(r slog.Record) recordKey {
	hasher := keyHashers.Get().(*keyHasher)
	defer keyHashers.Put(hasher)
	hasher.Reset()

	hasher.Write(h.prefix)
	b := append(hasher.buf[:0], 'l')
	b = strconv.AppendInt(b, int64(r.Level), 10)
	b = append(b, 'm')
	b = strconv.AppendQuote(b, r.Message)
	hasher.Write(b)
	r.Attrs(func(a slog.Attr) bool {
		hasher.Write(appendAttr(hasher.buf[:0], a))
		return true
	})
	return recordKey(hasher.Sum(hasher.buf[:0]))
}

// appendAttr appends the kind and quotes key and value, so 1 and "1" get
// different keys. It appends a group member by member, because the text of a
// group does not show where a value ends. The caller resolves a first.
func appendAttr(b []byte, a slog.Attr) []byte {
	b = append(b, 'a')
	b = strconv.AppendQuote(b, a.Key)
	b = append(b, a.Value.Kind().String()...)
	switch a.Value.Kind() {
	case slog.KindGroup:
		b = append(b, '{')
		for _, member := range a.Value.Group() {
			b = appendAttr(b, member)
		}
		return append(b, '}')
	case slog.KindInt64:
		// Value.String would allocate.
		b = append(b, '"')
		b = strconv.AppendInt(b, a.Value.Int64(), 10)
		return append(b, '"')
	default:
		return strconv.AppendQuote(b, a.Value.String())
	}
}

// window remembers the records logged within the last DedupWindow, at most
// DedupMaxEntries.
type window struct {
	mu       sync.Mutex
	loggedAt map[recordKey]time.Time
	// order is a ring buffer with the keys of loggedAt. The oldest is at head.
	order [DedupMaxEntries]recordKey
	head  int
	count int
}

// seen reports whether key was logged less than DedupWindow before now, and
// remembers it if not.
func (w *window) seen(key recordKey, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	for w.count > 0 && now.Sub(w.loggedAt[w.order[w.head]]) >= DedupWindow {
		w.forgetOldest()
	}
	if _, ok := w.loggedAt[key]; ok {
		return true
	}
	if w.count == DedupMaxEntries {
		w.forgetOldest()
	}
	w.loggedAt[key] = now
	w.order[(w.head+w.count)%DedupMaxEntries] = key
	w.count++
	return false
}

func (w *window) forgetOldest() {
	delete(w.loggedAt, w.order[w.head])
	w.head = (w.head + 1) % DedupMaxEntries
	w.count--
}
