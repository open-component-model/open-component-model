---
title: "Credential Lookup Is Now More Straightforward"
description: "Overlapping credential consumers now resolve by first match in config order. Why we changed it, which configs resolve differently, and how to check yours."
date: 2026-12-01T12:00:00+01:00
contributors: []
tags: ["ocm", "credentials", "configuration", "migration", "v2"]
draft: false
---

OCM finds credentials by matching a request, such as a push to `ghcr.io/my-org/repo`, against the consumer entries in your `.ocmconfig`. Often more than one entry matches: a hostname-only entry for `ghcr.io` and a more specific entry for `ghcr.io/my-org/*`, for example. Until now, OCM had no defined rule for that case. With our release `0.27.0` it has one: **the first matching entry in config order wins.**

This post explains why we changed the behavior, which configs resolve to different credentials, and how to check your own config.

## Why we changed it

OCM stores the consumer entries in a Go map. When more than one entry matched a request and none matched exactly, OCM used the first entry it found while it iterated over that map. Go deliberately randomizes the map iteration order, so the same config could resolve to different credentials on each run. In one measurement, a request that matched a hostname-only entry and a path-scoped entry resolved to one entry in 177 of 200 runs and to the other entry in the remaining 23 runs.

We looked at three ways to make this deterministic:

1. **Most specific entry wins.** OCM v1 did this with `pathprefix`: the longest matching prefix won. For glob paths, ports, and other attributes, "most specific" needs a ranking (more attributes, fewer wildcards, a tie-break), and predicting the result of that ranking from the config alone is hard.
2. **Last matching entry wins.** This agrees with how a later config file overrides an earlier one, but it makes you read a config from the bottom up.
3. **First matching entry wins.** You read the config from the top, and the first entry that matches is the one OCM uses. This is the same rule that resolvers and transfer rules already use.

We chose the third option. To keep the existing rule that a config file that loads later overrides an earlier one, OCM now puts the consumers of a later file **before** the consumers of an earlier file when it merges them.

## The new rule

- OCM checks the consumer entries in config order and uses the first entry that matches. Put specific entries before general entries.
- If more than one configuration file defines credentials, the entries of a file that loads later come first. A later file therefore still overrides an earlier one.
- If an earlier entry matches the identity of a later entry, OCM logs a warning, because the later entry is never selected for its own identity. If both entries have the same identity, OCM ignores the later entry completely.

## What changes for your config

### A catch-all entry before a specific entry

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

This order was common, because earlier versions of our own guide added specific entries after the hostname-only entry. If you followed that guide, check your config.

### An exact match after an overlapping entry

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
| `ghcr.io:443` (no scheme) | always `specific` | always `broad` |

Before, an entry whose identity was exactly equal to the request always won. That exception is gone. Both entries match the request (a hostname-only entry also matches the default port `443`), so the first entry wins. OCM logs a shadowing warning for the port entry. **Fix:** put the port entry first.

### A partial override in a second config file

Global config, which loads first:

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

Current working directory (CWD) config, which loads later:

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

Before, OCM merged the properties of all entries with the same identity. Now the CWD entry replaces the global entry completely, and OCM logs a warning about the duplicate identity. **Fix:** put all properties into the entry that should win.

### Typed and untyped credentials for the same identity

Before, a typed credential such as `OCICredentials/v1` always won over `Credentials/v1` for the same identity, wherever it was in the config. Now the first entry wins, whatever its credential type. **Fix:** remove the entry that you do not want, or put it after the one that you want.

### Nested paths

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

## How to check your config

1. Run `ocm get config`. It shows the effective credential config with the consumers in lookup order, so the consumers of the file that loads last come first.
2. Run a command that needs credentials and look for warnings in the log. A message that an identity "is shadowed by an earlier entry" names the entry that hides it. A message that an identity "is configured more than once" names the entry that OCM ignores.
3. Reorder the entries from specific to general, and complete partial overrides.

For the complete matching rules, see [Credential Resolution]({{< relref "docs/concepts/credential-resolution.md" >}}) and [Credential Consumer Identities]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}). If you migrate from OCM v1, also see [Migrate Legacy Credentials]({{< relref "docs/changelog/migrate-legacy-credentials.md" >}}).
