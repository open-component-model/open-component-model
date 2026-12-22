package portable

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/hashicorp/go-set/v3"
	"github.com/tetratelabs/wazero"
	experimentalsysfs "github.com/tetratelabs/wazero/experimental/sysfs"
	wasi "github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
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
	// CredentialOutput is what the guest wrote to the credentials filesystem's
	// output file, for contracts where the plugin produces a credential (a
	// credential-provider plugin). It is nil unless a credentials filesystem was
	// mounted for this call. The host folds this back into its credential graph.
	CredentialOutput []byte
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
	cfg := wazero.NewRuntimeConfig().WithCloseOnContextDone(true).WithCustomSections(true)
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
	exports  *set.TreeSet[string]
	// configData is the serialized plugin-configuration document delivered to
	// the guest as the /abi/config file at every instantiation. It is attached
	// once at registration (by the manager, which owns the wire format) and
	// then only read, so concurrent Invokes are race-free. nil means the
	// plugin declared no consumed config types and no config file is written.
	configData []byte
}

// AttachConfig attaches the serialized plugin-configuration document the host
// delivers to the guest as the DescriptorConfig file at every instantiation.
// The manager builds and marshals this document (the same wire format a native
// plugin receives on its --config argv); the plugin only carries and writes it.
// A nil or empty document detaches any previously attached config.
func (p *Plugin) AttachConfig(config []byte) {
	p.configData = config
}

// Load compiles a portable plugin module and verifies that it exports every
// method the contract requires. A module that omits a required export is
// rejected here -- a plugin that claims a contract but does not implement all of
// its methods is a load-time error, not a runtime surprise. This is the host
// enforcement that replaces the guest hand-checking a method selector.
//
// id identifies the plugin for log provenance (it is attached to every log line
// the plugin emits).
//
// Load compiles the module once. A caller that needs to verify the same module
// against several contracts should use LoadModule once and then Implements per
// contract, to avoid recompiling the module per contract.
func (r *Runner) Load(ctx context.Context, id string, wasm []byte, contract Contract) (*Plugin, error) {
	p, err := r.LoadModule(ctx, id, wasm)
	if err != nil {
		return nil, err
	}
	if err := p.Implements(contract); err != nil {
		_ = p.compiled.Close(ctx)
		return nil, err
	}
	p.contract = contract
	return p, nil
}

// LoadModule compiles a portable plugin module WITHOUT verifying it against a
// contract. It is the compile-once primitive: the returned Plugin records the
// module's export set, which the caller can check against one or more contracts
// with Implements -- so a module declaring several contracts is compiled only
// once rather than per contract.
func (r *Runner) LoadModule(ctx context.Context, id string, wasm []byte) (*Plugin, error) {
	compiled, err := r.runtime.CompileModule(ctx, wasm)
	if err != nil {
		return nil, fmt.Errorf("compiling portable plugin: %w", err)
	}
	exports := set.NewTreeSet[string](cmp.Compare[string])
	maps.Keys(compiled.ExportedFunctions())(exports.Insert)
	return &Plugin{runner: r, id: id, compiled: compiled, exports: exports}, nil
}

// Implements reports whether the plugin exports every method the contract
// requires, returning an error naming the missing exports otherwise. It is a
// cheap set operation over the already-compiled module -- no recompilation -- so
// it is safe to call for each contract a plugin declares.
func (p *Plugin) Implements(contract Contract) error {
	missing := contract.Exports.Copy()
	missing.RemoveSet(p.exports)
	if missing.Size() > 0 {
		return fmt.Errorf("portable plugin does not implement contract %q: missing export(s) %s",
			contract.Name, missing.String())
	}
	return nil
}

// Close releases the compiled module.
func (p *Plugin) Close(ctx context.Context) error {
	return p.compiled.Close(ctx)
}

// Capabilities returns the plugin's self-description, read from the module's
// MetadataSectionName custom section WITHOUT executing the guest. It reuses the
// module already compiled by LoadModule, so discovery performs no extra
// compilation and runs no guest code before the grant decision.
func (p *Plugin) Capabilities() (PortableCapabilities, error) {
	return ReadCapabilities(p.compiled)
}

// Guest mount paths. The ABI descriptor directory is mounted at /abi (not /),
// so that other grant-driven mounts (for example /tmp) are unambiguous siblings
// rather than children of the ABI root.
const (
	abiMountPath  = "/abi"
	tempMountPath = "/tmp"
	// netTCPMountPath and netTLSMountPath are the two networking filesystems.
	// Opening /net/tcp/<host:port> or /net/tls/<host:port> makes the host dial
	// the target (see netfs.go); both are gated by OutboundConnection at open time.
	netTCPMountPath = "/net/tcp"
	netTLSMountPath = "/net/tls"
	// credentialsMountPath is the memory-only credentials filesystem, mounted
	// (gated by ocm:use-credential) only for the residual cases where the host
	// cannot perform the credentialed operation for the plugin. See
	// credentialsfs.go.
	credentialsMountPath = "/credentials"
	// credentialInputFile and credentialOutputFile are the two synthetic files
	// under credentialsMountPath.
	credentialInputFile  = "input"
	credentialOutputFile = "output"
)

// InvokeOptions carries the per-call, privilege-relevant inputs for an
// invocation. It is separate from the Request (the contract payload) because it
// concerns what the host grants the guest for this call, not the contract data.
type InvokeOptions struct {
	// Enforcer is the plugin's compiled privilege policy (may be nil -> no checks).
	Enforcer *privilege.Enforcer
	// InputContentOrigins are the source-repository IDENTITIES the content fed to
	// this call originated from, used for the ocm:see-content check. A single
	// call may be fed content assembled from several related source repositories,
	// so this is modeled zero-to-many even though a given contract today
	// typically involves one. Empty means no provenance-gated content is involved
	// in this call. The plugin must be granted ocm:see-content for EVERY origin
	// (matched with the default identity chain).
	InputContentOrigins []runtime.Identity
	// TLSClientConfig is the host-side TLS configuration used when the guest
	// opens a /net/tls connection (mTLS client certificates, root CAs). TLS
	// terminates at the host; the guest never participates in the handshake. May
	// be nil, in which case host defaults apply.
	TLSClientConfig *tls.Config

	// Credential is the host-resolved credential to deliver to the guest via the
	// memory-only credentials filesystem. It is supplied only for the residual
	// cases where the host cannot perform the credentialed operation on the
	// plugin's behalf -- a custom access/repository type the core cannot
	// interpret, a remote signer, or a credential-provider plugin -- and only
	// when the plugin holds ocm:use-credential for CredentialIdentity; otherwise
	// it is nil and no credentials filesystem is mounted. For operations the host
	// brokers, the host applies credentials itself and the guest is given none.
	// (Note: host brokering does not by itself guarantee the guest needs no
	// credential -- an application-layer secret may still be residual even when
	// the host handles transport.)
	Credential []byte
	// CredentialIdentity is the consumer identity the host resolved Credential
	// for (the identity the plugin declared, exactly as in the native model). It
	// is the target of the ocm:use-credential check: the resolved secret crosses
	// to the guest only if the plugin is granted ocm:use-credential for an
	// identity pattern matching this. Required whenever Credential is set.
	CredentialIdentity runtime.Identity
}

// Invoke calls one of the plugin's method exports by name.
//
// It realizes the ADR's descriptor transport on wazero: the host creates a
// private directory holding the input/output/error streams as files and passes
// it to the guest as its single preopened directory. A plugin that declared
// consumed config types additionally finds its configuration document there as
// the config file (see AttachConfig). The log stream is handled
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
	if !p.exports.Contains(export) {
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
			if len(origin) == 0 {
				continue
			}
			ok, err := opts.Enforcer.CheckCall(p.id, privilege.OCMSeeContent, origin.String())
			if err != nil {
				return Result{}, fmt.Errorf("checking ocm:see-content for %q: %w", origin.String(), err)
			}
			if !ok {
				return Result{}, fmt.Errorf("portable plugin %q is not permitted to see content from %q (ocm:see-content not granted)",
					p.id, origin.String())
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
	// The plugin-configuration document (only when the plugin declared consumed
	// config types and matching configuration was found at registration). It
	// must exist BEFORE instantiation so the guest can read it during _initialize
	// or at the start of an export.
	if p.configData != nil {
		if err := os.WriteFile(filepath.Join(dir, DescriptorConfig), p.configData, 0o600); err != nil {
			return Result{}, fmt.Errorf("writing %s descriptor: %w", DescriptorConfig, err)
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
		if ok, err := opts.Enforcer.CheckTypeGranted(p.id, privilege.FSTemp); err != nil {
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

	// Networking: mount the /net/tcp and /net/tls host-brokered connection
	// filesystems when the plugin may open outbound connections. The per-open
	// privilege check lives in the netFS (it needs the transport, known only at
	// open), so here we only decide whether to mount at all: mount if there is no
	// enforcer (ungated) or the plugin holds the OutboundConnection privilege.
	// The host owns every connection the guest opens: the per-invocation registry
	// is swept on return (see below, after module instantiation).
	var registry *connRegistry
	mountNet := opts.Enforcer == nil
	if opts.Enforcer != nil {
		ok, err := opts.Enforcer.CheckTypeGranted(p.id, privilege.OutboundConnection)
		if err != nil {
			return Result{}, fmt.Errorf("checking OutboundConnection: %w", err)
		}
		mountNet = ok
	}
	if mountNet {
		registry = newConnRegistry(nil)
		sysFSCfg, ok := fsCfg.(experimentalsysfs.FSConfig)
		if !ok {
			return Result{}, errors.New("portable: wazero FSConfig does not support custom filesystem mounts")
		}
		// WithSysFSMount returns wazero.FSConfig, so re-cast between mounts.
		fsCfg = sysFSCfg.WithSysFSMount(newNetFS(protoTCP, nil, registry, opts.Enforcer, p.id), netTCPMountPath)
		fsCfg = fsCfg.(experimentalsysfs.FSConfig).
			WithSysFSMount(newNetFS(protoTLS, opts.TLSClientConfig, registry, opts.Enforcer, p.id), netTLSMountPath)
	}

	// Credentials: for the residual cases where the host cannot perform the
	// credentialed operation on the plugin's behalf, mount the memory-only
	// credentials filesystem -- gated by ocm:use-credential for the identity the
	// credential was resolved for. The host supplies the resolved input
	// credential and reads back any credential the guest produces after the
	// call. A plugin not granted ocm:use-credential for that identity is refused
	// before the guest runs.
	var credFS *credentialsFS
	if opts.Credential != nil {
		if opts.Enforcer != nil {
			target := opts.CredentialIdentity.String()
			ok, err := opts.Enforcer.CheckCall(p.id, privilege.OCMUseCredential, target)
			if err != nil {
				return Result{}, fmt.Errorf("checking ocm:use-credential for %q: %w", target, err)
			}
			if !ok {
				return Result{}, fmt.Errorf("portable plugin %q is not permitted to receive credentials for %q (ocm:use-credential not granted)",
					p.id, target)
			}
		}
		credFS = newCredentialsFS(opts.Credential)
		sysFSCfg, ok := fsCfg.(experimentalsysfs.FSConfig)
		if !ok {
			return Result{}, errors.New("portable: wazero FSConfig does not support custom filesystem mounts")
		}
		fsCfg = sysFSCfg.WithSysFSMount(credFS, credentialsMountPath)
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
	// Sweep any connections the guest left open BEFORE closing the module. This
	// defer is registered after mod.Close's, so by LIFO ordering it runs first:
	// the registry is swept while the guest's files still exist, which is the
	// leak backstop guaranteeing no host connection outlives this invocation.
	if registry != nil {
		defer registry.closeAll(ctx)
	}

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
	if credFS != nil {
		res.CredentialOutput = credFS.output()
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
