---
title: "Credential Resolution"
description: "Learn how OCM resolves credentials by building a config and observing which credentials get picked for different requests."
icon: "🔑"
weight: 4
toc: true
aliases:
  - /docs/tutorials/credential-resolution/
  - /docs/tutorials/understand-credential-resolution/
---

## Overview

Every time OCM accesses a registry, it resolves credentials automatically. This tutorial walks you through how that resolution works — given a config, which credentials does OCM pick for each request, and why?

This tutorial focuses on OCI registry credentials. For signing credential identities (`RSA/v1alpha1`), see the [Consumer Identities Reference]({{< relref "/docs/reference/configuration/credential-consumer-identities.md" >}}).

For the full concept, see [Credential System]({{< relref "/docs/concepts/credential-system.md" >}}).

**Estimated time:** ~10 minutes

## What you'll learn

- How OCM constructs a lookup identity from a request
- How consumers are matched — exact path, glob, hostname-only
- How the fallback from consumers to repositories works
- Why specificity matters when multiple consumers could match

## Prerequisites

- You have the [OCM CLI]({{< relref "/docs/getting-started/ocm-cli-installation.md" >}}) installed
- You are comfortable reading YAML

## How Resolution Works

When resolving credentials, OCM checks the two config sections in this order:

1. **`consumers`** — explicit consumer-to-credential mappings
2. **`repositories`** — fallback providers like Docker config files

Consumer entries always take priority over repository lookups. This means you can rely on Docker config for most registries while overriding specific ones with explicit credentials — without touching your Docker setup.

### Identity Matching

When OCM needs credentials for an operation (e.g., pushing to `ghcr.io/my-org/my-repo`), it constructs a **lookup identity** — a map of attributes like `type`, `hostname`, `scheme`, `port`, and `path`. It then tries to find a matching consumer entry in the credential graph.

```mermaid
flowchart TB
    req(["Request to ghcr.io/my-org/repo"])
    req --> lookup["Construct lookup identity<br>type + hostname + path"]
    lookup --> match{"First matching consumer<br>in config order?"}
    match -->|"yes"| creds["Use consumer credentials"]
    match -->|"no"| repos{"Repository<br>match?"}
    repos -->|"yes"| fallback["Use repository credentials"]
    repos -->|"no"| fail["No credentials"]

```

Matching runs three chained matchers **in order** — all three must pass:

1. **Path matcher** — compares `path` as a glob. If the configured entry has no `path`, any request path is accepted. `*` matches within exactly one segment (not across `/`), `**` matches across `/`. For the full syntax, see [Path Patterns]({{< relref "docs/reference/configuration/credential-consumer-identities.md#path-patterns" >}}).
2. **URL matcher** — compares `scheme`, `hostname`, and `port`. Applies default ports: `https` → `443`, `http` → `80`. Schemes match unless both sides set a different one, so an omitted scheme on either side still matches. When neither side sets a scheme, a well-known port **on the request** supplies the one used for port defaulting (`443` → `https`, `80` → `http`), so a scheme-less `host:443` request matches an entry that omits the port, just like `https://host` does. This inference is request-side only, so an entry with `port: "443"` and no scheme does not match a request that omits the port. An inferred scheme is only used for defaulting, never to override an explicit scheme, so `ssh://host:443` still matches an entry with only `port: "443"`.
3. **Equality matcher** — all remaining attributes (like `type`) must be exactly equal.

If any matcher fails, the entry is skipped. **First match wins**: OCM checks the consumer entries in config order and uses the first entry that matches, so put specific entries before general entries. If more than one configuration file defines credentials, the entries of a file that loads later come before the entries of earlier files, so a later file overrides an earlier one. If the same identity occurs in more than one entry, OCM uses it from the first entry and ignores it in the later entries; that is how a later file overrides an earlier one. The other identities of those later entries still apply. OCM logs a warning if an earlier entry matches the identity of a later entry, because the later entry is then never selected for its own identity. This usually means that a general entry comes before a specific one. For example, a hostname-only entry and the same host scoped to `port: "443"` both match a scheme-less `host:443` request, and the entry that comes first wins.

Quick reference:

| Configured identity | Request | Result | Why |
| --- | --- | --- | --- |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`path: my-org/my-repo` | `ghcr.io/my-org/my-repo` | ✅ | Exact path match |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`path: my-org/*` | `ghcr.io/my-org/my-repo` | ✅ | `*` matches `my-repo` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io` | `ghcr.io/my-org/my-repo` | ✅ | No path — accepts any |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`path: my-org` | `ghcr.io/my-org/my-repo` | ❌ | `my-org` ≠ `my-org/my-repo` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`path: my-org/*` | `ghcr.io/other-org/foo` | ❌ | `other-org` ≠ `my-org` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`path: my-org/**` | `ghcr.io/my-org/team/repo` | ✅ | `**` matches `team/repo` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`scheme: https` | `https://ghcr.io:443/repo` | ✅ | Port defaults to `443` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`scheme: http` | `https://ghcr.io/repo` | ❌ | `http` ≠ `https` |
| `type: OCIRegistry/v1`<br>`hostname: ghcr.io`<br>`port: 5000` | `https://ghcr.io:443/repo` | ❌ | `5000` ≠ `443` |

{{< callout context="note" >}}
`*` matches exactly one path segment. It does **not** match across `/` separators. Use `my-org/*/*` to match two-level paths like `my-org/team/repo`, or `my-org/**` to match any depth below `my-org`.
{{< /callout >}}

### Example A: Simple Hostname Match

The simplest case: a single consumer entry with just a `hostname`. Because no `path` is configured, it acts as a **catch-all** for that host.

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
        credentials:
          - type: Credentials/v1
            properties:
              username: ghcr-user
              password: ghp_token
```

| Request | Result | Why |
| --- | --- | --- |
| `ghcr.io/my-org/my-repo` | ✅ `ghcr-user` | No `path` in config → accepts any path |
| `ghcr.io/other-org/thing` | ✅ `ghcr-user` | Same — hostname matches, path is unrestricted |
| `ghcr.io:443/my-org/my-repo` (no scheme) | ✅ `ghcr-user` | Standard port `443` implies `https`, whose default port is `443`, so it collapses against the port-less entry |
| `docker.io/library/nginx` | ❌ No credentials | `docker.io` ≠ `ghcr.io` |

**Takeaway:** A hostname-only entry is the broadest match. It catches every request to that host regardless of path, on the default ports (`https`/`443` and `http`/`80`), including a scheme-less `:443` or `:80`. A request on a non-standard port still needs that port configured.

### Example B: Glob Path Matching with Multiple Consumers

Three consumers for the same host, with decreasing specificity:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # Consumer A: exact path
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/production
        credentials:
          - type: Credentials/v1
            properties:
              username: prod-user
              password: ghp_prod
      # Consumer B: glob path
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/*
        credentials:
          - type: Credentials/v1
            properties:
              username: org-user
              password: ghp_org
      # Consumer C: hostname only (catch-all)
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
        credentials:
          - type: Credentials/v1
            properties:
              username: catchall-user
              password: ghp_catchall
```

| Request | Matches A? | Matches B? | Matches C? | Why |
| --- | --- | --- | --- | --- |
| `ghcr.io/my-org/production` | ✅ | ✅ | ✅ | Exact path match on A; `*` also matches `production`; C has no path |
| `ghcr.io/my-org/staging` | ❌ | ✅ | ✅ | `staging` ≠ `production`, but `*` matches `staging` |
| `ghcr.io/my-org/team/repo` | ❌ | ❌ | ✅ | `*` matches **one** segment — `team/repo` has two. Only C matches |
| `ghcr.io/other-org/repo` | ❌ | ❌ | ✅ | `other-org` ≠ `my-org`; only the hostname catch-all matches |

Because the first match wins, `ghcr.io/my-org/production` uses `prod-user` (A), `ghcr.io/my-org/staging` uses `org-user` (B), and the other requests use `catchall-user` (C). If C came first, it would match every request.

{{< callout context="note" >}}
`*` matches exactly one path segment. It does **not** match across `/` separators. To match two levels like `my-org/team/repo`, use `my-org/*/*`, or `my-org/**` for any depth.
{{< /callout >}}

**Takeaway:** OCM uses the first entry in config order that matches the request. Order the entries from specific to general.

### Example B2: Two-Level Wildcard Matching (`*/*`)

What if you want to match exactly two path segments? Use `*/*` to match any organization/repository combination.

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # Consumer B: single-level wildcard, listed first so it wins for my-org
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: "my-org/*"
        credentials:
          - type: Credentials/v1
            properties:
              username: my-org-user
              password: ghp_my_org_token
      # Consumer A: two-level wildcard for any org/repo
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: "*/*"
        credentials:
          - type: Credentials/v1
            properties:
              username: org-user
              password: ghp_org_token
```

| Request | Consumer A (`*/*`) | Consumer B (`my-org/*`) | Result | Why |
| --- | --- | --- | --- | --- |
| `ghcr.io/my-org/repo` | ✅ | ✅ | ✅ `my-org-user` | A and B both match; B comes first in the config |
| `ghcr.io/other-org/project` | ✅ | ❌ | ✅ `org-user` | Only A matches (two-level wildcard) |
| `ghcr.io/my-org/team/subteam/repo` | ❌ | ❌ | ❌ No credentials | Path has 4 segments, `*/*` only matches 2 |
| `ghcr.io/singlelevel` | ❌ | ❌ | ❌ No credentials | Path has 1 segment, `*/*` requires exactly 2 |

{{< callout context="tip" >}}
`*/*` matches **exactly** two path segments. For three levels, use `*/*/*`, and so on. Each `*` matches one segment between `/` separators. To match any depth, use `**`.
{{< /callout >}}

**Takeaway:** Use `*/*` when you want to match any two-segment path structure (like organization/repository). Put more specific entries such as `my-org/*` before it, because the first matching entry wins.

### Example C: URL Normalization — Scheme and Port Defaults

When `scheme` is specified, OCM applies default port mapping:

- `https` without port → defaults to `443`
- `http` without port → defaults to `80`

This means `https://ghcr.io` and `https://ghcr.io:443` are **equivalent**.

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # HTTPS-only entry
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            scheme: https
        credentials:
          - type: Credentials/v1
            properties:
              username: secure-user
              password: ghp_secure
      # Custom port registry (no scheme)
      - identities:
          - type: OCIRegistry/v1
            hostname: myregistry.local
            port: "5000"
        credentials:
          - type: Credentials/v1
            properties:
              username: local-user
              password: local_pass
```

| Request | Result | Why |
| --- | --- | --- |
| `https://ghcr.io/my-org/repo` | ✅ `secure-user` | Scheme matches; no port defaults to `443` on both sides |
| `https://ghcr.io:443/repo` | ✅ `secure-user` | Explicit `443` equals the default `443` for `https` |
| `https://ghcr.io:8443/repo` | ❌ No credentials | Port `8443` ≠ default `443` |
| `http://ghcr.io/repo` | ❌ No credentials | Scheme `http` ≠ `https` |
| `ghcr.io/repo` (no scheme) | ✅ `secure-user` | Empty scheme on request matches any configured scheme — port `443` is applied via `https` config default |
| `myregistry.local:5000/repo` | ✅ `local-user` | Port `5000` matches; no scheme on either side |
| `myregistry.local/repo` (no port) | ❌ No credentials | No scheme and no well-known port means no default port — empty ≠ `5000` |

**Takeaway:** Port defaults apply when a `scheme` is present, and a well-known port (`443`, `80`) on the request supplies the scheme when both sides omit it. A request with no scheme matches any configured scheme; the non-empty side's scheme is used for port defaulting.

### Example D: The `oci` Scheme

`oci` and `https` are normalized to the same value inside the matcher, so a config with `scheme: oci` and one with `scheme: https` are interchangeable. `oci://` URLs also default to port `443` (via the same normalization).

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identities:
          - type: OCIRegistry/v1
            hostname: registry.example.com
            scheme: oci
        credentials:
          - type: Credentials/v1
            properties:
              username: oci-user
              password: oci_token
```

| Request | Result | Why |
| --- | --- | --- |
| `oci://registry.example.com/repo` | ✅ `oci-user` | `oci` normalizes to `https`; no port on either side, both default to `443` |
| `oci://registry.example.com:443/repo` | ✅ `oci-user` | Explicit `443` equals the normalized default `443` |
| `https://registry.example.com/repo` | ✅ `oci-user` | `https` and `oci` both normalize to `https` — they are equivalent |
| `https://registry.example.com:443/repo` | ✅ `oci-user` | Same normalization; explicit `443` matches default `443` |
| `oci://registry.example.com:5000/repo` | ❌ No credentials | Port `5000` ≠ `443` |
| `http://registry.example.com/repo` | ❌ No credentials | `http` normalizes to `http`, not `https` — scheme mismatch |

{{< callout context="note" >}}
`oci` and `https` are **equivalent schemes** in the OCM credential matcher — `normalizeScheme("oci")` returns `"https"`. You do not need separate consumer entries for `oci://` and `https://` URLs pointing to the same registry.
{{< /callout >}}

**Takeaway:** `scheme: oci` and `scheme: https` are interchangeable. Both default to port `443`. You never need to specify `port: "443"` explicitly for either; omitting `port` and relying on the default is sufficient.

### Example E: When Nothing Matches

This example shows common reasons why credential resolution fails. Given a single specific consumer:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            scheme: https
            path: my-org/*
        credentials:
          - type: Credentials/v1
            properties:
              username: org-user
              password: ghp_org
```

Every request below fails to match:

| Request | Why it fails |
| --- | --- |
| `https://quay.io/my-org/repo` | **Wrong hostname** — `quay.io` ≠ `ghcr.io` |
| `https://ghcr.io/my-org/team/repo` | **Path too deep** — `*` matches one segment, `team/repo` has two |
| `https://ghcr.io/my-org` | **Path too short** — `my-org` does not match `my-org/*` (glob requires a segment after `/`) |
| `http://ghcr.io/my-org/repo` | **Scheme mismatch** — `http` ≠ `https` |

{{< callout context="tip" >}}
There is **no prefix matching** — `path: my-org` does not match `my-org/production`. And `path: my-org/*` does not match `my-org` either. The glob pattern must match the full path.
{{< /callout >}}

**Takeaway:** If you get `401 Unauthorized` unexpectedly, check each attribute: `type`, `hostname`, `scheme`, `port`, and `path`. Every attribute present on the configured entry must match the request exactly (with glob support for `path` and port defaults for `https`/`http`).

## Troubleshooting

### Problem: `401 Unauthorized` despite having a consumer entry

**Cause:** The lookup identity doesn't match. Common issues: `path` mismatch or wrong `hostname`.

**Fix:** Check that `hostname` and `path` match the request. Remember, `path: my-org` does **not** match `my-org/production` — there is no prefix matching. See [Identity Matching](#identity-matching) above.

### Problem: `401 Unauthorized` when Docker fallback should work

**Cause:** Docker config doesn't have credentials for that registry.

**Fix:**

```bash
docker login <registry-hostname>
```

Then retry the OCM command.

## Next Steps

- [Guides: Configure Credentials for multiple Repositories ]({{< relref "docs/guides/transfer/configure-registry-credentials.md" >}}) - Configure OCM to authenticate against multiple OCI registries
- [Changelog: Migrate v1 Credentials to v2]({{< relref "docs/changelog/migrate-legacy-credentials.md" >}}) - Migrate an existing OCM v1 `.ocmconfig` file so it works with OCM v2

## Related Documentation

- [Concept: Credential System]({{< relref "/docs/concepts/credential-system.md" >}}) - Learn how the credential system automatically finds the right credentials for each operation
- [Reference: Consumer Identities]({{< relref "/docs/reference/configuration/credential-consumer-identities.md" >}}) - Complete reference for all identity types (OCI registries and RSA signing)
