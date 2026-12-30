# Agents Guide — Open Component Model (OCM)

Facts for AI agents working in this repo. If a fact here no longer matches the code, fix it.

## Repository Overview

OCM is a single-module Go monorepo implementing the Open Component Model specification. Two areas matter:

- **`bindings/go/`** — a single Go module: core library packages, the `ocm` CLI (Cobra), and the controller-runtime Kubernetes operator. Package list: `bindings/go/README.md`.
- **`website/`** — Hugo documentation site at <https://ocm.software>. See `website/README.md` and `website/CONTRIBUTING.md`.

Go version: `bindings/go/go.mod`. Build system is **Task**, not Make: <https://taskfile.dev/docs/guide>.

The formal specification OCM implements lives in a separate repo: <https://github.com/open-component-model/ocm-spec>. Treat it as the authoritative source for model semantics (descriptors, signing normalization, CTF/OCI storage).

The CLI and the Go bindings follow semantic versioning from 1.0.0 on: a breaking change to CLI commands and flags, to non-alpha types or to the exported Go API needs a new major version. Alpha types, features marked experimental, `internal/` packages and the controller API (`v1alpha1`) may still change.

## Commands

Discover all tasks: `task -a`. Most used:

```bash
task test                    # all unit tests, every module
task bindings/go:test        # unit tests for one module (append :test to any module path)
task bindings/go:test -- -run TestFoo   # focus (flags after -- pass through)
task test/integration        # all integration tests (needs Docker / external systems)
task generate                # run all code generators (see Code Generation)
task tidy                    # go mod tidy across all modules
task tools:lint              # golangci-lint on all modules
task tools:lint -- --fix     # auto-fix lint findings
task bindings/go/cli:build   # build ocm CLI into bindings/go/cli/tmp/bin/ocm
```

Controller e2e (own flow): `task bindings/go/kubernetes/controller:test/e2e -- --focus=<scenario>` (Ginkgo CLI, 4 parallel processes; `--procs=1` for serial), with Kind setup/teardown under the same `test/e2e/*` tasks.

Controller performance benchmark (own Kind cluster `ocm-perf`): same flow as e2e: `task bindings/go/kubernetes/controller:test/performance/setup/local`, then `:test/performance`, then `:test/performance/setup/teardown`. See `bindings/go/kubernetes/controller/test/performance/README.md`.

Website (from `website/`): `npm ci && npm run dev` serves <http://localhost:1313> live (`npm run dev:drafts` includes drafts); `npm run lint:scripts` runs ESLint and `npm test` runs the site-script unit tests (`npm run lint` and `lint:styles` fail: stylelint and markdownlint-cli2 are not installed). Lint website Markdown from the repository root with `task tools:markdownlint/website`. New docs: pick the section (Getting Started, Guides, migration guide, Concepts, Reference) with the Content Decision Flowchart in `website/CONTRIBUTING.md`, start from `website/content_templates/` (templates carry the required frontmatter), and use `{{< relref >}}` for internal links (`{{< docref >}}` in `website/content/docs/changelog/`). See `website/CONTRIBUTING.md` and `website/README.md`.

## Project Structure

```text
bindings/go/                     # ONE Go module: core libraries + ocm CLI (Cobra) + controller
├── cli/                         # docs/reference/ is generated (see Code Generation)
│   └── integration/             # CLI integration tests — same module, no separate go.mod
├── kubernetes/controller/       # controller-runtime operator
└── runtime/                     # runtime type system (Scheme/Typed)
website/content/                 # live docs; docs/reference/ocm-cli is MOUNTED (generated)
website/content_versioned/       # legacy snapshots — script-generated, never hand-edit
```

Read a package's `doc.go` (if present) and `README.md` before changing it.

## Code Style & Conventions

- **Comments** only when non-obvious: code says *what*, a comment says *why*. Don't narrate added lines.
- **Context**: pass `context.Context` through APIs. Prefer `t.Context()` over `context.Background()`/`.TODO()` in tests (goal for new code; not yet lint-enforced).
- **Runtime type system**: every typed object has a `runtime.Type` (Name + Version) via a `runtime.Scheme`. Walkthrough: [docs/coding-patterns.md#runtime-type-system](docs/coding-patterns.md#runtime-type-system) and the `bindings/go/runtime` package.
- Constructors, error handling, concurrency, JSON marshaling, cleanup: [docs/coding-patterns.md](docs/coding-patterns.md).

## Testing

- **`bindings/go/`**: testify (`require`/`assert`, `mock`), no Ginkgo. Table-driven with `t.Run()`. Use `require` for fail-fast checks and for error assertions in the test goroutine; use `assert` where `FailNow` is unsafe (child goroutines, `Eventually`/`EventuallyWithT` and `CollectT` callbacks, HTTP handlers). `testifylint` (enabled in `golangci.yml`) enforces this split via `require-error` and `go-require`, so follow its findings instead of converting `assert` to `require` wholesale. Test data from `testdata/` via `os.ReadFile`/`os.Open` or `//go:embed`.
- **`bindings/go/cli/`**: same testify split (`require` fail-fast, `assert` in goroutine/`Eventually` contexts). Helper `test.OCM()` (`bindings/go/cli/cmd/internal/test/test.go`) runs CLI commands programmatically. Integration tests in `bindings/go/cli/integration/` — same `bindings/go` module (no separate go.mod), testcontainers.
- **Binding integration tests** live in per-area `bindings/go/<area>/integration/` packages (oci, http, wget, github, s3, transfer, constructor, sigstore) with `Test_Integration_*` test funcs. Run one area via `task bindings/go/<area>/integration:test/integration`, all via `task test/integration` (needs Docker / external systems); sigstore additionally spins up its cosign scaffolding.
- **`bindings/go/kubernetes/controller/`**: Ginkgo v2 + Gomega (only area using Ginkgo). Filter with `-ginkgo.focus`, **not** `-run`. Suites self-provision envtest binaries via `internal/test/envtest.go` — no `KUBEBUILDER_ASSETS` setup.
- Logging: `log/slog` via `slog-context` in libraries; `logr` via controller-runtime zap in the controller.
- Idioms: [CLI](docs/coding-patterns.md#cli-idioms), [controller](docs/coding-patterns.md#controller-idioms).

## Git & PR Workflow

- **DCO sign-off mandatory**: commit with `-s`. Every commit ahead of the base must carry a `Signed-off-by:` trailer before push.
- **Conventional Commits** (CI-enforced on PR titles; allowlist = `ALLOWED_TYPES` in `.github/workflows/pull-request.yaml`). Types: `feat`, `fix`, `chore`, `refactor`, `docs`, `test`, `perf`, `revert`. Breaking: `!`. Use `chore:`, never `ci:`. Reverts: `revert: <reverted title>` with `Refs: <sha>` in the body — rename GitHub's default `Revert "..."` title, it fails the check.

  ```text
  Good:  feat(cli): add component version command
  Good:  fix(repository): handle nil pointer in resolver
  Bad:   updated some stuff            (no type, vague)
  Bad:   ci: fix workflow              (use chore:)
  ```

- **Keep a PR focused** — one logical change. `bindings/go` is the only buildable Go module; CI selects work by path filters, not by module.
- **Commit body says *why*** (motivation, root cause), not *what* — the diff shows what. Don't list changed files.
- After push verify CI: `gh pr checks <number>` (`--watch` to block). Don't claim green without evidence.
- **No interactive git** — the agent shell has no TTY. Use `-m` / `--no-edit`, never `-i` (`rebase -i`, bare `commit`, `merge`) or it hangs.

## Boundaries

- **Before finishing**: run the affected area's lint + tests (`task tools:lint`, `task <module>:test`). `task tools:lint` is Go-only; if you touched markdown, also lint the files you changed (the full `task tools:markdownlint` lints every non-website `.md` and is slow; `task tools:markdownlint/website` covers `website/`): `git diff --name-only --diff-filter=ACMR HEAD -- '*.md' ':!website/**' | xargs -r npx markdownlint-cli2 --config .github/config/.markdownlint-cli2.yaml` (use `website.markdownlint-cli2.yaml` for `website/**`). CI enforces MD022/MD032.
- **Ask first**: adding a dependency; changing a public API, CRD, or reconciliation path with broad blast radius; force-pushing (destructive).
- **Never commit** secrets or credentials.
- **Never hand-edit generated output** — run `task generate` and commit the result. Covers deepcopy, controller manifests, the **CLI reference** (`bindings/go/cli/docs/reference/` → mounted at `content/docs/reference/ocm-cli/`), and **JSON schemas** (generated from `bindings/go/` into the website's `static/schemas/`). The other `content/docs/reference/*.md` are hand-authored prose you edit directly — but they embed the generated schemas via a `{{< schema-renderer >}}` shortcode, so to change a documented schema field, edit the Go source and regenerate, not the page.
- **Never hand-edit** `website/content_versioned/` (legacy, generated) or Hugo version configs (`website/config/_default/hugo.yaml`, `module.yaml` — use `npm run register-docs-version -- x.y.z`).

## Security

- Credential handling and signing/verification are load-bearing: ADR 0002 (credentials), ADR 0008 (signing) in `docs/adr/`.
- **Controller performance**: for code touching many objects, weigh watch/list efficiency, reconcile cost, memory, caching.

## Keep in Sync

Coupled files — editing one without the other breaks CI or behavior:

- **Tool/binary versions live in per-area `.env` files (bot-managed through `.deps.yaml`)**: root `.env` (golangci-lint, deepcopy-gen, markdownlint-cli2), `bindings/go/kubernetes/controller/.env` (controller-tools, envtest, kind node, perf registry, prometheus-operator CRDs for e2e, helm-unittest, helm-values-schema-json), `bindings/go/sigstore/signing/handler/internal/.env` (OCM cosign fork release `COSIGN_VERSION` plus `COSIGN_CHECKSUMS_SHA256` of its `cosign_checksums.txt`; the same release is pinned as the `ghcr.io/open-component-model/cosign` image in the CLI Containerfile and controller Dockerfile — group "OCM cosign", enforced by `pin_sync_test.go` there), `bindings/go/sigstore/integration/.env` (scaffolding). Taskfiles source these — never hardcode a version in a Taskfile or script. Exception: explicit bash fallbacks for tools without an `.env` pin (controller Taskfile: `HELM_DOCS_VERSION`, `YQ_VERSION`); keep those documented in the Taskfile and don't extend the pattern. Cross-dir coupling: `sigstore/integration/Taskfile.yml` reads `COSIGN_VERSION` and `COSIGN_CHECKSUMS_SHA256` from `signing/handler/internal/.env`.
- `ENVTEST_K8S_VERSION` (`controller/.env`) ↔ `DefaultEnvTestVersion` (`.../internal/test/envtest.go`) — keep equal.
- Docs version ↔ `hugo.yaml` + `module.yaml` — only via `npm run register-docs-version`.
- Website Node/npm floors — check the `engines` field in `website/package.json`, don't restate here.

## Code Generation

`task generate` runs every generator (ocm type gen, JSON schema gen, deepcopy, controller manifests + deepcopy, CLI reference docs) then `task tidy`. Run after changing any generation marker and commit the output. `task -a` lists individual generators.

## Dependencies & CI

- [deps](https://github.com/open-component-model/deps) manages updates (`.github/workflows/deps.yml`), configured by `.deps.yaml` in the repository root. Branches and PRs keep the `renovate/` prefix from the Renovate era. Check a config change locally with `deps plan` (`--show-skipped` explains why a dependency is left alone), `deps config check` validates it offline. The `# renovate: datasource=… depName=…` markers in `.env`, workflow and `netlify.toml` files are the custom managers' markers and stay as they are. Manual add: `go get <module>@<version> && task tidy`.
- Pin every GitHub Action by commit SHA with the **exact** release in the trailing comment (`# v4.2.1`), never a floating major (`# v4`): zizmor's `ref-version-mismatch` audit resolves the comment and opens a code-scanning alert the moment upstream moves the major tag off the pinned commit. deps writes exact versions and updates comment and digest together.
- npm advisories (`website/`, `.github/scripts/`): first try to update the parent package (`npm update <parent>` or `npm audit fix`). Add an `overrides` entry only when no parent release allows the fixed version. Key the override by the vulnerable range and pin the exact fixed version: `"tar@<8.0.2": "8.0.2"`, not `"tar": "8.0.2"` and not `"tar": "^8.0.2"` / `">=8.0.2"`. A bare key forces every copy onto one version and blocks later upgrades by the parents. A `^` or `>=` value can resolve to a different version when the lockfile is refreshed. The range in the key also records why the override exists. `.github/workflows/website-redundant-overrides.yml` (`.github/scripts/check-redundant-overrides.js`) removes security overrides that `npm audit` no longer needs. Add non-security pins to `IGNORE` in that script.
- CI selects work by path filter (`dorny/paths-filter`), not module discovery: unit + integration tests run when `bindings/go`, the shared task plumbing, `ci.yml` or `unit-tests.yml` changes; lint runs for the changed module, or all modules when `golangci.yml` / `.env` / `ci.yml` changes. Full suite on `main`. PR title must be a valid Conventional Commit. Multi-arch builds: CLI for linux/darwin/windows, controller for linux, each amd64/arm64.
- Windows legs are gated on one output, `needs.changes.outputs.run_windows` (true on pushes to `main` only, never on PRs, because windows runners are billed at a premium): the `run_unit_tests` matrix runs `task bindings/go:test` natively on `windows-latest` through the reusable `unit-tests.yml`, and the `golangci_lint` matrix adds a `GOOS=windows` run so windows-only files behind build tags are type-checked. Both exclude `kubernetes/controller` (Linux-only image, envtest doesn't compile for windows); keep that filter identical in `ci.yml` and `bindings/go/Taskfile.yml`.
- On a PR, a `/windows` or `/macos` comment (`platform-command.yml`) runs the same `unit-tests.yml` on `windows-latest` or `macos-latest` for the head commit and comments the result. The command to platform table is `PLATFORMS` in `.github/scripts/platform-command.js`. Both have the `/perf` access check (shared in `.github/scripts/pr-command.js`: write or admin on the repo), take no arguments, and a new comment cancels the previous run of the same command on that PR. macOS has no CI leg, `/macos` is its only run, and unlike windows it includes `kubernetes/controller`. issue_comment runs do not show in PR checks, so the comment is the only result.
- Write OS-neutral code and tests: `filepath` for OS paths, `path` for tar/fs.FS/embed names, `filesystem.URIFromFilePath`/`FilePathFromURI` for `file://` URIs (and `URLPathFromFilePath`/`FilePathFromURLPath` when you need only the path component, as `git/internal/endpoint` does for go-git's unescaped `file://` URLs), and close every file/blob before its directory is removed (Windows can't delete open files).
- OS-specific files use the `_windows.go` / `_unix.go` suffixes, with an explicit `//go:build unix` on the unix side — not `_other.go` with `//go:build !windows`.

## Debugging

```bash
ocm --loglevel debug <command>                    # CLI debug logging
ocm get componentversion <component> -o yaml      # inspect descriptors
./my-plugin server --config='...' 2>&1 | tee plugin.log   # plugin logs
```
