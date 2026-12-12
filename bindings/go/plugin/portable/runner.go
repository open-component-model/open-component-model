package portable

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fxamacker/cbor/v2"
	"github.com/tetratelabs/wazero"
	wasi "github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Result is the outcome of one portable-plugin invocation, carrying what the
// guest wrote to each of its descriptors.
type Result struct {
	// Response is the decoded output descriptor. It is only meaningful when Err
	// is nil.
	Response Response
	// Err is the structured error the guest wrote to its error descriptor, or
	// nil if the call succeeded. A method that the plugin exports but that fails
	// at runtime writes an Error here rather than crashing. A method the plugin
	// does not export is rejected at Load, never reaching Invoke.
	Err *Error
	// Log is the raw bytes the guest wrote to its log descriptor (diagnostics
	// and progress), for the host to forward to its own logger.
	Log []byte
}

// Runner hosts portable (WebAssembly) plugins on the embedded wazero runtime.
// It is cross-platform, pure Go, and requires no CGO or external binary.
type Runner struct {
	runtime wazero.Runtime
}

// NewRunner creates a Runner with a wazero runtime and WASI preview1 support
// (so a guest compiled with GOOS=wasip1 can read and write its descriptors).
func NewRunner(ctx context.Context) *Runner {
	r := wazero.NewRuntime(ctx)
	wasi.MustInstantiate(ctx, r)
	return &Runner{runtime: r}
}

// Close releases the runtime and any compiled modules.
func (r *Runner) Close(ctx context.Context) error {
	return r.runtime.Close(ctx)
}

// Plugin is a loaded portable plugin: a compiled WebAssembly module that has
// been verified to export every method of a contract. Dispatch is per export,
// not per method field in a request.
type Plugin struct {
	runner   *Runner
	compiled wazero.CompiledModule
	contract Contract
	exports  map[string]struct{}
}

// Load compiles a portable plugin module and verifies that it exports every
// method the contract requires. A module that omits a required export is
// rejected here -- a plugin that claims a contract but does not implement all of
// its methods is a load-time error, not a runtime surprise. This is the host
// enforcement that replaces the guest hand-checking a method selector.
func (r *Runner) Load(ctx context.Context, wasm []byte, contract Contract) (*Plugin, error) {
	compiled, err := r.runtime.CompileModule(ctx, wasm)
	if err != nil {
		return nil, fmt.Errorf("compiling portable plugin: %w", err)
	}

	exports := make(map[string]struct{}, len(compiled.ExportedFunctions()))
	for name := range compiled.ExportedFunctions() {
		exports[name] = struct{}{}
	}

	var missing []string
	for _, want := range contract.Exports {
		if _, ok := exports[want]; !ok {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		_ = compiled.Close(ctx)
		sort.Strings(missing)
		return nil, fmt.Errorf("portable plugin does not implement contract %q: missing export(s) %s",
			contract.Name, strings.Join(missing, ", "))
	}

	return &Plugin{runner: r, compiled: compiled, contract: contract, exports: exports}, nil
}

// Close releases the compiled module.
func (p *Plugin) Close(ctx context.Context) error {
	return p.compiled.Close(ctx)
}

// Invoke calls one of the plugin's method exports by name.
//
// It realizes the ADR's four-descriptor transport on wazero: the host creates a
// private directory holding the input/output/error/log streams as files and
// passes it to the guest as its single preopened directory (the only thing the
// guest can touch). The host writes the CBOR request to the input stream,
// instantiates the module as a reactor (running only the Go runtime's
// _initialize, not main), calls the named export, and reads back the output,
// error, and log streams.
//
// export must be one of the contract's exports; calling an export the plugin
// does not provide is a host-side programming error (the contract was verified
// at Load) and returns an error.
//
// The returned Result separates a structured guest failure (Result.Err, written
// to the error descriptor) from the success Response (output descriptor) and
// from diagnostics (Result.Log, log descriptor). The returned error is reserved
// for host/transport failures (the guest trapped, or a stream could not be
// encoded/decoded), not for a plugin reporting a failed call, which is
// Result.Err.
//
// The guest has no ambient authority: wazero grants it only the preopened
// directory configured here (no network, no host functions, no other
// filesystem). Granting capabilities (via host functions, gated by policy) is
// not implemented yet.
func (p *Plugin) Invoke(ctx context.Context, export string, req Request) (Result, error) {
	if _, ok := p.exports[export]; !ok {
		return Result{}, fmt.Errorf("export %q is not provided by contract %q", export, p.contract.Name)
	}

	reqBytes, err := cbor.Marshal(req)
	if err != nil {
		return Result{}, fmt.Errorf("encoding request: %w", err)
	}

	// The preopened directory is the guest's entire world. Each descriptor is a
	// file in it; the guest opens them by the well-known names in abi.go.
	dir, err := os.MkdirTemp("", "ocm-portable-*")
	if err != nil {
		return Result{}, fmt.Errorf("creating descriptor directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if err := os.WriteFile(filepath.Join(dir, DescriptorInput), reqBytes, 0o600); err != nil {
		return Result{}, fmt.Errorf("writing input descriptor: %w", err)
	}
	// Pre-create the guest-written streams so the guest only ever opens
	// (never creates) files, keeping its required filesystem rights minimal.
	for _, name := range []string{DescriptorOutput, DescriptorError, DescriptorLog} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			return Result{}, fmt.Errorf("creating %s descriptor: %w", name, err)
		}
	}

	fsCfg := wazero.NewFSConfig().WithDirMount(dir, "/")
	// A reactor module runs _initialize (Go runtime setup) on instantiation and
	// leaves its exports callable, rather than running main and exiting like a
	// command module. A fresh instance per call keeps calls isolated.
	cfg := wazero.NewModuleConfig().WithFSConfig(fsCfg).WithStartFunctions("_initialize")

	mod, err := p.runner.runtime.InstantiateModule(ctx, p.compiled, cfg)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, DescriptorLog))
		return Result{Log: log}, fmt.Errorf("instantiating portable plugin: %w", err)
	}
	defer func() { _ = mod.Close(ctx) }()

	fn := mod.ExportedFunction(export)
	if fn == nil {
		// Unreachable given the Load-time check and the guard above, but keep
		// the host honest rather than nil-panic.
		return Result{}, fmt.Errorf("export %q disappeared after instantiation", export)
	}
	if _, err := fn.Call(ctx); err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, DescriptorLog))
		return Result{Log: log}, fmt.Errorf("calling export %q: %w", export, err)
	}

	res := Result{}
	if res.Log, err = os.ReadFile(filepath.Join(dir, DescriptorLog)); err != nil {
		return Result{}, fmt.Errorf("reading log descriptor: %w", err)
	}

	// A non-empty error descriptor means the guest reported a structured
	// failure; it takes precedence over any partial output.
	errBytes, err := os.ReadFile(filepath.Join(dir, DescriptorError))
	if err != nil {
		return res, fmt.Errorf("reading error descriptor: %w", err)
	}
	if len(errBytes) > 0 {
		var e Error
		if err := cbor.Unmarshal(errBytes, &e); err != nil {
			return res, fmt.Errorf("decoding error descriptor: %w", err)
		}
		res.Err = &e
		return res, nil
	}

	outBytes, err := os.ReadFile(filepath.Join(dir, DescriptorOutput))
	if err != nil {
		return res, fmt.Errorf("reading output descriptor: %w", err)
	}
	if len(outBytes) == 0 {
		return res, errors.New("portable plugin produced neither a response nor an error")
	}
	if err := cbor.Unmarshal(outBytes, &res.Response); err != nil {
		return res, fmt.Errorf("decoding response: %w", err)
	}
	return res, nil
}
