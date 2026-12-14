package portable

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/tetratelabs/wazero"
	wasi "github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
)

// Result is the outcome of one portable-plugin invocation. The guest's log
// stream is NOT part of Result: it is streamed live to the host logger while the
// guest runs (see Invoke) and nothing is retained in memory.
type Result struct {
	// Response is the decoded output descriptor. It is only meaningful when Err
	// is nil.
	Response Response
	// Err is the structured error the guest wrote to its error descriptor, or
	// nil if the call succeeded. A method that the plugin exports but that fails
	// at runtime writes an Error here rather than crashing. A method the plugin
	// does not export is rejected at Load, never reaching Invoke.
	Err *Error
}

// Runner hosts portable (WebAssembly) plugins on the embedded wazero runtime.
// It is cross-platform, pure Go, and requires no CGO or external binary.
type Runner struct {
	runtime     wazero.Runtime
	idleTimeout time.Duration
}

// Option configures a Runner.
type Option func(*Runner)

// WithIdleTimeout sets an idle execution timeout for guest calls. It is exposed
// in the same fashion as the native-plugin idle timeout, but with semantics
// specific to portable plugins: the timer starts when a guest export is called
// and is reset every time the guest writes a line to its log stream, so a plugin
// that reports progress is never terminated for taking a long time -- only a
// plugin that is silent for the whole interval is. The zero value (the default)
// means no timeout at all; an overall wall-clock cap is intentionally left to
// the caller (a CI step timeout, or interrupting the CLI).
func WithIdleTimeout(d time.Duration) Option {
	return func(r *Runner) { r.idleTimeout = d }
}

// NewRunner creates a Runner with a wazero runtime and WASI preview1 support
// (so a guest compiled with GOOS=wasip1 can read and write its descriptors).
//
// The runtime is configured WithCloseOnContextDone so that a guest call is
// terminated when the context passed to Invoke is canceled -- this is what lets
// the idle timeout (and caller cancellation) actually stop a runaway guest
// rather than block a goroutine forever.
func NewRunner(ctx context.Context, opts ...Option) *Runner {
	cfg := wazero.NewRuntimeConfig().WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	wasi.MustInstantiate(ctx, rt)
	r := &Runner{runtime: rt}
	for _, o := range opts {
		o(r)
	}
	return r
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
	id       string
	compiled wazero.CompiledModule
	contract Contract
	exports  map[string]struct{}
}

// Load compiles a portable plugin module and verifies that it exports every
// method the contract requires. A module that omits a required export is
// rejected here -- a plugin that claims a contract but does not implement all of
// its methods is a load-time error, not a runtime surprise. This is the host
// enforcement that replaces the guest hand-checking a method selector.
//
// id identifies the plugin for log provenance (it is attached to every log line
// the plugin emits).
func (r *Runner) Load(ctx context.Context, id string, wasm []byte, contract Contract) (*Plugin, error) {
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

	return &Plugin{runner: r, id: id, compiled: compiled, contract: contract, exports: exports}, nil
}

// Close releases the compiled module.
func (p *Plugin) Close(ctx context.Context) error {
	return p.compiled.Close(ctx)
}

// Guest mount paths. The ABI descriptor directory is mounted at /abi (not /),
// so that other grant-driven mounts (for example /tmp) are unambiguous siblings
// rather than children of the ABI root.
const (
	abiMountPath  = "/abi"
	tempMountPath = "/tmp"
)

// InvokeOptions carries the per-call, privilege-relevant inputs for an
// invocation. It is separate from the Request (the contract payload) because it
// concerns what the host grants the guest for this call, not the contract data.
type InvokeOptions struct {
	// Enforcer is the plugin's compiled privilege policy (may be nil -> no checks).
	Enforcer *privilege.Enforcer
	// InputContentOrigins are the source repository URIs the content fed to this
	// call originated from, used for the ocm:see-content check. A single call may
	// be fed content assembled from several related source repositories, so this
	// is modeled zero-to-many on principle even though a given contract today
	// typically involves one. Empty means no provenance-gated content is involved
	// in this call. The plugin must be granted ocm:see-content for EVERY origin.
	InputContentOrigins []string
}

// Invoke calls one of the plugin's method exports by name.
//
// It realizes the ADR's descriptor transport on wazero: the host creates a
// private directory holding the input/output/error streams as files and passes
// it to the guest as its single preopened directory. The log stream is handled
// differently -- it is the guest's stderr, which the host connects to an
// in-memory pipe and consumes line by line in a goroutine while the guest runs
// (streamPluginLog), re-emitting each line into the host logger with plugin
// provenance and resetting the idle timer. Nothing from the log stream is
// retained in memory.
//
// If the Runner has an idle timeout, a watchdog cancels the call when the guest
// has been silent (no log line) for the whole interval; a guest that writes
// progress to its log stream resets the timer. On cancellation wazero's
// WithCloseOnContextDone terminates the guest and Invoke returns a host error.
//
// The returned Result separates a structured guest failure (Result.Err, written
// to the error descriptor) from the success Response (output descriptor). The
// returned error is reserved for host/transport failures (the guest trapped,
// was terminated by the idle timeout, or a stream could not be encoded/decoded),
// not for a plugin reporting a failed call, which is Result.Err.
//
// The guest has no ambient authority: wazero grants it only the preopened
// directory configured here (no network, no host functions, no other
// filesystem). Granting capabilities (via host functions, gated by policy) is
// not implemented yet.
func (p *Plugin) invokeWith(ctx context.Context, export string, req Request, opts InvokeOptions) (Result, error) {
	if _, ok := p.exports[export]; !ok {
		return Result{}, fmt.Errorf("export %q is not provided by contract %q", export, p.contract.Name)
	}

	// Content-visibility gate: if this call is fed content from known source
	// repositories, the plugin must have been granted ocm:see-content for EVERY
	// one of them (a confidentiality grant is not satisfied by "one of N": being
	// allowed to see one source does not excuse seeing another). Denial is a hard
	// failure (the guest never runs), per least-surprise, naming the offending
	// origin.
	if opts.Enforcer != nil {
		for _, origin := range opts.InputContentOrigins {
			if origin == "" {
				continue
			}
			ok, err := opts.Enforcer.CheckCall(p.id, privilege.OCMSeeContent, origin)
			if err != nil {
				return Result{}, fmt.Errorf("checking ocm:see-content for %q: %w", origin, err)
			}
			if !ok {
				return Result{}, fmt.Errorf("portable plugin %q is not permitted to see content from %q (ocm:see-content not granted)",
					p.id, origin)
			}
		}
	}

	reqBytes, err := cbor.Marshal(req)
	if err != nil {
		return Result{}, fmt.Errorf("encoding request: %w", err)
	}

	// The preopened directory is the guest's entire filesystem world. input,
	// output, and error are files in it; log is the guest's stderr (below).
	dir, err := os.MkdirTemp("", "ocm-portable-*")
	if err != nil {
		return Result{}, fmt.Errorf("creating descriptor directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if err := os.WriteFile(filepath.Join(dir, DescriptorInput), reqBytes, 0o600); err != nil {
		return Result{}, fmt.Errorf("writing input descriptor: %w", err)
	}
	for _, name := range []string{DescriptorOutput, DescriptorError} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			return Result{}, fmt.Errorf("creating %s descriptor: %w", name, err)
		}
	}

	// The idle watchdog (only if an idle timeout is configured). callCtx is what
	// we pass to the guest; cancelling it terminates the guest via
	// WithCloseOnContextDone. idleTimedOut is a per-call flag (guarded by
	// timeoutMu) so the error path can attribute a termination to the idle
	// timeout; it is local to this call, so concurrent Invokes on the same
	// Plugin never share watchdog state.
	callCtx := ctx
	var timeoutMu sync.Mutex
	idleTimedOut := false
	var onActivity func()
	if p.runner.idleTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer := time.NewTimer(p.runner.idleTimeout)
		defer timer.Stop()
		onActivity = func() { timer.Reset(p.runner.idleTimeout) }
		go func() {
			select {
			case <-timer.C:
				timeoutMu.Lock()
				idleTimedOut = true
				timeoutMu.Unlock()
				cancel()
			case <-callCtx.Done():
			}
		}()
	}
	wasIdleTimeout := func() bool {
		timeoutMu.Lock()
		defer timeoutMu.Unlock()
		return idleTimedOut
	}

	// The guest's log stream (its stderr) is an in-memory pipe consumed live by
	// streamPluginLog, which resets the idle timer per line and re-emits into
	// the host logger. We own closing the pipe writer (wazero does not close it)
	// and join the reader before returning so no goroutine leaks and nothing is
	// buffered.
	logR, logW := io.Pipe()
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		streamPluginLog(ctx, logR, p.id, onActivity)
	}()
	// closeLog is idempotent; call it on every return path before joining.
	var closeOnce sync.Once
	closeLog := func() {
		closeOnce.Do(func() {
			_ = logW.Close()
			<-logDone
			_ = logR.Close()
		})
	}
	defer closeLog()

	// Mount the ABI descriptor directory at /abi. If the plugin was granted
	// fs:temp, also mount a fresh writable scratch directory at /tmp -- the only
	// generally-writable filesystem a portable plugin gets, demonstrating that
	// the sandbox confines the guest to exactly what the host grants.
	fsCfg := wazero.NewFSConfig().WithDirMount(dir, abiMountPath)
	if opts.Enforcer != nil {
		if ok, err := opts.Enforcer.CheckKindGranted(p.id, privilege.FSTemp); err != nil {
			return Result{}, fmt.Errorf("checking fs:temp: %w", err)
		} else if ok {
			tmpDir, err := os.MkdirTemp("", "ocm-portable-tmp-*")
			if err != nil {
				return Result{}, fmt.Errorf("creating temp mount: %w", err)
			}
			defer func() { _ = os.RemoveAll(tmpDir) }()
			fsCfg = fsCfg.WithDirMount(tmpDir, tempMountPath)
		}
	}
	cfg := wazero.NewModuleConfig().
		WithFSConfig(fsCfg).
		WithStderr(logW).
		WithStartFunctions("_initialize")

	mod, err := p.runner.runtime.InstantiateModule(callCtx, p.compiled, cfg)
	if err != nil {
		return Result{}, fmt.Errorf("instantiating portable plugin: %w", err)
	}
	defer func() { _ = mod.Close(ctx) }()

	fn := mod.ExportedFunction(export)
	if fn == nil {
		return Result{}, fmt.Errorf("export %q disappeared after instantiation", export)
	}
	if _, err := fn.Call(callCtx); err != nil {
		if wasIdleTimeout() {
			return Result{}, fmt.Errorf("portable plugin %q export %q terminated: idle timeout of %s elapsed with no log activity",
				p.contract.Name, export, p.runner.idleTimeout)
		}
		return Result{}, fmt.Errorf("calling export %q: %w", export, err)
	}

	// Close the log stream and join the reader now that the guest has returned,
	// so all log lines are flushed before we read the response.
	closeLog()

	var res Result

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

// Invoke calls an export with no privilege options (no enforcer, no content
// provenance), for callers that have not wired privileges. New code should
// prefer InvokeWith.
func (p *Plugin) Invoke(ctx context.Context, export string, req Request) (Result, error) {
	return p.invokeWith(ctx, export, req, InvokeOptions{})
}

// InvokeWith calls an export with explicit privilege options.
func (p *Plugin) InvokeWith(ctx context.Context, export string, req Request, opts InvokeOptions) (Result, error) {
	return p.invokeWith(ctx, export, req, opts)
}
