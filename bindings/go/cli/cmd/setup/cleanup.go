package setup

import (
	"context"
	"errors"
	"sync"

	"github.com/spf13/cobra"
)

// cobra.OnFinalize is not used for cleanups: it appends to a process-global, unsynchronized
// slice that is never cleared. Parallel executions race on it, and each execution runs the
// cleanups of all earlier executions again.

type cleanupKey struct{}

// StartCleanup attaches a cleanup registry for the current execution to the context of cmd.
// The returned function runs the registered cleanups in registration order. Only its first call has an effect.
func StartCleanup(cmd *cobra.Command) func() {
	var fns []func()
	cmd.SetContext(context.WithValue(cmd.Context(), cleanupKey{}, &fns))
	return sync.OnceFunc(func() {
		for _, fn := range fns {
			fn()
		}
	})
}

// AddCleanup registers fn to run when the current execution of cmd ends.
func AddCleanup(cmd *cobra.Command, fn func()) error {
	fns, ok := cmd.Context().Value(cleanupKey{}).(*[]func())
	if !ok {
		return errors.New("command execution has no cleanup registry")
	}
	*fns = append(*fns, fn)
	return nil
}
