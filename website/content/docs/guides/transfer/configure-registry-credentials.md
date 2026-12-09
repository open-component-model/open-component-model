---
title: "Configure Registry Credentials"
description: "Set up OCM credentials to authenticate against multiple OCI registries with explicit entries and Docker config fallback."
icon: "🔑"
weight: 5
toc: true
aliases:
  - /docs/how-to/configure-multiple-credentials/
  - /docs/how-to/configure-credentials-for-multiple-registries/
---

## Goal

Configure OCM to authenticate against multiple OCI registries — pinning explicit credentials for specific registries while using Docker config as a catch-all fallback.

## You'll end up with

- An OCM config file that resolves credentials automatically for every `ocm` command
- Explicit control over specific registry paths with Docker config covering the rest

## Prerequisites

- [OCM CLI]({{< relref "/docs/getting-started/ocm-cli-installation.md" >}}) installed
- Docker CLI installed and `docker login` run for any registries you want as fallback (creates `~/.docker/config.json`)

## Steps

{{< steps >}}

{{< step >}}
**Identity by hostname only**

Create `$HOME/.ocmconfig` with an identity that matches **any path** on a hostname:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # Hostname-only identity
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io  # No path = matches all paths
        credentials:
          - type: OCICredentials/v1
            username: my-user
            password: ghp_your_token_here
```

**Identity:** `hostname: ghcr.io` (no `path`)  
**Matches:** `ghcr.io/any-org/any-repo`, `ghcr.io/foo/bar`, etc. — all paths on this hostname.
{{< /step >}}

{{< step >}}
**Identity by hostname + exact path**

Add an identity that matches a **specific path** on a hostname:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # Hostname + exact path identity, before the hostname-only consumer
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/production  # Exact path match
        credentials:
          - type: OCICredentials/v1
            username: prod-user
            password: ghp_production_token
      # ... other consumers
```

**Identity:** `hostname: ghcr.io` + `path: my-org/production`  
**Matches:** Only `ghcr.io/my-org/production` (exact match)  
**Differs from step 1:** This consumer matches only one specific path. The hostname-only consumer from step 1 also matches `ghcr.io/my-org/production`. The first matching consumer wins, so add this consumer **before** the hostname-only consumer.
{{< /step >}}

{{< step >}}
**Identity by hostname + path pattern**

Add an identity that matches **multiple paths** using a glob pattern:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # ... the my-org/production consumer from step 2
      # Hostname + path glob identity, before the hostname-only consumer
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/*  # Glob — matches one segment after my-org/
        credentials:
          - type: OCICredentials/v1
            username: org-user
            password: ghp_org_token
```

**Identity:** `hostname: ghcr.io` + `path: my-org/*`  
**Matches:** `ghcr.io/my-org/staging`, `ghcr.io/my-org/dev`, etc. — any single segment after `my-org/`  
**Differs from step 2:** Uses a glob pattern (`*`) instead of an exact path. This pattern also matches `my-org/production` from step 2, so add it after the step 2 consumer and before the hostname-only consumer.
{{< /step >}}

{{< step >}}
**Identity via Docker config (fallback)**

Add a `repositories` section to use Docker config for **any registry** not matched by consumers:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
    # ... other consumers
    # Docker config fallback
    repositories:
      - repository:
          type: DockerConfig/v1
          dockerConfigFile: "~/.docker/config.json"  # Fallback for unmatched registries
```

**Identity:** Derived from the `auths` section in Docker config file (`~/.docker/config.json`)  
**Matches:** Any registry with credentials in Docker config that wasn't matched by a consumer  
**Differs from steps 1-3:** This is a **repository** (not a consumer). OCM checks all consumers first, then falls back to repositories. Use this for registries you authenticate with `docker login`.
{{< /step >}}

{{< step >}}
**Verify credentials resolve**

Config alone does not prove authentication works. Run any read-only command that
touches a protected registry and watch it succeed. `get cv` resolves credentials,
authenticates, and lists the component version without changing anything:

```bash
ocm get cv ghcr.io/my-org/production//ocm.software/examples/demo:1.0.0
```

To see **how** credentials were resolved, raise the
log level:

```bash
ocm --loglevel debug get cv ghcr.io/my-org/production//ocm.software/examples/demo:1.0.0
```

A successful listing confirms the identity matched and the credentials were
accepted by the registry. A `401 Unauthorized` points at a mismatched identity or
wrong credentials, see [Troubleshooting](#troubleshooting) below.
{{< /step >}}

{{< /steps >}}

## Complete Example Configuration

Here's a complete configuration combining all identity types:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # Exact path: matches only ghcr.io/my-org/production (first, so it wins over the glob)
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/production
        credentials:
          - type: OCICredentials/v1
            username: prod-user
            password: ghp_production_token
      # Path glob: matches ghcr.io/my-org/staging, ghcr.io/my-org/dev, etc.
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
            path: my-org/*
        credentials:
          - type: OCICredentials/v1
            username: org-user
            password: ghp_org_token
      # Hostname only: matches all other paths on ghcr.io
      - identities:
          - type: OCIRegistry/v1
            hostname: ghcr.io
        credentials:
          - type: OCICredentials/v1
            username: my-user
            password: ghp_your_token_here
    # Docker config: fallback for any registry not matched above
    repositories:
      - repository:
          type: DockerConfig/v1
          dockerConfigFile: "~/.docker/config.json"
```

**Resolution order** (the first matching consumer wins; see [Credential Resolution Tutorial]({{< relref "/docs/concepts/credential-resolution.md" >}}) for details):

1. `ghcr.io/my-org/production` → uses `prod-user` (exact path match)
2. `ghcr.io/my-org/staging` → uses `org-user` (glob `my-org/*` match)
3. `ghcr.io/other-org/repo` → uses `my-user` (hostname-only match)
4. `docker.io/library/nginx` → uses Docker config (no consumer matched)

## Troubleshooting

{{< callout context="tip" >}}
Use `ocm --loglevel debug` to enable debug logging. This shows which consumers are checked and how credentials are resolved.
{{< /callout >}}

### Symptom: `401 Unauthorized` for a registry with explicit credentials

**Cause:** The consumer identity doesn't match the request. Common issues: mismatched `path` or `hostname`.

**Fix:** Check that `hostname` and `path` match the registry URL exactly. Remember that `path: my-org` does **not** match `my-org/production`.

### Symptom: `401 Unauthorized` for a registry that should use Docker fallback

**Cause:** Docker config doesn't have credentials for that registry.

**Fix:** Run `docker login <registry-hostname>`, then retry the OCM command.

## Related Documentation

- [Changelog: Migrate Legacy Credentials]({{< relref "docs/changelog/migrate-legacy-credentials.md" >}}) - Migrate an existing legacy OCM `.ocmconfig` file so it works with the new OCM
- [Concept: Credential Resolution]({{< relref "/docs/concepts/credential-resolution.md" >}}) - learn how OCM resolves credentials by experimenting step-by-step
- [Concept: Credential System]({{< relref "/docs/concepts/credential-system.md" >}}) - Learn how the credential system automatically finds the right credentials for each operation
- [Reference: Credential Types]({{< relref "/docs/reference/configuration/credential-types.md" >}}) - all built-in typed credential types and their fields
