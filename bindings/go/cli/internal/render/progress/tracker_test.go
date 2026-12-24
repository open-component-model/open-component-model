package progress

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/internal/logging"
)

func noopFactory(_ io.Writer, _ int) Visualizer[any] { return &noopVisualizer{} }

func testFactory(vis Visualizer[any]) VisualizerFactory[any] {
	return func(_ io.Writer, _ int) Visualizer[any] { return vis }
}

// --- test helpers ---

type recordingVisualizer struct {
	begins []string
	events []Event[any]
	ends   []error
}

func (v *recordingVisualizer) Begin(name string)            { v.begins = append(v.begins, name) }
func (v *recordingVisualizer) HandleEvent(event Event[any]) { v.events = append(v.events, event) }
func (v *recordingVisualizer) End(err error)                { v.ends = append(v.ends, err) }

type noopVisualizer struct{}

func (n *noopVisualizer) Begin(string)           {}
func (n *noopVisualizer) HandleEvent(Event[any]) {}
func (n *noopVisualizer) End(error)              {}

// signalVisualizer signals each handled event on a buffered channel, so tests
// can wait until the tracker goroutine has processed an event before sending
// the next one. That removes the need to race processEvents with time.Sleep.
type signalVisualizer struct {
	recordingVisualizer
	handled chan struct{}
}

func newSignalVisualizer() *signalVisualizer {
	return &signalVisualizer{handled: make(chan struct{}, 8)}
}

func (v *signalVisualizer) HandleEvent(event Event[any]) {
	v.recordingVisualizer.HandleEvent(event)
	v.handled <- struct{}{}
}

type logBufferAwareVisualizer struct {
	noopVisualizer
	buf *SyncBuffer
}

func (v *logBufferAwareVisualizer) SetLogBuffer(buf *SyncBuffer) {
	v.buf = buf
}

// --- Tracker tests ---

func TestIsTerminal(t *testing.T) {
	tracker := NewTracker[any](t.Context(), &bytes.Buffer{}, noopFactory)
	assert.False(t, tracker.isTerminal)
	tracker.Stop()

	f, err := os.CreateTemp(t.TempDir(), "test")
	require.NoError(t, err)
	defer f.Close()
	tracker = NewTracker[any](t.Context(), f, noopFactory)
	assert.False(t, tracker.isTerminal)
	tracker.Stop()
}

func TestTracker_NonTerminal_NoSlogRedirect(t *testing.T) {
	originalLogger := slog.Default()
	defer slog.SetDefault(originalLogger)

	tracker := NewTracker[any](t.Context(), &bytes.Buffer{}, noopFactory)
	defer tracker.Stop()

	assert.Equal(t, originalLogger, slog.Default())
}

func TestNonTextLogRenderer_Helper(t *testing.T) {
	var nilCtx context.Context
	assert.False(t, nonTextLogRenderer(context.Background()))
	assert.False(t, nonTextLogRenderer(nilCtx))
	assert.True(t, nonTextLogRenderer(WithNonTextLogRenderer(context.Background())))
}

func TestUseTerminalVisualizer(t *testing.T) {
	text := context.Background()
	nonText := WithNonTextLogRenderer(context.Background())
	tests := []struct {
		name       string
		ctx        context.Context
		hasFactory bool
		isTTY      bool
		want       bool
	}{
		{name: "interactive with a text renderer animates", ctx: text, hasFactory: true, isTTY: true, want: true},
		{name: "non-interactive with a text renderer falls back", ctx: text, hasFactory: true, isTTY: false, want: false},
		{name: "interactive with another renderer falls back", ctx: nonText, hasFactory: true, isTTY: true, want: false},
		{name: "non-interactive with another renderer falls back", ctx: nonText, hasFactory: true, isTTY: false, want: false},
		{name: "no factory to animate with", ctx: text, hasFactory: false, isTTY: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, useTerminalVisualizer(tt.ctx, tt.hasFactory, tt.isTTY))
		})
	}
}

func TestTracker_StopIsIdempotent(t *testing.T) {
	originalLogger := slog.Default()
	defer slog.SetDefault(originalLogger)

	tracker := NewTracker[any](t.Context(), os.Stdout, noopFactory)
	tracker.Stop()
	tracker.Stop()
}

func TestTracker_LogBufferInjection(t *testing.T) {
	if !NewTracker[any](t.Context(), os.Stdout, noopFactory).isTerminal {
		t.Skip("stdout is not a terminal")
	}
	originalLogger := slog.Default()
	defer slog.SetDefault(originalLogger)

	vis := &logBufferAwareVisualizer{}
	tracker := NewTracker[any](t.Context(), os.Stdout, testFactory(vis))
	defer tracker.Stop()

	_ = tracker.StartOperation("test")

	assert.NotNil(t, vis.buf)
}

// drainingVisualizer mirrors the bar visualizer: End writes the buffered log
// lines to the output and drains the buffer.
type drainingVisualizer struct {
	noopVisualizer
	out io.Writer
	buf *SyncBuffer
}

func (v *drainingVisualizer) SetLogBuffer(buf *SyncBuffer) { v.buf = buf }

func (v *drainingVisualizer) End(error) {
	if v.buf != nil {
		_, _ = io.WriteString(v.out, v.buf.DrainString())
	}
}

func TestTracker_Stop_FlushesLogsAfterLastFinish(t *testing.T) {
	originalLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(originalLogger) })

	var out bytes.Buffer
	tracker := &Tracker[any]{
		out:        &out,
		isTerminal: true,
		factory: func(w io.Writer, _ int) Visualizer[any] {
			return &drainingVisualizer{out: w}
		},
	}

	op := tracker.StartOperation("test")
	slog.InfoContext(t.Context(), "during operation")
	op.Finish(nil)
	slog.InfoContext(t.Context(), "after finish")

	tracker.Stop()
	tracker.Stop()

	assert.Equal(t, 1, strings.Count(out.String(), "during operation"))
	assert.Equal(t, 1, strings.Count(out.String(), "after finish"))
	assert.True(t, strings.HasSuffix(out.String(), "\n"))
	assert.Equal(t, originalLogger, slog.Default())
}

func TestTracker_LogsBetweenOperationsAreKept(t *testing.T) {
	originalLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(originalLogger) })

	var out bytes.Buffer
	var visualizers []*drainingVisualizer
	tracker := &Tracker[any]{
		out:        &out,
		isTerminal: true,
		factory: func(w io.Writer, _ int) Visualizer[any] {
			vis := &drainingVisualizer{out: w}
			visualizers = append(visualizers, vis)
			return vis
		},
	}

	op1 := tracker.StartOperation("first")
	slog.InfoContext(t.Context(), "during first")
	op1.Finish(nil)
	slog.InfoContext(t.Context(), "between operations")
	op2 := tracker.StartOperation("second")
	op2.Finish(nil)
	slog.InfoContext(t.Context(), "after last finish")
	tracker.Stop()

	require.Len(t, visualizers, 2)
	assert.Same(t, visualizers[0].buf, visualizers[1].buf, "operations must share one log buffer")
	for _, line := range []string{"during first", "between operations", "after last finish"} {
		assert.Equal(t, 1, strings.Count(out.String(), line), line)
	}
	assert.Less(t, strings.Index(out.String(), "between operations"), strings.Index(out.String(), "after last finish"))
	assert.Equal(t, originalLogger, slog.Default())
}

func TestTracker_StartOperationAfterStop_InterceptsAgain(t *testing.T) {
	originalLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(originalLogger) })

	var out bytes.Buffer
	tracker := &Tracker[any]{
		out:        &out,
		isTerminal: true,
		factory: func(w io.Writer, _ int) Visualizer[any] {
			return &drainingVisualizer{out: w}
		},
	}

	tracker.StartOperation("first").Finish(nil)
	tracker.Stop()
	require.Equal(t, originalLogger, slog.Default())

	op := tracker.StartOperation("second")
	require.NotEqual(t, originalLogger, slog.Default(), "slog must be intercepted again after Stop")
	slog.InfoContext(t.Context(), "after restart")
	op.Finish(nil)
	tracker.Stop()

	assert.Equal(t, 1, strings.Count(out.String(), "after restart"))
	assert.Equal(t, originalLogger, slog.Default())
}

// --- Operation tests ---

func TestOperation_Finish_Success(t *testing.T) {
	vis := &recordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	op := tracker.StartOperation("Resolving")
	op.Finish(nil)

	require.Len(t, vis.begins, 1)
	assert.Equal(t, "Resolving", vis.begins[0])
	require.Len(t, vis.ends, 1)
	assert.NoError(t, vis.ends[0])
}

func TestOperation_Finish_Error(t *testing.T) {
	vis := &recordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	testErr := fmt.Errorf("resolve failed")
	op := tracker.StartOperation("Resolving")
	op.Finish(testErr)

	require.Len(t, vis.ends, 1)
	assert.Equal(t, testErr, vis.ends[0])
}

func TestOperation_WithEvents(t *testing.T) {
	vis := &recordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan string, 3)
	mapper := func(s string) Event[any] {
		return Event[any]{ID: s, Name: "display-" + s, State: Running}
	}

	op := tracker.StartOperation("Transferring",
		WithEvents(events, mapper, 3))
	events <- "item1"
	events <- "item2"
	events <- "item3"
	close(events)
	op.Finish(nil)

	require.Len(t, vis.begins, 1)
	assert.Equal(t, "Transferring", vis.begins[0])
	require.Len(t, vis.events, 3)
	assert.Equal(t, "display-item1", vis.events[0].Name)
	require.Len(t, vis.ends, 1)
	assert.NoError(t, vis.ends[0])
}

func TestOperation_WithEvents_CancelledContext(t *testing.T) {
	vis := &recordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan string, 1)
	mapper := func(s string) Event[any] {
		return Event[any]{ID: s, Name: s, State: Failed, Err: context.Canceled}
	}

	op := tracker.StartOperation("Transferring",
		WithEvents(events, mapper, 1))
	events <- "item1"
	close(events)
	op.Finish(nil)

	require.Len(t, vis.events, 1)
	assert.Equal(t, Cancelled, vis.events[0].State)
	assert.NoError(t, vis.events[0].Err)
}

// runningOrDone maps test input strings to events: "done:<id>" is a terminal
// event, any other string is a Running event for that ID.
func runningOrDone(s string) Event[any] {
	if id, ok := strings.CutPrefix(s, "done:"); ok {
		return Event[any]{ID: id, State: Completed}
	}
	return Event[any]{ID: s, State: Running}
}

type concurrencyRecordingVisualizer struct {
	recordingVisualizer
	runners int
}

func (v *concurrencyRecordingVisualizer) SetConcurrency(runners int) { v.runners = runners }

func TestOperation_InFlightCount(t *testing.T) {
	vis := newSignalVisualizer()
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan string, 4)

	op := tracker.StartOperation("Transferring",
		WithEvents(events, runningOrDone, 3))
	events <- "item1"
	<-vis.handled
	events <- "item2"
	<-vis.handled
	events <- "done:item1"
	<-vis.handled
	close(events)
	op.Finish(nil)

	require.Len(t, vis.events, 3)
	assert.Equal(t, 1, vis.events[0].InFlight, "first Running item is the only one in flight")
	assert.Equal(t, 2, vis.events[1].InFlight, "two Running items run in parallel")
	assert.Equal(t, 1, vis.events[2].InFlight, "one item remains in flight after a completion")
}

func TestOperation_WithConcurrency_WiredToVisualizer(t *testing.T) {
	vis := &concurrencyRecordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	op := tracker.StartOperation("Transferring", WithConcurrency[any](8))
	op.Finish(nil)

	assert.Equal(t, 8, vis.runners)
}

func TestOperation_EventDuration(t *testing.T) {
	vis := newSignalVisualizer()
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan string, 3)

	op := tracker.StartOperation("Transferring",
		WithEvents(events, runningOrDone, 2))
	events <- "item1"
	<-vis.handled // the tracker records the start time before handling the event
	time.Sleep(50 * time.Millisecond)
	events <- "done:item1"
	events <- "done:item2" // no Running event seen for item2
	close(events)
	op.Finish(nil)

	require.Len(t, vis.events, 3)

	assert.Equal(t, Running, vis.events[0].State)
	assert.Zero(t, vis.events[0].Duration, "running items have no duration yet")

	completed := vis.events[1]
	assert.Equal(t, Completed, completed.State)
	assert.GreaterOrEqual(t, completed.Duration, 50*time.Millisecond)
	assert.Less(t, completed.Duration, 10*time.Second, "duration must reflect the measured span")

	assert.Equal(t, Completed, vis.events[2].State)
	assert.Zero(t, vis.events[2].Duration, "duration stays zero when no Running event was seen")
}

func TestOperation_EventDuration_RepeatedRunning(t *testing.T) {
	vis := newSignalVisualizer()
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan string, 3)

	op := tracker.StartOperation("Transferring",
		WithEvents(events, runningOrDone, 1))
	events <- "item1"
	<-vis.handled
	time.Sleep(25 * time.Millisecond)
	events <- "item1" // repeated Running must keep the first start time
	<-vis.handled
	time.Sleep(25 * time.Millisecond)
	events <- "done:item1"
	close(events)
	op.Finish(nil)

	require.Len(t, vis.events, 3)
	assert.GreaterOrEqual(t, vis.events[2].Duration, 40*time.Millisecond,
		"repeated Running events must not reset the start time")
}

func TestOperation_EventDuration_ProducerSet(t *testing.T) {
	vis := &recordingVisualizer{}
	tracker := &Tracker[any]{out: &bytes.Buffer{}, isTerminal: true, factory: testFactory(vis)}

	events := make(chan Event[any], 2)
	mapper := func(e Event[any]) Event[any] { return e }

	op := tracker.StartOperation("Transferring",
		WithEvents(events, mapper, 1))
	events <- Event[any]{ID: "item1", State: Running}
	events <- Event[any]{ID: "item1", State: Completed, Duration: 42 * time.Second}
	close(events)
	op.Finish(nil)

	require.Len(t, vis.events, 2)
	assert.Equal(t, 42*time.Second, vis.events[1].Duration, "producer-set duration must not be overwritten")
}

func TestOperation_NonTerminal(t *testing.T) {
	tracker := NewTracker[any](t.Context(), &bytes.Buffer{}, noopFactory)
	defer tracker.Stop()

	op := tracker.StartOperation("Test")
	op.Finish(nil)
}

func TestOperation_NonTerminal_WithEvents(t *testing.T) {
	tracker := NewTracker[any](t.Context(), &bytes.Buffer{}, noopFactory)
	defer tracker.Stop()

	events := make(chan string, 1)
	mapper := func(s string) Event[any] {
		return Event[any]{ID: s, Name: s, State: Running}
	}

	op := tracker.StartOperation("Test",
		WithEvents(events, mapper, 1))
	events <- "item1"
	close(events)
	op.Finish(nil)
}

func TestTracker_DropsRepeatedWarnings(t *testing.T) {
	r := require.New(t)
	originalLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(originalLogger) })
	// The tracker replaces this handler, so the base logger's dedup does not
	// reach records logged while it is active.
	var out bytes.Buffer
	slog.SetDefault(slog.New(logging.NewDedupHandler(slog.NewTextHandler(&out, nil))))

	tracker := &Tracker[any]{
		out:        &out,
		isTerminal: true,
		factory: func(w io.Writer, _ int) Visualizer[any] {
			return &drainingVisualizer{out: w}
		},
	}

	op := tracker.StartOperation("transfer")
	for range 3 {
		slog.WarnContext(t.Context(), "plain HTTP is enabled", "host", "registry:5000")
	}
	op.Finish(nil)
	tracker.Stop()

	r.Equal(1, strings.Count(out.String(), "plain HTTP is enabled"))
}
