//go:build wasip1

// Command contentguest is a portable (WebAssembly) test plugin that probes the
// filesystem the host grants it, used by the content-visibility / fs-confinement
// tests. Its export deliberately tries filesystem operations and reports, via
// the structured response, whether each succeeded -- so the host test can assert
// the sandbox grants exactly what was intended and denies everything else.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o contentguest.wasm ./internal/contentguest
package main

import (
	"os"
	"path"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

func main() {}

const (
	abiRoot  = "/abi"
	tempRoot = "/tmp"
)

// ProbeFilesystem attempts two filesystem writes and records which succeeded in
// the response Digest field. It never fails the call for a denied operation --
// a denial is expected data, not an error -- so the host can distinguish
// "sandbox denied X" from "plugin crashed".
//
//go:wasmexport ProbeFilesystem
func ProbeFilesystem() {
	tempOK := tryWrite(path.Join(tempRoot, "scratch.txt"))
	// An absolute host-style path outside any mount must not be reachable.
	escapeOK := tryWrite("/etc/ocm-portable-escape.txt")

	result := "temp=" + yn(tempOK) + ";escape=" + yn(escapeOK)
	resp := portable.Response{ResourceName: "probe", ResourceVersion: "v1", Digest: result}
	writeOutput(resp)
}

func tryWrite(p string) bool {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return false
	}
	_, werr := f.Write([]byte("ok"))
	cerr := f.Close()
	return werr == nil && cerr == nil
}

func yn(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func writeOutput(v any) {
	b, err := cbor.Marshal(v)
	if err != nil {
		os.Exit(1)
	}
	f, err := os.OpenFile(path.Join(abiRoot, portable.DescriptorOutput), os.O_WRONLY, 0)
	if err != nil {
		os.Exit(1)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		os.Exit(1)
	}
	_ = f.Close()
}
