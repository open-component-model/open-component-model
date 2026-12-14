//go:build wasip1

// Command timeoutguest is a portable (WebAssembly) test plugin used by the
// runner's idle-timeout tests. It exercises the execution-duration control:
//
//   - Spin      loops forever without ever writing to the log stream, so an
//     idle timeout must terminate it.
//   - SpinLogging loops but periodically writes to the log stream, so the idle
//     timer keeps resetting and the call is NOT terminated; it then completes
//     normally with a response.
//
// It implements the same reduced digestprocessor Request/Response types as
// digestguest, reusing the portable ABI. It needs no privileges.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o timeoutguest.wasm ./internal/timeoutguest
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path"
	"time"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

func main() {}

const descriptorRoot = "/abi"

// logger emits structured slog JSON to stderr (the guest log stream).
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

// Spin loops forever and never logs. Under an idle timeout the host must
// terminate it; with no timeout it would run until the context is canceled.
//
//go:wasmexport Spin
func Spin() {
	for {
		// Busy spin with a tiny sleep so we yield; crucially, never log.
		time.Sleep(time.Millisecond)
	}
}

// SpinLogging loops for a bounded number of iterations, writing a progress line
// to the log stream each iteration (resetting the host's idle timer), then
// returns a normal response. With a sensibly sized idle timeout this must NOT
// be terminated, proving that log activity resets the timer.
//
//go:wasmexport SpinLogging
func SpinLogging() {
	for i := 0; i < 20; i++ {
		logger.Info("progress", "iteration", i)
		time.Sleep(20 * time.Millisecond)
	}
	resp := portable.Response{
		ResourceName:    "done",
		ResourceVersion: "v1",
		Digest:          "sha256:ok",
	}
	b, err := cbor.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "timeoutguest: encode: %v\n", err)
		os.Exit(1)
	}
	f, err := os.OpenFile(path.Join(descriptorRoot, portable.DescriptorOutput), os.O_WRONLY, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "timeoutguest: open output: %v\n", err)
		os.Exit(1)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		fmt.Fprintf(os.Stderr, "timeoutguest: write output: %v\n", err)
		os.Exit(1)
	}
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "timeoutguest: close output: %v\n", err)
		os.Exit(1)
	}
}

// Malformed writes a line to the log stream that is NOT valid slog JSON, to
// exercise the host's graceful handling: the host must not drop it or crash,
// but surface it as a wrapped Error record carrying the raw text. After the bad
// line it returns a normal response so the call still succeeds.
//
//go:wasmexport Malformed
func Malformed() {
	fmt.Fprintln(os.Stderr, "this is not slog json at all")
	writeResponse()
}

// writeResponse writes a canned success response to the output descriptor.
func writeResponse() {
	resp := portable.Response{ResourceName: "done", ResourceVersion: "v1", Digest: "sha256:ok"}
	b, err := cbor.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "timeoutguest: encode: %v\n", err)
		os.Exit(1)
	}
	f, err := os.OpenFile(path.Join(descriptorRoot, portable.DescriptorOutput), os.O_WRONLY, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "timeoutguest: open output: %v\n", err)
		os.Exit(1)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		os.Exit(1)
	}
	_ = f.Close()
}
