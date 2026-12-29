# Shared LLM Skills

On-demand workflow instructions for contributors working in the Open Component Model monorepo.

Skills complement the repository's reference documentation — they do not replace it. Project rules and conventions stay in [AGENTS.md](../../AGENTS.md), [docs/coding-patterns.md](../../docs/coding-patterns.md), and [CONTRIBUTING.md](../../CONTRIBUTING.md); skills encode repeatable procedures and point back to those sources of truth.

## Directory Layout & Format

Skills follow the cross-tool [Agent Skills](https://agentskills.io) format:

```text
.agents/skills/
├── README.md
└── <skill-name>/
    ├── SKILL.md          # Required: YAML frontmatter + instructions
    ├── references/       # Optional: supporting reference material
    ├── scripts/          # Optional: helper scripts
    └── assets/           # Optional: templates or fixtures
```

Each `SKILL.md` starts with YAML frontmatter defining `name` (matching the directory name) and `description` (stating both what the skill does and when an assistant should load it), followed by concise, imperative Markdown instructions:

```markdown
---
name: example-skill
description: Short summary of what the skill does and when to use it.
---

# Example Skill

...
```

### Naming & Authoring Guidelines

- **Naming:** Use short, lowercase, task-oriented kebab-case names without an `ocm-` prefix (for example `create-pr`, `verify-change`). This keeps contributor workflow skills distinct from user-facing OCM authoring skills.
- **No duplication:** Link to existing repository guides (`AGENTS.md`, `docs/coding-patterns.md`, `CONTRIBUTING.md`, issue/PR templates, CI workflows) rather than copying rules into skills.
- **Vendor-neutral & public:** Keep skills portable across assistants. Never include personal filesystem paths, private forks, credentials, or internal-only tooling.
- **Confirm before side effects:** Skills must not instruct an assistant to force-push, rewrite shared history, post GitHub reviews/comments, or resolve review threads without explicit user confirmation.
- **Licensing:** Files in `.agents/skills/` are covered by the repository's Apache-2.0 license in [REUSE.toml](../../REUSE.toml).

## Using These Skills

- **Codex, GitHub Copilot, Cursor, Gemini CLI, and other `agentskills.io`-compatible tools** discover `.agents/skills/` automatically from the repository root.
- **Claude Code** scans `.claude/skills/` instead of `.agents/skills/`. On macOS and Linux, create a local symlink with:

  ```bash
  task init/claude-skills
  ```

  If `.claude/skills` already exists as a real directory, move or remove it before running the task. `.claude` is listed in [.gitignore](../../.gitignore), so the local symlink stays untracked and Windows checkouts avoid broken git symlinks.

## Lifecycle: Review, Update, Retire

- **Review:** Changes to `.agents/skills/` go through normal pull requests and require review under [.github/CODEOWNERS](../../.github/CODEOWNERS) (`@open-component-model/Maintainers`).
- **Validation:** Try every new or substantially updated skill on at least one real task before merging and adjust it based on what actually helped.
- **Updates:** Update a skill whenever the repository workflow, template, or CI check it relies on changes.
- **Retirement:** Remove a skill once its workflow is obsolete or has been absorbed into automated checks or repository docs.

## Available Skills

Skills are added here as they are introduced under [open-component-model/ocm-project#1478](https://github.com/open-component-model/ocm-project/issues/1478).
