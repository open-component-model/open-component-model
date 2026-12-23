# Plugin Sandboxing and Portability

* **Status**: proposed
* **Deciders**: OCM maintainers (TBD)
* **Date**: 2026-12-04

Technical Story: OCM plugins today are OS-native binaries that run with the full ambient
privileges of the user who invokes `ocm`, and are selected automatically by data type. This is
a portability problem (a plugin binary is tied to one OS/architecture) and a security problem
(a plugin can do anything the user can). This ADR introduces a plugin taxonomy and a
cross-platform, sandboxed, least-privilege plugin model to address both.

## Context and Problem Statement

The plugin system defined in [ADR-0001](./0001_plugins.md) runs external plugins as **separate
native binaries** that communicate with the core over a Unix domain socket or loopback TCP. The
plugin manager discovers them from a directory, runs each plugin's `capabilities` subcommand at
startup, and starts a plugin's `server` process lazily when a command first needs that
capability. Plugin selection is **type-driven**: the core runs an installed plugin whenever data
of a matching `runtime.Type` appears, with no per-operation user choice.

A started `server` process is not re-spawned per request: once started it is cached and reused
for every subsequent call to that plugin within the same CLI invocation. The core shuts its
plugins down when the CLI process exits (the plugin manager stops each plugin, killing it if it
does not stop in time). A plugin's `server` process therefore does not outlive the `ocm`
invocation that started it; it is not a persistent daemon across invocations.

This design has two load-bearing limitations, both already acknowledged in existing
documentation:

- **Weak isolation (security).** Process separation gives *fault* and *memory* isolation only
  — not *privilege* isolation. A plugin runs as a host process with the user's full privileges
  and can open any file, make any network connection, and read any credential the user can. The
  [Secure Design document](../security/secure-design.md) "Plugin Isolation" section describes
  only process-level isolation; the [Security Assurance Case](../security/assurance-case.md)
  threat **T8 (Plugin Compromise)** and its residual risks ("Plugin binary integrity at
  discovery", "Plugin communication not encrypted") capture the gap. The TOI threat model
  (ADR-0035, on a separate branch at time of writing) raises the same concern as **T9**
  (implementor code execution on the host) and **TOI-R1**, and its requirement **R11**
  explicitly anticipates that "the OCM core will provide a general plugin-privilege opt-in
  model". This ADR is that model. Compounding the weak isolation, the core performs **no
  trust check on the plugin directory or binary** before executing it: discovery is a plain
  directory scan that runs any executable-named file it finds, with no verification of
  directory/file permissions or ownership (the only permission operation in the flow is
  `chmod 0o755` to make a downloaded binary executable). A world-writable plugin directory is
  therefore a trusted-search-path escalation vector today — any local user who can write there
  can have the core execute a binary with the invoking user's full privileges.
- **No portability.** An external plugin is a single native executable (ELF/Mach-O/PE). It must
  be built per OS and architecture, and there is no mechanism to bundle or guarantee a language
  runtime. This burdens plugin authors and users, and prevents one plugin artifact from working
  everywhere the `ocm` CLI does (Linux, macOS, Windows).

Additional context that shapes the decision:

- There are **no production external plugins** in the OCM v2 codebase or the
  `open-component-model` GitHub organization today (OCM v2 is pre-GA). The only external plugins
  that exist are the per-contract test fixtures under `bindings/go/plugin/internal/testplugin-*`.
  There is therefore no installed base to break.
- Plugin selection being type-driven means the user's only existing opt-in is the decision to
  **install** a plugin — a per-operation prompt has no precedent and is impractical (a plain
  `ocm get cv` must not prompt).

## Decision Drivers

* **Cross-OS support** — a plugin artifact should run on every platform the CLI supports.
* **Least privilege with user opt-in** — a plugin should start with no ambient authority; any
  capability it needs should be granted explicitly by the user.
* **Do not invent an isolation/privilege system from scratch** — reuse mature, well-tested
  building blocks.
* **Preserve the existing plugin contracts** — the capability interfaces (repository, resource,
  input, digest, component-lister, blob-transformer, signing, credentials) and the forthcoming
  TOI config-transform contract must remain implementable.
* **Keep the core build model** — OCM builds `CGO_ENABLED=0` (static, no libc, `FROM scratch`
  images, FIPS). A solution must not require CGO or an external OS binary in the core.
* **Non-lossy migration** — anything genuinely impossible under the new model must remain
  expressible.

## Considered Options

* Option 1 — Build a cross-OS privilege/sandbox abstraction layer ourselves.
* Option 2 — Use an OS sandbox (e.g. nsjail, or runc `libcontainer`) to jail native plugins.
* Option 3 — **WebAssembly sandbox (wazero) + policy engine (casbin)** for a new portable plugin
  kind. **(chosen)**
* Option 4 — All-in native: require the operator to provision an OS user/privileges per plugin.

## Decision Outcome

Chosen [Option 3](#option-3-webassembly-wazero--policy-engine-casbin): run sandboxable plugins
as **WebAssembly modules** on the pure-Go [wazero](https://github.com/tetratelabs/wazero)
runtime, grant them capabilities only through explicit **host functions** whose use is gated by
an [Apache casbin](https://github.com/apache/casbin) policy the user opts into. Introduce a
three-way **plugin kind** taxonomy and make the sandboxed kind the preferred default.

Justification:

* wazero is pure Go with no CGO and no external binary, so it preserves OCM's static/`scratch`/
  FIPS build model, and it is cross-OS (Linux, macOS, Windows, BSDs).
* A WebAssembly guest has no ambient host access; capabilities are additive and host-mediated,
  which gives least-privilege-by-construction and a natural place (each host function) to apply
  the user's opt-in policy via casbin.
* Neither nsjail nor libcontainer is cross-OS (both Linux-only), and libcontainer additionally
  requires CGO and re-exec-as-container-init, breaking the build model.
* Building our own cross-OS abstraction is expensive and is what the maintainers explicitly do
  not want to do.

### Plugin kind taxonomy

This ADR replaces the implicit "internal vs external" split of [ADR-0001](./0001_plugins.md)
with three explicit kinds:

- **internal** — compiled into the OCM binary and run in-process (today's
  `RegisterInternal*` / `RegisterPluginImplementationForTypeAndCapabilities` path). Used when
  OCM cannot function without the capability, or practically every user always wants it (for
  example the built-in OCI and CTF repositories). The core invokes an internal plugin as a
  direct in-process Go method call on the registered object — there is no serialization,
  transport, or process boundary (unlike `native` plugins, which use JSON over HTTP, and
  `portable` plugins, which use CBOR over descriptors). Fully trusted — it *is* OCM — so
  sandboxing does not apply.
- **native** — a standalone native OS binary, i.e. the external-plugin model of ADR-0001. It is
  an **escape hatch** for the rare capability that genuinely cannot be expressed as a portable
  plugin. It is **discouraged**: it is not portable across operating systems, it runs with the
  user's full privileges (so it can do more damage), and it is therefore less trusted.
- **portable** — a sandboxed, cross-OS plugin delivered as a WebAssembly module and executed by
  wazero. It has no ambient authority and can perform only the operations the user has granted.
  This is the **preferred, default** kind.

> Terminology note: ADR-0001 and the Go API use "internal" (e.g. `RegisterInternal*`) and
> "built-in" interchangeably for the in-process kind, and "external" for the subprocess kind.
> This ADR adopts **internal** for the in-process kind (to match the existing `RegisterInternal*`
> method names, which are unchanged) and **splits the former "external" kind into `native` and
> `portable`**. "external" is deliberately retired as a taxonomy term, because `native` and
> `portable` differ so greatly in trust and portability that a single umbrella word would hide
> the security-critical distinction. When referring to the non-internal kinds collectively,
> name the pair explicitly ("native and portable").

**Everyone should prefer portable over native.** Plugin authors should default to `portable`
because their plugins will then run on every platform and be trusted to run with least
privilege; they should fall back to `native` only when a capability is impossible under
WebAssembly. Users should prefer installing `portable` plugins and should treat a `native`
plugin as a higher-risk choice, because a `native` plugin runs with their full privileges.

### Distinguishing native from portable

The plugin kind is a first-class attribute the core determines before a plugin is run, so the
core and the user can decide how to treat it. Because `internal` plugins are compiled in, the
distinction that must be made at discovery time is `native` vs `portable`.

**Kind is determined by the directory a plugin is discovered in — native and portable plugins
live in separate, independently configured directories.** Discovery today is a scan of the
plugin directory (or directories — the plugin configuration already accepts a list of
locations) that treats any discovered executable as a plugin, with no inherent signal of kind.
Rather than overload a filename or extension, this ADR keeps `native` and `portable` plugins in
**distinct locations** (for example `.../plugins/native/` and `.../plugins/portable/`), each
configured separately. The directory a plugin is found in determines its kind:

- Everything discovered under a `portable` location is run as a `portable` plugin; everything
  under a `native` location is run as a `native` plugin.
- The artifact must match its location's kind (a loadable WebAssembly module in a `portable`
  location, an OS executable in a `native` location); the core enforces this, rejecting a
  mismatched file rather than running it as the other kind (see the directory invariants below).

Separate directories make the trust tiers physical rather than advisory: an environment that
permits no native plugins simply configures no `native` location, and an administrator can
lock down, omit, or separately mount the `native` directory independently of the `portable`
one.

**The core MUST enforce two invariants on the configured plugin directories.** First, a `native`
location and a `portable` location MUST NOT be the same directory (nor may one be nested inside
the other), so that the directory a plugin is discovered in is an unambiguous signal of its
kind; a configuration that maps both kinds to the same path is a configuration error and MUST
be rejected. Second, each location MUST contain only files that appear to be valid plugins of
that location's kind — a `portable` location only loadable WebAssembly modules, a `native`
location only executables the OS can run. A file that does not appear to be a valid plugin of
the location's kind (including a native binary found in a `portable` location, or a `.wasm`
found in a `native` location) MUST be refused, reported as an error, and never executed as the
other kind. These invariants keep the "the directory determines the kind" rule above sound: no
file can be silently reclassified, and in particular a native binary can never be run
unsandboxed by being placed in the portable location.

**The core MUST verify the trust of the `native` plugin directory before executing a native
plugin.** Because a `native` plugin runs unsandboxed with the user's full privileges, and
because the core performs no such check today (see Context), the core MUST refuse to execute a
native plugin from a directory that is **world-writable** (and SHOULD similarly reject a
directory not owned by the user or a trusted system account), reporting a clear error rather
than silently running it. This closes the trusted-search-path escalation vector for the kind
that can actually do harm. The `portable` location is **exempt** from this check: a tampered or
attacker-planted `.wasm` there still runs inside the sandbox with only the privileges the user
granted, so a world-writable portable directory cannot escalate privilege (the integrity of
*which* portable module runs is instead addressed by signing/verification when the plugin is
distributed as a component version).

**Disclosure.** The kind, together with a portable plugin's declared required privileges (see
below), is surfaced by `ocm describe` of a component that references a plugin, so a user can see
whether a plugin is sandboxed, and what it would be allowed to do, before installing or running
it. This single kind attribute subsumes a separate "does this plugin support being run in a
sandbox?" flag: `portable` is sandboxed by construction, `native` is not sandboxable, and
`internal` is not applicable.

### Plugin self-description (metadata custom section)

A portable plugin declares what it implements and what it needs — its contract
capabilities, required privileges, and consumed config types — as a JSON
document carried in a WebAssembly **custom section** named `ocm-plugin.metadata`.
The host reads this section at discovery **without executing the guest**: custom
sections are inert data that WebAssembly semantics ignore, so the host learns a
plugin's required privileges and makes the user's grant decision *before* any
guest code runs. This directly addresses the threat-model gap of performing no
trust check before execution — there is nothing to execute to learn what a
plugin wants.

The section is read through the embedded WebAssembly runtime's custom-section
support, so the WebAssembly binary format is the runtime's concern, not OCM's.
Reading the manifest is the single source of self-description; there is no
runtime "capabilities" entry point to call.

Plugin authors add the section to a compiled `.wasm` after the build with any
tool that writes a WebAssembly custom section — for example `llvm-objcopy
--add-section ocm-plugin.metadata=metadata.json` — or with the small appender
OCM uses in its own tests (`portable.AppendCustomSection`), which authors may
copy into their build tooling to avoid depending on an external toolchain. JSON
(rather than the CBOR used on the call ABI) is deliberate here: the manifest is
produced at build time by ordinary CI tooling, where JSON is the lower-friction
format.

### Plugin configuration (consumed config types)

A portable plugin that consumes OCM configuration declares the config types it
needs in its metadata (`supportedConfigTypes`) — the same declaration a native
plugin makes in its capabilities spec. The host resolves that declaration at
registration: it filters the user's OCM configuration down to entries whose
type matches a declared type (exact `runtime.Type` match), and a plugin that
declared types for which the configuration has no entries **fails
registration**, with the same error the native path produces. Configuration a
plugin consumes is drawn from the user's existing OCM configuration — **no new
flag or config surface exists for this** (see "User-facing configuration").

Delivery is the portable counterpart of the native `--config` argv: the
manager builds the **same wire document** a native plugin receives
(`plugin/manager/types.Config`: plugin id, idle timeout, and the matching
configurations) and the runner writes it, at every instantiation, as a
**reserved `config` file** in the descriptor directory (`/abi/config`). The
guest reads it with ordinary file I/O — during `_initialize` or at the start
of an export, at its discretion. No additional preopen, mount, or privilege is
involved: configuration is a plugin-declared need (the declaration is static
metadata read before execution, and the content comes from the user's own
configuration), so unlike `/net`, `/credentials`, or `/tmp` it is not a grant.
The `ConnectionType` field of the document has no meaning for the portable
kind (there is no connection) and is left empty.

### Relationship to ADR-0035 (TOI threat model)

ADR-0035 requirement **R11** calls for an opt-in plus allow-list for implementor-supplied
plugins and records "the expectation that OCM core will provide a general plugin-privilege
opt-in model." **This ADR is that model.** The per-privilege grant mechanism below subsumes
R11's bare-minimum allow-list: a user granting a plugin a specific set of privileges is a
strictly finer-grained opt-in than an all-or-nothing "may this plugin run" list. The TOI
config-transform is the first intended consumer of the portable kind.

### Backward compatibility and migration

Because there are no production external plugins today, nothing is broken by introducing the new
model. The `native` kind preserves the existing ADR-0001 external-plugin behavior unchanged, so
any capability that cannot (yet) be expressed under WebAssembly remains available. The intended
direction is **portable-first, native-as-escape-hatch, internal-for-the-core**. The existing
per-contract test plugins can be reprovided as `portable` plugins to exercise the new path.

### Option 3: WebAssembly (wazero) + policy engine (casbin)

#### Description

A `portable` plugin is compiled to WebAssembly (`wasm32`, typically `wasip1`). The OCM core
(the host) instantiates the module with wazero, and the module runs with **no** ambient
authority: no filesystem, no network, no environment, no sockets, unless the host grants them.
The host exposes a small, fixed set of **host functions** (native Go running in the OCM
process) that the guest may import; every host-function call is checked against a **casbin**
policy derived from the privileges the user granted to that plugin. A guest that was not
granted a capability cannot reach the corresponding host function, and therefore cannot perform
that operation at all.

#### High-level Architecture

```mermaid
sequenceDiagram
    actor User
    participant ocm as OCM core (host)
    participant casbin as casbin policy
    participant wasm as portable plugin (wazero guest)

    User->>ocm: grant privileges P to plugin X (opt-in)
    ocm->>wasm: instantiate module (no ambient authority); pass input/output/error/log fds
    ocm->>wasm: import host functions for P only
    ocm->>wasm: write CBOR request to the input fd
    wasm->>ocm: open a capability (e.g. /net/tls/host:port)
    ocm->>casbin: Enforce(plugin X, capability, resource)
    alt allowed
        casbin-->>ocm: allow
        ocm->>ocm: perform I/O with OCM's own client + credentials
        ocm-->>wasm: capability result (host function return)
    else denied
        casbin-->>ocm: deny
        ocm-->>wasm: permission error
    end
    wasm-->>ocm: write CBOR response to the output fd (errors to error, logs to log)
```

#### Core-to-portable communication

Unlike `native` plugins (which run as a server reachable over a Unix domain socket or loopback
TCP and exchange JSON over HTTP), a `portable` plugin is **not a server and has no socket or
port**. The host communicates with it over **file descriptors the host opens and passes to the
plugin** — the WASI-native model of pre-opened descriptors, which the guest uses with ordinary
read/write. The host passes four descriptors:

- `input` — the plugin reads its request from this descriptor.
- `output` — the plugin writes its response to this descriptor.
- `error` — the plugin writes error information to this descriptor.
- `log` — the plugin writes diagnostics and progress messages to this stream. Unlike the
  other three, `log` is a **live stream the host observes while the guest runs** (not read back
  only after the call): the host connects it to an in-memory pipe and consumes it line by line
  in a goroutine, so **nothing is retained in memory**. A plugin emits **structured slog JSON**
  lines (the same convention native plugins use); the host re-emits each line into its own logger
  at the line's level, adding **provenance** attributes (`plugin`, `kind`) so a user can always
  tell a log line came from a plugin and which one. A line that is **not** valid slog JSON is
  never dropped and never fatal: the host surfaces it as an **error-level** record carrying a
  fixed "malformed" message plus the original text verbatim in a `raw` attribute, so the user
  still sees the content and understands it is shown as an error because its source was
  malformed. Beyond diagnostics `log` is **load-bearing**: each line is the guest's activity
  signal and resets the idle execution timeout (see "Execution duration, parallelism, and
  resource limits"). A plugin author must know that a long-running computation that never logs
  can be terminated under an idle timeout; emitting periodic progress to `log` prevents that.
  (This structured re-emit, provenance, and malformed-line wrapping apply to the `portable`
  path; the existing `native` log handling is intentionally left unchanged.)

Typed/structured data exchanged over these descriptors (the contract request and response, and
structured error information) is marshalled with **CBOR** (Concise Binary Object
Representation), a compact, self-describing, language-ubiquitous binary encoding
([CBOR](https://en.wikipedia.org/wiki/CBOR)). CBOR replaces the JSON-over-HTTP wire format used
by `native` plugins; the contract request/response *types* are unchanged, only their encoding
and transport differ.

This descriptor-plus-CBOR design is chosen because it is cross-platform, it does not require
plugin authors to reason about contiguous/linear memory, and it requires no shared
memory-management scheme to be agreed between the core and the plugin — the plugin only needs to
read and write byte streams, which every language and the WASI runtime already provide.

Two further channels are unchanged by the transport choice:

- **Bulk data (blobs)**: passed by reference, as today, via `types.Location`. The host
  materializes an input blob to a file and grants the guest read access to exactly that path
  (a WASI preopen); the guest writes outputs to a granted path. This preserves the existing
  `Location` convention and keeps large payloads off the request/response descriptors.
- **Outward capabilities** (network, credentials, repositories): never performed by the guest
  directly, and never exposed as linear-memory host functions. They are delivered as additional
  **host-provided filesystems** the guest opens with ordinary file I/O (see "Credentials and
  outbound connections" below). The host performs the actual operation using OCM's own HTTP
  client, TLS, and credential graph. This is what lets a `portable` plugin reach a dynamic,
  open-ended set of endpoints (for example a component-lister crawling nested component versions
  across registries not known in advance) without the host pre-opening connections, while every
  such capability is gated at `open` time by the relevant casbin-checked privilege. The
  input/output/error/log descriptors carry the structured contract call; the capability
  filesystems carry the granted, policy-checked outward operations — the two coexist.

#### Credentials and outbound connections

Outward capabilities are delivered to the guest as **host-provided filesystems**, mounted
alongside the ABI descriptor directory. The guest uses ordinary file I/O; the host does the real
work. This keeps everything stream-shaped (no shared linear memory) and places a privilege check
at the point the guest opens the capability. Both mechanisms are implemented in the portable
runner and exercised end to end with a Go-compiled `wasip1` guest.

**Credentials (only for residual cases).** Most operations do not need the guest to see
credentials at all: the guest computes or transforms, and when an authenticated outward operation
is one the **host can perform on the plugin's behalf** (every built-in access/repository type, and
transport-layer authentication — see below), the **host** applies the credential itself, so no
secret crosses into the guest. A credential crosses the boundary only in the **residual** cases
the host cannot perform for the plugin: a **custom** access/repository type the core cannot
interpret (so the plugin itself constructs the authenticated request), a remote signer, and
chiefly the **credential-provider** contracts, where a plugin *is* the source of a credential (for
example a Vault plugin that must itself be given its own access credential to reach the secret
store, and that returns the resolved credential). For those cases the host mounts a small
**credentials filesystem** (for example at `/credentials`) with two synthetic, **memory-only**
files: the guest reads the host-resolved credential it was given from an `input` stream, and writes
any credential it produces to an `output` stream that the host folds back into its credential
graph. Nothing is written to disk, the files exist only for the duration of the call, and the host
supplies an `input` credential only when the plugin holds the granted `ocm:use-credential`
privilege for the identity the credential was resolved for — a plugin that needs no credential is
given none.

Two properties bound what "residual" means. First, the host resolves the credential for the
**identity the plugin declares** (exactly as in the native model — the plugin answers "what
identity does this subject need?", the host resolves it against the credential graph); the guest
never initiates resolution of an arbitrary identity, and `ocm:use-credential` gates only whether
the resolved secret may cross into the guest. Second, **host brokering does not by itself
guarantee the guest needs no credential**: even for a contract whose transport the host brokers, an
**application-layer** secret (an `Authorization` header, a bearer token, a custom-scheme
credential the host cannot inject because it does not understand the access type) may still be
residual and must be grantable. The per-contract table under "Privilege model" records, for each
existing contract, whether and how its credential need is reduced.

**Outbound TLS/TCP connections.** When a `portable` plugin must reach the network, the host
mounts **both** networking filesystems: `/net/tcp/<host:port>` for plain TCP and
`/net/tls/<host:port>` for TLS. Opening such a path makes the **host** dial the target and returns
a file whose reads and writes are relayed to and from the host-side connection; a Go guest can
wrap it with `net.FileConn` and use `net/http` normally. Two properties are guaranteed:

- **(a) The guest can only open connections it is privileged to make.** The `open` is refused
  unless the plugin's `OutboundConnection` grant identity is a subset of the connection identity
  (deny-by-default, checked via casbin at open time); the guest never opens a real host socket
  itself.
- **(b) TLS terminates at the host.** For a TLS connection the host performs the TLS handshake and
  encryption; the guest sees only the decrypted byte stream. Consequently the guest is not a
  participant in the TLS session: ALPN is not available (so negotiated HTTP/2 is not), and mutual
  TLS client certificates are supplied from host configuration, not by the guest. Guests use
  HTTP/1.1. Because TLS terminates at the host, **transport-layer credentials are a host concern,
  never an `ocm:use-credential` case**: to present an mTLS client certificate the host may itself
  need to perform a credential lookup (to obtain the client cert and key), but that resolution and
  application happen entirely host-side and the guest never sees the material. Only
  **application-layer** secrets the host cannot inject (because it does not understand the access
  type) are handed to the guest, gated by `ocm:use-credential`.

**Connection semantics and lifecycle.** The networking filesystems are deliberately simple and
are scoped to a single invocation. The following behaviours are decided and load-bearing:

- **Open is dial.** Each `open` of a `/net/tcp/<host:port>` or `/net/tls/<host:port>` path dials a
  fresh host connection. There is no connection pooling or reuse at this layer; any pooling is the
  guest's own concern (its `net/http` transport).
- **Repeated opens create independent connections.** Opening the same `<host:port>` again — with
  no intervening close — dials a second, independent host connection. This matches ordinary socket
  semantics (an HTTP connection pool legitimately opens several connections to one host); the host
  does not deduplicate, and the second open is not an error.
- **The connection namespace is not enumerable.** The guest cannot list open connections: a
  directory read of the networking filesystem returns empty. This is a deliberate decision, not an
  omission — enumeration would hand the guest a capability it does not need and would expose other
  concurrent activity, cutting against isolation; it also has no analogue the guest's `net` stack
  expects. Observability of outbound connections, if needed, is provided host-side (logs/metrics),
  never through the guest filesystem.
- **Eager close.** When the guest closes its connection file, the host closes the underlying host
  connection immediately (idempotently) and removes it from the host's per-invocation connection
  registry.
- **Guaranteed cleanup on return (leak backstop).** The host keeps a per-invocation registry of
  every connection it dialed on the guest's behalf. When the guest call returns — whether the
  guest closed its files or not, and whether it returned normally, errored, hit the idle timeout,
  or trapped — the host closes every still-open connection and clears the registry. No host
  connection outlives the invocation that created it. Closing connections the guest left open is
  reported as an **informational** host log message in neutral wording (it is a legitimate choice,
  especially for short-lived CLI workflows, to let the host clean up on exit rather than close
  every resource explicitly); it is not a warning or an error.

**Required Go-wasip1 workaround (as of this ADR).** A current Go `wasip1` runtime bug means
`net.FileConn(f)` on a file obtained from `os.Open` dereferences a nil pointer in
`internal/poll` (the `poll.SysFile` the opened file carries is left uninitialized). Until that is
fixed upstream, a guest must re-wrap the descriptor as `net.FileConn(os.NewFile(f.Fd(),
f.Name()))`, which takes an initialization path that does not clear the `SysFile`. Tracked as
[golang/go#84146](https://github.com/golang/go/issues/84146) (which carries a minimal reproducer).
This affects only Go-compiled guests and is invisible to the capability model; it is
noted here so implementers know to apply it. OCM deliberately does **not** ship a portable-guest
SDK to hide this workaround: the workaround is the only thing such an SDK would currently
centralize, and a three-line idiom documented here is a better maintenance/benefit tradeoff than a
library to maintain. A broader portable-guest SDK remains a deferred open item (see below).

#### Execution duration, parallelism, and resource limits

**Execution duration (opt-in idle timeout).** By default a portable-plugin call has **no
timeout at all**. A caller may optionally set an **idle timeout**, exposed in the same fashion
as the existing native-plugin idle timeout (`WithIdleTimeout`). Its semantics are specific to
portable plugins: the timer starts when the guest function is called and is **reset every time
the guest writes to its `log` descriptor**, so a plugin that reports progress is never killed
for taking a long time — only a plugin that goes silent for the whole idle interval is
terminated (with a clean host error). An *overall* wall-clock cap is intentionally **not**
provided by the core: a user can trivially impose one with a CI step timeout or by interrupting
the CLI, whereas "terminate only on no activity" is the hard-to-DIY part the core adds value by
providing. Termination is implemented with wazero's context-cancellation support
(`WithCloseOnContextDone`): the host cancels the call context when the idle interval elapses.

**Parallelism is owned by the host.** A portable plugin has **no ability to decide whether it
runs in parallel**. If the OCM core chooses to execute portable-plugin calls concurrently it is
free to do so; if it chooses to serialize them it may. This is inherent to the model: the guest
runs single-threaded (the WebAssembly threads feature is not enabled), one module instance per
call, with no way to spawn host concurrency. "How many cores may a guest consume" is therefore a
host scheduling decision, never a guest one.

**One module instance per call.** The host compiles a module once (at load) and instantiates a
**fresh instance for every invocation**, tearing it down afterward. This is a deliberate choice
for isolation — no guest state leaks between calls — at the cost of per-call instantiation
overhead. Instance reuse is a possible future optimization if call volume ever makes the
overhead significant; it is intentionally not done now.

**Compilation reuse (deferred performance optimization).** Compiling a WebAssembly module (wazero
translating it to native code) is the expensive step, and it currently happens more than strictly
necessary: discovery compiles each module once to read its declared capabilities, and loading
compiles it again. Within a single `ocm` invocation this can be deduplicated with an in-memory
wazero `CompilationCache` shared by the runtime (the cache is keyed on the module bytes, so the
load-time compile becomes a hit on the discovery-time compile). A larger win is an **on-disk**
compilation cache (`wazero.NewCompilationCacheWithDir`), which reuses compiled output **across
separate `ocm` invocations** — each CLI run is a fresh process today, so without it every run
recompiles every portable plugin from scratch. Both are deferred. **Security caveat for the
on-disk cache:** the cache directory has the **same trust requirements as the plugin directory** —
it stores host-executable compiled code, so a world-writable or attacker-writable cache dir is a
code-injection vector (a poisoned cache entry would be executed as the invoking user). When this
is implemented, the cache directory MUST be treated as trusted (owned by the user, not
world-writable), exactly as the ADR requires of the plugin directories.

**Memory, output size, and expansion ratio are intentionally not capped.** The core does **not**
impose a guest memory limit, an output-size limit, or an input-to-output expansion-ratio limit.
Rationale: OCM runs as a CLI process, so a memory-hungry guest is no worse a denial-of-service
vector than any other CLI tool (or than the core's own code), and a user cannot meaningfully
predict a correct per-operation memory budget — a cap would mostly produce false failures on
legitimate large operations. Likewise, output size is bounded by the same disk/memory that
bounds any OCM operation (a `download` that exceeds available space fails regardless), and an
expansion-ratio cap is unenforceable without source metadata declaring the ratio (tar/gz, for
example, have no reliable a-priori ratio). The one execution resource the core bounds is
duration, via the opt-in idle timeout above.

> Adding a CBOR library to the core is a new dependency and is therefore an "ask first" item
> under the contributor guidelines; this ADR records the format decision, and the dependency is
> introduced when the portable-plugin transport is implemented.

#### Contract dispatch: one WebAssembly export per contract method

A `native` plugin expresses the contract it implements as a multi-method Go interface, and the
reference SDK dispatches each method by a named HTTP route (for example
`/resource/digest/process`). A `portable` plugin expresses the same thing structurally: **each
contract method is a distinct WebAssembly export**, and the method set a plugin implements *is*
its export set. The plugin author implements a method by exporting a function for it and omits a
method by not exporting it; there is no request-level method selector and no author-written
dispatch or "unknown method" handling.

Consequently a `portable` plugin is a **reactor** module (an empty `main`/entry function plus one
exported function per implemented method), not a command module that runs once and exits. The
host instantiates it once, runs only its initializer, and then calls individual exports by name
per request — the direct analog of the `native` SDK's route mux.

Verification of contract conformance is **the host's responsibility, performed at load time**.
When the host loads a `portable` plugin for a contract, it enumerates the module's exports and
**rejects the plugin if any export required by that contract is missing**, with an actionable
error naming the plugin, the contract, and the missing export(s). This moves "is this method
supported?" from a runtime check the plugin author must write (and could get wrong) to a
structural guarantee the core enforces before the plugin is ever invoked. The three failure
modes are therefore cleanly separated:

- **Method not implemented** — detected by the host at load time (missing export); the plugin is
  rejected and never invoked for that contract.
- **Method implemented but fails at runtime** — reported by the guest as structured error
  information on the `error` descriptor, distinct from a crash.
- **Host/transport failure** (a trap, or a CBOR encode/decode failure) — surfaced by the host as
  an invocation error.

This design depends only on standard WebAssembly module exports and is therefore not tied to any
particular guest language or toolchain.



#### Export naming

Export names must be globally unique within a single WASM module, because one module may implement multiple contracts. Two contracts can both declare a method named `GetIdentity` (or `Ping`, `Resolve`), so bare method names collide.

Export names therefore have the form:

```
{contract name}{version}.{method name}
```

where `{contract name}` is the contract's plugin-type token (for example `digestprocessor.ResourceDigestProcessor`), `{version}` is the contract package version (for example `V1`), and `{method name}` is the contract method (for example `ProcessResourceDigest`).

Example exports for the digestprocessor contract:

```
digestprocessor.ResourceDigestProcessorV1.ProcessResourceDigest
digestprocessor.ResourceDigestProcessorV1.GetIdentity
```

The host matches these names against each contract's `Contract.Exports` set at load time. A plugin that claims a contract must export every namespaced name that contract requires.

#### Privilege model and the minimal privilege set

Privileges are **deny-by-default**. A plugin **declares** the privileges it needs (in its
capabilities), the **user grants** some or all of them, and the **framework enforces** each
grant at the corresponding host function via casbin. The following minimal set is sufficient
for the existing contracts and the TOI config-transform contract:

| Privilege | What it allows | Needed by (examples) |
|-----------|----------------|----------------------|
| `fs:temp` | Create, read, and write files in a framework-provided temporary directory scoped to the plugin invocation (cleaned up afterwards). | Any plugin that must stage intermediate files (for example the TOI transform writing `/toi/inputs/parameters`, input methods buffering a download). |
| `OutboundConnection` | Permit the plugin to open a host-brokered outbound connection. The host dials the target and relays bytes; the guest never opens a real socket. Its resource is a connection **identity** `{type: OutboundConnection, hostname, port, transportEncryption}` the host builds from the path the guest opens (`/net/tcp/<host:port>` → `transportEncryption=none`, `/net/tls/<host:port>` → `tls`). Matched by **subset**: the grant identity must be a subset of the connection identity, so a type-only grant permits any connection and adding attributes narrows it (by host, port, or transport). | input (artifact download), digest (remote bytes of a custom type), component-lister and repository access for custom types. |
| `ocm:see-content` | Permit the plugin to *see* (be fed) content that originated from a given source repository URI (globbing allowed). The plugin never fetches it — the host does all I/O — so this gates whose data may flow into the plugin's view, not where it may cause reads. Checked at call time against the resolved provenance of the content handed to the plugin. | transform, input, digest, resource, component-lister. |
| `ocm:use-credential` | Permit a credential the host resolved to be **handed to the plugin** for the residual cases the host cannot perform on the plugin's behalf — a custom access/repository type the core cannot interpret, a remote signer, or a credential-provider plugin. It does **not** let the guest initiate resolution of an arbitrary identity: the host resolves the identity the plugin declared (exactly as for native plugins), and this privilege gates whether that resolved secret may cross into the guest via the credentials filesystem. Scoped to a **credential-identity pattern** matched with the **same `runtime.Identity.Match` the credential graph uses** (not a plain glob): non-path attributes (`type`, `hostname`, port) match by **equality**, and the `path` attribute matches as a **glob**. A `*` target is the broad "any identity" grant; narrowing is done by adding a `path` glob (or by naming the exact non-path attributes). | credential-provider contracts; a plugin that performs application-layer authentication for a custom access/repository type the host cannot broker; a remote signer. |
| `ocm:repository-read` | Ask the host to perform read OCM/OCI repository operations (list component versions, get a component version, get a local resource or source) against a runtime-supplied reference. | component-lister, the read component-version repository contract. |
| `ocm:repository-write` | Ask the host to perform write OCM/OCI repository operations (add a component version, add a local resource or source) against a runtime-supplied reference. | the write component-version repository contract. |

Notes:

- `fs:temp` is called out explicitly because several contracts (notably the TOI transform) need
  scratch files; it grants a **framework-controlled** temp area, not arbitrary filesystem
  access. It is also retained as the clearest demonstration that the sandbox confines the guest:
  a `portable` plugin has *no* filesystem at all unless the host mounts it, and `fs:temp` is the
  only generally-writable area it can be given.
- **Input/output blob access is NOT a user-facing privilege.** Earlier drafts had
  `fs:read-input` / `fs:write-output`; these were dropped. The input blob a transform/input/
  resource plugin reads and the output blob it writes are not user-chosen resources and convey no
  incremental authority: a plugin invoked at all must, by definition of its contract, read its
  input and write its output. Denying it would merely make the plugin fail, and the grant conveys
  no consequence a user could weigh. Instead the host **automatically** mounts exactly the one
  input blob (read-only) and the one output location (writable) for the specific call, scoped to
  that call and torn down afterwards. This is **confinement** (a security property of the
  transport: the plugin sees only this call's blobs and nothing else), not an authorization the
  user grants or can deny.
- `ocm:see-content` is the one genuinely user-facing *content* privilege, and it is a
  **confidentiality/provenance** grant, not an I/O grant: it is the inbound dual of
  `OutboundConnection`.
  It is keyed on a **source repository identity** (path globbing allowed); a user may grant several,
  either as an array in a single grant or as repeated grants -- both are an additive union under
  the allow-only policy. There is **no contract scoping**: trust to *see* content is per-source,
  not per-contract (seeing is seeing; the contract it acts under does not change what harm it
  could do by merely observing). Denial is a **hard failure** of the call (the guest never runs),
  with an actionable error naming the origin. Because the core maps each content type to exactly
  one plugin (one plugin per type), there is no case where the core's routing forces a conflict;
  a command can become unrunnable only when a user's own grants are inconsistent with what the
  command needs, and the error says how to fix it. For an open-ended traversal the failure may be
  *late* (after some work); a best-effort pre-flight provenance check is a possible future
  enhancement. A single call may be fed content assembled from **several** source
  repositories; the host checks every origin and permits the call only if the plugin is granted
  `ocm:see-content` for **all** of them (all-must-be-granted). Note the contract-facing request
  stays single-object to preserve parity with the native contracts (and the S5 conformance goal);
  it is only the portable runner's *internal* per-call context that is modeled zero-to-many, as
  future-proofing for batch/collection processing.
- There is no privilege for diagnostic logging. Every plugin may always write to its `log`
  descriptor (see the transport section). Logging conveys no capability -- it reaches only the
  host's logger -- so gating it would serve no security purpose and would only produce confusing
  silent failures.

#### Per-contract credential reduction

The portable model reduces, but does not eliminate, the credentials a plugin needs. The reduction
follows one principle: **a plugin's credential need is eliminated only for operations the host
performs on the plugin's behalf.** Where the plugin itself performs the work the host cannot (a
custom access/repository type the core cannot interpret, a remote signer, a credential provider),
the **application-layer** credential is *residual* and is grantable via `ocm:use-credential`.
**Transport/TLS credentials are always host-applied** (TLS terminates at the host; mTLS client
certificates are resolved and presented host-side — see the networking section), so they are never
an `ocm:use-credential` case. The table below records, for each existing contract, whether and how
the credential need is reduced. "Eliminated" always means *for the host-brokered part*; a contract
may still carry a residual application-layer credential (host brokering does not by itself
guarantee zero credentials).

| Contract | Selected by / purpose | Who performs the credentialed work | Portable credential outcome |
|----------|-----------------------|------------------------------------|-----------------------------|
| `resource` (download/upload) | access type; extends OCM with **custom** access types | plugin (custom type) / host (built-in) | **Residual** for custom types: application-layer secret via `/credentials`, gated by `ocm:use-credential`; transport/TLS host-applied. **Eliminated** for built-in types (no plugin). Upload may need a **write-capable** credential (higher-trust grant). |
| `componentversionrepository` | repository-spec type; **custom** repository types | plugin (custom) / host (built-in) | **Residual** for custom types; covers **read *and* write**, so may be a **write-capable** credential. Transport/TLS host-applied. **Eliminated** for built-in. |
| `componentlister` | repository-spec type; **custom** repository types | plugin (custom) / host (built-in) | **Residual** for custom types (read-oriented); transport/TLS host-applied. **Eliminated** for built-in. |
| `input` (resource/source) | input-spec type → local blob | (a) plugin fetch of a custom type; (b) host fetch of a built-in type; (c) no I/O (local/inline) | **Spans all three:** **Residual** (a, application-layer via `ocm:use-credential`); **Eliminated** (b); **None — structurally guaranteed** (c, e.g. file/dir/utf8 inputs). The one contract where "zero credentials" is provable. |
| `digestprocessor` | resource access type; computes a digest, may read **remote bytes** | plugin (custom type, reads bytes) / host (built-in or host-supplied bytes) | **Residual** where the plugin reads remote bytes of a custom type (application-layer via `ocm:use-credential`, transport host-applied). **Eliminated**/**None** where the host supplies the bytes or the digest is pure compute. |
| `blobtransformer` | transformer-spec type; **pure transform over a host-supplied blob** | neither — the host supplies the input blob | **None by construction** — a transform over a handed-in blob needs no source I/O. (A transformer that additionally reaches out would be an `OutboundConnection`/residual case, but the base contract is credential-free.) |
| `signinghandler` (sign) | signer-spec type; may call a **remote signer/KMS** | plugin (remote signer) / local (in-process key) | **Residual** when signing via a remote signer/KMS (its access secret via `ocm:use-credential`). **None** for purely local signing. |
| `signinghandler` (verify) | verifier-spec type; key/trust material may be remote | plugin (remote material) / local | **Residual** only when verification material is remotely fetched with a secret; usually **None**. |
| `credentialplugin` (provider) | credential **type** → one resolver; plugin *is* the credential source | plugin (resolves against its backing store) | **Residual by definition** — the canonical two-way `/credentials` case: its own access secret is graph-resolved and handed in (`ocm:use-credential`); it emits a credential back out. |
| `credentialrepository` (provider) | repository type → fallback resolver (e.g. Docker config helper) | plugin (reads from the credential repo) | **Residual by definition** — same provider nature; access secret in via `ocm:use-credential`, resolved credentials out. |
| `credentialtyperepository` | registers credential *types* (schemas) | neither — no secret I/O | **None** — type/schema registration only; no credential crosses. |

Two consequences the table makes explicit. **Write-capable residuals** (`resource` upload,
`componentversionrepository`) hand the plugin a credential that can *mutate* a repository — a
higher-trust grant than a read-only download credential, surfaced to the user at disclosure/grant
time; it pairs with `ocm:repository-write`, which gates the *host-brokered* write path, whereas
`ocm:use-credential` gates handing a *write-capable secret* to a plugin that writes to a repository
type the host cannot broker. And `input` sub-kind (c), `blobtransformer`, and
`credentialtyperepository` are the places where **zero credentials is structurally guaranteed** —
the concrete answer to "can we ever guarantee a contract needs no credential?": yes, for
local/inline inputs, pure blob transforms, and type registration; everywhere else the credential is
either host-applied or a grantable residual.

**Portable contracts are similar to, but not identical to, native contracts.** A native
credential-consuming contract has the shape `(GetXCredentialConsumerIdentity, Action(…, creds))`
because the plugin itself performs the I/O. A portable contract **drops the credential wherever the
host brokers the operation** — the identity/credential-receipt point survives only for the residual
non-brokerable cases above. This is a deliberate reduction of the guest's privilege surface, not a
reshaping of the contract semantics. Two inherited credential-resolution semantics apply unchanged
(and are documented so the portable model does not accidentally diverge from the graph):

- **Arity is one, per invocation.** Each identity method returns a single `runtime.Identity`
  derived from the per-call subject (resource/spec/signature), so the identity — and even its
  *type* — can vary from one invocation to the next. There is no contract today that resolves a
  *set* of credentials for one operation; "resolve a set per call" is a **non-goal**, as is
  guest-initiated resolution of an arbitrary identity.
- **Under-specified identities narrow to one, by load order.** The credential graph resolves a
  query identity to the **first** matching node in lookup order (not a merge, not an error): a
  less-specific query (for example a `type`+`hostname` identity with no `path`) matches several
  graph entries but yields exactly one credential, chosen by configuration load order
  ("last-loaded config searched first"). A config consumer entry may also bind **multiple**
  identities to one credential set — the config accepts both the singular `identity` (legacy) and
  the plural `identities` spellings, folded into one list at parse time. These are host-side
  mechanics the guest never participates in.

#### Declaring, disclosing, and granting privileges

The privilege flow has three mechanisms: a plugin **declares** what it needs, OCM **discloses**
that to the user, and the user **grants** some or all of it. Enforcement (described above) then
happens at each host function via casbin.

**Declaration and retrieval.** A `portable` plugin declares its required privileges as part of
the capability metadata it already advertises. A plugin today returns a capability
specification from its `capabilities` output ([ADR-0001](./0001_plugins.md)); this ADR adds a
`requiredPrivileges` field to that specification — each entry naming a privilege from the set
above, whether it is required or optional, and a short human-readable reason. The core
**retrieves** the declaration through the same path it already uses to read capabilities, so no
new retrieval channel is introduced. When a plugin is distributed as an OCM component version
([ADR-0011](./0011_plugin_registry.md)), its declaration is part of the signed artifact and is
therefore tamper-evident under the existing verification workflow
([ADR-0008](./0008_signing_verification.md)).

**Disclosure to the user.** `ocm describe` of a component that references a `portable` plugin
surfaces the plugin's kind (see above) together with its declared `requiredPrivileges` and their
reasons, so the user can review what the plugin will be able to do before installing or running
it. If a plugin would run without the privileges it declared as required, the core reports the
missing privileges (and their reasons) rather than silently granting them or failing opaquely.

**Granting — and why grants live in OCM configuration, not with plugin registration.** A grant
is recorded in the user's OCM configuration (`generic.config.ocm.software`), alongside the
existing plugin configuration (`plugin.config.ocm.software`), under a dedicated configuration
type (working name `plugin.privileges.config.ocm.software`) that maps a plugin identity to the
set of granted privileges, with per-privilege scoping where meaningful (for example restricting
`OutboundConnection` to a particular host). This configuration
type MUST be registered with `ocm get config` (the command that renders the effective, merged
configuration) so a user can inspect the privilege grants that are actually in effect. How
grants are produced and enforced is described below.

This ADR deliberately places grants in configuration rather than colocating them with plugin
**registration** (the plugin directory / the artifact a plugin was installed from). The two are
different concerns:

- Plugin **registration** is *distribution state* — which plugin binary is present and where it
  came from. That location may be shared or managed by a tool: an operator can point the plugin
  directory at a common path, and the plugin registry install flow
  ([ADR-0011](./0011_plugin_registry.md)) writes into it. Integrity of *which* binary runs
  belongs here.
- A privilege **grant** is a *per-user trust decision* — what this person running `ocm` is
  willing to let the plugin do. Putting it in a potentially shared or tool-populated
  registration location would risk one user's (or an installer's) trust decision applying to
  everyone, or being overwritten on reinstall. OCM configuration is already the per-user,
  user-authored, precedence-ordered place for such decisions and supports layering via
  `--config`, which matches the semantics of a grant.

Keeping these separate means the question "which plugin binary is this?" (registration +
signing) and the question "what am I allowing it to do?" (grant) are answered by the right
owner in the right place.

**How grants are produced (batch-first, no interactive prompts).** OCM CLI usage is
overwhelmingly non-interactive (CI and other batch processing); interactive use is mostly demos
and hand testing. A grant-when-needed prompt (the mobile-app permission model) would therefore
be a poor fit. Instead, grants are **declarative configuration produced ahead of use** by a
command, so the user never hand-types privilege names (avoiding typos) and automation never
blocks on a prompt:

- `ocm download plugin --grant <config-file>` — when installing a plugin, also write the
  configuration that grants the plugin **all of its declared required privileges** into
  `<config-file>`. The file may be new or existing. A user who wants to review the privileges
  first writes to a **fresh file** and inspects it; it can then be merged into a larger
  configuration using the OCM CLI, or used as-is via `--config`.
- `ocm plugin grant <plugin> --config <config-file>` — the same operation as a standalone
  command, for granting an already-installed plugin (or re-granting after its required
  privileges change). It writes the grant for the plugin's declared required privileges into the
  named file.
- The V2 equivalent of V1's `ocm bootstrap cfg` (exact command grammar to be decided by the OCM
  team) — which fetches the starter artifacts for a bootstrap-capable component (exemplar
  parameters, exemplar credentials, the config schema) — additionally emits, **when the package
  declares a `portable` transform plugin**, the configuration that grants that transform its
  declared required privileges, as part of the starter set. This uses the same grant mechanism
  as the two commands above, so the starter bundle is sufficient to run the action without
  hitting the startup privilege abort; if the package declares no transform (the no-transform
  path), no grant configuration is produced. This forward-references the TOI work (ADR-0035 and
  its implementation), where the transform plugin is the first `portable` consumer.

These commands grant the plugin's full declared required set; a user who wants a narrower grant
edits the produced configuration by hand. The effective, merged result of all configuration
sources can always be inspected with `ocm get config`, which serves as the verification step
after granting (by command or by hand). The OCM CLI performs **no interactive prompting** for
privileges.

**Enforcement — two enforcement points.** Granting is **deny-by-default**, and enforcement
happens at two distinct points. These are complementary: the startup gate is a coarse, early,
fail-fast check, while the per-call check is the authoritative one.

*Startup gate (coarse, fail-fast).* To fail fast in batch rather than deep inside a run, the CLI
checks grants at **startup**: if any discovered `portable` plugin is missing one or more of its
declared **required** privilege KINDS, the CLI **aborts** with an actionable error that names the
plugin, the missing privileges, and the `ocm plugin grant` remedy. (Optional declared privileges
do not trigger an abort.) This gate only answers "is each required privilege kind granted at
all?" — it is a configuration sanity check, not the security boundary.

Because discovery sees every installed plugin, a strict startup abort would otherwise let a
single ungranted plugin break every command — including the very commands needed to fix it. The
**plugin-management and inspection commands are therefore exempt** from the startup abort:
`ocm plugin grant`, `ocm download plugin`, `ocm get config`, and help still run so the user can
always inspect requirements and produce the missing grant. Every other command aborts until the
required privileges are granted. This keeps real (batch) runs fail-fast and unambiguous while
avoiding a lock-out.

*Per-call enforcement (authoritative).* **Every host-function call is checked by casbin at the
time of the call**, against the actual runtime argument, regardless of what the startup gate
concluded. This is the real security boundary, and it is necessary — not merely a duplicate of
the startup gate — for two reasons:

- **Scoped (parameterized) privileges can only be decided at call time.** A grant may be
  value-scoped (for example `OutboundConnection` limited to a host, `ocm:repository-read` /
  `ocm:repository-write` limited to a specific repository identity, or an `fs` privilege
  limited to specific paths). At startup the core knows the *grant* but not the concrete
  argument the plugin will pass, so whether a given call is within scope is only knowable when
  the call is made. The startup gate can therefore only check the un-parameterized
  "granted at all?"; the in-scope decision is inherently a per-call check.
- **A plugin can change between the startup check and its use.** Because `portable` plugins are
  discovered lazily and the module on disk could be replaced after the startup gate ran, the
  startup assertion may be stale by the time the plugin is invoked. Per-call enforcement closes
  this gap for what matters: a swapped module still cannot *escalate* privilege, because every
  capability it invokes is checked at call time against the user's grant and the sandbox bounds
  it to host functions regardless. (The swap can make the startup message stale; it cannot make
  the plugin exceed its granted, scoped privileges.)

So the startup gate is a usability/fail-fast convenience, and the per-call casbin check is the
authoritative least-privilege boundary. A privilege-denied call returns a permission error to
the plugin (written to its `error` descriptor), failing the operation rather than performing it.

#### Privilege evaluation model

The privilege checks above are evaluated by an [Apache casbin](https://github.com/apache/casbin)
policy, but **casbin never appears in OCM configuration**. Users express grants only as typed
OCM privilege objects (the `plugin.privileges.config.ocm.software` config); the core owns a
compiler that turns those grants into a casbin policy at load time. This keeps the solution
decoupled from casbin: the privilege *model* (the casbin request/matcher definitions) is a fixed
internal artifact authored and versioned with the code, and only the *policy* lines are
synthesized from the user's grants. Casbin can later be replaced without touching any user's
configuration.

**Privileges with and without a resource.** Each privilege type declares whether it has a
resource:

- **Without-resource** privileges have no resource (for example `fs:temp`). They are fully
  decidable at startup: either the plugin was granted the
  privilege or it was not.
- **With-resource** privileges are scoped to a resource that is only known at call time, and that
  resource is always a `runtime.Identity`: `OutboundConnection` to a connection identity,
  `ocm:see-content` to a source-repository identity, `ocm:repository-read`/`-write` to a repository
  identity, `ocm:use-credential` to a credential identity. Their *kind* is decidable at startup;
  their *target* only at call time.

**Request families, one model.** casbin allows a single model to define multiple request
shapes, each selected at the call site via an `EnforceContext`. Every with-resource target is a
`runtime.Identity` (serialized to its `key=value,...` string at the casbin boundary and parsed back
by a custom matcher), so there is no glob/URI string path. This design uses three families:

- a **no-resource** request (plugin + privilege kind) used by the **startup** check — "does the
  plugin hold a grant of this kind at all?" — and for `fs:temp` (which has no resource);
- a **default-chain identity** request (plugin + kind + target) whose matcher calls the registered
  `identityMatch` function: `request.Match(grant)` with the default `runtime.Identity.Match` chain
  (path glob + URL/port defaulting + equality). Used by `ocm:use-credential`, `ocm:see-content`, and
  the repository read/write privileges;
- a **subset-match** request whose matcher calls the registered `identitySubsetMatch` function: the
  grant identity must be a **subset** of the request identity (`IdentitySubset(grant, request)`), so
  a type-only grant permits any resource of that type and adding attributes narrows it. Used by
  `OutboundConnection`.

Both custom matchers parse the request and grant targets back into `runtime.Identity` and delegate
to the authoritative `runtime` matching — identical to the OCM credential graph, never a
reimplementation. Both targets are well-formed by construction (the request is the host's own
resolved identity; the grant comes from OCM config (un)marshalling), so a parse failure is an
internal invariant breach surfaced as an error (fail-closed). The `*` wildcard is short-circuited
before either function runs. Keeping the predicate in the `runtime` matchers — rather than
replicating their multi-leg semantics in casbin matcher syntax — keeps casbin the single
enforcement boundary (denials and log messages uniform across privileges) while the match logic
stays in one authoritative place.

**Policy synthesis.** The compiler emits, per grant:

- a without-resource grant → one no-resource policy line (used by the startup gate and, at
  call time, to authorize the resourceless privilege itself — for example `fs:temp` when a guest
  creates a temp file);
- a with-resource grant → **both** a no-resource policy line (so the startup kind-existence check
  passes without a target) **and** a with-resource policy line carrying the target. For a broad
  grant the target is the wildcard `*`; for a narrowed grant it is a specific resource
  specification. A broad `*` with-resource line matches any target at call time; a specific line
  matches only its target.

**Allow-only, additive.** The policy contains only allow rules; there are no deny rules. A grant
adds an ability and nothing subtracts one, so the startup over-approximation is sound (a
call-time check can only be more restrictive by a target *not matching a grant*, never by a deny
rule the startup check could not see). A user **narrows** a with-resource privilege by granting a
specific resource instead of the `*` default — not by adding a deny. Consequently `*` and a
specific grant are simply two independent allows (a union), which keeps the allow-only model
pure.

**Grant production and review.** `ocm download plugin --grant` writes, for every with-resource
privilege the plugin declares, a broad (`*`) grant into the named config file; the user reviews
that file and may replace any `*` with a specific resource before the grant is used. Disclosure
of *what a plugin requires* is handled by `ocm describe` reading the plugin's declared required
privileges directly — it is not a casbin query — and the reviewable `--grant` file is the
preview of *what will be allowed*. No third "dry-run" evaluation path is needed.

#### Contract

- A `portable` plugin reads a CBOR-encoded request from its `input` descriptor and writes a
  CBOR-encoded response to its `output` descriptor, structured error information to its `error`
  descriptor, and diagnostics/progress to its `log` descriptor. It does not expose a socket, a
  port, or a shared-memory interface.
- A `portable` plugin may import only the host functions corresponding to privileges the user
  granted; all others are absent from its import environment.
- A `portable` plugin declares the privileges it requires (`requiredPrivileges`) as part of its
  advertised capabilities, so the core can retrieve them, `ocm describe` can disclose them, and
  the user can grant them with `ocm download plugin --grant` or `ocm plugin grant` before the
  plugin is used. The CLI aborts at startup (management commands excepted) if a `portable`
  plugin's required privileges are not granted.
- The existing capability contracts (their request/response types and semantics) are unchanged;
  only the encoding (CBOR), the transport (descriptors), and the execution sandbox differ from
  `native` plugins.

#### Contract versioning and immutability

Plugin contracts are a published interface between the core and independently authored plugins,
so they follow the interface-versioning discipline proven by earlier interface-definition
systems (for example Java interfaces and COM): **a published contract and its parameter
structures are immutable.** Once a contract (and the request/response structures it uses) has
been published, it is not altered in place.

When a published contract is found lacking, the change is made by **publishing a new,
separately-named contract** rather than modifying the old one. For example, if the published
`TOITransform` contract needs to change, a `TOITransform2` contract is published; the original
`TOITransform` is marked **deprecated** but left unchanged.

To give plugin authors and users a migration window, OCM commits to **at least one release in
which both a deprecated contract and its replacement are available** before the deprecated
contract may be removed. This lets a plugin and the core be upgraded independently across that
overlap. The rule applies to every portable-plugin contract; `TOITransform`/`TOITransform2` is
only the illustrative example. (CBOR's self-describing encoding and the descriptor transport do
not themselves provide compatibility across contract changes — that is the role of this
versioning discipline.)

## Pros and Cons of the Options

### [Option 1] Build a cross-OS privilege/sandbox abstraction ourselves

Pros:

* Full control over the model and user experience.

Cons:

* Very expensive to build and maintain across OS idiosyncrasies; historically a poor user
  experience. Explicitly not wanted by the maintainers.

### [Option 2] OS sandbox (nsjail / libcontainer) around native plugins

Pros:

* Reuses mature, battle-tested Linux isolation primitives (namespaces, seccomp, cgroups).
* Can jail an arbitrary native binary without changing the plugin ABI.

Cons:

* **Linux-only** — fails the cross-OS driver.
* nsjail is an external C++ binary that must be installed/bundled; libcontainer requires **CGO**
  and re-exec-as-container-init, breaking OCM's static/`scratch`/FIPS build model and pulling in
  a container-runtime dependency tree.

### [Option 3] WebAssembly (wazero) + casbin

Pros:

* Cross-OS; pure Go, no CGO, no external binary — preserves the core build model.
* Least privilege by construction; every capability is an explicit, policy-gated host function.
* casbin provides a mature, declarative, user-reviewable privilege policy.
* The descriptor + CBOR transport is cross-platform, needs no shared memory-management scheme,
  and does not ask plugin authors to reason about linear memory — a plugin only reads and writes
  byte streams.

Cons:

* A plugin must be compiled to WebAssembly (`wasm32`/`wasip1`); it is a new authoring model and
  does not run arbitrary existing native plugins.
* Requires a WebAssembly guest SDK and a host-function layer to be built.
* The heaviest contracts (repository) need a larger host-function surface.

### [Option 4] All-in native with operator-provisioned OS user

Pros:

* Uses native OS privilege mechanisms directly; no new runtime.

Cons:

* Pushes OS-user/privilege setup onto operators — the party least able to validate it — which is
  known to cause the majority of support problems; not cross-OS uniform.

## Discovery and Distribution

`portable` and `native` plugins are distributed as OCM component versions exactly as in
[ADR-0011](./0011_plugin_registry.md), and are signed and verified through the same supply chain
([ADR-0008](./0008_signing_verification.md)). The plugin kind is recorded with the plugin's
advertised capabilities so the core and the user can see, before running it, whether a plugin is
sandboxed (`portable`) or runs with full privileges (`native`). A `portable` plugin's required
privileges are part of that advertised metadata, enabling an informed grant decision.

## User-facing configuration

Every capability this ADR introduces must be reachable by a user through a flag or OCM config
entry; a knob that exists only in Go with no way to set it ("dangling functionality") is not
acceptable. The user-facing surface the `portable` kind requires is:

- **A separate portable plugin directory.** Today a single plugin directory (the
  `--plugin-directory` flag and the `locations` field of `plugin.config.ocm.software`) is used
  for the external/native plugins. Because native and portable plugins MUST live in distinct
  directories (see "Distinguishing native from portable"), the directory surface becomes
  kind-aware: a portable location is configured independently of the native one (via a portable
  directory flag and/or portable `locations` in config). Omitting the native location means no
  native plugins can run; omitting the portable location means no portable plugins can run.
- **A portable idle timeout**, distinct from the native idle timeout. It is a separate config
  value (not shared with native's `idleTimeout`) so the two kinds can default differently: the
  native idle timeout keeps its existing default, while the portable idle timeout **defaults to
  no timeout** (see "Execution duration, parallelism, and resource limits"). One value governs
  all portable plugins (there is no per-plugin override), mirroring how the native idle timeout
  is a single value for all native plugins.
- **Per-plugin privilege grants**, expressed as the `plugin.privileges.config.ocm.software`
  config and produced/edited through the grant commands (`ocm download plugin --grant`, `ocm
  plugin grant`) and inspected through `ocm get config` and `ocm describe` (see "Declaring,
  disclosing, and granting privileges" and "Privilege evaluation model").
- **Consumed configuration needs no new surface.** A portable plugin's consumed config types
  are satisfied from the user's existing OCM configuration (`generic.config.ocm.software`
  entries); the user configures a plugin the same way they already configure every other OCM
  consumer of typed configuration. A plugin whose declared config types have no matching
  entries fails registration with an actionable error (see "Plugin configuration").

**Deliberately NOT added:** a portable analogue of the native `--plugin-shutdown-timeout` flag.
That flag bounds how long the core waits before force-killing a native plugin *subprocess* at
shutdown. A portable plugin is not a subprocess: it is torn down in-process by closing its
wazero module / cancelling its context, which is effectively immediate, so there is nothing to
wait on and no force-kill to bound. Mirroring the flag would create a knob with no effect.

No new config field or flag introduced here is wired into the Go code until the stage that
actually consumes it, so that at every stage the user-facing surface and the behavior behind it
land together rather than leaving an inert knob.

## Prior art and addressing known WebAssembly concerns

A WebAssembly-based plugin approach was previously explored by an OCM maintainer (about a year
before this ADR) in the `try-helm-plugin-architecture` spike
([Skarlso/open-component-model@try-helm-plugin-architecture](https://github.com/Skarlso/open-component-model/tree/try-helm-plugin-architecture)).
That effort reported friction with managing WebAssembly and with networking, filesystem access,
memory sharing, credentials, location rules, concurrency, "what to run / when to build", CPU
limits, general missing functionality, and — most emphatically — the overhead of hosting a
WebAssembly runtime environment. This section records that prior art in good faith and states,
per concern, either how this design concretely handles it today or that it is an open item still
requiring investigation or proof-of-concept before a firm claim can be made.

The single most important architectural difference is the runtime layer. The prior spike used
**extism**, a framework layered on top of a WebAssembly runtime with its own plugin model,
host-function ABI, and memory-passing conventions. This design instead embeds **wazero**
directly. Several of the reported problems (the management overhead, the memory-sharing ABI, and
"hosting our own running environment") are properties of that extra framework layer, not of
WebAssembly itself, so they do not transfer unchanged to a wazero-based design.

There is, however, a real tension to name. One OCM maintainer's position is that the project
"definitely should not host its own running environment," while the lead developer's direction
(recorded as ADR-0035 R11) is that the core **should** provide a general, cross-OS,
user-grantable plugin-privilege model. These pull in opposite directions, and this ADR does not
paper over it: **defining, portably, the privilege types a user may grant a plugin necessarily
means taking on some ownership of an execution environment** — the privilege model *is* an
execution environment, since it decides what the guest may touch. The question is therefore not
*whether* to own a running environment but *how heavy* that ownership is. The maintainer's
objection targets a **heavyweight, framework-style** environment (a separate hosted runtime, a
plugin-development-kit, host/guest version coupling, possibly CGO or a sidecar). The lead's
requirement is satisfied by a **lightweight, in-process, library-local** environment. This ADR
deliberately takes on only the minimal ownership the privilege model requires — wazero as a
linked library, host-brokered capabilities, an opt-in idle timeout — and rejects the heavyweight
framework the objection warns about. The concern is valid about *degree*; the resolution is to
keep the owned surface small, explicit, and library-local.

**Concerns this design concretely handles today:**

- **Hosting a runtime / overhead.** wazero is a **pure-Go, CGO-free library linked into the
  CLI**. There is no separate runtime to install, no daemon, no external process, and no
  per-plugin OS environment to provision — instantiating a guest is an in-process library call.
  There is therefore no "hosted running environment" to manage.
- **Memory sharing.** This design has **no shared-linear-memory contract** between host and
  guest. The transport is streaming CBOR over the four descriptors, and exported functions use
  numeric-only `//go:wasmexport` signatures — no pointers or memory offsets cross the boundary.
  The class of problems rooted in a host/guest pointer-passing ABI does not arise.
- **Credentials.** The guest never resolves, holds, or applies credentials. As in the existing
  native-plugin model (where the core resolves credentials and passes only what a single call
  needs), credentials remain **host-applied**: any authenticated operation is performed by a host
  function in the trusted OCM process, gated by a granted privilege. A guest is never given
  standing or ambient credentials.
- **"What to run."** Which artifact is a portable plugin, and which contract methods it
  implements, is unambiguous and host-verified: discovery is by the portable plugin directory and
  the `.wasm` extension, and at load time the host enumerates the module's exports and rejects a
  module that does not export every method its claimed contract requires (see *Contract
  dispatch*).
- **Filesystem access and location rules (mechanism).** A guest has no filesystem by default;
  the host grants access to exactly one host-created directory via a WASI preopen, and bulk data
  crosses by `types.Location` (the host materializes an input blob to a granted path and reads
  outputs from a granted path). The mechanism is in place in the prototype runner; the remaining
  work is to prove scoping and denial (see open items).

**Concerns that require investigation or proof-of-concept before a firm claim (open items):**

- **Filesystem scoping and denial.** The grant *mechanism* exists, but we have not yet
  demonstrated that access is correctly confined to the granted path and denied outside it, nor
  exercised the `fs:temp` privilege, the automatic per-call input/output blob confinement, and
  the `ocm:see-content` provenance gate end to end. *POC
  needed.*
- **Networking.** *Resolved and implemented.* Host-brokered outbound connections are delivered as
  the `/net/tcp` and `/net/tls` host filesystems: the guest never opens a real socket, the `open`
  is gated by `OutboundConnection`, TLS terminates at the host, and the host owns connection lifecycle
  (eager close on the guest closing its file, plus a guaranteed per-invocation cleanup sweep so no
  connection outlives the call). See *Credentials and outbound connections*.
- **Concurrency.** The intended model is one short-lived module instance per invocation (no
  shared mutable guest state), with the host deciding serial vs. parallel execution. Isolation of
  concurrent invocations has not yet been demonstrated. *POC needed.*
- **CPU / resource limits.** Resolved in design (see "Execution duration, parallelism, and
  resource limits"); a proof-of-concept of the idle-timeout termination is the remaining work.
  The only execution resource the core bounds is **duration**, via an **opt-in idle timeout**
  (off by default) that resets on `log` activity and terminates a silent guest through wazero's
  `WithCloseOnContextDone`. CPU-core limiting is **not applicable by construction**: the guest is
  single-threaded (threads feature not enabled) and parallelism is a host decision, so a guest
  cannot consume cores of its own accord, and the duration bound transitively caps CPU. Memory,
  output size, and expansion ratio are **deliberately not capped** (rationale in that section).
  *POC of the idle-timeout termination needed; the limit model itself is decided.*
- **"When to build" / build model.** The author compiles the plugin to `wasm32`/`wasip1` ahead
  of time and ships the `.wasm`; the host does not build plugins. The end-to-end authoring and
  build/release workflow is not yet specified. A dedicated **portable-guest SDK** (the portable
  analogue of the existing native-plugin SDK at `bindings/go/plugin/client/sdk`, which manages a
  native plugin's lifecycle, handler registration, and idle behaviour) is a **deliberately
  deferred open item**: native plugins have such an SDK and portable plugins currently do not, and
  that asymmetry is recorded here as a conscious decision rather than an oversight. The only guest
  idiom that currently *requires* documentation — the Go-wasip1 `net.FileConn` workaround — is
  documented inline (see *Credentials and outbound connections*) rather than wrapped in a library.
  *Design work needed.*
- **"General missing functionality."** The intended answer is that any capability the guest
  lacks is supplied on demand by a host function, so missing WASI/guest functionality is not a
  hard ceiling. Confirming this across the full contract surface (especially the repository
  contracts) is outstanding. *Investigation needed per contract.*

None of these open items currently appears to invalidate the approach; they are the specific
things a proof-of-concept must demonstrate (or, where it cannot, feed back into the design)
before this ADR's claims are treated as proven rather than intended.

## Conclusion

OCM adopts a three-kind plugin taxonomy — **internal**, **native**, **portable** — and makes
`portable` (WebAssembly on wazero, with capabilities granted through casbin-gated host
functions) the preferred, default, cross-OS, least-privilege plugin kind. `native` remains a
discouraged escape hatch for capabilities impossible under WebAssembly, and `internal` remains
for core functionality. This resolves the portability and privilege-isolation gaps in the
current plugin system, realizes the plugin-privilege opt-in model anticipated by ADR-0035 R11,
and does so without CGO, without an external sandbox binary, and without breaking any existing
plugin (there are none in production today).
