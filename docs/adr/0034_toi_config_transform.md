# Bringing TOI (Tiny OCM Installer) to OCM v2

* **Status**: proposed
* **Deciders**: OCM maintainers (TBD)
* **Date**: 2026-12-01

**Technical Story:** OCM v1 ships TOI ("Tiny OCM Installer"), a bootstrap mechanism
(`ocm bootstrap`, `toiPackage` resources) that runs an executor image against a
component version with user configuration and credentials. OCM v2 has no equivalent
([ocm-project#839](https://github.com/open-component-model/ocm-project/issues/839)).
This ADR is a **straw-man** for bringing TOI forward to v2 in a way that fits the v2
architecture and the team's two stated constraints: (1) no dependency on spiff++, and
(2) keep the CLI lean / minimize its CVE surface.

> **NOTE:** This is a discussion starter, not a finalized decision. Several points are
> explicitly left open for the team (CLI grammar, the exact transform-plugin contract
> shape). The intent is a concrete artifact to refine together.

## Context and Problem Statement

TOI in v1 provides, at a high level:

- A way for users to **discover** a component's bootstrap support and its actions
  (`ocm describe`), fetch exemplar config/credential files and a config schema
  (`ocm bootstrap configuration`), and **invoke** actions (`ocm bootstrap package`).
- A framework for **implementors** to describe actions, map them to an executor
  (a container image), template/mutate user input, resolve credentials, and extract
  outputs.
- A stable **executor ABI**: inputs mounted under `/toi/inputs/` and outputs read back
  from `/toi/outputs/`. Executor images rely on this contract and must keep working.

Two parts of the v1 implementation conflict with v2's goals:

1. **Templating is spiff++.** v1 uses `mandelsoft/spiff` for `configTemplate`,
   `parameterMapping` (incl. the `getCredentials`/`hasCredentials` functions) and
   template libraries. v2 has **zero** spiff and the team does not want to add it.
2. **Container execution pulls in the Docker/moby client.** v1's docker driver imports
   `moby/moby/client` and `docker/cli/cli/command`. `moby/moby` is the engine/server
   codebase; importing its client drags the whole module — and its (largely server-side)
   CVE stream — into the CLI. v2 core deliberately does **not** carry this today.

## Decision Drivers

* No spiff++ dependency in the CLI.
* Keep the CLI lean; minimize CVE surface (no moby client in core).
* Preserve the critical v1 TOI functionality (discover / configure / invoke, schema
  validation, credential resolution, outputs).
* **Preserve the `/toi` executor ABI verbatim** so existing executor images keep working.
* Give implementors more power, not less (any templating language, any runtime).
* Use v2 idioms (data-oriented `descriptor`/`repository`/`blob` APIs; the plugin system;
  verb-first CLI grammar). Do **not** carry forward abandoned v1 CLI styles.

## Considered Options

* **Option 1 — Port v1 as-is.** Bring spiff++ and the moby client into v2 core.
* **Option 2 — Replace spiff with a reduced in-core templater** + move credential
  injection into Go.
* **Option 3 — Move templating out of core into a new `toi_config_transform` plugin
  contract; keep execution as a lean built-in exec driver.** (Chosen.)

## Decision Outcome

Chosen: **Option 3**.

The CLI core keeps only: resource access, JSON-schema validation, credential
resolution, the `/toi` ABI assembly, and a lean built-in container-execution driver. All
templating/mutation of configuration is delegated to an external plugin via a new
`toi_config_transform` contract. Container execution shells out to the `docker`/`podman`
CLI rather than importing a runtime API client.

Justification:

* Removes spiff++ from the CLI entirely (templating lives in a plugin, in any language).
* Keeps the moby client out of core (execution is a stdlib `os/exec` call to the
  container CLI); minimizes CVE surface.
* Preserves the `/toi` ABI verbatim, so existing executor images keep working.
* Gives implementors more power: any templating engine, versioned and shipped
  independently as a plugin; any container runtime via a configurable executable.
* A **no-transform path** keeps the common case plugin-free (see below).

### Option 3

#### Description

Evolve the `toiPackage` resource so the CLI no longer owns templating. An executor may
declare an optional, typed `transform` specification plus the component-local resources
the transform needs. When present, the CLI **resolves every input from the component
version and materializes it to a local file** (using OCM's credentials), then calls a
`toi_config_transform` plugin selected by the transform spec's `runtime.Type`, passing
local-file locations (user input, transform resources, optionally the package) each
paired with resource metadata, plus any credentials the transform itself needs; the
plugin reads the local files and writes a local file that becomes `/toi/inputs/parameters`.
The plugin does **no fetching or authentication of inputs** — that is OCM's job.

When **no** `transform` is declared, the raw user input (after JSON-schema validation)
becomes `/toi/inputs/parameters` directly — **no plugin required**. This covers
executors that resolve credentials themselves (e.g. an image that already contains the
OCM CLI and reads `/toi/inputs/ocmconfig`, filling an in-image template).

#### High-level Architecture

```mermaid
flowchart TD
    U[User: parameters + credentials file] --> CLI
    CV[Component version: toiPackage + resources] --> CLI
    CLI[ocm bootstrap] -->|validate schema| CLI
    CLI -->|resolve credentials| CR[Credential graph]
    CLI -->|transform declared?| D{transform?}
    D -->|no| P[/toi/inputs/parameters = raw user input/]
    D -->|yes| TP[toi_config_transform plugin]
    TP --> P
    CLI --> ABI[Assemble /toi/inputs: config, ocmconfig, ocmrepo, parameters]
    P --> ABI
    ABI --> EX[Container exec driver: docker/podman CLI]
    EX --> OUT[/toi/outputs -> user/]
```

#### Contract

##### The `/toi` executor ABI (preserved verbatim)

Root `/toi`. Inputs under `/toi/inputs/`, outputs under `/toi/outputs/`. Up to four
input files are staged (each only when present):

* `config` — the executor's static config after processing (what to install).
* `ocmconfig` — an ocmconfig file with credentials **inline** (not external
  references) plus forwarded consumers. Extractable by any code that understands the
  format; no live OCM runtime required.
* `ocmrepo` — a CTF (Common Transport Archive) of the complete component version
  (recursive, global access kept). Useful only to images with OCM/CTF-aware tooling.
* `parameters` — the user configuration after all processing (the transform output, or
  raw validated input when no transform). In practice the main place raw credentials
  land, placed by the transform.

Outputs: the executor writes labeled files under `/toi/outputs/`; the package maps them;
the CLI validates requested outputs against the outputs the package's inline executor
entry declares, and returns
them to the user. **These paths/names are a hard compatibility constraint.**

##### New plugin contract: `toi_config_transform`

A new plugin capability type, modeled on the existing contracts (typed spec +
credentials + location-based I/O, as in `blobtransformer`/`input`), but with
**multiple** input locations, which `blobtransformer` (single location) does not fit.

* **Selection**: by the `runtime.Type` of the transform `Specification` — the plugin's
  capability declares `SupportedTransformSpecTypes`. No plugin-by-resource-ref.
* **Request**: the typed `Specification`; the inputs as `TransformInput`s — each a
  `types.Location` **of kind `localFile`** paired with resource metadata (`Identity` +
  `ResourceType`) so the plugin can tell them apart — for the user input, the N
  `transformResources`, and optionally the package; plus `credentials runtime.Typed`.
  **OCM resolves and materializes every input to a local file BEFORE the call** (using
  OCM's credentials); the plugin never fetches or authenticates to a content source.
  `credentials` are for the transform's own needs (e.g. calling a templating service),
  NOT for fetching inputs. An `IdentityProvider.GetIdentity` lets the manager resolve
  those plugin credentials.
* **Response**: an output `types.Location` (also `localFile`) whose content becomes
  `/toi/inputs/parameters`.
* **Consistency**: `types.Location` is used uniformly across the contract for both
  built-in and external transforms, and is stipulated to be `localFile`. This keeps large
  or numerous resource blobs on disk (no in-memory pressure) and keeps stub/test code on
  the same mechanism as production code.
* **Built-in vs external**: a transform type MAY ship built-in (e.g. a trivial
  pass-through/merge) or as an external plugin, via the same contract.
* **Optional `validate` (not built for the straw-man)**: the contract COULD later
  include a `validate` method so the plugin — the only component that understands its
  templating language — can check that its transform resources are well-formed. This is
  explicitly deemed not necessary for now (the package author controls both the
  resources and the package; malformed templates surface at transform time).

Illustrative (names/shape are a starting point, not locked):

```go
type Executor struct {
    Actions     []string                  `json:"actions,omitempty"`
    ResourceRef *metav1.ResourceReference `json:"resourceRef,omitempty"`
    Transform   *TransformSpec            `json:"transform,omitempty"` // nil => raw input
    Outputs     map[string]string         `json:"outputs,omitempty"`
}

type TransformSpec struct {
    Specification      json.RawMessage            `json:"specification"` // typed; selects plugin
    TransformResources []metav1.ResourceReference `json:"transformResources,omitempty"`
}
```

`PackageSpecification` drops the in-core `configTemplate`/`templateLibraries`; it keeps
`configScheme` (CLI-side validation) and the credentials request.

##### Resource model and validation

Resource `type` in v2 is an open string (see `descriptor/v2` and `constructor/spec/v1`:
`Type string`) — there is no closed enum or type-registry validation. `toiPackage`
follows the existing `ocmPlugin` precedent: a feature-specific resource type that a
command matches on, needing no core type registration. The `bootstrap` command locates
the package by matching `type == toiPackage`, exactly as `download plugin` matches
`ocmPlugin`.

**`toiPackage` is the ONLY TOI resource type in the component constructor.** There is no
`toiExecutor` constructor resource type. Executors are ALWAYS inline in the package
(`PackageSpecification.Executors`), and an executor's `resourceRef` points directly at
the image resource (`ociImage`) or carries an inline image reference.

Dropping a separate executor resource type does NOT reduce validation. From the inline
executor entries + package the CLI still validates: action→executor routing
(first-match, incl. the `nil`-actions catch-all); declared `outputs` consistency; user
input against the package `configScheme`; image/resource resolution; and credential
requests. The one thing not validated in core is template/scheme correctness — and that
is a consequence of **templating living in the plugin by design**, NOT of the executor
being inline. (If recovered later, it belongs in the optional transform `validate`
above.)

##### Container execution

A built-in **exec driver** shells out to the container CLI via `os/exec` (no moby
client). Operation set (faithful to v1):

1. (pull if policy requires) → `inspect` for repo digests + image `USER`.
2. validate the pinned image digest (integrity gate).
3. create the container (not started); derive the container UID for input ownership.
4. attach/inherit stdio (live logs); stage `/toi/inputs/*` via `cp` (not bind-mount).
5. start; wait for exit (capture code).
6. extract declared `/toi/outputs/*` via `cp` — **always**, even on non-zero exit.
7. remove the container, unless cleanup is disabled (leave-for-troubleshooting).

Runtime selection:

* **Default**: `docker` resolved on `PATH` (so a user's `docker` shim is honored with
  no flag).
* **Override**: `bootstrap` accepts an option (working name `--executor-runtime`) naming
  any executable — `podman`, an absolute path, or a **shell script** — that accepts a
  docker-style argument vector. The driver execs it directly (never via `sh -c`), emits
  a stable minimal docker-style argv for the fixed op-set, and relies on stdio/exit-code
  passthrough. This delegates all runtime-specific adaptation (e.g. rootless podman `cp`
  UID mapping) to the user's executable/shim.

Image requirements: **none** beyond the image itself. `docker cp`/`podman cp` operate on
the container filesystem engine-side and do **not** require `tar` (or a shell) in the
image — unlike `kubectl cp`. docker and podman share the `create`/`cp`/`start`/`wait`/
`rm`/`inspect` surface; the known parity-sensitive area is rootless/userns `cp`
ownership, handled by the driver's UID logic and covered by tests.

An execution **plugin** seam is deliberately **optional**: the configurable-executable
approach already covers docker/podman/shim adaptation, so a plugin is only warranted for
a fundamentally different execution *model* (e.g. run-as-a-Kubernetes-Job).

##### CLI grammar (OPEN — for the team to decide)

v2 uses strict **verb-first** commands, canonical **kebab-case** names with short
**aliases**, one package per command exporting `New()`, context via `PersistentPreRunE`.
v1's flexible/reversible grammar and `toicmds`/option-provider scaffolding are **not**
carried forward. A recommended (not locked) shape:

* `ocm bootstrap component-version {reference} {action}` (alias `cv`) — invoke an action.
* a describe path for the package (reuse `ocm describe` conventions).
* a config-extraction path for exemplar files + schema (align with `ocm get config`).

The exact verbs/nouns are left **open** for the maintainers; only the conventions above
(verb-first, kebab+aliases, no v1 scaffolding) are asserted.

## Pros and Cons of the Options

### Option 1 — Port v1 as-is

Pros:

* Least design effort; preserves v1 authoring (spiff templates) unchanged.

Cons:

* Reintroduces spiff++ — explicitly unwanted.
* Pulls the moby client (and its CVE stream) into the CLI — violates the lean-CLI goal.
* Depends on v1's object-oriented CV/resource APIs that v2 removed; not a drop-in.

### Option 2 — Reduced in-core templater + Go credential injection

Pros:

* No spiff, no plugin machinery; everything stays in one binary.

Cons:

* Re-implements a templating DSL in core — ongoing maintenance + CVE surface in core.
* Changes the authoring contract anyway (our package relies on spiff features), without
  the upside of letting implementors choose their own engine.
* Container execution problem remains unsolved.

### Option 3 — `toi_config_transform` plugin + lean exec driver (chosen)

Pros:

* No spiff and no moby client in core; smallest core dependency/CVE surface.
* Implementors pick any templating engine; ship/version it independently.
* `/toi` ABI preserved; existing executor images keep working.
* No-transform path keeps the common case plugin-free (good for our cd-mcp-setup usage).

Cons:

* Introduces a new public plugin contract (needs team buy-in; blast radius).
* Live log streaming and output extraction cross process boundaries / CLI parsing (for
  the exec driver, mitigated by stdio passthrough and `cp`).
* Two moving parts (transform plugin + exec driver) instead of one monolith.

## Discovery and Distribution

* A `toi_config_transform` plugin is shipped as an `ocmPlugin` resource in a component,
  installed via `ocm download plugin`, discovered from the plugin directory
  (default `~/.config/ocm/plugins`), and selected at runtime by the transform spec type.
  Built-in transforms are compiled in and always available.
* The container-execution driver is built-in (exec-based). The container runtime itself
  (`docker`/`podman`/shim) is provided by the user's environment, selected by PATH or
  `--executor-runtime`.
* CLI reference docs are **generated** (`task generate`) once commands exist; they are
  not hand-authored.

## Conclusion

Option 3 brings TOI to v2 while satisfying both constraints: templating leaves the CLI
(no spiff), and container execution uses the container CLI (no moby client). The `/toi`
ABI is preserved verbatim, the common case needs no plugin, and implementors gain
freedom of templating engine and container runtime. Open points for the team: the exact
`toi_config_transform` request/response Go types, and the CLI command grammar.

