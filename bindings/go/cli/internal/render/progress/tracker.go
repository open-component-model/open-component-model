package progress

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"golang.org/x/term"
)

// State represents the lifecycle state of a tracked item.
type State string

const (
	Running   State = "running"
	Completed State = "completed"
	Failed    State = "failed"
	Cancelled State = "cancelled"
	Unknown   State = "unknown"
)

// Event holds progress data for a single tracked item.
type Event[T any] struct {
	ID    string
	Name  string
	State State
	Err   error
	Data  T

	// Duration is the elapsed time from the item's Running event to its
	// terminal (Completed, Failed, Cancelled) event. The tracker populates
	// it; zero means unknown, either because no Running event was seen or
	// the item never reached a terminal state.
	Duration time.Duration

	// InFlight is the number of items currently being processed in parallel
	// at the time this event was handled, including this item while it runs.
	InFlight int
}

// Operation represents a running unit of work created by [Tracker.StartOperation].
type Operation interface {
	Finish(err error)
}

// OperationOption configures an operation created by [Tracker.StartOperation].
type OperationOption[T any] func(*operationConfig[T])

type operationConfig[T any] struct {
	total          int
	concurrency    int
	errorFormatter func(T, error) string
	events         <-chan Event[T]
}

// WithEvents sets the event source for an operation.
// The mapper converts raw events (E) to typed [Event]s.
// Event processing is started by [Tracker.StartOperation].
func WithEvents[T, E any](events <-chan E, mapper func(E) Event[T], total int) OperationOption[T] {
	return func(cfg *operationConfig[T]) {
		cfg.total = total
		cfg.events = mapChannel(events, mapper)
	}
}

// mapChannel converts a typed channel to an Event[T] channel.
func mapChannel[T, E any](in <-chan E, mapper func(E) Event[T]) <-chan Event[T] {
	out := make(chan Event[T])
	go func() {
		defer close(out)
		for e := range in {
			out <- mapper(e)
		}
	}()
	return out
}

// WithErrorFormatter sets a typed error formatter for the operation.
func WithErrorFormatter[T any](f func(T, error) string) OperationOption[T] {
	return func(cfg *operationConfig[T]) {
		cfg.errorFormatter = f
	}
}

// WithConcurrency records how many items the operation may process in parallel
// ("runners"). Visualizers that implement [ConcurrencyAware] surface it.
func WithConcurrency[T any](runners int) OperationOption[T] {
	return func(cfg *operationConfig[T]) {
		cfg.concurrency = runners
	}
}

// nonTextLogRendererKey marks a context as carrying a log renderer other than
// plain text.
type nonTextLogRendererKey struct{}

// WithNonTextLogRenderer returns a context that tells [NewTracker] the log
// records are rendered by something other than a plain-text renderer. While the
// interactive visualizer runs it buffers records and re-renders them as text, so
// any other renderer is only delivered as the user asked for it with the
// interactive visualizer off.
func WithNonTextLogRenderer(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonTextLogRendererKey{}, true)
}

func nonTextLogRenderer(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(nonTextLogRendererKey{}).(bool)
	return marked
}

// useTerminalVisualizer reports whether the interactive terminal visualizer
// should be used. The two axes are whether the output is interactive and which
// log renderer the records go through:
//
//	interactive, text renderer      -> interactive visualizer, records re-rendered as text above it
//	non-interactive, text renderer  -> slog fallback, text records
//	any other renderer              -> slog fallback, that renderer's records
//
// isTTY carries the first axis, [WithNonTextLogRenderer] the second. A factory
// must be present for there to be an interactive visualizer at all.
func useTerminalVisualizer(ctx context.Context, hasFactory, isTTY bool) bool {
	return hasFactory && isTTY && !nonTextLogRenderer(ctx)
}

// Tracker manages progress rendering for CLI operations.
//
// In terminal mode, it uses the injected factory and redirects slog to a buffer
// so log output does not corrupt the animated UI.
// In non-terminal mode, a slog-based fallback is used.
type Tracker[T any] struct {
	out            io.Writer
	isTerminal     bool
	previousLogger *slog.Logger
	logBuffer      *SyncBuffer
	factory        VisualizerFactory[T]
}

// NewTracker creates a tracker for the given output writer.
// The factory creates terminal visualizers; in non-terminal mode it is ignored.
// If factory is nil, the tracker always uses [SlogVisualizer].
// A context carrying [WithNonTextLogRenderer] also disables the terminal
// visualizer, regardless of whether out is a TTY.
func NewTracker[T any](ctx context.Context, out io.Writer, factory ...VisualizerFactory[T]) *Tracker[T] {
	var f VisualizerFactory[T]
	if len(factory) > 0 {
		f = factory[0]
	}
	return &Tracker[T]{
		out:        out,
		isTerminal: useTerminalVisualizer(ctx, f != nil, isTerminal(out)),
		factory:    f,
	}
}

// StartOperation creates and starts an operation with the given name.
func (t *Tracker[T]) StartOperation(name string, opts ...OperationOption[T]) Operation {
	cfg := &operationConfig[T]{}
	for _, opt := range opts {
		opt(cfg)
	}

	var vis Visualizer[T]
	if t.isTerminal {
		vis = t.factory(t.out, cfg.total)
		if cfg.errorFormatter != nil {
			if setter, ok := vis.(ErrorFormatterSetter[T]); ok {
				setter.SetErrorFormatter(cfg.errorFormatter)
			}
		}
		t.interceptSlog(vis)
	} else {
		vis = &SlogVisualizer[T]{}
	}

	if cfg.concurrency > 0 {
		if setter, ok := vis.(ConcurrencyAware); ok {
			setter.SetConcurrency(cfg.concurrency)
		}
	}

	vis.Begin(name)

	op := &operation[T]{vis: vis}
	if cfg.events != nil {
		op.processEvents(cfg.events)
	}

	return op
}

// interceptSlog redirects slog to a buffer and passes it to the visualizer
// if it supports [LogBufferAware].
//
// The buffer lives for the whole tracker, not per operation: records logged
// between two operations land in it and are rendered by the next visualizer
// (or flushed by [Tracker.Stop]) instead of being lost in a discarded buffer.
func (t *Tracker[T]) interceptSlog(vis Visualizer[T]) {
	lba, ok := vis.(LogBufferAware)
	if !ok {
		return
	}
	if t.logBuffer == nil {
		if t.previousLogger == nil {
			t.previousLogger = slog.Default()
		}
		t.logBuffer = &SyncBuffer{}
		slog.SetDefault(slog.New(newBufferedHandler(t.logBuffer, t.previousLogger.Handler())))
	}
	lba.SetLogBuffer(t.logBuffer)
}

func isTerminal(out io.Writer) bool {
	if f, ok := out.(*os.File); ok {
		return term.IsTerminal(int(f.Fd()))
	}
	return false
}

// Stop flushes log lines buffered after the last operation finished to the
// output and restores the original slog logger. Must be called when done.
// Safe to call on a nil receiver and multiple times. A later
// [Tracker.StartOperation] intercepts slog again.
//
// Stop must not run concurrently with [Tracker.StartOperation] or
// [Operation.Finish]: call it after the last Finish has returned.
func (t *Tracker[T]) Stop() {
	if t == nil {
		return
	}
	if t.logBuffer != nil {
		if t.logBuffer.Len() > 0 {
			_, _ = io.WriteString(t.out, t.logBuffer.DrainString())
		}
		t.logBuffer = nil
	}
	if t.previousLogger != nil {
		slog.SetDefault(t.previousLogger)
		t.previousLogger = nil
	}
}

type operation[T any] struct {
	vis      Visualizer[T]
	finished chan struct{}
}

func (op *operation[T]) Finish(err error) {
	if op.finished != nil {
		<-op.finished
	}
	op.vis.End(err)
}

func (op *operation[T]) processEvents(events <-chan Event[T]) {
	op.finished = make(chan struct{})
	go func() {
		defer close(op.finished)
		starts := make(map[string]time.Time)
		for event := range events {
			if event.Err != nil && (errors.Is(event.Err, context.Canceled) || errors.Is(event.Err, context.DeadlineExceeded)) {
				event.State = Cancelled
				event.Err = nil
			}
			switch event.State {
			case Running:
				// Repeated Running updates for one item keep the first start
				// time, so the duration spans the whole processing.
				if _, ok := starts[event.ID]; !ok {
					starts[event.ID] = time.Now()
				}
			case Completed, Failed, Cancelled:
				if start, ok := starts[event.ID]; ok {
					// Producers may set their own measurement; tracker timing is the fallback.
					if event.Duration == 0 {
						event.Duration = time.Since(start)
					}
					delete(starts, event.ID)
				}
			}
			// After updating the running set, expose how many items run in parallel right now.
			event.InFlight = len(starts)
			op.vis.HandleEvent(event)
		}
	}()
}
