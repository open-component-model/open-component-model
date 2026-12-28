# Contributing to OCM

This document helps you get started with contributing to the
[open-component-model](https://github.com/open-component-model/open-component-model) mono-repo.

For the general contribution process (fork-and-pull workflow, commit requirements, code of conduct, and more), see the
[central contributing guide](https://ocm.software/community/contributing/) on the project website.

## Prerequisites

- **Go 1.26+**
- **[Task](https://taskfile.dev/)** - runs all build, test, and lint commands
- **Docker** - required for integration tests and container builds

## Project Structure

```text
.
├── .agents/skills/       # Shared LLM skills for contributor workflows
├── bindings/go/          # Go module: core libraries, ocm CLI, Kubernetes controller
├── website/              # Project website (ocm.software)
├── conformance/          # End-to-end conformance scenarios
├── docs/
│   ├── adr/              # Architecture Decision Records
│   ├── community/        # Community and SIG docs
│   └── steering/         # Governance
├── Taskfile.yml          # Root build automation
├── golangci.yml          # Shared linter configuration
└── .env                  # Shared tool versions
```

Each area has its own contributing guide with area-specific setup, testing conventions, and development workflows:

| Area | Guide | Summary |
|------|-------|---------|
| Go library | [`bindings/go/CONTRIBUTING.md`](bindings/go/CONTRIBUTING.md) | Module structure, testify conventions, integration tests |
| CLI | [`bindings/go/cli/CONTRIBUTING.md`](bindings/go/cli/CONTRIBUTING.md) | Building, testing, documentation generation |
| Kubernetes controller | [`bindings/go/kubernetes/controller/CONTRIBUTING.md`](bindings/go/kubernetes/controller/CONTRIBUTING.md) | Ginkgo tests, envtest, CRD generation, Helm chart |
| Website | [`website/CONTRIBUTING.md`](website/CONTRIBUTING.md) | Local dev setup, Diataxis framework, content templates |

## Common Tasks

All build automation is managed through [Task](https://taskfile.dev/). Run commands from the repository root:

```bash
# List all available tasks
task --list

# Build CLI and controller
task

# Run all unit tests across every module
task test

# Run all integration tests (requires Docker)
task test/integration

# Run code generators (types, JSON schemas, deepcopy, CRDs, CLI docs)
task generate

# Lint all Go modules
task tools:lint

# Lint with auto-fix
task tools:lint -- --fix

# Lint all Markdown files
task tools:markdownlint

# Initialize the Go workspace (first time setup)
task init/go.work

# Run go mod tidy on all modules
task tidy
```

## Go Versions

`bindings/go/go.mod` has two directives:

| Directive   | Value      | Meaning                                                                                                      |
|-------------|------------|--------------------------------------------------------------------------------------------------------------|
| `go`        | `1.xx.0`   | The **minimum** Go a consumer needs to build against this module. Usually, a minor with 0 for patch          |
| `toolchain` | `go1.xx.5` | The Go version **open-component-model** uses for builds, testing and scanning. Usually, specific with patch. |

deps (the dependency bot, see `.github/workflows/deps.yml`) bumps `toolchain` on every Go release, along with the
`golang` container images, etc. Since `setup-go` already
references the go.mod files, it should automatically get the right version. It never bumps the `go` directive in the go
mod files. That is only increased if we require or would like to use some new go version ability.

This directive CANNOT be below the HIGHEST directive compared to all dependencies:

```bash
cd bindings/go && go list -m -f '{{.GoVersion}} {{.Path}}' all | sort -V | tail -5
```

## Linting

A single `golangci.yml` at the repository root configures linting for all Go modules. The `task tools:lint` command
runs `golangci-lint` concurrently across every module using this shared configuration. Always use the task command
rather than running `golangci-lint` directly to ensure you use the correct version and config.

## Code Generation

Several types of code are generated from source:

| Generator | Task | What it produces |
|-----------|------|------------------|
| ocmtypegen | `bindings/go/generator:ocmtypegen/generate` | OCM type system code |
| jsonschemagen | `bindings/go/generator:jsonschemagen/generate` | JSON schema definitions |
| deepcopy-gen | `tools:deepcopy-gen/generate-deepcopy` | Kubernetes-style DeepCopy methods |
| controller-gen | `bindings/go/kubernetes/controller:manifests` | CRD, RBAC, and webhook manifests |
| controller-gen | `bindings/go/kubernetes/controller:generate` | Go deepcopy and runtime.Object implementations |
| CLI docs | `bindings/go/cli:generate/docs` | CLI reference documentation |

Run `task generate` to execute all generators at once. If you change types, schemas, CRDs, or CLI commands, run this
before committing.

## Shared LLM Skills

Reusable workflow instructions for LLM coding assistants live in [`.agents/skills/`](.agents/skills/README.md). Most `agentskills.io`-compatible tools pick them up automatically; Claude Code users on macOS/Linux can link them locally with `task init/claude-skills`. See [`.agents/skills/README.md`](.agents/skills/README.md) for format conventions and how to propose or update skills.

## Architecture Decisions

Design decisions are documented in [`docs/adr/`](docs/adr). If you are proposing a significant change, consider writing
an ADR first.

## Questions?

- Check existing issues in the [project](https://github.com/open-component-model/ocm-project/issues) or
  [repository](https://github.com/open-component-model/open-component-model/issues)
- See [how to engage](https://ocm.software/community/) with the community
- Review the [Linux Foundation EU Code of Conduct](https://linuxfoundation.eu/policies/code-of-conduct)
