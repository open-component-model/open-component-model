package logging_test

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/internal/logging"
)

const msg = "plain HTTP is enabled for this host"

// recorder counts the records that reach it.
type recorder struct {
	mu    *sync.Mutex
	count *int
	level slog.Level
}

func newRecorder(level slog.Level) recorder {
	return recorder{mu: &sync.Mutex{}, count: new(int), level: level}
}

func (r recorder) Enabled(_ context.Context, level slog.Level) bool { return level >= r.level }
func (r recorder) WithAttrs([]slog.Attr) slog.Handler               { return r }
func (r recorder) WithGroup(string) slog.Handler                    { return r }

func (r recorder) Handle(context.Context, slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.count++
	return nil
}

func (r recorder) logged() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return *r.count
}

func record(at time.Time, level slog.Level, message string, attrs ...slog.Attr) slog.Record {
	rec := slog.NewRecord(at, level, message, 0)
	rec.AddAttrs(attrs...)
	return rec
}

func scalars() []slog.Attr {
	return []slog.Attr{
		slog.String("string", "a"),
		slog.Int("int", -1),
		slog.Uint64("uint", 1),
		slog.Duration("duration", 1500*time.Millisecond),
		slog.Float64("float", 1.5),
		slog.Bool("bool", true),
	}
}

func mixedKinds() []slog.Attr {
	return append(scalars(),
		slog.Time("time", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		slog.Any("err", errors.New("a")),
		slog.Group("group", slog.Int("a", 1)),
	)
}

func TestDedupHandler(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	host := slog.String("host", "a:5000")

	tests := []struct {
		name    string
		records []slog.Record
		want    int
	}{
		{
			name: "a repeated warning within the window is logged once",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, host),
				record(start.Add(time.Second), slog.LevelWarn, msg, host),
				record(start.Add(logging.DedupWindow-time.Nanosecond), slog.LevelWarn, msg, host),
			},
			want: 1,
		},
		{
			name: "repeated info and debug records are logged every time",
			records: []slog.Record{
				record(start, slog.LevelInfo, msg, host),
				record(start, slog.LevelInfo, msg, host),
				record(start, slog.LevelDebug, msg, host),
				record(start, slog.LevelDebug, msg, host),
			},
			want: 4,
		},
		{
			name: "a repeated error is logged every time",
			records: []slog.Record{
				record(start, slog.LevelError, msg, host),
				record(start, slog.LevelError, msg, host),
			},
			want: 2,
		},
		{
			name: "the window starts at the last logged record, not at a dropped one",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, host),
				record(start.Add(logging.DedupWindow/2), slog.LevelWarn, msg, host),
				record(start.Add(logging.DedupWindow), slog.LevelWarn, msg, host),
				record(start.Add(logging.DedupWindow+time.Second), slog.LevelWarn, msg, host),
			},
			want: 2,
		},
		{
			name: "another message, attribute value or attribute key is another record",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, host),
				record(start, slog.LevelWarn, "other", host),
				record(start, slog.LevelWarn, msg, slog.String("host", "b:5000")),
				record(start, slog.LevelWarn, msg, slog.String("registry", "a:5000")),
				record(start, slog.LevelWarn, msg),
			},
			want: 5,
		},
		{
			name: "a message that contains an encoded attribute differs from the attribute",
			records: []slog.Record{
				record(start, slog.LevelWarn, "ma\x01k"+string(binary.AppendVarint(nil, int64(slog.KindString)))+"\x01v"),
				record(start, slog.LevelWarn, "m", slog.String("k", "v")),
			},
			want: 2,
		},
		{
			name: "a number and the same text are different values",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.Int("n", 1)),
				record(start, slog.LevelWarn, msg, slog.String("n", "1")),
			},
			want: 2,
		},
		{
			name: "key and value do not run into each other",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.String("ab", "c")),
				record(start, slog.LevelWarn, msg, slog.String("a", "bc")),
			},
			want: 2,
		},
		{
			name: "equal values of each kind are logged once",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, mixedKinds()...),
				record(start, slog.LevelWarn, msg, mixedKinds()...),
			},
			want: 1,
		},
		{
			name: "another value of the same kind is another record",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.Int("v", 1)),
				record(start, slog.LevelWarn, msg, slog.Int("v", -1)),
				record(start, slog.LevelWarn, msg, slog.Uint64("v", 1)),
				record(start, slog.LevelWarn, msg, slog.Uint64("v", 2)),
				record(start, slog.LevelWarn, msg, slog.Duration("v", 1)),
				record(start, slog.LevelWarn, msg, slog.Duration("v", 2)),
				record(start, slog.LevelWarn, msg, slog.Float64("v", 1)),
				record(start, slog.LevelWarn, msg, slog.Float64("v", 1.5)),
				record(start, slog.LevelWarn, msg, slog.Bool("v", true)),
				record(start, slog.LevelWarn, msg, slog.Bool("v", false)),
				record(start, slog.LevelWarn, msg, slog.Time("v", start)),
				record(start, slog.LevelWarn, msg, slog.Time("v", start.Add(1))),
				record(start, slog.LevelWarn, msg, slog.Any("v", errors.New("a"))),
				record(start, slog.LevelWarn, msg, slog.Any("v", errors.New("b"))),
			},
			want: 14,
		},
		{
			name: "groups that print the same text but have other members are different values",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.String("a", "1 b=2"))),
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.String("a", "1"), slog.String("b", "2"))),
			},
			want: 2,
		},
		{
			name: "an attribute inside a group differs from one after it",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.Int("a", 1), slog.Int("b", 2))),
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.Int("a", 1)), slog.Int("b", 2)),
			},
			want: 2,
		},
		{
			name: "a repeated group is logged once",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.Int("a", 1))),
				record(start, slog.LevelWarn, msg, slog.Group("g", slog.Int("a", 1))),
			},
			want: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			rec := newRecorder(slog.LevelDebug)
			h := logging.NewDedupHandler(rec)
			for _, record := range tt.records {
				r.NoError(h.Handle(t.Context(), record))
			}
			r.Equal(tt.want, rec.logged())
		})
	}
}

func TestHandler_DedupLevel(t *testing.T) {
	tests := []struct {
		name  string
		opts  []logging.DedupOption
		level slog.Level
		want  int
	}{
		{name: "by default a repeated warning is dropped", level: slog.LevelWarn, want: 1},
		{name: "by default a repeated error passes", level: slog.LevelError, want: 2},
		{name: "by default a repeated info passes", level: slog.LevelInfo, want: 2},
		{name: "at info a repeated info is dropped", opts: []logging.DedupOption{logging.WithDedupLevel(slog.LevelInfo)}, level: slog.LevelInfo, want: 1},
		{name: "at info a repeated warning is dropped", opts: []logging.DedupOption{logging.WithDedupLevel(slog.LevelInfo)}, level: slog.LevelWarn, want: 1},
		{name: "at info a repeated debug passes", opts: []logging.DedupOption{logging.WithDedupLevel(slog.LevelInfo)}, level: slog.LevelDebug, want: 2},
		{name: "at info a repeated error passes", opts: []logging.DedupOption{logging.WithDedupLevel(slog.LevelInfo)}, level: slog.LevelError, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			rec := newRecorder(slog.LevelDebug)
			logger := slog.New(logging.NewDedupHandler(rec, tt.opts...))

			logger.Log(t.Context(), tt.level, msg)
			logger.Log(t.Context(), tt.level, msg)
			r.Equal(tt.want, rec.logged())
		})
	}

	t.Run("derived handlers keep the level", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		base := slog.New(logging.NewDedupHandler(rec, logging.WithDedupLevel(slog.LevelInfo)))

		for _, logger := range []*slog.Logger{base.With("realm", "oci"), base.WithGroup("oci")} {
			logger.Info(msg)
			logger.Info(msg)
		}
		r.Equal(2, rec.logged())
	})

	t.Run("the same message at another level is another record", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		logger := slog.New(logging.NewDedupHandler(rec, logging.WithDedupLevel(slog.LevelInfo)))

		logger.Info(msg)
		logger.Warn(msg)
		r.Equal(2, rec.logged())
	})
}

func TestHandler_LowerLevelsDoNotEvictAWarning(t *testing.T) {
	r := require.New(t)
	rec := newRecorder(slog.LevelDebug)
	logger := slog.New(logging.NewDedupHandler(rec))

	logger.Warn(msg)
	for i := range logging.DedupMaxEntries {
		logger.Debug(strconv.Itoa(i))
	}
	logger.Warn(msg)
	r.Equal(logging.DedupMaxEntries+1, rec.logged(), "the second warning is dropped")
}

func TestHandler_ForgetsTheOldestRecordWhenFull(t *testing.T) {
	r := require.New(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newRecorder(slog.LevelDebug)
	h := logging.NewDedupHandler(rec)

	for i := range logging.DedupMaxEntries + 1 {
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i))))
	}
	r.Equal(logging.DedupMaxEntries+1, rec.logged())

	r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(logging.DedupMaxEntries))))
	r.Equal(logging.DedupMaxEntries+1, rec.logged(), "the newest record is still remembered")

	r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, "0")))
	r.Equal(logging.DedupMaxEntries+2, rec.logged(), "the oldest record was forgotten")
}

func TestHandler_RemembersTheNewestRecordsAfterManyEvictions(t *testing.T) {
	r := require.New(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newRecorder(slog.LevelDebug)
	h := logging.NewDedupHandler(rec)

	const total = 2*logging.DedupMaxEntries + logging.DedupMaxEntries/2
	for i := range total {
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i))))
	}
	for i := total - logging.DedupMaxEntries; i < total; i++ {
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i))))
	}
	r.Equal(total, rec.logged(), "the newest records are still remembered")

	for i := range logging.DedupMaxEntries {
		r.NoError(h.Handle(t.Context(), record(start.Add(logging.DedupWindow), slog.LevelWarn, strconv.Itoa(i))))
	}
	r.Equal(total+logging.DedupMaxEntries, rec.logged(), "all records expire after the window")
}

func TestHandler_Allocations(t *testing.T) {
	attrs := []slog.Attr{slog.String("host", "a:5000"), slog.Int("attempt", 1)}

	t.Run("a dropped record does not allocate", func(t *testing.T) {
		r := require.New(t)
		h := logging.NewDedupHandler(newRecorder(slog.LevelDebug)).WithAttrs(attrs)
		rec := record(time.Now(), slog.LevelWarn, msg, attrs...)
		ctx := t.Context()
		r.NoError(h.Handle(ctx, rec))

		r.Zero(testing.AllocsPerRun(100, func() { _ = h.Handle(ctx, rec) }))
	})

	t.Run("a dropped record with many attributes does not allocate", func(t *testing.T) {
		r := require.New(t)
		h := logging.NewDedupHandler(newRecorder(slog.LevelDebug))
		many := make([]slog.Attr, 20)
		for i := range many {
			many[i] = slog.String("key"+strconv.Itoa(i), strings.Repeat("x", 100))
		}
		rec := record(time.Now(), slog.LevelWarn, msg, many...)
		ctx := t.Context()
		r.NoError(h.Handle(ctx, rec))

		r.Zero(testing.AllocsPerRun(100, func() { _ = h.Handle(ctx, rec) }))
	})

	t.Run("a dropped record with numbers, bools and durations does not allocate", func(t *testing.T) {
		r := require.New(t)
		h := logging.NewDedupHandler(newRecorder(slog.LevelDebug))
		rec := record(time.Now(), slog.LevelWarn, msg, scalars()...)
		ctx := t.Context()
		r.NoError(h.Handle(ctx, rec))

		r.Zero(testing.AllocsPerRun(100, func() { _ = h.Handle(ctx, rec) }))
	})

	t.Run("WithAttrs allocates only the handler and its prefix", func(t *testing.T) {
		h := logging.NewDedupHandler(slog.DiscardHandler)
		require.LessOrEqual(t, testing.AllocsPerRun(100, func() { h.WithAttrs(attrs) }), 2.0)
	})
}

func TestHandler_MemoryDoesNotGrowWithRecordSize(t *testing.T) {
	r := require.New(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const attrSize = 64 << 10
	h := logging.NewDedupHandler(newRecorder(slog.LevelDebug))

	before := liveHeap()
	for i := range logging.DedupMaxEntries {
		big := slog.String("config", strings.Repeat("x", attrSize))
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i), big)))
	}
	grown := int64(liveHeap()) - int64(before)
	runtime.KeepAlive(h)

	r.Less(grown, int64(logging.DedupMaxEntries*attrSize/8), "the handler keeps the records it has seen")
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestHandler_ZeroTimeUsesTheCurrentTime(t *testing.T) {
	r := require.New(t)
	rec := newRecorder(slog.LevelDebug)
	h := logging.NewDedupHandler(rec)

	r.NoError(h.Handle(t.Context(), record(time.Time{}, slog.LevelWarn, msg)))
	r.NoError(h.Handle(t.Context(), record(time.Time{}, slog.LevelWarn, msg)))
	r.NoError(h.Handle(t.Context(), record(time.Now(), slog.LevelWarn, msg)))
	r.Equal(1, rec.logged(), "the zero-time record was remembered at the current time")

	r.NoError(h.Handle(t.Context(), record(time.Now().Add(logging.DedupWindow), slog.LevelWarn, msg)))
	r.Equal(2, rec.logged(), "the zero-time record expires after the window")
}

func TestHandler_DerivedHandlers(t *testing.T) {
	t.Run("handlers with other attributes or groups log on their own", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		base := slog.New(logging.NewDedupHandler(rec))

		for _, logger := range []*slog.Logger{
			base,
			base.With("realm", "oci"),
			base.With("realm", "helm"),
			base.WithGroup("oci"),
			base.WithGroup("oci").With("realm", "oci"),
		} {
			logger.Warn(msg, slog.String("host", "a:5000"))
			logger.Warn(msg, slog.String("host", "a:5000"))
		}
		r.Equal(5, rec.logged())
	})

	t.Run("an empty derivation is the same handler", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		h := logging.NewDedupHandler(rec)

		for _, derived := range []slog.Handler{h, h.WithAttrs(nil), h.WithGroup("")} {
			slog.New(derived).Warn(msg, slog.String("host", "a:5000"))
		}
		r.Equal(1, rec.logged())
	})

	t.Run("two handlers do not share their memory", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		slog.New(logging.NewDedupHandler(rec)).Warn(msg)
		slog.New(logging.NewDedupHandler(rec)).Warn(msg)
		r.Equal(2, rec.logged())
	})
}

func TestHandler_ConcurrentRecordsLogOnce(t *testing.T) {
	rec := newRecorder(slog.LevelDebug)
	logger := slog.New(logging.NewDedupHandler(rec))

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			logger.Warn(msg, slog.String("host", "a:5000"))
		})
	}
	wg.Wait()
	require.Equal(t, 1, rec.logged())
}

// countingValuer returns how often LogValue was called, so a second call shows
// in the output.
type countingValuer struct{ calls *int }

func (c countingValuer) LogValue() slog.Value {
	*c.calls++
	return slog.IntValue(*c.calls)
}

func TestHandler_ResolvesALogValuerOnce(t *testing.T) {
	noTime := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}
	tests := []struct {
		name string
		log  func(*slog.Logger, slog.LogValuer)
		want string
	}{
		{name: "record attribute", log: func(l *slog.Logger, v slog.LogValuer) { l.Warn(msg, "v", v) }, want: "v=1"},
		{name: "logger attribute", log: func(l *slog.Logger, v slog.LogValuer) { l.With("v", v).Warn(msg) }, want: "v=1"},
		{name: "group member of a record", log: func(l *slog.Logger, v slog.LogValuer) { l.Warn(msg, slog.Group("g", "v", v)) }, want: "g.v=1"},
		{name: "group member of a logger", log: func(l *slog.Logger, v slog.LogValuer) { l.With(slog.Group("g", "v", v)).Warn(msg) }, want: "g.v=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			var out strings.Builder
			calls := 0
			tt.log(slog.New(logging.NewDedupHandler(slog.NewTextHandler(&out, noTime))), countingValuer{calls: &calls})

			r.Equal(1, calls)
			r.Equal("level=WARN msg=\""+msg+"\" "+tt.want+"\n", out.String())
		})
	}
}

func TestHandler_EnabledFollowsNext(t *testing.T) {
	r := require.New(t)
	h := logging.NewDedupHandler(newRecorder(slog.LevelWarn))
	r.False(h.Enabled(t.Context(), slog.LevelInfo))
	r.True(h.Enabled(t.Context(), slog.LevelWarn))
}
