---
title: "TEMPLATE: Guide Title"
description: "Replace with what the reader achieves with this guide and why it matters, in 110 to 160 characters so search results show it in full."
weight: 999
toc: true
---

{{< callout context="note" title="Using this template" >}}
Use this template for pages in `getting-started/`, `guides/<phase>/` and `changelog/migrate-*.md`.
Keep the required sections. Delete every section marked *optional* that does not help the reader,
and delete all instructional text, including this callout, before publishing.
{{< /callout >}}

One or two sentences: what the reader does on this page and why they would want to.
Link to the relevant concept instead of explaining it here.

## Goal

One sentence: what you will achieve.

## You'll end up with

- A concrete outcome (artifact, configuration or state)
- A verifiable success condition

**Estimated time:** ~X minutes

## Why Migrate? (optional)

Migration guides only: list what breaks or changes if the reader does not migrate.

## Scenario (optional)

For multi-step workflows, describe the situation and name the concrete values used throughout. Readers copy and paste them.

- **Component:** `github.com/acme.org/helloworld:1.0.0`
- **Repository:** `ghcr.io/acme-ocm`
- **Working directory:** `/tmp/ocm-guide`

## How It Works (optional)

Add a diagram if it gives the reader a mental model before the steps. Keep it to 3–5 nodes.

```mermaid
flowchart LR
    A[Input] -- "ocm command" --> B[OCM artifact] --> C[(Registry)]
```

One sentence explaining the diagram.

## Prerequisites

- [OCM CLI]({{< relref "docs/getting-started/ocm-cli-installation.md" >}}) installed
- Access to the required repository or service (example: `ghcr.io`)
- Required credentials or keys (example: GitHub token with package write access)

{{< callout context="caution" >}}
Mention anything that can cause data loss or unexpected changes.
{{< /callout >}}

## Steps

Use the `steps` shortcode with one `step` per step for three or more steps.
For one or two short steps, or for migration guides, numbered `###` headings (`### 1. Do X`) are enough.

{{< steps >}}
{{< step >}}

### Create the component constructor file

Say *what* this step does in one or two sentences. Link to a concept for the *why*.

```yaml
# yaml-language-server: $schema=https://ocm.software/{{< site-version >}}/schemas/bindings/go/constructor/schema-2020-12.json
components:
- name: github.com/acme.org/helloworld
  version: 1.0.0
  provider:
    name: acme.org
  resources:
    - name: mylocalfile
      type: blob
      input:
        type: File/v1
        path: ./my-resource.txt
```

{{< /step >}}
{{< step >}}

### Build the component version

If the step has variants (platforms, resource types, signing methods), show them as tabs:

{{< tabs "target-repository" >}}
{{< tab "CTF archive" >}}

```bash
ocm add cv --repository ./transport-archive
```

{{< /tab >}}
{{< tab "OCI registry" >}}

```bash
ocm add cv --repository ghcr.io/acme-ocm
```

{{< /tab >}}
{{< /tabs >}}

Hide long output in a details block:

{{< details "Expected output" >}}

```text
 COMPONENT                      │ VERSION │ PROVIDER
────────────────────────────────┼─────────┼──────────
 github.com/acme.org/helloworld │ 1.0.0   │ acme.org
```

{{< /details >}}

{{< /step >}}
{{< step >}}

### Verify the result

End with the shortest check that proves success:

```bash
ocm get cv ./transport-archive//github.com/acme.org/helloworld:1.0.0
```

You should see the component listed with version `1.0.0`.

{{< /step >}}
{{< /steps >}}

## What You've Learned (optional)

For multi-step workflows, summarize the takeaways in 3–6 bullets and link the concepts behind them.

- You defined a component version in a constructor file
- You built it with `ocm add cv`
- You verified it with `ocm get cv`

## Check Your Understanding (optional)

Two or three questions that test the concepts behind the steps. Put each answer in its own details block.

{{< details "Why is the component version stored in a CTF archive first?" >}}
One or two sentences answering the question, with a link to the concept.
{{< /details >}}

## Troubleshooting

### Symptom: `component constructor "component-constructor.yaml" does not exist`

**Cause:** `ocm add cv` looks for `component-constructor.yaml` in the current directory.

**Fix:**

```bash
ocm add cv --constructor /path/to/component-constructor.yaml
```

## Cleanup (optional)

```bash
rm -rf transport-archive /tmp/ocm-guide
```

{{< callout context="caution" >}}
Say what the cleanup deletes.
{{< /callout >}}

## Next Steps

- [Guide: <name>]({{< relref "docs/guides/<phase>/<file>.md" >}})

## Related Documentation

- [Concept: <name>]({{< relref "docs/concepts/<file>.md" >}})
- [Reference: <command>]({{< relref "docs/reference/<file>.md" >}})

---

## ✓ Before publishing

Make sure to comply with our [CONTRIBUTING guide](../CONTRIBUTING.md) and check:

- [ ] Title starts with an action verb (Create, Configure, Deploy, Sign, Transfer, Migrate, ...)
- [ ] Description has 110 to 160 characters
- [ ] Goal is one sentence; "You'll end up with" lists verifiable outcomes and a realistic time estimate
- [ ] Prerequisites list everything the reader needs
- [ ] Every command can be copied and works exactly as written
- [ ] Every step ends with a visible success indicator; long output sits in a `details` shortcode
- [ ] Variants use the `tabs` shortcode
- [ ] "Why" explanations are links to Concepts, not inline text
- [ ] Troubleshooting uses symptom, cause, fix
- [ ] Optional sections that do not help the reader are deleted
- [ ] Internal links use `relref` (`docref` in `changelog/` pages) and resolve
