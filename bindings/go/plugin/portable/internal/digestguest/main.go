//go:build wasip1

// Command digestguest is an example portable (WebAssembly) plugin used by the
// portable runner's tests. It is a heavily modified copy of the digestprocessor
// test plugin (bindings/go/plugin/internal/testplugin-digester). It keeps the
// same conceptual behavior (produce a digest response for a resource) but
// follows the portable ABI defined in the portable package.
//
// Each contract method is a distinct WebAssembly export (a //go:wasmexport
// function), not a branch of a method switch: the host chooses the method by
// calling the export by name, and a method this plugin does not export is
// rejected by the host at load time rather than handled here. The plugin author
// therefore cannot forget to handle a method or hand-write an "unknown method"
// path; the set of methods is exactly the set of exports.
//
// Each export reads its CBOR request from the input descriptor and writes its
// CBOR response to the output descriptor, a structured CBOR Error to the error
// descriptor if it fails at runtime, and diagnostics to the log stream (the
// guest's stderr, which the host observes live). input, output, and error are
// files in the guest's single preopened directory, which wazero mounts at the
// root; log is stderr.
//
// It needs NO privileges: it performs pure computation over its input and
// imports no host functions, makes no network calls, and touches no files
// outside the descriptors the host handed it.
//
// Build (reactor, so exports stay callable and main is not run):
//
// GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o digestguest.wasm ./internal/digestguest
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// main is empty: this is a reactor module. The host instantiates it (running
// only the Go runtime's _initialize) and then calls the exports below.
func main() {}

// descriptorRoot is where the host's preopened descriptor directory is mounted
// in the guest (WithDirMount(dir, "/abi")).
const descriptorRoot = "/abi"

// ProcessResourceDigest is the portable export for the digestprocessor
// ProcessResourceDigest method. It computes a sha256 over the resource identity;
// the point is to show a portable plugin returning a computed result, not the
// algorithm.
//
//go:wasmexport digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest
func ProcessResourceDigest() {
	handle(func(req portable.Request) (portable.Response, *portable.Error) {
		logf("processing %s@%s", req.ResourceName, req.ResourceVersion)
		sum := sha256.Sum256([]byte(req.ResourceName + "@" + req.ResourceVersion))
		return portable.Response{
			ResourceName:    req.ResourceName,
			ResourceVersion: req.ResourceVersion,
			Digest:          "sha256:" + hex.EncodeToString(sum[:]),
		}, nil
	})
}

// GetIdentity is the portable export for the digestprocessor GetIdentity method.
// It is exported (so this plugin satisfies the contract) but reports a runtime
// failure, to exercise the structured-error path distinctly from a crash.
//
//go:wasmexport digestprocessor.ResourceDigestProcessorV1.GetIdentity
func GetIdentity() {
	handle(func(portable.Request) (portable.Response, *portable.Error) {
		logf("GetIdentity is not supported by this example plugin")
		return portable.Response{}, &portable.Error{Message: "GetIdentity is not supported"}
	})
}

// handle wires an export body to the descriptor transport: read+decode the
// request, run fn, then write either the response or the structured error. A
// transport failure (cannot open/read/write a descriptor) is the only thing
// that aborts the process.
func handle(fn func(portable.Request) (portable.Response, *portable.Error)) {
	reqBytes, err := os.ReadFile(path.Join(descriptorRoot, portable.DescriptorInput))
	if err != nil {
		fatal("reading input descriptor: %v", err)
	}
	var req portable.Request
	if err := cbor.Unmarshal(reqBytes, &req); err != nil {
		fatal("decoding request: %v", err)
	}

	resp, callErr := fn(req)
	if callErr != nil {
		writeDescriptor(portable.DescriptorError, *callErr)
		return
	}
	writeDescriptor(portable.DescriptorOutput, resp)
}

// logger emits structured slog JSON to stderr, which is the guest's log stream:
// the host observes it live, re-emits it into the host logger at its level, and
// treats each line as the activity signal that resets the idle timeout. Portable
// plugins log as JSON slog (like native plugins) so the host can parse level and
// attributes; a non-slog line would be surfaced by the host as a wrapped error.
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

// logf writes a best-effort diagnostic line to the log stream.
func logf(format string, a ...any) {
	logger.Info(fmt.Sprintf(format, a...))
}

// writeDescriptor CBOR-encodes v and writes it to the named descriptor.
func writeDescriptor(name string, v any) {
	b, err := cbor.Marshal(v)
	if err != nil {
		fatal("encoding %s: %v", name, err)
	}
	f, err := os.OpenFile(path.Join(descriptorRoot, name), os.O_WRONLY, 0)
	if err != nil {
		fatal("opening %s descriptor: %v", name, err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		fatal("writing %s descriptor: %v", name, err)
	}
	if err := f.Close(); err != nil {
		fatal("closing %s descriptor: %v", name, err)
	}
}

// fatal reports a transport-level failure (the only kind that crashes the
// guest) to stderr and exits; the host surfaces this as a trap.
func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "digestguest: "+format+"\n", a...)
	os.Exit(1)
}
