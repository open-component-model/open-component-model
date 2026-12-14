package progress_test

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/internal/render/progress"
	"ocm.software/open-component-model/bindings/go/cli/internal/render/progress/bar"
)

func TestTracker_BarVisualizer_LogsAppearExactlyOnce(t *testing.T) {
	originalLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(originalLogger) })

	// SyncBuffer because the bar visualizer renders frames from its animation
	// goroutine while the test goroutine writes via End and Stop.
	var out progress.SyncBuffer
	tracker := progress.NewTerminalTrackerForTest(&out, bar.NewVisualizer[string])

	events := make(chan progress.Event[string], 2)
	op1 := tracker.StartOperation("first", progress.WithEvents(events, func(e progress.Event[string]) progress.Event[string] { return e }, 1))
	slog.InfoContext(t.Context(), "during operation")
	events <- progress.Event[string]{ID: "item", State: progress.Running}
	events <- progress.Event[string]{ID: "item", State: progress.Completed}
	close(events)
	op1.Finish(nil)

	slog.InfoContext(t.Context(), "between operations")

	op2 := tracker.StartOperation("second")
	op2.Finish(nil)

	slog.InfoContext(t.Context(), "after last finish")
	tracker.Stop()

	got := out.DrainString()
	for _, line := range []string{"during operation", "between operations", "after last finish"} {
		assert.Equal(t, 1, strings.Count(got, line), "%q in output:\n%s", line, got)
	}
	between := strings.Index(got, "between operations")
	require.GreaterOrEqual(t, between, 0)
	assert.Less(t, strings.Index(got, "first"), between)
	assert.Less(t, between, strings.Index(got, "after last finish"))
	assert.Equal(t, originalLogger, slog.Default())
}
