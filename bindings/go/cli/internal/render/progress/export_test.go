package progress

import "io"

// NewTerminalTrackerForTest builds a tracker that always uses the terminal
// visualizer, so external tests can drive real visualizers without a TTY.
func NewTerminalTrackerForTest[T any](out io.Writer, factory VisualizerFactory[T]) *Tracker[T] {
	return &Tracker[T]{out: out, isTerminal: true, factory: factory}
}
