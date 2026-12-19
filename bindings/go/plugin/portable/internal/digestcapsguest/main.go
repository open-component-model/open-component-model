//go:build wasip1

// Command digestcapsguest is a portable (WebAssembly) digest-processor plugin
// that ALSO exports the reserved `capabilities` declaration, so the plugin
// manager can discover what it implements and which privileges it requires
// without granting it anything. It is used by the CLI integration test that
// drives a portable plugin end-to-end through the real ocm command.
//
// It declares the digest-processor contract for a single test access type and
// requires NO privileges (it computes a digest over the resource identity).
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o digestcapsguest.wasm ./internal/digestcapsguest
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func main() {}

const descriptorRoot = "/abi"

// TestAccessType is the resource access type this plugin handles. The CLI
// integration test builds a resource of this type so the manager routes it here.
const TestAccessType = "portableTestAccess"

// capabilities declares what this plugin implements. The host calls it with only
// the ABI descriptor directory mounted (no privileges) and reads the CBOR
// PortableCapabilities from the output descriptor.
//
//go:wasmexport capabilities
func capabilities() {
	decl := portable.PortableCapabilities{
		Capabilities: []portable.Capability{{
			ContractType:   runtime.NewUnversionedType("digestProcessorRepository"),
			SupportedTypes: []runtime.Type{runtime.NewUnversionedType(TestAccessType)},
		}},
		// No required privileges: pure computation over the resource identity.
	}
	writeDescriptor(portable.DescriptorOutput, decl)
}

// ProcessResourceDigest computes a sha256 over the resource identity.
//
//go:wasmexport ProcessResourceDigest
func ProcessResourceDigest() {
	handle(func(req portable.Request) (portable.Response, *portable.Error) {
		sum := sha256.Sum256([]byte(req.ResourceName + "@" + req.ResourceVersion))
		return portable.Response{
			ResourceName:    req.ResourceName,
			ResourceVersion: req.ResourceVersion,
			Digest:          "sha256:" + hex.EncodeToString(sum[:]),
		}, nil
	})
}

// GetIdentity is exported to satisfy the contract but reports it is unsupported.
//
//go:wasmexport GetIdentity
func GetIdentity() {
	handle(func(portable.Request) (portable.Response, *portable.Error) {
		return portable.Response{}, &portable.Error{Message: "GetIdentity is not supported"}
	})
}

func handle(fn func(portable.Request) (portable.Response, *portable.Error)) {
	reqBytes, err := os.ReadFile(path.Join(descriptorRoot, portable.DescriptorInput))
	if err != nil {
		fatal("reading input descriptor: %v", err)
	}
	var req portable.Request
	if len(reqBytes) > 0 {
		if err := cbor.Unmarshal(reqBytes, &req); err != nil {
			fatal("decoding request: %v", err)
		}
	}
	resp, callErr := fn(req)
	if callErr != nil {
		writeDescriptor(portable.DescriptorError, *callErr)
		return
	}
	writeDescriptor(portable.DescriptorOutput, resp)
}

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

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "digestcapsguest: "+format+"\n", a...)
	os.Exit(1)
}
