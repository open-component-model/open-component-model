package cmd_test

import (
	"errors"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/cmd"
	"ocm.software/open-component-model/bindings/go/cli/cmd/setup"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
)

// TestCleanupRunsOncePerExecution executes the same root twice. Each execution must run
// only its own cleanup, exactly once, also when the command fails.
func TestCleanupRunsOncePerExecution(t *testing.T) {
	errRun := errors.New("run failed")
	for _, runErr := range []error{nil, errRun} {
		var runs []int
		root := cmd.New()
		root.AddCommand(&cobra.Command{Use: "probe", RunE: func(c *cobra.Command, _ []string) error {
			i := len(runs)
			runs = append(runs, 0)
			require.NoError(t, setup.AddCleanup(c, func() { runs[i]++ }))
			return runErr
		}})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"probe"})
		ctx := ocmctx.WithSyscalls(t.Context(), &ocmctx.Syscalls{
			Stat:        func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			Getenv:      func(string) string { return "" },
			UserHomeDir: func() (string, error) { return "", nil },
			Getwd:       func() (string, error) { return "", nil },
			Executable:  func() (string, error) { return "", nil },
		})

		for range 2 {
			require.ErrorIs(t, root.ExecuteContext(ctx), runErr)
		}
		require.Equal(t, []int{1, 1}, runs)
	}
}
