# OCM Security Assurance Case — TOI (Tiny OCM Installer) Addendum

* **Status**: proposed
* **Deciders**: OCM maintainers (TBD)
* **Date**: 2026-12-04  <!-- updated after the 2026-12-04 TOI threat-model design meeting -->

This document is an **addendum to the [OCM Security Assurance Case](../security/assurance-case.md)**,
extending it to cover **TOI (Tiny OCM Installer)**: the `ocm bootstrap` capability that runs
an implementor-supplied executor image against user-supplied configuration, with credentials
resolved on the user's machine. It follows the structure, threat-ID scheme, trust-boundary
numbering, and Mitigation/Evidence conventions of the main assurance case **so that each
section here can be copy-pasted into the corresponding section of `assurance-case.md`** once
TOI lands in OCM v2.

> **Audience**: This is a contributor and auditor document. It is not end-user documentation.

> **How to read this document**: For completeness this ADR restates the **full** threat model
> (T1-T12), threat actors, and trust boundaries (1-8), so it stands alone for reviewers.
> Rows reproduced from the main assurance case are tagged **⭐ COPIED** and are unchanged in
> meaning; TOI-specific additions (T9-T12, the implementor actor, boundaries 7-8, and all
> TOI mitigations) are new here. When this work merges, the **⭐ COPIED** rows are dropped
> and the new rows are pasted into `assurance-case.md`.

> **Forthcoming implementation ADR**: several TOI mitigations below are satisfied by design
> decisions that will be recorded in a separate implementation ADR, referenced throughout as
> **ADR 0035+N** (placeholder number — not yet assigned). Its working title is
> **"Bringing TOI (Tiny OCM Installer) to OCM v2"** and it corresponds to
> [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467). Until it
> is authored, the detailed obligations those mitigations impose are enumerated in
> [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2)
> at the end of this document.

> **NOTE on evidence paths**: TOI does not yet exist in OCM v2. **v1 baseline** evidence cites
> the v1 implementation in the separate `ocm` (v1) repository under `api/ocm/tools/toi` and
> `cmds/ocm/commands/toicmds`; these paths are **not** in this repository.

## Purpose and Scope

This addendum extends the assurance case to the TOI subsystem:

- The v1 TOI library and CLI (`api/ocm/tools/toi`, `cmds/ocm/commands/toicmds`) **as the
  baseline** the v2 design is compared against.
- The proposed v2 TOI design: a `toi_config_transform` plugin for templating selected by a
  typed spec, OCM materializing all plugin inputs as local files, and a lean built-in
  container driver that shells out to the `docker`/`podman` CLI (ADR 0035+N, forthcoming).

Consistent with the main assurance case, it does **not** cover the internal behavior of
external executor images or external transform-plugin implementations (implementor-controlled
code delivered inside the component version), user-managed infrastructure, or the OCM
specification.

## Threat Model

The full threat set applicable to a TOI-enabled OCM. T1-T8 are reproduced from the main
assurance case (**⭐ COPIED**); T9-T12 are TOI-specific additions.

| ID | Threat | Description |
|----|--------|-------------|
| T1 ⭐ COPIED | Supply chain tampering | An attacker modifies a component descriptor or its artifacts after signing, attempting to inject malicious content. |
| T2 ⭐ COPIED | Credential theft | An attacker obtains signing keys, registry credentials, or Vault tokens from configuration files or environment. |
| T3 ⭐ COPIED | Signature forgery | An attacker produces a valid-looking signature without possessing the legitimate signing key. |
| T4 ⭐ COPIED | Transport interception | An attacker intercepts or modifies data in transit between the CLI/controller and OCI registries or other services. |
| T5 ⭐ COPIED | Input injection | An attacker provides malicious input through CLI flags, configuration files, or component descriptors to cause unexpected behavior. |
| T6 ⭐ COPIED | Container escape / privilege escalation | An attacker exploits the controller's runtime environment to gain elevated access to the cluster. |
| T7 ⭐ COPIED | Trust anchor manipulation | An attacker embeds a self-signed root CA in a signature to bypass the verifier's trust store. |
| T8 ⭐ COPIED | Plugin compromise | A malicious or vulnerable plugin is loaded and used by the OCM runtime. |
| T9 | Implementor code execution on the host | TOI runs implementor-supplied templating/transform logic on the user's machine, in the user's OS context, before the executor container is started. |
| T10 | Credential placement by the implementor | The implementor's package/transform selects which of the user's credentials are resolved and where they are placed in the inputs delivered to the executor. |
| T11 | Secret-bearing inputs/outputs on the host filesystem | Rendered parameters, inline-credential `ocmconfig`, the component-version CTF, and executor output files (which may contain secrets) are materialized on the host before/after the container run. |
| T12 | Unverified executor image / component version before execution | The executor image is run with resolved credentials without mandatory signature or component-version verification; image-digest pinning is honored only if the package specifies it. |

## Security Assumptions and Trust Boundaries

### Assumptions

Assumptions marked **⭐ COPIED** are reproduced from the main assurance case; the rest are
TOI-specific.

- ⭐ COPIED — The operating system and Go runtime provide correct cryptographic primitives.
- ⭐ COPIED — System trust roots (CA certificates) are maintained by the platform operator.
- ⭐ COPIED — Private signing keys are stored securely by the user or organization.
- ⭐ COPIED — The artifact storage (OCI registry, Helm repository) is secured by the
  deploying organization with respect to authentication, authorization, and transport.
- (TOI) The executor image and the transform plugin are **implementor-controlled code**
  delivered inside the component version, and are therefore signable and pinnable through the
  same supply chain as any other OCM artifact.
- (TOI) The container runtime (`docker`/`podman` on the user's PATH, or a user-supplied shim)
  is installed and trusted by the user; TOI relies on it as provided.
- (TOI) The user runs `ocm bootstrap` with their own OS privileges. The executor and the
  transform plugin run with those privileges, as every OCM plugin does (see Trust Boundary 3) —
  BUT, unlike an ordinary plugin the user explicitly chose to install, a TOI transform plugin
  is named by the component and would otherwise be executed **implicitly** by `bootstrap`. TOI
  therefore does NOT assume the user silently accepts that execution: it gates the transform
  plugin behind an explicit opt-in and a configuration allow-list (see T9 and R11).
- (TOI) Parameter data supplied by the user is **data, not code**; credential material
  supplied by the user is sensitive.

### Threat Actors

Actors marked **⭐ COPIED** are reproduced from the main assurance case; the implementor row
is the TOI-specific addition.

| Actor | Trust Level | Description |
|-------|-------------|-------------|
| Cluster Administrator ⭐ COPIED | Trusted | Configures RBAC, deploys the controller, responsible for cluster security posture. |
| OCM Controller User ⭐ COPIED | Partially trusted | DevOps user creating or updating OCM API objects. Authorized via cluster RBAC; assumed not malicious but may be compromised. |
| OCM Controller Service Account ⭐ COPIED | Minimally privileged | Service account under which the controller process runs; granted least-privilege RBAC by the cluster administrator. |
| External Attacker ⭐ COPIED | Untrusted | Attacker without cluster access attempting to tamper with artifacts, intercept traffic, or exploit the controller through external interfaces. |
| User / Operator (TOI) | Partially trusted (supplies **data**, which may be template-evaluated) | Runs `ocm bootstrap`: supplies parameter data and the credentials file and runs the process with their own OS privileges. The user supplies **data**, not an executor image or transform logic — BUT the user's parameters are themselves a template that the transform engine **evaluates** host-side (see T9/R9), so user content is not strictly inert. |
| TOI Installer Implementor — "implementor" (TOI) | Partially trusted (code author) | Builds the component version using the TOI framework: the `toiPackage`, its templates/transform and libraries, the executor image, and the credential requests. Their code runs host-side (transform) and in a container (executor). Trusted insofar as the component version is signed/verified; otherwise their code runs with the user's privileges. |

### Trust Boundaries

Boundaries 1-6 are reproduced from the main assurance case (**⭐ COPIED**); 7-8 are the
TOI-specific additions and continue the numbering.

1. **User to CLI** ⭐ COPIED: The user provides configuration, credentials, and component references to the CLI. The CLI validates inputs before processing.
2. **CLI/Controller to OCI Registry** ⭐ COPIED: Communication crosses a network boundary. TLS protects data in transit.
3. **Core to Plugin** ⭐ COPIED: Plugins run as separate processes. The core controls connection parameters and validates plugin capabilities. (The TOI `toi_config_transform` plugin crosses **exactly this** boundary, by the same mechanism as every other plugin — see T9.)
4. **Signer to Verifier** ⭐ COPIED: The signed descriptor crosses a trust boundary. The verifier independently recomputes digests and validates signatures against its own trust material.
5. **Controller to Kubernetes API Server** ⭐ COPIED: The controller watches and reads API objects over HTTPS; cluster RBAC controls access. A compromised API Server is out of scope.
6. **Controller to External Artifact Storage** ⭐ COPIED: Crosses the cluster boundary. Production uses HTTPS; plain HTTP is a development-only residual risk.
7. **Implementor to Host (pre-container templating)** (TOI): Implementor-supplied templating/transform logic executes on the host — in-process in v1 (spiff), or in a plugin process in v2 — before the executor container starts. Its output is validated against the package `configScheme`. This is a specialization of Boundary 3, not a new mechanism.
8. **Host to Executor Container** (TOI): OCM stages `/toi/inputs/*` (from host-resident content) into the container, runs it, and copies declared `/toi/outputs/*` back to the host. The executor image reference and config are implementor-controlled; the `/toi` ABI (`inputs/{config,ocmconfig,ocmrepo,parameters}`, `outputs/*`) is the stable contract across this boundary.

## Mitigations

Every threat is listed with a **Goal** and a **Mitigation / Evidence** table. T1-T8
subsections are reproduced from the main assurance case and tagged **⭐ COPIED** (their
mitigation rows are abridged to the controls relevant here; see `assurance-case.md` for the
full set). T9-T12 are the TOI-specific threats; their mitigations are complete.

For TOI mitigations not yet implemented, the Evidence column cites **both**:

- **ADR 0035+N** — "Bringing TOI (Tiny OCM Installer) to OCM v2" (forthcoming), i.e.
  [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467); and
- the matching obligation in
  [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2).

**Reading the T9-T12 tables — baseline rows vs. mitigation rows.** For the TOI-specific
threats (T9-T12), the Mitigation/Evidence table interleaves two KINDS of rows:

- rows tagged **📜 V1 BASELINE** are **descriptive of existing v1 behavior**, NOT v2
  mitigations — they establish the baseline the v2 design is measured against (and their
  Evidence cites v1 `ocm`-repo source);
- untagged rows are the **actual v2 mitigations**; and
- a closing **vs v1** row summarizes the delta (NO CHANGE / improvement / potential increase).

When pasting into `assurance-case.md`, the **📜 V1 BASELINE** rows are context for reviewers
and would typically be dropped, keeping the untagged mitigation rows.

### T1: Supply Chain Tampering ⭐ COPIED

**Goal**: Detect any modification to a component descriptor or its artifacts after signing.

| Mitigation | Evidence |
|------------|----------|
| Descriptors are normalized with a versioned algorithm before hashing; verification recomputes and compares the digest, rejecting mismatch. `IsSafelyDigestible` requires complete digests for all references and accessible resources. | `bindings/go/signing/digest.go`; [ADR-0008](./0008_signing_verification.md) |

### T2: Credential Theft ⭐ COPIED

**Goal**: Prevent exposure of sensitive credentials through configuration files or runtime state.

| Mitigation | Evidence |
|------------|----------|
| Signing/verifying configs must not contain key material; credentials resolve at runtime through the credential graph with limited recursion. | [ADR-0002](./0002_credentials.md); [ADR-0008](./0008_signing_verification.md) |

### T3: Signature Forgery ⭐ COPIED

**Goal**: Ensure only holders of legitimate signing keys can produce valid signatures.

| Mitigation | Evidence |
|------------|----------|
| RSA verification via `crypto/rsa` (PSS / PKCS1v15); hash + signature algorithm allowlists; X.509 chain validation with code-signing EKU for PEM signatures. | `bindings/go/rsa/signing/handler/handler.go`; [ADR-0008](./0008_signing_verification.md) |

### T4: Transport Interception ⭐ COPIED

**Goal**: Protect data in transit between OCM components and external services.

| Mitigation | Evidence |
|------------|----------|
| TLS verification on by default; `InsecureSkipVerify` is an explicit, warned opt-in; HTTP/2 disabled by default in the controller. | `bindings/go/http/transport.go`; `bindings/go/kubernetes/controller/cmd/main.go` |

### T5: Input Injection ⭐ COPIED

**Goal**: Prevent malicious input from causing unexpected behavior.

| Mitigation | Evidence |
|------------|----------|
| CLI enum-flag allowlists; hash/signature algorithm allowlists; RFC 2253 issuer-DN parsing; reject signature specs without a precalculated digest. | `bindings/go/cli/internal/flags/enum/flag.go`; `bindings/go/signing/digest.go`; [ADR-0008](./0008_signing_verification.md) |

### T6: Container Escape / Privilege Escalation ⭐ COPIED

**Goal**: Minimize the attack surface and blast radius of the controller's runtime environment.

| Mitigation | Evidence |
|------------|----------|
| Distroless non-root base image (`65532:65532`); static `CGO_ENABLED=0` builds; base images pinned by SHA-256. | `bindings/go/kubernetes/controller/Dockerfile` |

### T7: Trust Anchor Manipulation ⭐ COPIED

**Goal**: Prevent signers from embedding root CAs that bypass the verifier's trust store.

| Mitigation | Evidence |
|------------|----------|
| Self-signed certs embedded in PEM signatures are rejected; a verifier-supplied anchor overrides system roots and must terminate the chain. | `bindings/go/rsa/signing/handler/handler.go` (`classifyEmbeddedChain`, `verifyChainWithOptionalAnchor`) |

### T8: Plugin Compromise ⭐ COPIED

**Goal**: Limit the impact of a malicious or vulnerable plugin.

| Mitigation | Evidence |
|------------|----------|
| Plugins run as separate processes over UDS/TCP (fault/memory isolation; **not** a container or namespace); the manager controls the connection location; lazy-loaded; built-in registration available; distributable + verifiable as component versions. **This posture applies uniformly to ALL plugins, including the TOI transform plugin (see T9).** | [ADR-0001](./0001_plugins.md); `bindings/go/plugin/manager/registries/plugins/process.go`; [Secure Design — Plugin Isolation](../security/secure-design.md#plugin-isolation) |

### T9: Implementor Code Execution on the Host

**Goal**: Bound and make explicit the implementor-controlled code that runs host-side, in the
user's OS context, before the executor container starts; ensure the user can review and
constrain it.

| Mitigation | Evidence |
|------------|----------|
| 📜 **V1 BASELINE (descriptive — not a v2 mitigation):** templating runs in-process via spiff/dynaml — a YAML-oriented expression language plus two registered credential functions (`getCredentials`/`hasCredentials`), not an arbitrary scripting runtime — so blast radius is bounded by spiff's capabilities. Templates/`templateLibraries` are implementor-authored, fetched from the component version. | v1 `api/ocm/tools/toi/install/action.go` (`ProcessConfig`, `ExecuteAction`), `install/functions.go` |
| 📜 **V1 BASELINE (descriptive — not a v2 mitigation) — where transform definitions come from, and that user input is itself a template.** The `configTemplate`, executor template, `parameterMapping`, and `templateLibraries` are all **implementor-authored**. Faithful to v1, however, the **user's parameters are NOT inert data**: `ProcessConfig` merges them into the cascade as a spiff **stub** (`spiff.CascadeWith` with `TemplateData`/`StubData`), so user-supplied content is itself a template the engine **evaluates** host-side and may carry dynaml expressions. Thus two parties feed the host-side engine: the implementor (the dominant, logic-bearing templates) and the user (parameters, evaluated as a template). The user content is schema-validated (JSON-schema) around the cascade, which bounds but does not eliminate its expressive power. | v1 `api/ocm/tools/toi/install/action.go` (`ProcessConfig`, lines ~227-285: `TemplateData`/`StubData`/`CascadeWith`); user params merged as a stub |
| **Same execution model as every OCM plugin (no new mechanism).** The v2 transform runs as an ordinary plugin: a separate host **process** (`os/exec`) over UDS/localhost TCP — NOT a container/namespace, with the user's privileges. Process separation gives fault/memory isolation only. Any objection to this posture is a **plugin-system-wide** matter (T8), not a TOI-specific delta. | `bindings/go/plugin/manager/registries/plugins/process.go` (`cmd *exec.Cmd`), `.../registries/*/registry.go` (`plugin.Cmd.Start()`); [ADR-0001](./0001_plugins.md); [Secure Design — Plugin Isolation](../security/secure-design.md#plugin-isolation) |
| **Implied plugin execution is the TOI-specific delta.** Outside TOI the user EXPLICITLY chooses to install a plugin; with TOI the transform plugin is named by the component, so running `bootstrap` would otherwise execute it **implicitly**. This implied execution — not the plugin mechanism itself (T8) — is what makes host-side code execution a TOI concern. | [ADR-0001](./0001_plugins.md); [Secure Design — Plugin Isolation](../security/secure-design.md#plugin-isolation) |
| **Primary mitigation = explicit opt-in + allow-list (NOT disclosure alone).** The user MUST opt in before a TOI transform plugin runs, and the OCM configuration MUST enumerate which plugins are permitted to perform bootstrapping; a plugin absent from that allow-list is refused. This turns the implicit, arbitrary host-side execution into an alert-then-opt-in decision (the "app permission" model, not the "assume all user privileges" model). It is the bare-minimum control; the OCM core is expected to provide a fuller plugin-privilege opt-in model (up to container isolation) that TOI consumes — see R11 and Residual Risks TOI-R1. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R11) |
| **Supporting control = informed consent (disclosure).** `ocm describe` discloses which resources and which transform plugin a `toiPackage` will use, so the user can review the implementor code before opting in, and warns when the component is unsigned or the executor/transform resources are unpinned. Disclosure SUPPORTS the opt-in above; on its own it is NOT an adequate control for arbitrary host-side execution. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R1) |
| **Optional: executor-does-templating (no host-side transform).** When no `transform` is declared, **ZERO transforms take place**: the user input is validated against the package `configScheme` and then passed through **verbatim** as `/toi/inputs/parameters` — no transform plugin or engine runs host-side, and the user input is NOT template-evaluated (contrast R9). Implementors who want the executor container to be the only place their logic runs pass transform resources under `/toi/inputs` and render inside the container. The plugin path and this no-transform path **coexist**. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R4) |
| **vs v1:** authorship NO CHANGE (implementor-controlled in both; user input is a template in both — see R9); location NO CHANGE (host-side, pre-container in both); blast radius POTENTIAL INCREASE (a v2 transform plugin could embed a general engine vs spiff's bounded DSL) — a function of which plugin the implementor ships, bounded by explicit opt-in + allow-list (R11), disclosure (R1), and integrity (T12). | See Residual Risks TOI-R1; [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R9) |

### T10: Credential Placement by the Implementor

**Goal**: Make explicit that the implementor — not the user — selects which credentials
resolve and where they are placed in executor inputs, and keep that selection reviewable.

| Mitigation | Evidence |
|------------|----------|
| 📜 **V1 BASELINE (descriptive — not a v2 mitigation):** the package's credential requests, `credentialMapping`, and the implementor's `parameterMapping` (via `getCredentials`) decide which user credentials resolve and where they are written. The user supplies the credentials file; the implementor's package decides the mapping. (This refutes the review premise that "in v1 the user had to map each credential themselves" — mapping was implementor-driven in v1.) | v1 `api/ocm/tools/toi/install/credentials.go` (`GetCredentials`), `install/action.go`, `install/functions.go` |
| **v2:** credential selection/placement is driven by the transform spec and the plugin's `GetIdentity(spec)`, resolved against OCM's credential graph; OCM performs all resolution/authentication and passes resolved values to the plugin (the plugin does no fetch/auth of its own). | [ADR-0002](./0002_credentials.md); ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R2, R6) |
| **Reviewability:** because credential selection is declared in the (signable) `toiPackage`/transform spec and the plugin identity, `ocm describe` can surface which credentials a package requests, so the user reviews the mapping before supplying secrets. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R1) |
| **vs v1:** NO MATERIAL CHANGE. The implementor drove credential selection/placement in v1 too; `GetIdentity` makes it explicit but does not shift control from user to implementor. | — |

### T11: Secret-Bearing Inputs and Outputs on the Host Filesystem

**Goal**: Limit exposure of secrets that are necessarily materialized on the host before they
enter, and after they leave, the executor container.

| Mitigation | Evidence |
|------------|----------|
| 📜 **V1 BASELINE (descriptive — not a v2 mitigation):** `setupFiles` marshals processed parameters and the credential-carrying `ocmconfig`, and writes the whole CV as a CTF, to a host **temp filesystem cleaned via a finalizer**; these become `/toi/inputs/*`. Inputs enter the container by copy from host-resident content. | v1 `api/ocm/tools/toi/install/action.go` (`setupFiles`, `osfs.NewTempFileSystem`, `finalize.With(vfs.Cleanup)`); `drivers/docker/driver.go` |
| **Defined output/secret file hygiene (default-secure).** Materialized inputs and transform output use restrictive permissions by default — files `0600`, directories `0700` — with defined ownership and guaranteed cleanup on every exit path. A warned opt-out flag relaxes output-directory permissions (mirrors the `InsecureSkipVerify` default-secure + runtime-warning pattern). | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R7) |
| **Stream secret-bearing inputs via named pipes (reduce files-at-rest).** The core streams the secret-bearing `parameters` through a Unix named pipe (`unixNamedPipe` location, already supported by the plugin location IO) on the core↔plugin leg, and through `docker`/`podman cp -` (tar stream on STDIN into a created/stopped container) on the core→container leg — so plaintext credentials need never land in a host file at rest. This is how the OCM core handles these inputs; it is **not an opt-in** — the only thing that varies per package is WHICH input resources the implementor declares the transform needs, not whether they are streamed. (Reduces files-at-rest exposure, not in-memory/kernel-buffer exposure. On platforms without Unix named pipes the core falls back to a `0600` local file — a platform fallback, not a user option. Requires a tar envelope, as `cp -` DEST must be a directory, and deterministic FIFO/goroutine teardown.) | `bindings/go/plugin/manager/types/types.go` (`LocationTypeUnixNamedPipe`); `bindings/go/cli/internal/plugin/builtin/location/location_blob_io.go`; ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R8) |
| Executor output files (e.g. a generated kubeconfig) may contain secrets and are copied back to the host, then written to the user's filesystem under the hygiene rules above. The package enumerates these outputs and the implementor can flag which are sensitive, which `describe` discloses and which drives stricter hygiene. | v1 `drivers/docker/driver.go` (`fetchOutputs`); ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R1, R7, R10) |
| **vs v1:** NO CHANGE in principle (v1 also held secrets on the host temp fs and copied host-resident content). v2 DELTA: hygiene is now **explicitly specified** (above) rather than implicit, and named-pipe streaming can shrink the files-at-rest window below v1's. | See Residual Risks TOI-R2 |

### T12: Unverified Executor Image / Component Version Before Execution

**Goal**: Ensure the implementor code that runs with the user's resolved credentials is the
intended, unmodified code, and let the user set the integrity bar.

| Mitigation | Evidence |
|------------|----------|
| 📜 **V1 BASELINE (descriptive — not a v2 mitigation; weak):** `validateImageDigest` checks a pinned digest ONLY when the package sets one; otherwise no-op. No mandatory signature/CV verification gates execution. | v1 `api/ocm/tools/toi/drivers/docker/driver.go` (`validateImageDigest`) |
| **Integrity hierarchy — signature verification is primary and SUBSUMES image pinning.** The OCM signature is computed over the normalized descriptor, which **includes each resource's `digest`** (and excludes `access`). So a verified signature already pins the executor image's content — whether or not the `toiPackage` reference carries an `@sha256:` digest. `verify component-version` resolves the tag once and pins the reference to the verified OCI digest for the run. Requiring a pinned reference ON TOP of a passing verification is therefore redundant. | [ADR-0006](./0006_component_constructors.md) ("a digest is included in component version signatures"); [ADR-0016](./0016_ownership_annotations.md) (normalisation includes resource digest, excludes access); [ADR-0008](./0008_signing_verification.md); `bindings/go/signing/digest.go` (`IsSafelyDigestible`, `VerifyDigestMatchesDescriptor`) |
| **User-selectable integrity bar (default-secure).** `ocm bootstrap` verifies the component version by default before running an executor with credentials; a warned opt-out is required to run unverified. When the component is unsigned/unverifiable, a pinned executor-image digest is **required as the fallback** integrity check. The two are tiers of one control (verified signature > pinned reference > unsigned+unpinned), NOT two orthogonal flags; do not additionally fail on an unpinned reference when verification passes. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R3) |
| **Disclosure of integrity state.** `ocm describe` warns when the component version is unsigned/unverifiable, the executor image reference is unpinned, or a referenced transform plugin resource is unpinned — so the user sees the integrity posture before running. | ADR 0035+N (forthcoming, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467)); [Requirements for ADR 0035+N](#requirements-for-adr-0035n--bringing-toi-tiny-ocm-installer-to-ocm-v2) (R1) |
| **vs v1:** IMPROVEMENT. v1 pinned only if the package opted in and never required verification; v2 makes verification the default bar and reuses OCM's existing signing machinery rather than a bespoke check. | See Residual Risks TOI-R3 |

## Residual Risks

TOI-specific residual risks, in the main assurance case's `Risk / Description / Current
Status` format. (The main case's existing residual risks — plugin binary integrity at
discovery, unencrypted plugin IPC, etc. — still apply and are **⭐ COPIED** by reference.)

| Risk | Description | Current Status |
|------|-------------|----------------|
| TOI-R1: Transform-plugin blast radius | A v2 `toi_config_transform` plugin could embed a general templating/scripting engine with file/env/exec access, exceeding v1 spiff's bounded DSL. It runs as a host process with the user's privileges (process isolation only), exactly like every other OCM plugin. | Inherits the plugin system's posture (T8) — NOT a TOI-specific isolation regression. The TOI-specific delta is that the plugin runs **implicitly**, so TOI gates it behind an explicit opt-in + a configuration allow-list of bootstrap-permitted plugins (R11, the bare minimum), supported by disclosure (R1) and integrity (R3), and avoidable via the no-transform / executor-does-templating path (R4). The OCM core is EXPECTED to provide a general plugin-privilege opt-in model (up to container isolation) that TOI will consume; designing that mechanism is out of scope for this ADR. |
| TOI-R2: Host-resident secrets | Rendered params, inline-credential `ocmconfig`, the CTF, and output files are materialized on the host. | Addressed by explicit file hygiene defaults + cleanup (R7) and by named-pipe streaming of secret-bearing inputs, which the core always does (R8). Residual: secrets still transit process memory / kernel buffers (not files) — inherent, same as v1. |
| TOI-R3: Integrity before execution | Running an executor with credentials against unverified/unpinned code. | Addressed by verify-by-default with the signature-subsumes-pinning hierarchy and unsigned-fallback pinning (R3); disclosed by describe (R1). Residual: a user may opt out (warned). |
| TOI-R4: Failed-run residue on the host | Keeping v1's "leave container on failure" behavior leaves the container and its copied-in secret inputs on the host. | Make it opt-in and documented, consistent with v1's `CLEANUP_CONTAINERS` (R7). |

## Summary of v1 → v2 Deltas

- **Unchanged (TOI invariants):** implementor controls templates/transform (T9) and
  credential selection/placement (T10); templating runs host-side pre-container (T9);
  secrets are host-resident and inputs copied from the host (T11).
- **Improvements in v2:** verification is the default integrity bar and reuses OCM signing,
  with signature subsuming image pinning (T12); file hygiene is explicitly specified (T11);
  the container client is leaner (exec `docker`/`podman`, no in-process moby) with
  direct-exec argv (no `sh -c`) narrowing shell-injection surface; disclosure via describe
  (T9/T10/T12).
- **New v2 control:** because the transform plugin would run **implicitly** (named by the
  component, not explicitly installed by the user), v2 gates it behind an explicit opt-in plus
  a configuration allow-list of plugins permitted to perform bootstrapping (R11). This is the
  bare minimum; the OCM core is expected to grow a general plugin-privilege opt-in model (up to
  container isolation) that TOI consumes.
- **Potential increase:** transform-engine blast radius MAY exceed spiff's if an implementor
  ships a powerful engine (TOI-R1) — a plugin-system-wide property, bounded by the opt-in +
  allow-list (R11), review + integrity, and avoidable via the no-transform /
  executor-does-templating path.

## Requirements for ADR 0035+N — "Bringing TOI (Tiny OCM Installer) to OCM v2"

This section enumerates the concrete obligations that the forthcoming implementation ADR
(**ADR 0035+N**, [PR #4467](https://github.com/open-component-model/open-component-model/pull/4467))
and its code MUST satisfy to realize the mitigations above. It is written to be **paste-ready**
into ADR 0035+N once that document is authored. Each requirement notes the threat(s) it serves
and the PR #4467 review concern(s) it closes.

### R1 — Disclosure via `describe` (serves T9, T10, T12; closes review #3 visibility, #5)

`ocm describe` of a `toiPackage` MUST surface, for user review BEFORE any execution:

- the actions and, per action, the executor image reference and any `toi_config_transform`
  plugin/transform resource the package will use;
- the credential requests the package/transform declares (which credentials will be resolved
  and, where expressible, where they are placed);
- the set of additional resources the package references;
- **the files the bootstrapping logic will output** — enumerated from the package's executor
  `outputs` stanza (each `outputs` entry maps an output label to an executor output name;
  e.g. our `toiPackage.yaml` lists `kubeconfig-mcp`, `project.yaml`, `mcp.yaml`, etc.) — and,
  for each, **whether the implementor flagged it as containing secret/sensitive data** (see R10).

`describe` MUST emit non-fatal **warnings** when: the component version is unsigned or not
verifiable; the executor image reference is not pinned to a digest; or a referenced transform
plugin resource is not pinned. Warnings are advisory (describe is read-only) and exist so the
user can make an informed decision before `bootstrap`.

### R2 — Host-side credential resolution; plugin does no fetch/auth (serves T10)

OCM MUST resolve all credentials through the credential graph host-side and pass resolved
values to the transform plugin and/or into `/toi/inputs`. The transform plugin MUST NOT fetch
or authenticate inputs itself; `GetIdentity(spec)` declares what it needs, OCM supplies it.
Credential selection/placement remains implementor-declared (via the transform spec), matching
v1 semantics — this is NOT a user-vs-implementor trust shift.

### R3 — Verification as the default integrity bar; signature subsumes pinning (serves T12; closes review #5)

`ocm bootstrap` MUST, by default, verify the component version before running an executor with
credentials. The control is a **single tiered integrity gate**, not two orthogonal options:

1. **Verified signature (strong):** because the OCM signature covers the normalized
   descriptor, which includes each resource's `digest`, a passing verification already pins
   the executor image's content. When verification passes, OCM MUST run the executor at the
   verified digest and MUST NOT additionally fail on an unpinned `toiPackage` reference
   (pinning would be redundant).
2. **Pinned reference (fallback):** when the component is unsigned/unverifiable, OCM MUST
   require the executor image (and any transform plugin resource) to be pinned to a digest as
   the fallback integrity check.
3. **Opt-out:** running fully unverified AND unpinned MUST require an explicit flag and MUST
   emit a runtime warning (mirroring the `InsecureSkipVerify` default-secure + warn pattern).

Implementation MUST reuse OCM's existing verification machinery
([ADR-0008](./0008_signing_verification.md), `IsSafelyDigestible`,
`VerifyDigestMatchesDescriptor`, `verify component-version` tag-to-digest pinning) rather than
a bespoke check.

### R4 — No-transform / executor-does-templating path (serves T9; closes review #6)

The design MUST retain the no-transform path: when a `toiPackage` declares no `transform`,
**ZERO transforms take place**. The user input MUST be validated against the package
`configScheme` and then passed through **verbatim** as `/toi/inputs/parameters`: no transform
plugin or engine is invoked, and the user input MUST NOT be template-evaluated (this is the
case where R9's user-input-as-template concern does not arise). Implementors who want the
executor container to be the only place their logic runs MUST be able to ship transform
resources under `/toi/inputs` and render inside the container. The plugin path and this
no-transform path MUST coexist; neither is mandatory. This directly provides the reviewer's suggested "let the executor image do it" option without
removing the plugin contract for those who want host-side templating.

### R9 — User input is a template, evaluated host-side (serves T9, T10)

As in v1, user-supplied parameters are not inert data: they are merged into the transform as
a template and evaluated host-side (v1 merges them into the spiff cascade as a stub). v2
preserves this behavior. Accordingly:

- user content MUST be JSON-schema validated (against the package `configScheme`) before
  and/or after evaluation, bounding what the user can express;
- the transform contract MUST treat evaluating user input as part of the
  implementor-selected transform's behavior (the implementor ships the engine that decides
  how user content is interpreted), so the trust attribution matches T9/T10: the implementor
  controls the engine, the user controls the (validated, evaluated) parameter content;
- `ocm describe` SHOULD make it discoverable that a package evaluates user input as a
  template (so the user understands their parameters are more than data).

This keeps the threat model's "who controls which input" boundary accurate: both the
implementor (templates/transform) and the user (parameters-as-template) feed the host-side
engine.

### R10 — Implementor declares which output files are secret/sensitive (serves T11, T12; closes review #3)

A `toiPackage` already **enumerates** the files an action produces in its executor `outputs`
stanza (output label -> executor output name). The implementation MUST let the implementor
additionally **flag which of those outputs contain secret/sensitive data** (e.g. a generated
kubeconfig). The exact spelling is for ADR 0035+N, but the flag MUST be expressible per
output entry in the package definition and MUST be covered by the signature (i.e. part of the
signed descriptor), so it cannot be silently altered.

OCM MUST use this flag to:

- **disclose** it via `ocm describe` (R1): the user is told not only which files will be
  written but which are expected to carry secrets, so they can place/handle the output
  directory accordingly;
- **apply stricter hygiene** (R7) to flagged outputs: restrictive permissions and guaranteed
  cleanup are mandatory for sensitive outputs, and the relax opt-out MUST NOT apply to them
  (or MUST warn more loudly).

Absence of a flag MUST default to the safe assumption for permissions/cleanup (treat as
potentially sensitive) rather than world-readable; the flag is an implementor aid for
disclosure and for relaxing hygiene on outputs known to be non-sensitive, not a precondition
for protecting secrets.

### R6 — Preserve the `/toi` executor ABI verbatim (serves T10, T11)

The implementation MUST preserve the stable executor-facing ABI: inputs under
`/toi/inputs/{config,ocmconfig,ocmrepo,parameters}` and outputs under `/toi/outputs/*`, each
written only when applicable. This keeps existing executor images working and localizes any
credential-placement coupling to the `parameters` stream.

### R7 — Output/secret file hygiene, default-secure (serves T11, TOI-R4; closes review #3, #4-outputs)

The implementation MUST define and enforce:

- **Permissions:** materialized inputs and transform output are created with files `0600` and
  containing directories `0700` by default (`CopyBlobToOSPath` already writes `0600` files;
  the directory mode and the overall contract MUST be explicit).
- **Ownership:** documented; note that `docker`/`podman cp` sets container-side files to the
  container user by default (`--archive`/`-a` preserves source ownership) — state the chosen
  behavior.
- **Cleanup:** materialized secret-bearing inputs are removed on ALL exit paths (success,
  error, panic), matching or exceeding v1's finalizer-cleaned temp filesystem.
- **Relax opt-out:** a flag (working name, e.g. `--allow-world-readable-output`) MAY relax
  output-directory permissions; using it MUST emit a runtime warning. It MUST NOT relax
  permissions on outputs the implementor flagged as sensitive (R10), or MUST warn more loudly
  for them.
- **Failed-run residue:** any "leave container on failure" behavior MUST be opt-in and
  documented, consistent with v1's `CLEANUP_CONTAINERS`.

### R8 — Stream secret-bearing inputs via named pipes to reduce files-at-rest (serves T11)

The core MUST stream the secret-bearing `parameters` so plaintext credentials never land in
a host file at rest. This is core behavior, not a per-run option; the only per-package
variation is which input resources the implementor declares the transform needs:

- **Core↔plugin:** pass a Unix named pipe to the transform plugin using the existing
  `types.LocationTypeUnixNamedPipe` location type (already handled by the builtin plugin
  location IO), with a goroutine per exchanged resource and `O_NONBLOCK` reads.
- **Core→container:** a goroutine reads the plugin's output pipe, wraps the bytes as a
  single-entry tar, and writes that tar to the STDIN of `docker cp - <container>:/toi/inputs`
  (equivalently `podman cp -`); both runtimes accept a tar stream on STDIN into a
  created/stopped container (official docs), and the straw-man op-set already creates the
  container before input staging, so no reordering is needed.

Constraints the implementation MUST honor: `cp -` requires the destination to be a directory
(hence the in-memory tar envelope); on platforms without Unix named pipes the core MUST fall
back to a `0600` local file (a platform fallback, not a user option); FIFOs are
single-reader/single-use (a file is required if an input is read more than once); and all FIFOs and goroutines MUST be torn down
deterministically on every exit path. This reduces files-at-rest exposure only — secrets
still transit process memory and kernel pipe buffers.

### R11 — Opt-in and privilege gating for the TOI transform plugin (serves T9, T8; captures the 2026-12-04 design meeting)

Unlike an ordinary OCM plugin, which the user **explicitly** chooses to install, a TOI
transform plugin is named by the component version and would otherwise be executed
**implicitly** when the user runs `ocm bootstrap`. Because that execution is implied rather
than user-chosen, TOI MUST NOT run it silently. This requirement adopts the alert-then-opt-in
model (the "app asks for the permissions it needs" posture) over the "an installer assumes all
of the user's privileges" posture.

1. **Opt-in requirement.** Before a TOI transform plugin is loaded or executed, the user MUST
   explicitly opt in to running it. `bootstrap` MUST NOT execute an implied transform plugin
   without that opt-in.
2. **Bare minimum — configuration allow-list.** The OCM configuration MUST be able to state
   which plugins are permitted to perform bootstrapping. A transform plugin that is not on the
   allow-list MUST be refused, even if the component names it. This is the minimum acceptable
   control; doing nothing (silent implicit execution) is explicitly rejected.
3. **Expectation on OCM core.** A plugin privilege system is **plugin-system-wide**, not
   TOI-specific — the absence of one is a property of the whole plugin framework, and if
   solved it should be solved for all plugins, not only those used by TOI. TOI therefore does
   not invent its own isolation mechanism; it records the EXPECTATION that OCM core will
   provide a model by which the user opts in to granting a plugin the privileges it needs. The
   available options form a spectrum, from the allow-list above (bare minimum) through to
   running the plugin under container isolation with fine-grained, user-granted privileges
   (most secure). The concrete mechanism is to be designed separately; this ADR only requires
   that TOI consume it once it exists and apply the opt-in + allow-list in the interim.

These obligations do not shift the templating design (the transform path and the no-transform
path of R4 are unchanged); they gate WHETHER and under WHAT privileges an implied transform
plugin may run.

## References

- [OCM Security Assurance Case](../security/assurance-case.md)
- [Secure Design — Plugin Isolation](../security/secure-design.md#plugin-isolation)
- [ADR 0035+N: Bringing TOI (Tiny OCM Installer) to OCM v2 (forthcoming)](https://github.com/open-component-model/open-component-model/pull/4467)
- [ADR-0001: Plugin System](./0001_plugins.md)
- [ADR-0002: Credential System](./0002_credentials.md)
- [ADR-0006: Component Constructors](./0006_component_constructors.md)
- [ADR-0008: Signing and Verification](./0008_signing_verification.md)
- [ADR-0016: Ownership Annotations](./0016_ownership_annotations.md)
- [OCM-Project Issue 839](https://github.com/open-component-model/ocm-project/issues/839)
