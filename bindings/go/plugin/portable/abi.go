// Package portable implements the portable (WebAssembly) plugin kind described
// in docs/adr/0036_plugin_sandboxing_and_portability.md.
//
// # Transport
//
// The host runs a WebAssembly guest on the embedded wazero runtime and exchanges
// CBOR-encoded messages with it over the four file descriptors the ADR defines.
// Because a wasip1 guest addresses host-opened descriptors as files under a
// preopened directory, the host passes a single preopened directory containing
// four well-known streams, which the guest reads and writes with ordinary file
// I/O:
//
//   - DescriptorInput  — the guest reads its CBOR request from here.
//   - DescriptorOutput — the guest writes its CBOR response here.
//   - DescriptorError  — the guest writes a structured CBOR Error here when a
//     call fails; the host distinguishes this from a crash.
//   - DescriptorLog    — the NAME reserved for the log stream. In the current
//     transport the log stream is the guest's stderr, which the host observes
//     LIVE while the guest runs (not read back only afterward). Logging is an
//     always-on, non-privileged channel that conveys no capability, but it is
//     load-bearing for liveness: each write resets the optional idle timeout, so
//     a progress-reporting guest is never terminated for running long.
//
// The error and log channels are deliberately distinct: a structured failure
// result is not the same as diagnostic logging, and the host routes them
// differently (an Error fails the call; log lines go to the host logger).
//
// # Contracts and method dispatch
//
// A portable plugin implements a contract, which — exactly like the native
// contracts (for example digestprocessor.ResourceDigestProcessorContract) — is a
// set of named methods. A native plugin advertises each method as an HTTP route
// on its mux; a portable plugin advertises each method as a **named WebAssembly
// export** (a //go:wasmexport function). Dispatch is therefore the host calling
// that export by name rather than the guest switching on a method field in the
// request:
//
//   - The host enumerates the module's exported functions. If the module does
//     not export every function the requested contract requires (see Contract /
//     Contracts), the host rejects the plugin up front — a plugin that claims a
//     contract but omits one of its methods is a load-time error, not a runtime
//     surprise. The plugin author cannot forget to handle a method: a method it
//     does not export simply is not part of its type surface.
//   - To invoke a method, the host calls the matching export by name. The export
//     takes no arguments and returns nothing (//go:wasmexport permits only
//     numeric wasm types, not Go structs); it reads its CBOR request from the
//     input descriptor and writes its CBOR response to the output descriptor, a
//     structured CBOR Error to the error descriptor on failure, and diagnostics
//     to the log descriptor.
//
// The request/response types are the contract's own types (here reduced for the
// prototype); only the encoding (CBOR), the transport (descriptors), and the
// dispatch mechanism (named exports) differ from native.
//
// This is work in progress: the runner is not yet wired into the plugin manager,
// and the privilege model (host functions gated by policy) is not yet
// implemented. A portable plugin presently gets no ambient authority at all.
package portable

import (
	"cmp"

	"github.com/hashicorp/go-set/v3"
)

// Descriptor stream names. The host creates these as files in the preopened
// directory it passes to the guest; the guest opens them by name. They are the
// portable-transport realization of the four descriptors in the ADR.
const (
	// DescriptorInput carries the CBOR Request from host to guest.
	DescriptorInput = "input"
	// DescriptorOutput carries the CBOR Response from guest to host.
	DescriptorOutput = "output"
	// DescriptorError carries a structured CBOR Error from guest to host.
	DescriptorError = "error"
	// DescriptorLog is the reserved name for the log stream. The current
	// transport carries it on the guest's stderr (a live, host-observed stream),
	// not as a file in the preopened directory like the other three.
	DescriptorLog = "log"
	// DescriptorConfig carries the plugin-configuration document the host
	// writes for plugins that declare consumed config types. It is the same
	// JSON document a native plugin receives on its --config argv (see
	// plugin/manager/types.Config): the portable counterpart of that channel.
	// The host writes it into the preopened descriptor directory before the
	// module is instantiated, so the guest reads it with ordinary file I/O at
	// any point. The name is reserved: the host never materializes anything
	// else under it.
	DescriptorConfig = "config"
)

// Export constants name the WebAssembly functions a portable plugin exports,
// one per contract method. They are the dispatch analog of a native plugin's
// HTTP route constants: the host calls the export by name to invoke the method.
const (
	// ExportProcessResourceDigest mirrors
	// digestprocessor.ProcessResourceDigest ("/resource/digest/process").
	// Export names are namespaced as {contract name}{version}.{method name} so a
	// single WASM module can implement multiple contracts without export-name
	// collisions.
	ExportProcessResourceDigest = "digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest"
	// ExportGetIdentity mirrors digestprocessor Identity ("/identity").
	ExportGetIdentity           = "digestprocessor.ResourceDigestProcessorV1.GetIdentity"
)

// Contract is a named set of method exports a portable plugin must provide to
// implement it. It is the portable-plugin analog of a Go contract interface
// (for example digestprocessor.ResourceDigestProcessorContract): the host uses
// it to verify, when a module is loaded, that the plugin actually exports every
// method the contract requires.
type Contract struct {
	// Name identifies the contract (for diagnostics).
	Name string
	// Exports is the set of WebAssembly function names the plugin must export,
	// one per contract method. A set (not a slice) because exports are unordered
	// and cannot contain duplicates.
	Exports *set.TreeSet[string]
}

// DigestProcessorContract is the portable form of
// digestprocessor.ResourceDigestProcessorContract. A plugin claiming it must
// export both methods.
var DigestProcessorContract = Contract{
	Name:    "digestprocessor.ResourceDigestProcessor",
	Exports: set.TreeSetFrom([]string{ExportProcessResourceDigest, ExportGetIdentity}, cmp.Compare[string]),
}

// Request is the CBOR message the host writes to the input descriptor before
// calling an export. It no longer carries a method selector: the host chose the
// method by choosing which export to call. The fields are the (reduced) request
// payload for the digestprocessor contract.
type Request struct {
	// ResourceName and ResourceVersion identify the resource whose digest is
	// being processed.
	ResourceName    string `cbor:"resourceName"`
	ResourceVersion string `cbor:"resourceVersion"`
}

// Response is the CBOR message the guest writes to the output descriptor on
// success.
type Response struct {
	// ResourceName and ResourceVersion echo the processed resource identity.
	ResourceName    string `cbor:"resourceName"`
	ResourceVersion string `cbor:"resourceVersion"`
	// Digest is the digest the guest computed for the resource.
	Digest string `cbor:"digest"`
}

// Error is the structured failure the guest writes to the error descriptor when
// a method it does export cannot complete the call. It is distinct from a guest
// crash and from log output. (A method the plugin does not implement is caught
// at load time by the missing export, not reported here.)
type Error struct {
	// Message is a human-readable description of the failure.
	Message string `cbor:"message"`
}
