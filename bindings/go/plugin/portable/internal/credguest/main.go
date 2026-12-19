//go:build wasip1

// Command credguest is a portable (WebAssembly) test plugin that exercises the
// memory-only credentials filesystem (/credentials). It reads the host-supplied
// input credential and writes a derived credential to the output file, modeling
// a credential-provider plugin. The host test asserts the ocm:use-credential
// gate and the input/output round-trip.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o credguest.wasm ./internal/credguest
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
	credRoot = "/credentials"
)

// Resolve reads /credentials/input, writes "resolved:" + input to
// /credentials/output, and reports via the response whether each step worked.
//
//go:wasmexport Resolve
func Resolve() {
	in, readErr := os.ReadFile(path.Join(credRoot, "input"))
	writeErr := os.WriteFile(path.Join(credRoot, "output"), append([]byte("resolved:"), in...), 0o600)

	digest := "read=" + ok(readErr) + ";write=" + ok(writeErr) + ";input=" + string(in)
	writeOutput(portable.Response{ResourceName: "resolve", ResourceVersion: "", Digest: digest})
}

func ok(err error) string {
	if err == nil {
		return "ok"
	}
	return "err"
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
