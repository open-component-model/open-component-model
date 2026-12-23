//go:build wasip1

// Command partialguest is an example portable plugin that deliberately exports
// only ONE of the digestprocessor contract's two methods. It exists so a test
// can show the host rejecting, at load time, a plugin that claims a contract but
// does not export all of its methods. See the digestguest package for the
// transport and ABI details; this file keeps only what the test needs.
//
// Build (reactor):
//
// GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o partialguest.wasm ./internal/partialguest
package main

func main() {}

// ProcessResourceDigest is exported; GetIdentity is intentionally NOT, so a
// plugin built from this package fails the DigestProcessorContract check.
//
//go:wasmexport digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest
func ProcessResourceDigest() {}
