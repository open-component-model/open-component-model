package scan

import (
	"errors"
	"strings"
)

var (
	// ErrUnsupported is returned by a scanner that cannot scan the requested target kind or
	// resource, and by a scanner that is asked for something it does not implement.
	ErrUnsupported = errors.New("unsupported by the scanner")
	// ErrSBOMNotAvailable is returned by Prepare in ModeSBOM when the resource has no SBOM
	// for every platform. It is a failure, not a skip.
	ErrSBOMNotAvailable = errors.New("no sbom available for every platform of the resource")
	// ErrSkipped is returned by Prepare for a resource that asks not to be scanned.
	ErrSkipped = errors.New("resource is excluded from scanning")
	// ErrBusy is returned by a scanner that cannot take another scan right now. The scan
	// can be repeated later unchanged.
	ErrBusy = errors.New("scanner is busy")
)

// MaxToolErrorOutput is the number of bytes of a tool's error output a ToolError keeps.
const MaxToolErrorOutput = 4096

// ToolError is the failure of a command-line tool a scanner runs.
type ToolError struct {
	// Stderr is the end of the tool's error output, at most MaxToolErrorOutput bytes.
	Stderr string
	// Err is what running the tool returned, for example its exit status. May be nil.
	Err error
}

// NewToolError returns a ToolError for a tool that failed with err and wrote stderr. It
// keeps the last MaxToolErrorOutput bytes of stderr, where tools report what went wrong.
func NewToolError(err error, stderr []byte) *ToolError {
	if len(stderr) > MaxToolErrorOutput {
		stderr = stderr[len(stderr)-MaxToolErrorOutput:]
	}
	// A cut can split a multi-byte character: drop what is left of it.
	return &ToolError{
		Stderr: strings.TrimSpace(strings.ToValidUTF8(string(stderr), "")),
		Err:    err,
	}
}

// Error names the failure and the tool's error output.
func (e *ToolError) Error() string {
	switch {
	case e.Err != nil && e.Stderr != "":
		return "scan tool failed: " + e.Err.Error() + ": " + e.Stderr
	case e.Err != nil:
		return "scan tool failed: " + e.Err.Error()
	case e.Stderr != "":
		return "scan tool failed: " + e.Stderr
	default:
		return "scan tool failed"
	}
}

// Unwrap returns Err.
func (e *ToolError) Unwrap() error {
	return e.Err
}
