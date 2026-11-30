package clitool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// waitDelay is how long Run waits for the output of a tool it has killed. A tool may
// leave children behind that keep its output open.
const waitDelay = 10 * time.Second

// Run runs binary with args and returns what it wrote to standard output.
//
// The tool runs in the environment of this process with env ("KEY=value") added to it.
// A timeout above zero bounds this one run; ctx bounds it as well. The tool is killed
// when either ends.
//
// A tool that could be started and then failed is a [*scan.ToolError] with the end of
// its error output: it exited with a status other than zero, or it was killed, in which
// case the error also matches [context.DeadlineExceeded] or [context.Canceled]. A tool
// that could not be started is any other error, for example one matching
// [exec.ErrNotFound].
func Run(ctx context.Context, timeout time.Duration, env []string, binary string, args ...string) (stdout []byte, err error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var (
		output bytes.Buffer
		failed = tail{limit: scan.MaxToolErrorOutput}
	)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = &output
	cmd.Stderr = &failed
	cmd.WaitDelay = waitDelay

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", binary, err)
	}
	if err := cmd.Wait(); err != nil {
		// A killed tool says "signal: killed"; why it was killed is the better answer.
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, scan.NewToolError(err, failed.data)
	}
	return output.Bytes(), nil
}

// tail is a writer that keeps the last limit bytes written to it.
type tail struct {
	limit int
	data  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	// Trim only when twice the limit is held, so that small writes do not copy each time.
	if len(t.data) > 2*t.limit {
		t.data = append(t.data[:0], t.data[len(t.data)-t.limit:]...)
	}
	return len(p), nil
}
