---
title: "Migrate to First-Match Credential Lookup"
icon: "arrow-autofit-right"
description: "Reorder credential consumers for the first-match lookup in config order, and fix configs that now resolve to different credentials than before."
weight: 25
toc: true
---

## Goal

Order the consumer entries in your credential configuration so that each request resolves to the credentials you intend, now that OCM uses **the first matching entry in config order**.

{{< callout context="caution" >}}
Some configurations now resolve to different credentials than before. This affects configurations where more than one consumer entry matches a request, where the same identity occurs in more than one entry, or where a second configuration file overrides only part of an entry.
{{< /callout >}}

## Why Migrate?

Before this change, OCM had no defined rule for a request that matched more than one consumer entry. OCM stored the entries in a Go map and used the first match it found while it iterated over that map. Go randomizes the map iteration order, so the same configuration would randomly resolve to different credentials on each run.

OCM now uses the first matching entry in config order. You can read the result directly from the configuration, from the top. Resolvers and transfer rules use the same rule. This is different from legacy OCM, which used a "most specific entry wins" rule. That rule depended on a ranking of attributes (hostname, port, scheme) and path prefix length, which was not easy to reason about from the configuration alone.

## The new rule

- OCM checks the consumer entries in config order and uses the first entry that matches. Put specific entries before general entries.
- If more than one configuration file defines credentials, the entries of a file that loads later come first. A later file therefore still overrides an earlier one.
- If an earlier entry matches the identity of a later entry, OCM logs a warning, because the later entry is never selected for its own identity. If both entries have the same identity, OCM ignores that identity in the later entry without a warning, because that is how a configuration that loads later overrides an earlier one. The other identities of the later entry still apply.

For the complete matching rules, see [Credential Resolution]({{< docref "docs/concepts/credential-resolution.md" >}}).

## Prerequisites

- [OCM CLI]({{< docref "/docs/getting-started/ocm-cli-installation.md" >}}) installed
- A credential configuration (`.ocmconfig`) with more than one consumer entry for the same host

## Steps

### 1. Show the lookup order

```bash
ocm get config
```

The output shows the effective credential configuration with the consumers in lookup order. The consumers of the file that loads last come first.

### 2. Find shadowed entries

Run a command that needs credentials, for example `ocm get cv` for a component in a protected registry. OCM logs a warning at the default log level for each identity that "is shadowed by an earlier entry" and names the earlier entry that hides it. Each warning points to one of the cases in the next step.

An identity that occurs in more than one entry is not reported: OCM takes it from the first entry, which is the documented way to override an earlier configuration file. Run `ocm get config` from step 1 to see which entry that is.

### 3. Fix each affected entry

#### A catch-all entry before a specific entry

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: catchall-user
          password: ghp_catchall
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
        path: my-org/*
    credentials:
      - type: Credentials/v1
        properties:
          username: org-user
          password: ghp_org
```

| Request | Before | Now |
| --- | --- | --- |
| `ghcr.io/my-org/repo` | `org-user` or `catchall-user`, different between runs | always `catchall-user` |

Before, the specific entry won in some runs. Now the catch-all entry always wins, and OCM logs a warning that the `my-org/*` entry is shadowed. **Fix:** put the `my-org/*` entry before the hostname-only entry.

This order was common, because earlier versions of the [registry credentials guide]({{< docref "docs/guides/transfer/configure-registry-credentials.md" >}}) added specific entries after the hostname-only entry. If you followed that guide, check your configuration.

#### An exact match after an overlapping entry

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: broad
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
        port: "443"
    credentials:
      - type: Credentials/v1
        properties:
          username: specific
```

| Request | Before | Now |
| --- | --- | --- |
| `ghcr.io:443` (no scheme, no path) | always `specific` | always `broad` |
| `ghcr.io:443/my-org/repo` (no scheme) | `specific` or `broad`, different between runs | always `broad` |

Before, an entry whose identity was exactly equal to the request always won, so a request without a path always resolved to `specific`. A request with a path matched both entries without an exact match, so the result changed between runs. Now the exact-match exception is gone. Both entries match each request (a hostname-only entry also matches the default port `443`), so the first entry wins. OCM logs a shadowing warning for the port entry. **Fix:** put the port entry first.

#### A partial override in a second configuration file

Global configuration, which loads first:

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: my-user
          password: old-token
```

Configuration in the current working directory (CWD), which loads later:

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          password: new-token
```

| Request | Before | Now |
| --- | --- | --- |
| `ghcr.io/any/repo` | `my-user` with `new-token` (fields merged) | only `new-token`, no username |

Before, OCM merged the properties of all entries with the same identity. Now the CWD entry replaces the global entry completely. **Fix:** put all properties into the entry that should win.

#### Typed and untyped credentials for the same identity

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: generic-user
          password: ghp_generic
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
    credentials:
      - type: OCICredentials/v1
        username: oci-user
        password: ghp_oci
```

| Request | Before | Now |
| --- | --- | --- |
| `ghcr.io/any/repo` | always `oci-user` | always `generic-user` |

Before, a typed credential such as `OCICredentials/v1` always won over a generic `Credentials/v1` entry for the same identity, wherever it was in the configuration. Now the first entry wins, whatever its credential type. **Fix:** remove the entry that you do not want, or put it after the one that you want.

#### Nested paths

```yaml
consumers:
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
        path: my-org/*/*
    credentials:
      - type: Credentials/v1
        properties:
          username: org-user
  - identities:
      - type: OCIRegistry/v1
        hostname: ghcr.io
        path: my-org/team/*
    credentials:
      - type: Credentials/v1
        properties:
          username: team-user
```

| Request | OCM v1 (`pathprefix`) | OCM v2 before | Now |
| --- | --- | --- | --- |
| `ghcr.io/my-org/team/repo` | the longest prefix, `team-user` | `org-user` or `team-user`, different between runs | always `org-user` |

OCM logs a shadowing warning for the `my-org/team/*` entry. **Fix:** put the `my-org/team/*` entry first. If you migrate from OCM v1, put entries with a longer prefix before entries with a shorter one.

### 4. Check the result

Run `ocm get config` and the command from step 2 again. Check that the consumers are in the order that you want, and that OCM logs no shadowing warnings.

## Related documentation

- [Concept: Credential Resolution]({{< docref "docs/concepts/credential-resolution.md" >}}) - How OCM matches requests to consumer entries
- [Reference: Credential Consumer Identities]({{< docref "docs/reference/configuration/credential-consumer-identities.md" >}}) - Identity attributes and matching behavior per consumer type
- [Guides: Configure Credentials for Multiple Registries]({{< docref "docs/guides/transfer/configure-registry-credentials.md" >}}) - Set up credentials for multiple registries in the right order
- [Migrate Legacy Credentials]({{< docref "docs/changelog/migrate-legacy-credentials.md" >}}) - Move an OCM v1 credential configuration to OCM v2
