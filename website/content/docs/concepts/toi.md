---
title: "TOI (Tiny OCM Installer)"
description: "What TOI is and how OCM v2 runs a component's bootstrap actions in a container, with templating delegated to a plugin."
weight: 17
toc: true
hasMermaid: true
---

{{< callout type="note" >}}
TOI support in OCM v2 is **in progress** (see
[ocm-project#839](https://github.com/open-component-model/ocm-project/issues/839)).
The design is captured in ADR `0034_toi_config_transform`. This page describes the
intended v2 model; commands and types are not final.
{{< /callout >}}

## What is TOI?

TOI ("Tiny OCM Installer") is a small bootstrap mechanism on top of OCM. A component
version can carry a `toiPackage` resource that describes one or more **actions** (for
example `setup` or `teardown`), each backed by an **executor** — a container image that
OCM runs with the user's configuration, resolved credentials, and the component's own
content. OCM makes no assumption about what the executor does; it just runs it against a
stable contract and returns any output files.

It lets a provider ship self-contained bootstrap logic (everything baked into the
executor image, so users need no extra tools), while users discover, configure, and
invoke those actions through the OCM CLI.

## Why does it exist?

- **Minimize operator burden:** one command runs a provider-authored action; required
  tools and logic live in the executor image, not on the operator's machine.
- **Discoverable and validated:** the package carries a human-readable description,
  exemplar config/credential files, and a JSON schema the CLI validates input against.
- **Portable and signed:** the executor image and its inputs travel as OCM resources, so
  they flow through normal transfer/registry mechanisms and integrity checks.

## How it works

```mermaid
flowchart TD
    CV[Component version: toiPackage + resources] --> CLI[ocm bootstrap]
    U[User: parameters + credentials] --> CLI
    CLI -->|validate against schema| CLI
    CLI -->|resolve credentials| CR[Credential graph]
    CLI -->|transform declared?| D{transform?}
    D -->|no| RAW[parameters = raw validated input]
    D -->|yes| TP[toi_config_transform plugin]
    TP --> PARAMS[parameters]
    RAW --> PARAMS
    CLI --> ABI[Assemble /toi/inputs]
    PARAMS --> ABI
    ABI --> EX[Container exec driver: docker/podman CLI]
    EX --> OUT[/toi/outputs returned to user/]
```

The CLI validates user input against the package schema, resolves credentials, prepares
the executor inputs, runs the executor image, and returns declared outputs.

### The `/toi` executor ABI

The executor image is built against a fixed contract. Inputs are staged under
`/toi/inputs/` and outputs are read from `/toi/outputs/`:

| Path | Content |
| ---- | ------- |
| `/toi/inputs/config` | The executor's static config (what to install). |
| `/toi/inputs/ocmconfig` | An ocmconfig file with credentials inline, extractable without a live OCM runtime. |
| `/toi/inputs/ocmrepo` | A CTF archive of the complete component version (for OCM/CTF-aware images). |
| `/toi/inputs/parameters` | The user configuration after processing (transform output, or raw validated input). |
| `/toi/outputs/*` | Labeled files the executor produces; the CLI returns the declared ones. |

This contract is preserved from OCM v1 so existing executor images keep working.

### Templating via a transform plugin

In v2 the CLI does not own a templating language. When an executor needs to transform
user input (for example, map it into executor-specific parameters or inject credential
values), it declares a typed `transform` specification. OCM resolves every input from the
component version and **materializes it to a local file** (using OCM's credentials), then
selects a `toi_config_transform` **plugin** by the spec type and hands it those local
files — the user input, the transform resources, and optionally the package — each paired
with resource metadata so the plugin can tell them apart. The plugin reads local files and
writes a local file; it does **no fetching or authentication of inputs**. Its output
becomes `/toi/inputs/parameters`.

{{< callout type="note" >}}
Inputs and outputs cross the plugin boundary as **local-file locations**, not in-memory
content. OCM does all resolution and authentication; the plugin only reads and writes
local files. This keeps large resources off the heap and keeps test stubs on the same
mechanism as production code.
{{< /callout >}}

If no transform is declared, the raw (schema-validated) user input becomes `parameters`
directly — no plugin needed. This suits executor images that already contain the OCM CLI
and resolve credentials from `/toi/inputs/ocmconfig` themselves.

### Container execution

OCM runs the executor by invoking the container CLI (`docker` by default, resolved on
`PATH`; overridable to `podman` or any docker-argument-compatible executable, including a
shell script). Inputs are copied in and outputs copied out via the container CLI's `cp`,
which — unlike `kubectl cp` — requires no `tar` inside the image. The container's
standard output and error stream live to the console for troubleshooting.

{{< callout type="note" >}}
The OCM CLI does **not** embed a container runtime API client. Execution is a child
process running `docker`/`podman`, keeping the CLI's dependency and CVE surface small.
{{< /callout >}}

## Key properties

| Property | Description |
| -------- | ----------- |
| **Stable executor ABI** | `/toi/inputs/*` and `/toi/outputs/*` are fixed, so executor images are portable across OCM versions. |
| **Pluggable templating** | Any templating engine, shipped as a `toi_config_transform` plugin; the common case needs none. |
| **Runtime-agnostic execution** | `docker`/`podman`/shim selected by PATH or flag; no runtime API client in the CLI. |
| **Schema-validated input** | User configuration is validated against the package's JSON schema before use. |

## Relationship to other concepts

- **[Plugin System]({{< relref "docs/concepts/plugin-system.md" >}})** — TOI templating is
  delivered as an external (or built-in) plugin via the `toi_config_transform` contract;
  plugins are discovered and run exactly as other OCM plugins.
- **[Credential System]({{< relref "docs/concepts/credential-system.md" >}})** — the CLI
  resolves credentials through the credential graph and passes them to the transform
  and/or into the executor inputs.

## When to use it

- Use **TOI** when a component should carry runnable bootstrap actions that an operator
  invokes with a single command, without assembling tools themselves.
- It becomes relevant when you need discoverable, schema-validated, credential-aware
  installation steps packaged alongside the artifacts they operate on.
- You can ignore it if deployment is handled by the
  [OCM controllers]({{< relref "docs/concepts/ocm-controllers.md" >}}) instead.

## Related documentation

- [Concept: Plugin System]({{< relref "docs/concepts/plugin-system.md" >}})
- [Key Differences Between OCM v1 and v2]({{< relref "docs/changelog/differences-v1-v2.md" >}})

