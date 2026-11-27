package scan_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
)

func TestToolError(t *testing.T) {
	exit := errors.New("exit status 1")

	tests := []struct {
		name string
		err  *scan.ToolError
		want string
	}{
		{name: "exit status and output", err: scan.NewToolError(exit, []byte("FATAL\tno such file\n")), want: "scan tool failed: exit status 1: FATAL\tno such file"},
		{name: "exit status only", err: scan.NewToolError(exit, nil), want: "scan tool failed: exit status 1"},
		{name: "output only", err: scan.NewToolError(nil, []byte(" boom ")), want: "scan tool failed: boom"},
		{name: "nothing", err: scan.NewToolError(nil, nil), want: "scan tool failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.EqualError(t, tt.err, tt.want)
		})
	}

	t.Run("is found in a chain and unwraps to its cause", func(t *testing.T) {
		r := require.New(t)
		wrapped := fmt.Errorf("scan of platform linux/amd64: %w", scan.NewToolError(exit, []byte("boom")))

		var toolErr *scan.ToolError
		r.ErrorAs(wrapped, &toolErr)
		r.Equal("boom", toolErr.Stderr)
		r.ErrorIs(wrapped, exit)
	})

	t.Run("keeps the end of long output", func(t *testing.T) {
		r := require.New(t)
		output := strings.Repeat("warning: slow\n", 1000) + "FATAL: the reason"

		err := scan.NewToolError(exit, []byte(output))
		r.LessOrEqual(len(err.Stderr), scan.MaxToolErrorOutput)
		r.Greater(len(err.Stderr), scan.MaxToolErrorOutput-len("warning: slow\n"))
		r.True(strings.HasSuffix(err.Stderr, "FATAL: the reason"))
	})

	t.Run("a cut through a character leaves valid text", func(t *testing.T) {
		r := require.New(t)
		// Three bytes per character: a cut at 4096 bytes from the end falls into one.
		output := strings.Repeat("€", 2000)
		r.NotZero((len(output) - scan.MaxToolErrorOutput) % 3)

		err := scan.NewToolError(exit, []byte(output))
		r.True(utf8.ValidString(err.Stderr))
		r.Equal(strings.Repeat("€", scan.MaxToolErrorOutput/3), err.Stderr)
	})
}
