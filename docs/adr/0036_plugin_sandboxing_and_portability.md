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
    wasm->>ocm: host-function call (e.g. net:fetch url)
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
- `log` — the plugin writes diagnostics and progress messages to this descriptor.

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
  directly. The guest calls a host function with a runtime-supplied argument (for example a URL
  or a component reference), and the host performs the operation using OCM's own HTTP client,
  TLS, and credential graph. This is what lets a `portable` plugin reach a dynamic, open-ended
  set of endpoints (for example a component-lister crawling nested component versions across
  registries not known in advance) without the host having to pre-open connections. The
  input/output/error/log descriptors carry the structured contract call; host functions carry
  the granted, casbin-checked capability calls — the two coexist.

> Adding a CBOR library to the core is a new dependency and is therefore an "ask first" item
> under the contributor guidelines; this ADR records the format decision, and the dependency is
> introduced when the portable-plugin transport is implemented.

#### Privilege model and the minimal privilege set

Privileges are **deny-by-default**. A plugin **declares** the privileges it needs (in its
capabilities), the **user grants** some or all of them, and the **framework enforces** each
grant at the corresponding host function via casbin. The following minimal set is sufficient
for the existing contracts and the TOI config-transform contract:

| Privilege | What it allows | Needed by (examples) |
|-----------|----------------|----------------------|
| `fs:temp` | Create, read, and write files in a framework-provided temporary directory scoped to the plugin invocation (cleaned up afterwards). | Any plugin that must stage intermediate files (for example the TOI transform writing `/toi/inputs/parameters`, input methods buffering a download). |
| `fs:read-input` | Read the specific input `Location`(s) the host materialized for this call. | transform, input, digest, resource. |
| `fs:write-output` | Write to the specific output `Location` the host designated for this call. | transform, input, resource. |
| `net:fetch` | Ask the host to fetch a runtime-supplied URL and return its bytes; the host performs the request with OCM's HTTP client, TLS, and (if granted) credentials. | input (artifact download), digest (remote bytes), component-lister and repository access. |
| `ocm:resolve-credential` | Ask the host to resolve a credential for a given consumer identity through the OCM credential graph; the host returns the resolved value. | any contract that authenticates to a remote source. |
| `ocm:repository-read` | Ask the host to perform read OCM/OCI repository operations (list component versions, get a component version, get a local resource or source) against a runtime-supplied reference. | component-lister, the read component-version repository contract. |
| `ocm:repository-write` | Ask the host to perform write OCM/OCI repository operations (add a component version, add a local resource or source) against a runtime-supplied reference. | the write component-version repository contract. |

Notes:

- `fs:temp` is called out explicitly because several contracts (notably the TOI transform) need
  scratch files; it grants a **framework-controlled** temp area, not arbitrary filesystem
  access.
- There is no privilege for diagnostic logging. Every plugin may always write to its `log`
  descriptor (see the transport section). Logging conveys no capability — it reaches only the
  host's logger — so gating it would serve no security purpose and would only produce confusing
  silent failures.
- Repository access is split into **read** (`ocm:repository-read`) and **write**
  (`ocm:repository-write`) privileges, so a read-only consumer (for example a component-lister)
  can be granted read without the much higher-trust ability to write to a repository. This
  mirrors the existing contract split (`ReadOCMRepositoryPluginContract` vs
  `WriteOCMRepositoryPluginContract`, composed as `ReadWriteOCMRepositoryPluginContract`): a
  plugin implementing only the read contract declares only `ocm:repository-read`; one
  implementing read and write declares both.
- The set is intentionally small. It is scoped to what the existing contracts require; new
  capabilities add new privileges rather than widening existing ones.
- Because every outward operation is a host function, the privileges above are the complete
  description of what any `portable` plugin can do. A `portable` plugin granted none of them is
  a pure, offline, deterministic computation over its inputs.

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
`net:fetch` to particular host patterns). This configuration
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
  value-scoped (for example `net:fetch` limited to a host pattern, `ocm:repository-read` /
  `ocm:repository-write` limited to a specific repository reference, or an `fs` privilege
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

## Conclusion

OCM adopts a three-kind plugin taxonomy — **internal**, **native**, **portable** — and makes
`portable` (WebAssembly on wazero, with capabilities granted through casbin-gated host
functions) the preferred, default, cross-OS, least-privilege plugin kind. `native` remains a
discouraged escape hatch for capabilities impossible under WebAssembly, and `internal` remains
for core functionality. This resolves the portability and privilege-isolation gaps in the
current plugin system, realizes the plugin-privilege opt-in model anticipated by ADR-0035 R11,
and does so without CGO, without an external sandbox binary, and without breaking any existing
plugin (there are none in production today).
