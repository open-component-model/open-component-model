package logdedup_test

import (
	"context"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/internal/logdedup"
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

func TestHandler(t *testing.T) {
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
				record(start.Add(logdedup.Window-time.Nanosecond), slog.LevelWarn, msg, host),
			},
			want: 1,
		},
		{
			name: "info and debug records are deduplicated too",
			records: []slog.Record{
				record(start, slog.LevelInfo, msg, host),
				record(start, slog.LevelInfo, msg, host),
				record(start, slog.LevelDebug, msg, host),
				record(start, slog.LevelDebug, msg, host),
			},
			want: 2,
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
				record(start.Add(logdedup.Window/2), slog.LevelWarn, msg, host),
				record(start.Add(logdedup.Window), slog.LevelWarn, msg, host),
				record(start.Add(logdedup.Window+time.Second), slog.LevelWarn, msg, host),
			},
			want: 2,
		},
		{
			name: "another message, attribute value, attribute key or level is another record",
			records: []slog.Record{
				record(start, slog.LevelWarn, msg, host),
				record(start, slog.LevelWarn, "other", host),
				record(start, slog.LevelWarn, msg, slog.String("host", "b:5000")),
				record(start, slog.LevelWarn, msg, slog.String("registry", "a:5000")),
				record(start, slog.LevelInfo, msg, host),
				record(start, slog.LevelWarn, msg),
			},
			want: 6,
		},
		{
			name: "quoting keeps message and attributes apart",
			records: []slog.Record{
				record(start, slog.LevelWarn, `m"a"k""v"`),
				record(start, slog.LevelWarn, "m", slog.String("k", "v")),
			},
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			rec := newRecorder(slog.LevelDebug)
			h := logdedup.NewHandler(rec)
			for _, record := range tt.records {
				r.NoError(h.Handle(t.Context(), record))
			}
			r.Equal(tt.want, rec.logged())
		})
	}
}

func TestHandler_ForgetsTheOldestRecordWhenFull(t *testing.T) {
	r := require.New(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newRecorder(slog.LevelDebug)
	h := logdedup.NewHandler(rec)

	for i := range logdedup.MaxEntries + 1 {
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i))))
	}
	r.Equal(logdedup.MaxEntries+1, rec.logged())

	r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(logdedup.MaxEntries))))
	r.Equal(logdedup.MaxEntries+1, rec.logged(), "the newest record is still remembered")

	r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, "0")))
	r.Equal(logdedup.MaxEntries+2, rec.logged(), "the oldest record was forgotten")
}

func TestHandler_MemoryDoesNotGrowWithRecordSize(t *testing.T) {
	r := require.New(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const attrSize = 64 << 10
	h := logdedup.NewHandler(newRecorder(slog.LevelDebug))

	before := liveHeap()
	for i := range logdedup.MaxEntries {
		big := slog.String("config", strings.Repeat("x", attrSize))
		r.NoError(h.Handle(t.Context(), record(start, slog.LevelWarn, strconv.Itoa(i), big)))
	}
	grown := int64(liveHeap()) - int64(before)
	runtime.KeepAlive(h)

	r.Less(grown, int64(logdedup.MaxEntries*attrSize/8), "the handler keeps the records it has seen")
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
	h := logdedup.NewHandler(rec)

	r.NoError(h.Handle(t.Context(), record(time.Time{}, slog.LevelWarn, msg)))
	r.NoError(h.Handle(t.Context(), record(time.Time{}, slog.LevelWarn, msg)))
	r.NoError(h.Handle(t.Context(), record(time.Now(), slog.LevelWarn, msg)))
	r.Equal(1, rec.logged(), "the zero-time record was remembered at the current time")

	r.NoError(h.Handle(t.Context(), record(time.Now().Add(logdedup.Window), slog.LevelWarn, msg)))
	r.Equal(2, rec.logged(), "the zero-time record expires after the window")
}

func TestHandler_DerivedHandlers(t *testing.T) {
	t.Run("handlers with other attributes or groups log on their own", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		base := slog.New(logdedup.NewHandler(rec))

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
		h := logdedup.NewHandler(rec)

		for _, derived := range []slog.Handler{h, h.WithAttrs(nil), h.WithGroup("")} {
			slog.New(derived).Warn(msg, slog.String("host", "a:5000"))
		}
		r.Equal(1, rec.logged())
	})

	t.Run("two handlers do not share their memory", func(t *testing.T) {
		r := require.New(t)
		rec := newRecorder(slog.LevelDebug)
		slog.New(logdedup.NewHandler(rec)).Warn(msg)
		slog.New(logdedup.NewHandler(rec)).Warn(msg)
		r.Equal(2, rec.logged())
	})
}

func TestHandler_ConcurrentRecordsLogOnce(t *testing.T) {
	rec := newRecorder(slog.LevelDebug)
	logger := slog.New(logdedup.NewHandler(rec))

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			logger.Warn(msg, slog.String("host", "a:5000"))
		})
	}
	wg.Wait()
	require.Equal(t, 1, rec.logged())
}

func TestHandler_EnabledFollowsNext(t *testing.T) {
	r := require.New(t)
	h := logdedup.NewHandler(newRecorder(slog.LevelWarn))
	r.False(h.Enabled(t.Context(), slog.LevelInfo))
	r.True(h.Enabled(t.Context(), slog.LevelWarn))
}
