//go:build wasip1

// Command configcapsguest is a portable (WebAssembly) digest-processor plugin
// that CONSUMES PLUGIN CONFIGURATION. It is the S3 express+consume proof: its
// metadata declares a consumed config type (supportedConfigTypes), the host
// filters the user's OCM configuration for it at registration, and the runner
// delivers the matching entries as the /abi/config JSON document (the same wire
// format a native plugin receives on --config). The guest reads that file with
// ordinary file I/O and folds the salt it carries into the digest it computes,
// so the resulting digest is a deterministic function of the configuration --
// which is what makes delivery observable from the outside.
//
// The declaration lives in metadata.json beside this file; the build step
// appends it to the compiled .wasm (via portable.AppendCustomSection in tests,
// or llvm-objcopy).
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o configcapsguest.wasm ./internal/configcapsguest
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path"

	"github.com/fxamacker/cbor/v2"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// configType is the consumed config type this plugin declares in its metadata.
// The host guarantees that when this plugin is registered, the config document
// contains at least one entry of this type -- registration fails otherwise.
const configType = "portableTestConfig/v1alpha1"

func main() {}

const descriptorRoot = "/abi"

// ProcessResourceDigest computes a sha256 over the resource identity and the
// salt from the consumed configuration.
//
//go:wasmexport digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest
func ProcessResourceDigest() {
	handle(func(req portable.Request) (portable.Response, *portable.Error) {
		salt, err := configSalt()
		if err != nil {
			return portable.Response{}, &portable.Error{Message: err.Error()}
		}
		sum := sha256.Sum256([]byte(req.ResourceName + "@" + req.ResourceVersion + "@" + salt))
		return portable.Response{
			ResourceName:    req.ResourceName,
			ResourceVersion: req.ResourceVersion,
			Digest:          "sha256:" + hex.EncodeToString(sum[:]),
		}, nil
	})
}

// GetIdentity is exported to satisfy the contract but reports it is unsupported.
//
//go:wasmexport digestprocessor.ResourceDigestProcessorV1.GetIdentity
func GetIdentity() {
	handle(func(portable.Request) (portable.Response, *portable.Error) {
		return portable.Response{}, &portable.Error{Message: "GetIdentity is not supported"}
	})
}

// configSalt reads the plugin-configuration document the host pushed into the
// descriptor directory at instantiation and extracts the salt our config type
// carries. A missing file is a host/contract violation (the plugin declared the
// type, so registration must have matched entries) and is reported as such.
func configSalt() (string, error) {
	b, err := os.ReadFile(path.Join(descriptorRoot, portable.DescriptorConfig))
	if err != nil {
		return "", fmt.Errorf("reading config descriptor: %w", err)
	}
	var envelope struct {
		ConfigTypes []struct {
			Type string `json:"type"`
			Salt string `json:"salt"`
		} `json:"configTypes"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil {
		return "", fmt.Errorf("decoding config descriptor: %w", err)
	}
	for _, entry := range envelope.ConfigTypes {
		if entry.Type == configType {
			return entry.Salt, nil
		}
	}
	return "", fmt.Errorf("no configuration entry of type %s in the config descriptor", configType)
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
	fmt.Fprintf(os.Stderr, "configcapsguest: "+format+"\n", a...)
	os.Exit(1)
}
