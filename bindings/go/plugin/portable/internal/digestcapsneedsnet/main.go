//go:build wasip1

// Command digestcapsneedsnet is a portable digest-processor plugin identical to
// digestcapsguest EXCEPT that it declares a REQUIRED OutboundConnection
// privilege (in its metadata.json custom section). It is used by the CLI
// integration test to prove the startup gate denies a plugin whose required
// privilege the user did not grant.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o x.wasm ./internal/digestcapsneedsnet
//
//	(then append metadata.json as the ocm-plugin.metadata custom section)
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

func main() {}

const descriptorRoot = "/abi"

//go:wasmexport digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest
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

//go:wasmexport digestprocessor.ResourceDigestProcessorV1.GetIdentity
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
	fmt.Fprintf(os.Stderr, "digestcapsneedsnet: "+format+"\n", a...)
	os.Exit(1)
}
